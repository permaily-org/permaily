package providersync

import (
	"fmt"

	"bytes"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/store"
)

// errEndWrite is a step's end write that failed (V2).
var errEndWrite = errors.New("providersync: the step's end write failed")

// finishOwed takes over the claims this enclave owes a decision: a
// deletion it committed and could not end (its last write failed), and the
// claims the walk of the claims found left unfinished by their worker past
// ClaimStale. No later event may name their message (deleted, or moved
// where no unit reads it), so without this a claim stayed deleting, or an
// import over a published copy importing, until it expired, the copy of a
// message the provider no longer has readable meanwhile (found by the
// simulation on fresh seeds, Outlook 5885; the orchestrator's case of a
// stop before the copy's delete). Each is opened as any check is: a
// deleting one finished (no provider call), a checking one decided on its
// evidence, an importing one taken over stale. One whose turn finds no
// time stays owed; any other is forgotten once tried (the walk finds it
// again if it is still unfinished).
func (st *step) finishOwed() error {
	if st.ps.owedTried {
		// Once a poll, at its first step: a claim owed that cannot end
		// never takes every step's first call from the live mail (the
		// eighth review's 45268).
		return nil
	}
	st.ps.owedTried = true
	owed := st.e.owedFinishes(st.id())
	if len(owed) > 0 && st.kind == contracts.MailboxOutlook && st.list == nil {
		// A Graph import is placed with the step's listing: read first,
		// or its takeover found its parent unplaced and waited, every
		// walk (the sixth review, U6).
		if err := st.listFolders(); err != nil {
			if errors.Is(err, errDiscovering) {
				return nil
			}
			return err
		}
		st.ps.list = st.list
	}
	for _, o := range owed {
		if !st.mayStart() {
			return nil
		}
		// The debt is judged again by the claim as it is now: one ended
		// since (stored, gone, excluded by another worker, or none) owes
		// nothing; one still in progress (importing, checking, a deletion
		// committed and not finished, D35) is owed still (6g, Gmail 69978:
		// a claim stored meanwhile by the other enclave was checked hours
		// later, two writes in a quiet hour).
		if c, err := st.imp().Read(st.ctx, st.box, o); errors.Is(err, store.ErrNotFound) || err == nil && !c.Deleted && (c.State == mailboxes.ClaimStored || c.State == mailboxes.ClaimGone || c.State == mailboxes.ClaimExcluded) {
			st.e.finished(st.id(), o)
			continue
		} else if err != nil {
			return err
		}
		// Judged as a listed import is, if it is one: by the date its body
		// says (Gmail) or its claim stored (Graph, IMAP), its place, its
		// size and the person's own deletion (the eighth review's 44778:
		// a takeover with no date stored a message outside the window).
		// Listed, through the one rule with no claim in hand: the stale
		// claim it takes over keeps its first writer's origin, which the
		// body read checks (toldLive), so a claim told live is admitted.
		w := &work{o: o, op: opCheck, pass: passUnit, adm: importAdmission(admitInfo{listed: true}, providers.Change{}, nil), owed: true, since: st.e.owedSince(st.id(), o, st.e.now())}
		err := st.one(w)
		switch {
		case w.terminal:
			st.e.finished(st.id(), o)
		case err == nil || errors.Is(err, errWait):
			// It waited for time, its place or its own young claim: owed
			// still, tried again at the next poll from what was kept (the
			// eighth review's 45268: forgotten after one try, its next try
			// a TallyEvery later began from nothing, 181 times).
			st.e.triedFinish(st.id(), o)
		default:
			st.e.finished(st.id(), o)
			return err
		}
	}
	return nil
}

// run is the kind's work of one step, between its reads and its end
// writes; it says whether the poll goes on.
func (st *step) run() (bool, error) {
	found, err := st.readSync()
	if err != nil {
		return false, err
	}
	if !found {
		if err := st.bootstrap(); err != nil {
			return false, err
		}
	}
	if st.sync.Rebuild {
		// The reset a state made again owes, whoever made it and however
		// a step was cut since (F3).
		if err := st.resetAll(); err != nil {
			return false, err
		}
	}
	// The walk of the claims, when one is under way, before any claim
	// write of the step (walkTally).
	// A walk that fails holds nothing up: counts are never a reason for
	// mail to wait (R4).
	var more bool
	if werr := st.walkTally(); werr != nil {
		st.e.count("tally_failed")
	}
	err = st.stopHistory()
	if err == nil {
		err = st.finishOwed()
	}
	switch {
	case err != nil:
	case st.kind == contracts.MailboxGmail:
		more, err = st.runGmail()
	case st.kind == contracts.MailboxIMAP:
		more, err = st.runIMAP()
	default:
		more, err = st.runGraph()
	}
	if errors.Is(err, errDiscovering) {
		// A walk of the folders not done yet, or no time left in the step
		// for the listing, wherever a step asked for it: no failure, the
		// next step goes on (F11).
		more, err = true, nil
	}
	werr := st.end()
	if werr != nil {
		// The fold# texts kept stay: a write that failed forgot its own,
		// and the next write of one gone stale meets its version (U3).
		st.lostCounts()
	}
	if werr != nil && err == nil && !errors.Is(werr, errSyncLost) {
		err = fmt.Errorf("%w: %w", errEndWrite, werr)
	}
	if err != nil {
		return false, err
	}
	return (more || st.cut.Load()) && st.syncOK, nil
}

// end is the step's end writes: each changed fold# entry, then the sync
// entry at the version of its last read or write, then the handoffs that
// write made safe (L1). A step that changed nothing writes nothing: nor
// one whose state marshals to the text it read or wrote, as a quiet poll's
// full turn of the rotation leaves it, its place where it began (quiet
// polls, 2026-12-27).
func (st *step) end() error {
	for _, h := range slices.Sorted(maps.Keys(st.folds)) {
		f := st.folds[h]
		if f.dirty && !f.gone && f.c != nil {
			if err := st.writeFold(f); err != nil {
				st.syncOK = false
				return err
			}
		}
	}
	if st.dirty && len(st.handoffs) == 0 && st.syncUnchanged() {
		st.dirty = false
	}
	if st.dirty || len(st.handoffs) > 0 {
		if err := st.writeSync(); err != nil {
			return err
		}
	}
	st.handoff()
	return nil
}

// syncUnchanged says the step's sync state marshals to the text it last
// read or wrote, every write of it so far having succeeded: writing it
// would store the same entry again.
func (st *step) syncUnchanged() bool {
	if !st.syncOK || st.sync == nil || st.syncText == nil {
		return false
	}
	plain, err := MarshalSync(st.sync)
	return err == nil && bytes.Equal(plain, st.syncText)
}

// bootstrap makes the sync state the step found missing. With no provider
// claim it is the first poll (ADR 0042, "Bootstrap"); with one it is a
// storage fault, made again at once (ErrExists: read, and gone on with)
// and followed by a reset of every scope whose reconciliation checks every
// claim by its own evidence (choice 54, N1).
func (st *step) bootstrap() error {
	if err := st.alive(); err != nil {
		return err
	}
	claims, err := st.imp().List(st.ctx, st.box, "", "", 1)
	if err != nil {
		return err
	}
	now := st.e.now()
	s := &SyncState{V: 1, Kind: st.kind, Phase: PhaseImporting, Import: ImportCounts{StartedAt: now}}
	lost := len(claims) > 0 || st.syncVer != 0
	switch {
	case lost:
		s.Phase = PhaseSyncing
		st.e.count("sync_lost")
	case st.box.HistoryDays == 0:
		s.Phase = PhaseSyncing
	}
	if st.kind == contracts.MailboxGmail && !lost {
		s.GmailHistory = st.box.GmailBaseline
		if st.box.HistoryDays > 0 {
			s.Backfill = &Backfill{After: st.box.ConnectedAt.AddDate(0, 0, -st.box.HistoryDays).Add(-24 * time.Hour), StartedAt: now}
		}
	}
	if st.kind == contracts.MailboxGmail && lost {
		// The live position is taken again before anything else.
		base, err := st.src.Baseline(st.ctx, providers.Scope{Kind: st.kind})
		if err != nil {
			return err
		}
		s.GmailHistory = base.HistoryID
	}
	// The reset is owed from this very write (F3).
	s.Rebuild = lost
	st.sync, st.dirty = s, true
	if err := st.writeSync(); err != nil {
		if !errors.Is(err, errSyncLost) {
			return err
		}
		// The other enclave made it first: read it and go on.
		found, err := st.readSync()
		if err != nil {
			return err
		}
		if !found {
			return errSyncLost
		}
		return nil
	}
	return nil
}

// resetAll starts the reset of every scope after a local checkpoint lost
// (G4): Gmail's new baseline and enumeration; for Graph, a new round
// written to every fold# before the sync write that clears its live; for
// IMAP every folder's position kept; and one reconciliation of every claim
// of the mailbox, started only after those writes.
func (st *step) resetAll() error {
	now := st.e.now()
	switch st.kind {
	case contracts.MailboxGmail:
		st.mu.Lock()
		st.beginResync(now)
		st.sync.Resync = &Resync{Baseline: providers.Position{HistoryID: st.sync.GmailHistory}, StartedAt: now}
		st.sync.Rebuild = false
		st.mu.Unlock()
	case contracts.MailboxOutlook, contracts.MailboxIMAP:
		hs, err := st.listFolds()
		if err != nil {
			return err
		}
		st.mu.Lock()
		have := map[string]bool{}
		for _, f := range st.sync.Folders {
			have[f.Folder] = true
		}
		st.mu.Unlock()
		for _, h := range slices.Sorted(maps.Keys(hs)) {
			fe, err := st.readFold(h)
			if err != nil {
				return err
			}
			if fe.c == nil {
				continue
			}
			if st.kind == contracts.MailboxOutlook {
				if err := st.blankFold(fe); err != nil {
					return err
				}
			}
			st.mu.Lock()
			if !have[h] && len(st.sync.Folders) < providers.MaxFolders {
				st.sync.Folders = append(st.sync.Folders, FolderState{Folder: h, Cursor: true})
				have[h] = true
			}
			st.mu.Unlock()
		}
		st.mu.Lock()
		st.beginResync(now)
		st.sync.Resync = &Resync{StartedAt: now}
		st.sync.Rebuild = false
		st.mu.Unlock()
	}
	return st.writeSync()
}

// blankFold gives a Graph folder a new round from its start. One already
// blank is not written again: a reset of every folder cut by its step's
// time goes on at the next poll where it stopped, and a mailbox of nearly
// MaxFolders ends it at 500 ms a store call too (the fourteenth review,
// R14.2: 192 writes in a step of 60 s, begun again from the first at every
// poll).
func (st *step) blankFold(fe *foldEntry) error {
	if fe.c.Delta == "" && fe.c.Backfill == "" && fe.c.Unit == nil && fe.c.LiveUnit == nil {
		return nil
	}
	fe.c.Delta, fe.c.Backfill, fe.c.Unit, fe.c.LiveUnit = "", "", nil, nil
	return st.writeFold(fe)
}

// beginResync puts the state in resyncing with a new reconciliation (a
// reset during a resync starts a new one), clearing every Graph folder's
// live: what a lost state or a lost cursor restarts. Its caller holds st.mu
// and writes the state.
func (st *step) beginResync(now time.Time) {
	st.beginReconcile(now, nil, true)
}

// beginReconcile is beginResync clearing the live of the folders that
// restart only (restart, by their HMAC; every one with all): a reset of
// one Graph folder leaves the others' (G9).
func (st *step) beginReconcile(now time.Time, restart []string, all bool) {
	s := st.sync
	if s.Phase != PhaseResyncing {
		s.PhaseBefore = s.Phase
		s.Phase = PhaseResyncing
	}
	s.Reconcile = &Reconcile{StartedAt: now, Nonce: random(16)}
	st.begun = true
	s.Unit = nil
	s.CaughtUp = true
	for i := range s.Folders {
		if all || slices.Contains(restart, s.Folders[i].Folder) {
			s.Folders[i].Live = false
		}
	}
	st.dirty = true
	st.e.count("reset")
}

// maybeEndResync returns the phase to what it was once the enumeration has
// completed and the reconciliation passed its last claim (ADR 0042,
// "Resets", 4), and leaves importing once every backfill is done or a
// bound stopped it.
func (st *step) maybeEndPhase(enumerated bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	s := st.sync
	if s.Phase == PhaseResyncing && enumerated && s.Reconcile == nil {
		s.Phase, s.PhaseBefore = s.PhaseBefore, ""
		if s.Phase == "" {
			// A state written resyncing without the phase before it.
			s.Phase = PhaseSyncing
		}
		s.Resync = nil
		st.dirty = true
	}
	if s.Phase == PhaseImporting && st.backfillsDone() {
		s.Phase = PhaseSyncing
		st.dirty = true
	}
	if s.Phase == PhaseResyncing && s.PhaseBefore == PhaseImporting && st.backfillsDone() {
		s.PhaseBefore = PhaseSyncing
		st.dirty = true
	}
}

// backfillsDone says the history import ended: Gmail's backfill listed to
// its end or stopped by a bound; Graph's and IMAP's per folder (folds),
// which their steps record in folderBackfills.
func (st *step) backfillsDone() bool {
	s := st.sync
	if s.Import.StoppedWhy != "" {
		return true
	}
	switch st.kind {
	case contracts.MailboxGmail:
		return s.Backfill == nil || s.Backfill.Done
	}
	return st.foldersDone
}

// unitRun is one unit as a step works on it: its scope's name, the start
// it was found with, and how a start is written.
type unitRun struct {
	scope string
	u     providers.Unit
	// start is the stored unit start (sync.unit or fold#.unit); write
	// writes it before the unit's first effect.
	start *UnitStart
	write func(*UnitStart) error
	// items builds the unit's work from its changes, each with its claim
	// as read (nil: none).
	items func(ch providers.Change, c *mailboxes.ProviderClaim, resumed bool) *work
	// batch, when set, opens up to that many items' claims before their
	// reads (Graph: the listing is read after the claim writes).
	batch func(ws []*work) error
	// after, afterDone: where the reading this unit comes from moves its
	// scope's cursor, kept in its start (Graph, U10).
	after     string
	afterDone bool
	// placeMarked: a refusal for place this unit made is kept by its
	// scope's durable mark (a fold#'s passed_over, which gives the folder
	// its add-only round once it is included again), or needs none
	// (Gmail: a label change is a later history record).
	placeMarked bool
}

// provedFor says a claim holding its unit's nonce is proved to the unit's
// resumption: stored or gone; refused for a bound (a size, a structure: the
// message's own); refused for its place only while placeMarked. A refusal
// for place whose mark is not there (lost with the end write of the step
// that refused it) proves nothing: the message is judged again, its place
// perhaps back (the ninth review, X8, Outlook 57384). The person's
// deletion is decided before this.
func provedFor(c *mailboxes.ProviderClaim, placeMarked bool) bool {
	switch c.State {
	case mailboxes.ClaimStored, mailboxes.ClaimGone:
		return true
	case mailboxes.ClaimExcluded:
		return c.ExcludedWhy != mailboxes.ExcludedPlace || placeMarked
	}
	return false
}

// unitResult is how a unit ended in a step.
type unitResult struct {
	done    bool // every effect terminal: the cursor may pass it
	effects bool // the unit had effects (its start was written)
	// waiting: an effect waits on another worker's younger claim (or a
	// parent not placed): this poll goes no further with the unit.
	waiting bool
	nonce   string
}

// runUnit works on one unit (ADR 0042, "Units and progress"): with the
// same identity and digest as the stored start, an item whose claim holds
// the start's nonce and is proved by it (provedFor) is not asked of the
// provider again; otherwise a new nonce, written as the unit's start before
// its first effect. An effect that is not terminal keeps the unit for a
// later step. Each item's claim is read as the scan reaches it and its
// effect follows at once (a batch: as many items as the step's calls fit),
// and what the poll found proved under the nonce is not read again by its
// later steps, so what a step does before its first effect does not grow
// with the unit (the ninth review, X1: a step read every claim of a page of
// 100 before any work, at every step, and at 100 ms a store call and 24 s
// a Graph call no claim was ever written). Every claim is still read
// before its own write.
func (st *step) runUnit(r unitRun) (unitResult, error) {
	res, err := st.unitSteps(r)
	if err == nil && !res.done && !res.waiting && (st.cut.Load() || r.start != nil && r.start.StartedAt.Before(st.ps.started)) {
		// Due work put off because it did not fit the step, before any
		// claim too, or a unit an earlier poll left that this one did not
		// finish: undone, so a read alone is no OK poll (the ninth review,
		// X2). Waits by design (another worker's young claim, a place
		// whose links are being read) are not.
		st.ps.undone.Store(true)
	}
	return res, err
}

// unitSteps is runUnit's work.
func (st *step) unitSteps(r unitRun) (unitResult, error) {
	id, dg := st.unitID(r.scope, r.u), st.unitDigest(r.u)
	nonce, resumed := "", false
	if r.start != nil && r.start.ID == id && r.start.Digest == dg && (r.after == "" || r.start.After != "") {
		// A Graph unit's start without the link of its reading (written
		// before it was kept) is not resumed: it begins again with a new
		// nonce, so nothing is skipped on a reading whose link is lost
		// (the eighth review, W2).
		nonce, resumed = r.start.Nonce, true
	}
	res := unitResult{done: true}
	since := st.e.now()
	if resumed {
		since = r.start.StartedAt
	}
	begun := false
	var cur *UnitStart
	if resumed {
		cur = r.start
	}
	// begin writes the unit's start, once, before its first effect.
	begin := func() error {
		if begun {
			return nil
		}
		begun = true
		if !resumed {
			nonce = random(16)
			start := &UnitStart{ID: id, Digest: dg, Nonce: nonce, StartedAt: since, After: r.after, AfterDone: r.afterDone}
			if err := r.write(start); err != nil {
				return err
			}
			cur = start
		}
		res.effects, res.nonce = true, nonce
		return nil
	}
	// The prefix of changes that need nothing more (R10.2): skipped unread
	// when resumed; grown while each change, in order, needs nothing; kept
	// in the unit's start when a step leaves the unit with more of it.
	skip := 0
	if resumed {
		skip = min(r.start.Prefix, len(r.u.Changes))
		if skip > 0 {
			st.oweTally()
		}
	}
	prefix, open := skip, true
	mark := func(i int, nothing bool) {
		if open && nothing {
			prefix = i + 1
		} else {
			open = false
		}
	}
	keep := func() error {
		if prefix <= skip {
			return nil
		}
		var s UnitStart
		if cur != nil {
			s = *cur
		} else {
			nonce = random(16)
			s = UnitStart{ID: id, Digest: dg, Nonce: nonce, StartedAt: since, After: r.after, AfterDone: r.afterDone}
		}
		s.Prefix = prefix
		if err := r.write(&s); err != nil {
			return err
		}
		cur, skip = &s, prefix
		return nil
	}
	var todo []*work
	calls := 0
	for i, ch := range r.u.Changes {
		if i < skip {
			continue
		}
		if err := st.alive(); err != nil {
			return unitResult{}, err
		}
		if resumed && st.ps.proved[provedKey{nonce, ch.Occurrence}] {
			st.oweTally()
			mark(i, true)
			continue
		}
		if r.batch == nil && !st.mayStart() {
			// No effect fits: the rest waits for a later step, unread.
			if !begun {
				return unitResult{}, keep()
			}
			res.done = false
			break
		}
		if r.batch != nil && len(todo) > 0 && !st.callsFit(calls+1) {
			// The batch has what the step's calls fit: the rest unread.
			res.done = false
			break
		}
		c, err := st.imp().Read(st.ctx, st.box, ch.Occurrence)
		if errors.Is(err, store.ErrNotFound) {
			c = nil
		} else if err != nil {
			return unitResult{}, err
		}
		if c != nil && c.Deleted {
			// The person deleted the copy: done, whatever the provider
			// does, until the claim expires (choice 11), once its own
			// delete is finished; until then the unit waits (F8).
			err := st.finishPersons(c)
			if err != nil {
				res.done, res.waiting = false, true
			}
			mark(i, err == nil)
			continue
		}
		if resumed && c != nil && c.CheckedIn == nonce && provedFor(c, r.placeMarked) {
			// Made terminal by an earlier step of this unit, which counted
			// it, unless that step's end write was lost: a walk of the
			// claims says.
			st.ps.prove(provedKey{nonce, ch.Occurrence})
			st.oweTally()
			mark(i, true)
			continue
		}
		w := r.items(ch, c, resumed)
		if w == nil {
			mark(i, true)
			continue
		}
		if r.batch != nil {
			// A batch's items as far as the step's calls fit: the rest is
			// read by a later step.
			n := st.callsOf(w)
			if w.op == opImport {
				n = max(n, 2)
			}
			if len(todo) > 0 && !st.callsFit(calls+n) {
				res.done = false
				break
			}
			todo, calls = append(todo, w), calls+n
			mark(i, false)
			continue
		}
		if err := begin(); err != nil {
			return unitResult{}, err
		}
		w.nonce, w.since = nonce, since
		if w.pass == 0 {
			w.pass = passUnit
		}
		err = st.one(w)
		if errors.Is(err, errWait) {
			if !w.settleOnly {
				res.done, res.waiting = false, true
			}
			mark(i, false)
			continue
		}
		if err != nil {
			return unitResult{}, err
		}
		if !w.terminal && !w.settleOnly {
			res.done = false
		}
		// A refusal for the folder's own place whose mark is not durable
		// yet (it goes with the step's end write), or an effect that leaves
		// another debt to that write, ends the prefix: a resumption after a
		// lost end write must meet it again (the eleventh review, R11.1).
		mark(i, (w.terminal || w.settleOnly) && !w.debt && (!w.placeRefused || r.placeMarked))
	}
	if len(todo) == 0 {
		if !res.done {
			if err := keep(); err != nil {
				return unitResult{}, err
			}
		}
		return res, nil
	}
	if !st.mayStart() {
		return unitResult{}, keep()
	}
	if err := begin(); err != nil {
		return unitResult{}, err
	}
	for _, w := range todo {
		w.nonce, w.since = nonce, since
		if w.pass == 0 {
			w.pass = passUnit
		}
	}
	if err := r.batch(todo); err != nil {
		return unitResult{}, err
	}
	for _, w := range todo {
		if w.settleOnly {
			// Decided if it could be, never what holds its unit: the walk
			// of the claims takes it over otherwise (U6).
			continue
		}
		if !w.terminal {
			res.done = false
		}
		if w.waited {
			res.waiting = true
		}
	}
	if !res.done {
		if err := keep(); err != nil {
			return unitResult{}, err
		}
	}
	return res, nil
}

// provedKey is a claim found proved under a unit's nonce (provedFor).
type provedKey struct {
	nonce string
	o     providers.Occurrence
}
