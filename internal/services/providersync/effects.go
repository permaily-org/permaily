package providersync

import (
	"encoding/hex"
	"errors"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/inbox"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/store"
)

// The effects on one message, each ordered by its claim (ADR 0042, "Effect
// boundaries"): the claim written (made, taken over, or moved to checking)
// before the provider is read about that message, and the effect committed
// by a write at that version, so an observation made before another
// effect's write never commits. No stored position, cursor or list
// authorises a deletion: a deletion rests on Source.Evidence about that one
// message, read in the step that deletes, after its checking write.

// op is what a unit asks of one message.
type op int

const (
	// opImport: an addition (or a change of a message not held) to read
	// and store, exclude or find gone.
	opImport op = iota + 1
	// opCheck: a held message's removal candidate, or a reconciliation's
	// check: its evidence read after its checking write.
	opCheck
	// opAway: the hourly pass's check of a copy kept away (Graph, J2).
	opAway
)

// pass is whose proof slot a check writes (J3, K5).
type pass int

const (
	passUnit pass = iota + 1
	passReconcile
	passAway
)

// admitInfo is how an addition is admitted and what its origin is (ADR
// 0042, "The admission rule", "Origin").
type admitInfo struct {
	// listed: listed from the past (a backfill, a reset's enumeration, a
	// Graph round, a folder newly included): admitted only by its date.
	listed bool
	// live: from the live stream as new mail (Gmail's messageAdded after
	// the baseline, an IMAP UID at or above the folder's baseline, a Graph
	// delta change after the folder's first round).
	live bool
	// reset: listed by an IMAP reset's enumeration, which copies again what
	// the reset's reconciliation deletes: admitted by its date alone, never
	// stopped by the history bounds (ADR 0042, "The admission rule", T36).
	reset bool
	// date is the listing's date when it gives one (Graph, IMAP).
	date time.Time
	// gmailBackfill: Gmail's backfill, which leaves to the live stream a
	// message whose historyId is above the baseline, or not given.
	gmailBackfill bool
	// graphLive: a Graph live addition, whose parent is read before its
	// body (J7).
	graphLive bool
}

// work is one message a step works on.
type work struct {
	o     providers.Occurrence
	op    op
	pass  pass
	adm   admitInfo
	nonce string
	size  int64
	// idx is the work's change's place in its unit (F6); counted only
	// for a unit's work, which has its nonce. fold is the fold# its unit
	// lives in (Graph, IMAP), where its counts go (G6).
	idx  int
	fold *foldEntry
	// c is the claim once opened; awayEnt and away the entry an away check
	// read after its checking write.
	c       *mailboxes.ProviderClaim
	awayEnt *store.Entry
	away    *Away
	// opened: its claim write is done and its reads are owed.
	opened   bool
	terminal bool
	// src, when set, is the Source this work's reads go through (a side of
	// a Graph step's turns).
	src providers.Source
	// waited: its claim or its reads met errWait.
	waited bool
}

// source is the Source w's reads go through.
func (st *step) source(w *work) providers.Source {
	if w != nil && w.src != nil {
		return w.src
	}
	return st.src
}

// errWait is an effect that is not terminal now (a younger claim of
// another worker, a parent not placed, a mark that lost its version): its
// unit waits.
var errWait = errors.New("providersync: the effect is not terminal yet")

// open writes w's claim before anything of the provider is read about it:
// an import's claim made or taken over (importing), a check's moved to
// checking. It answers terminal when nothing is owed (a claim held stored,
// nothing held for a removal), opened when w's reads are owed, errWait when
// another worker's younger claim holds it.
func (st *step) open(w *work) error {
	if err := st.alive(); err != nil {
		return err
	}
	if w.op == opImport {
		return st.acquire(w)
	}
	c, err := st.e.cfg.Importer.Read(st.ctx, st.box, w.o)
	if errors.Is(err, store.ErrNotFound) {
		w.terminal = true
		return nil
	}
	if err != nil {
		return err
	}
	w.c = c
	if c.Deleted {
		if err := st.finishPersons(c); err != nil {
			return errWait
		}
		w.terminal = true
		return nil
	}
	switch c.State {
	case mailboxes.ClaimStored:
		return st.checking(w)
	case mailboxes.ClaimExcluded, mailboxes.ClaimGone:
		w.terminal = true
		return nil
	}
	// Importing, checking or deleting: a younger one waits; a stale one is
	// taken over by Claim and decided on this step's own reading.
	return st.acquire(w)
}

// acquire takes w's claim through Claim and says what is owed by what it
// acquired (mailboxes.Acquisition).
func (st *step) acquire(w *work) error {
	imp := st.e.cfg.Importer
	for range 2 {
		// What is known of the message is stored with its claim (G8): the
		// live stream's origin, the listing's date.
		origin := ""
		if w.adm.live {
			origin = mailboxes.OriginLive
		}
		c, err := imp.ClaimAs(st.ctx, st.box, w.o, origin, w.adm.date)
		switch {
		case errors.Is(err, inbox.ErrClaimed):
			return errWait
		case errors.Is(err, mailboxes.ErrClaimTooOld):
			// Its copy expired a day before: nothing is left to decide.
			w.terminal = true
			return nil
		case err != nil:
			return err
		}
		w.c = c
		st.mu.Lock()
		st.effects++
		st.mu.Unlock()
		switch c.Acquired {
		case mailboxes.HeldDeleted:
			// The person's delete: finished before it is done with (G5).
			if err := st.finishPersons(c); err != nil {
				return errWait
			}
			w.terminal = true
			return nil
		case mailboxes.HeldStored:
			w.terminal = true
			return nil
		case mailboxes.HeldDeleting:
			// A deletion committed by a stopped worker: finished, then the
			// event that waited on it decided anew.
			if err := imp.Finish(st.ctx, st.box, c); err != nil {
				return err
			}
			if w.op != opImport {
				w.terminal = true
				return nil
			}
			continue
		case mailboxes.AcquiredCheck:
			w.op = opCheck
			w.opened = true
			return nil
		}
		// New, fresh or stale: an import's reads are owed.
		w.op = opImport
		w.opened = true
		return nil
	}
	return errWait
}

// checking moves a stored claim to checking at the version read, carrying
// the other pass's slot (both, for the away pass).
func (st *step) checking(w *work) error {
	c := w.c
	cw := mailboxes.ClaimWrite{To: mailboxes.ClaimChecking, CheckedAt: c.CheckedAt}
	switch w.pass {
	case passUnit:
		cw.ReconciledIn = c.ReconciledIn
	case passReconcile:
		cw.CheckedIn = c.CheckedIn
	case passAway:
		cw.CheckedIn, cw.ReconciledIn = c.CheckedIn, c.ReconciledIn
	}
	if err := st.e.cfg.Importer.Transit(st.ctx, st.box, c, cw); err != nil {
		if errors.Is(err, mailboxes.ErrClaimTooOld) {
			w.terminal = true
			return nil
		}
		return st.refused(w, err)
	}
	st.mu.Lock()
	st.effects++
	st.mu.Unlock()
	w.opened = true
	return nil
}

// finish does w's reads and its terminal write, its claim opened.
func (st *step) finish(w *work) error {
	if w.terminal || !w.opened {
		return nil
	}
	if w.op == opImport {
		return st.fetch(w)
	}
	return st.decide(w)
}

// reject ends an import that is not stored through the claim's own
// Rejection: excluded (its place, too_large) or gone for a claim acquired
// new or fresh; a stale takeover is written deleting and finished, so it
// never ends terminal over a readable item. Only accepted evidence (a
// Gmail excluded label, not found, an excluded well-known parent) comes
// here for a stale takeover; every other refusal goes through refuse.
func (st *step) reject(w *work, to mailboxes.ClaimState, why string) error {
	imp := st.e.cfg.Importer
	cw, err := w.c.Rejection(to, why)
	if err != nil {
		return err
	}
	cw.CheckedAt = st.e.now()
	if cw.To != mailboxes.ClaimDeleting {
		cw.CheckedIn = w.nonce
	}
	if err := imp.Transit(st.ctx, st.box, w.c, cw); err != nil {
		return st.refused(w, err)
	}
	if cw.To == mailboxes.ClaimDeleting {
		checked, reconciled := st.proofs(w)
		if err := imp.FinishIn(st.ctx, st.box, w.c, checked, reconciled); err != nil {
			return err
		}
	}
	w.terminal = true
	return nil
}

// refuse ends an import refused for a reason that is no evidence the
// message is gone (too large, too complex, unreadable, its date, a place
// that is not evidence; review of #310, F1): a stale takeover keeps the
// copy an earlier writer published, marked stored over it
// (Importer.Keep), and later evidence may still remove it; one that holds
// only staged parts, or a claim acquired new or fresh, is ended by its
// Rejection as reject does.
func (st *step) refuse(w *work, to mailboxes.ClaimState, why string) error {
	if w.c != nil && w.c.Acquired == mailboxes.AcquiredStale && w.c.State == mailboxes.ClaimImporting {
		kept, err := st.e.cfg.Importer.Keep(st.ctx, st.box, w.c, w.nonce)
		switch {
		case errors.Is(err, mailboxes.ErrMarkLost):
			return errWait
		case err != nil:
			return st.refused(w, err)
		case kept:
			st.e.count("stale_kept")
			w.terminal = true
			return nil
		}
	}
	return st.reject(w, to, why)
}

// RawTriesMax is how many reads of one message in a row may answer
// outside their shape before the engine stops waiting for it.
const RawTriesMax = 3

// unreadable answers a message whose read came back outside its shape. The
// first RawTriesMax−1 times its unit waits (the claim is taken over and
// read again once stale); then, so that one message never holds its
// mailbox's stream for ever, its claim is ended by Rejection(excluded,
// too_complex) and counted, once, as a message that could not be copied,
// which the person sees (a stale takeover's rejection is deleting, then
// gone, and the import that takes it over is ended excluded at once).
// Excluded is taken over by any later import of the message (a later
// change, a reset's enumeration), so nothing is lost for good on a
// transient answer; a read that succeeds forgets the count.
func (st *step) unreadable(w *work) error {
	n := st.e.readFailed(st.id(), w.o)
	if n < RawTriesMax {
		return errWait
	}
	if n == RawTriesMax {
		st.count(w, func(s *SyncState) { s.TooComplex++ })
	}
	st.e.count("unreadable")
	return st.refuse(w, mailboxes.ClaimExcluded, mailboxes.ExcludedTooComplex)
}

// notFoundAtImport ends an import the provider answered does not exist:
// gone. A Graph 404 that is no evidence (notFoundIsEvidence false) never
// deletes what a stopped writer may have published: that claim waits (T207).
func (st *step) notFoundAtImport(w *work) error {
	if st.kind == contracts.MailboxOutlook && !st.caps.NotFoundIsEvidence && w.c.Acquired == mailboxes.AcquiredStale {
		return errWait
	}
	return st.reject(w, mailboxes.ClaimGone, "")
}

// graphParent reads a Graph message's parentFolderId now and places it
// with this step's listing.
func (st *step) graphParent(w *work) (providers.Evidence, providers.Class, error) {
	ev, err := st.evidence(w, providers.Scope{Kind: st.kind, Folder: st.scopeFolder(w.o)}, w.o)
	if err != nil {
		return ev, providers.ClassUnknown, err
	}
	if ev.Fact != providers.FactPresent {
		return ev, providers.ClassUnknown, nil
	}
	c, err := st.placeOf(w, ev.Parent)
	return ev, c, err
}

// placeKept says a folder's place is kept from an earlier step (H7).
func (st *step) placeKept(folder string) bool {
	st.e.mu.Lock()
	defer st.e.mu.Unlock()
	kp, ok := st.e.keptPlaces[st.id()+"\x00"+folder]
	return ok && st.e.now().Sub(kp.at) < KeepFor
}

// keptParent is a message's parent an earlier step of this enclave read
// before its body, within KeepFor (H7).
func (st *step) keptParent(w *work) (string, bool) {
	st.e.mu.Lock()
	defer st.e.mu.Unlock()
	kp, ok := st.e.keptParents[st.id()+"\x00"+w.o.ID]
	return kp.value, ok && st.e.now().Sub(kp.at) < KeepFor
}

// classOf places a Graph folder with this step's listing.
func (st *step) classOf(folder string) providers.Class {
	if st.list == nil {
		return providers.ClassUnknown
	}
	return st.list.ClassOf(folder)
}

// fetch reads an import's message after its claim's importing write and
// stores, excludes or finds it gone (ADR 0042, "Storing", "Per provider").
func (st *step) fetch(w *work) error {
	if st.kind == contracts.MailboxOutlook {
		// A body and the parent after it, at the pace this step's calls
		// take, must end inside the step: otherwise the step reads now what
		// the next can keep (the parent and its place) and the import waits
		// for it, rather than being cut and starting over (H7).
		// The calls it needs: the body, the parent after it, and the
		// parent's place unless an earlier step kept it.
		need := time.Duration(3)
		if parent, ok := st.keptParent(w); ok && st.placeKept(parent) {
			need = 2
		}
		if per := st.budget.perCall(); per > 0 && st.ctx.left()-StepCutoff < need*per {
			if _, ok := st.keptParent(w); !ok && st.ctx.left()-StepCutoff >= 2*per {
				// The first half now: the parent and its place.
				if ev, _, err := st.graphParent(w); err == nil && ev.Fact == providers.FactPresent {
					keepIn(st.e, &st.e.keptParents, st.id()+"\x00"+w.o.ID, keptPlace{value: ev.Parent, at: st.e.now()})
				}
			}
			st.e.count("import_deferred")
			return errWait
		}
	}
	if w.adm.graphLive {
		// A live addition's parent before its body (J7, choice 50); one an
		// earlier step of this enclave read, within KeepFor, is not read
		// again (H7): the parent read after the body decides.
		var ev providers.Evidence
		var class providers.Class
		var err error
		if parent, ok := st.keptParent(w); ok {
			ev = providers.Evidence{Occurrence: w.o, Fact: providers.FactPresent, Parent: parent}
			class, err = st.placeOf(w, parent)
		} else {
			ev, class, err = st.graphParent(w)
		}
		if err != nil {
			return err
		}
		switch {
		case ev.Fact == providers.FactNotFound:
			return st.notFoundAtImport(w)
		case class == providers.ClassExcluded && st.gone(ev):
			return st.reject(w, mailboxes.ClaimExcluded, mailboxes.ExcludedPlace)
		case class == providers.ClassExcluded:
			// A child of junk, say: excluded, but no evidence (choice 48).
			return st.refuse(w, mailboxes.ClaimExcluded, mailboxes.ExcludedPlace)
		case class != providers.ClassIncluded:
			return errWait
		}
	}
	release, err := st.e.pool.Reserve(st.ctx, ClassRaw)
	if err != nil {
		return err
	}
	defer release()
	bp := st.e.pool.rawBuffer()
	defer st.e.pool.putRaw(bp)
	st.budget.importMode(w.adm.listed)
	got, err := st.source(w).Raw(st.ctx, w.o, *bp)
	st.budget.importMode(false)
	switch {
	case errors.Is(err, providers.ErrNotFound):
		return st.notFoundAtImport(w)
	case errors.Is(err, providers.ErrTooLarge):
		st.count(w, func(s *SyncState) { s.TooLarge++ })
		return st.refuse(w, mailboxes.ClaimExcluded, mailboxes.ExcludedTooLarge)
	case errors.Is(err, providers.ErrInvalid), err == nil && len(got.Body) == 0 && w.size != 0:
		// An answer outside its shape, or an empty body where the listing
		// said there was one: never stored, never terminal by itself.
		return st.unreadable(w)
	case err != nil:
		return err
	}
	st.e.readOK(st.id(), w.o)
	class := got.Class
	date := got.Date
	// Gmail's labels in the answer are evidence (an excluded label); an
	// IMAP folder's class is not, nor a Graph parent below an excluded
	// well-known folder (choice 48).
	evidence := st.kind == contracts.MailboxGmail
	if st.kind == contracts.MailboxOutlook {
		// The parent after the body and before Store.
		ev, c, err := st.graphParent(w)
		if err != nil {
			return err
		}
		if ev.Fact == providers.FactNotFound {
			return st.notFoundAtImport(w)
		}
		class, date, evidence = c, w.adm.date, st.gone(ev)
		if date.IsZero() && !w.adm.listed {
			// No listing dated it (a reconciliation or a pass finishing a
			// stale import): the date its claim stored (G8, replacing F5's
			// Date header, which a sender writes).
			date = w.c.Date
		}
	}
	switch class {
	case providers.ClassExcluded:
		if !evidence {
			return st.refuse(w, mailboxes.ClaimExcluded, mailboxes.ExcludedPlace)
		}
		return st.reject(w, mailboxes.ClaimExcluded, mailboxes.ExcludedPlace)
	case providers.ClassIncluded:
	default:
		// Unknown: not stored, the unit waits (an unknown raw is not
		// stored; a parent the listing does not place is not terminal).
		return errWait
	}
	if w.adm.gmailBackfill && got.HistoryID > st.box.GmailBaseline {
		// Added or changed after connecting: the live stream decides it.
		return st.refuse(w, mailboxes.ClaimExcluded, mailboxes.ExcludedPlace)
	}
	if w.adm.gmailBackfill && got.HistoryID == 0 {
		// Not said (T94): the live stream brings only what came after the
		// baseline, so the message is decided by its date under the
		// admission rule below, as every listed message is; a message
		// with no date either is skipped and counted (review F4).
		st.e.count("history_id_missing")
	}
	origin := mailboxes.OriginHistory
	if w.adm.live || w.c.Origin == mailboxes.OriginLive || (!date.IsZero() && !date.Before(st.box.ConnectedAt)) {
		// The live stream's, now or when the claim was made (G8).
		origin = mailboxes.OriginLive
	}
	if w.adm.listed && !w.adm.live {
		if !st.admitted(date) {
			st.count(w, func(s *SyncState) { s.Import.Skipped++ })
			return st.refuse(w, mailboxes.ClaimExcluded, mailboxes.ExcludedPlace)
		}
		if date.Before(st.box.ConnectedAt.Add(-ConnectMargin)) && !w.adm.reset && !st.historyOpen() {
			st.count(w, func(s *SyncState) { s.Import.Skipped++ })
			return st.refuse(w, mailboxes.ClaimExcluded, mailboxes.ExcludedPlace)
		}
	}
	err = st.e.cfg.Importer.Import(st.ctx, st.box, w.c, mailboxes.ImportMessage{Raw: got.Body, Origin: origin, Date: date, CheckedIn: w.nonce})
	switch {
	case err == nil:
		if w.c.State != mailboxes.ClaimStored {
			return errWait
		}
		if origin == mailboxes.OriginHistory {
			n := int64(len(got.Body))
			st.count(w, func(s *SyncState) { s.Import.Stored++; s.Import.Bytes += n })
		}
		w.terminal = true
		st.e.count("stored")
		return nil
	case errors.Is(err, mailboxes.ErrTooComplex), errors.Is(err, providers.ErrTooLarge):
		// Refused by the preflight or its bound; a stale takeover over an
		// earlier writer's published copy keeps it, stored (F1), and the
		// person is not told it could not be copied.
		if w.c.State != mailboxes.ClaimStored {
			if errors.Is(err, providers.ErrTooLarge) {
				st.count(w, func(s *SyncState) { s.TooLarge++ })
			} else {
				st.count(w, func(s *SyncState) { s.TooComplex++ })
			}
		}
		w.terminal = true
		return nil
	case errors.Is(err, mailboxes.ErrImportBusy):
		return providers.ErrBusy
	case errors.Is(err, mailboxes.ErrMarkLost):
		// A mark that met another version (no fallback, I6): not
		// terminal, the unit is taken again.
		return errWait
	}
	return st.refused(w, err)
}

// finishPersons finishes a person's delete whose claim was written Deleted
// and whose copy is still there (the delete's answer lost after the claim's
// write, so its mark and its copy's deletion never came): one store read of
// the item, then inbox's Delete when it is there, and no provider call. A
// claim found with no copy is remembered, so an ordinary Deleted claim
// costs that read once in this enclave.
//
// It answers an error while the finish is owed and not confirmed (a read
// or the delete failed, the step's time is up): the caller keeps the claim
// pending, so no cursor or position moves past it (the review of #310,
// F8).
func (st *step) finishPersons(c *mailboxes.ProviderClaim) error {
	r := st.e.cfg.Reader
	if r == nil || !c.Deleted {
		return nil
	}
	if err := st.alive(); err != nil {
		return err
	}
	k := st.id() + "\x00" + c.Key + "\x00" + c.Message
	st.e.mu.Lock()
	done := st.e.personDone[k]
	st.e.mu.Unlock()
	if done {
		return nil
	}
	_, err := r.History(st.ctx, st.box.Box, c.Message)
	switch {
	case errors.Is(err, contracts.ErrNotFound):
	case err != nil:
		st.e.count("person_delete_owed")
		return err
	default:
		if _, err := r.Delete(st.ctx, st.box.Box, []string{c.Message}); err != nil {
			st.e.count("person_delete_owed")
			return err
		}
		st.e.count("person_delete_finished")
	}
	st.e.rememberPerson(k)
	return nil
}

// refused answers a write of w's claim the service refused: another write
// came first (ErrConflict, the person's delete among them), or the claim
// allows no write (ErrTransition: the person deleted the copy). The claim
// is read again: one the person deleted is done; another conflict waits
// for the next step, which reads it afresh.
func (st *step) refused(w *work, err error) error {
	if !errors.Is(err, store.ErrConflict) && !errors.Is(err, store.ErrExists) && !errors.Is(err, mailboxes.ErrTransition) {
		return err
	}
	c, rerr := st.e.cfg.Importer.Read(st.ctx, st.box, w.o)
	if rerr == nil && c.Deleted {
		// The person's delete landed meanwhile: finished before the work
		// is done with, kept waiting while it fails (G5).
		if err := st.finishPersons(c); err != nil {
			return errWait
		}
		w.c, w.terminal = c, true
		return nil
	}
	if errors.Is(err, mailboxes.ErrTransition) {
		return err
	}
	return errWait
}

// admitted is the admission rule for a message listed from the past: its
// provider date at or after connected_at less the history and
// ConnectMargin, at or after now less the retention, and not more than
// ClockSkew in the future; no date, no admission.
func (st *step) admitted(date time.Time) bool {
	if date.IsZero() {
		return false
	}
	now := st.e.now()
	from := st.box.ConnectedAt.AddDate(0, 0, -st.box.HistoryDays).Add(-ConnectMargin)
	return !date.Before(from) && !date.Before(now.AddDate(0, 0, -st.box.RetentionDays)) && !date.After(now.Add(clockSkew))
}

// historyOpen says whether history may still be admitted: no bound of
// choice 10 reached; reaching one now is recorded. A reset's enumeration
// does not ask (admitInfo.reset).
func (st *step) historyOpen() bool {
	t := st.totals()
	st.mu.Lock()
	defer st.mu.Unlock()
	s := st.sync
	if s.Import.StoppedWhy != "" {
		return false
	}
	// The time bound is the import's own: once it has ended, the time
	// since it began bounds nothing (a folder discovered later is admitted
	// by its date, ADR 0042, "The admission rule").
	importing := s.Phase == PhaseImporting || s.PhaseBefore == PhaseImporting
	why := ""
	switch {
	case t.Stored >= HistoryMessagesMax:
		why = StoppedMessages
	case t.Bytes >= HistoryBytesMax:
		why = StoppedBytes
	case importing && !s.Import.StartedAt.IsZero() && st.e.now().Sub(s.Import.StartedAt) >= HistoryTimeMax:
		why = StoppedTime
	}
	if why != "" {
		s.Import.StoppedWhy = why
		st.dirty = true
		return false
	}
	return true
}

// count notes a count of w's effect where its unit lives (G6): a Graph or
// IMAP unit's in its fold#, Gmail's and every other in sync; and, for a
// unit's work, sets its change's bit in that same entry's unit start, so a
// count and the fact that it was counted are one write (F6, G7).
func (st *step) count(w *work, f func(*SyncState)) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if w != nil && w.fold != nil && w.fold.c != nil {
		var d SyncState
		f(&d)
		fe := w.fold
		c := FoldCounts{}
		if fe.c.Counts != nil {
			c = *fe.c.Counts
		}
		c = c.add(countsOf(&d))
		fe.c.Counts = &c
		if w.pass == passUnit && w.nonce != "" && fe.c.Unit != nil && fe.c.Unit.Nonce == w.nonce {
			fe.c.Unit.Bits = setBit(fe.c.Unit.Bits, w.idx)
		}
		fe.dirty = true
		return
	}
	if st.sync == nil {
		return
	}
	f(st.sync)
	st.dirty = true
	if w != nil && w.pass == passUnit && w.nonce != "" && st.sync.Unit != nil && st.sync.Unit.Nonce == w.nonce {
		st.sync.Unit.Bits = setBit(st.sync.Unit.Bits, w.idx)
	}
}

// setBit is bits with the bit at idx set; past CountedChanges, unchanged.
func setBit(bits string, idx int) string {
	if idx < 0 || idx >= CountedChanges {
		return bits
	}
	b, _ := hex.DecodeString(bits)
	for len(b) <= idx/8 {
		b = append(b, 0)
	}
	b[idx/8] |= 1 << (idx % 8)
	return hex.EncodeToString(b)
}

// hasBit says whether the bit at idx is set; past CountedChanges, it is
// taken as set (a change there is counted by its own step only).
func hasBit(bits string, idx int) bool {
	if idx < 0 || idx >= CountedChanges {
		return true
	}
	b, _ := hex.DecodeString(bits)
	return idx/8 < len(b) && b[idx/8]&(1<<(idx%8)) != 0
}

// recount counts again, from its claim, a change of a replayed unit made
// terminal by an earlier step whose write of the unit's entry was lost
// (F6): too large, too complex, or history stored (its size the copy's).
// start is the unit's start as stored, whose bits say what is counted.
func (st *step) recount(start *UnitStart, idx int, c *mailboxes.ProviderClaim, fold *foldEntry) {
	st.mu.Lock()
	done := start == nil || hasBit(start.Bits, idx)
	st.mu.Unlock()
	if done {
		return
	}
	w := &work{pass: passUnit, nonce: start.Nonce, idx: idx, fold: fold}
	none := func(*SyncState) {}
	switch {
	case c.State == mailboxes.ClaimExcluded && c.ExcludedWhy == mailboxes.ExcludedTooLarge:
		st.count(w, func(s *SyncState) { s.TooLarge++ })
	case c.State == mailboxes.ClaimExcluded && c.ExcludedWhy == mailboxes.ExcludedTooComplex:
		st.count(w, func(s *SyncState) { s.TooComplex++ })
	case c.State == mailboxes.ClaimStored && st.e.cfg.Reader != nil:
		history, err := st.e.cfg.Reader.History(st.ctx, st.box.Box, c.Message)
		if err != nil {
			return
		}
		if !history {
			st.count(w, none)
			return
		}
		m, err := st.e.cfg.Reader.Get(st.ctx, st.box.Box, c.Message)
		if err != nil {
			return
		}
		n := int64(m.Size)
		st.count(w, func(s *SyncState) { s.Import.Stored++; s.Import.Bytes += n })
	default:
		st.count(w, none)
	}
}

// note changes the sync state's counts.
func (st *step) note(f func(*SyncState)) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.sync != nil {
		f(st.sync)
		st.dirty = true
	}
}

// scopeFolder is the Evidence scope's folder of o: IMAP's own folder;
// Graph's evidence is by immutable id, under the step's scope of the
// mailbox's inbox name.
func (st *step) scopeFolder(o providers.Occurrence) string {
	if o.Kind == contracts.MailboxIMAP {
		return o.Folder
	}
	if o.Kind == contracts.MailboxOutlook {
		return graphEvidenceScope
	}
	return ""
}

// graphEvidenceScope is the folder a Graph Evidence call names: Graph's
// evidence is read by immutable id, wherever the message is.
const graphEvidenceScope = "inbox"

// evidence reads the fact about one occurrence now.
func (st *step) evidence(w *work, s providers.Scope, o providers.Occurrence) (providers.Evidence, error) {
	if err := st.alive(); err != nil {
		return providers.Evidence{}, err
	}
	evs, err := st.source(w).Evidence(st.ctx, s, []providers.Occurrence{o})
	if err != nil {
		return providers.Evidence{}, err
	}
	if len(evs) != 1 || evs[0].Occurrence != o {
		return providers.Evidence{}, providers.ErrInvalid
	}
	return evs[0], nil
}

// gone says whether ev proves the message gone from the included places
// (ADR 0042, "Deletions"): a Gmail 404 or its current labels excluded; a
// Graph ErrorItemNotFound (notFoundIsEvidence), or its parent one of the
// excluded well-known folders itself (wellKnownIsEvidence, its id from this
// step's lookups); an IMAP UID absent from a completed search under the
// claim's UIDVALIDITY, a greater UIDVALIDITY, or NONEXISTENT. Anything else
// is no evidence: an unknown class, a parent elsewhere, a FactNone.
func (st *step) gone(ev providers.Evidence) bool {
	switch ev.Fact {
	case providers.FactNotFound:
		switch st.kind {
		case contracts.MailboxIMAP:
			return ev.Proof == providers.ProofAbsent || ev.Proof == providers.ProofGreaterValidity || ev.Proof == providers.ProofNonexistent
		case contracts.MailboxGmail:
			return ev.Proof == providers.ProofNotFound
		}
		return ev.Proof == providers.ProofNotFound && st.caps.NotFoundIsEvidence
	case providers.FactPresent:
		switch st.kind {
		case contracts.MailboxGmail:
			return ev.Class == providers.ClassExcluded
		case contracts.MailboxOutlook:
			return st.caps.WellKnownIsEvidence && st.list != nil && st.list.WellKnownOf(ev.Parent) != ""
		}
	}
	if ev.Proof == providers.ReasonValidityDecreased {
		st.e.count(providers.ReasonValidityDecreased)
	}
	return false
}

// decide reads a check's evidence after its checking write and commits:
// deleting then finished when the evidence proves the message gone, else
// back stored with the pass's proof (ADR 0042, "Deletions", "The order").
func (st *step) decide(w *work) error {
	ev, err := st.evidence(w, providers.Scope{Kind: st.kind, Folder: st.scopeFolder(w.o)}, w.o)
	if err != nil {
		return err
	}
	if w.op == opAway {
		// The entry read after the checking write.
		ent, a, err := st.readAway(awayKey(w.c.Key))
		if err != nil {
			return err
		}
		w.awayEnt, w.away = ent, a
	}
	return st.commit(w, ev)
}

// The fates of an old IMAP epoch's copy at its folder's reset (G2).
const (
	fateDelete = iota
	fateKeep
	fateWait
)

// oldEpoch decides a stored copy of an IMAP epoch a greater UIDVALIDITY
// ended (G2, the owner's ruling to confirm): it goes only when the new
// epoch's enumeration would admit the message were it still there, by the
// provider date its claim stored (G8) under the admission rule, and that
// enumeration has finished, so a message still there is copied again
// before its old copy goes; until it has, the decision waits. Any other
// copy (one whose date the claim does not hold, or that the rule refuses)
// stays, kept: checked by nothing more, until its retention or the
// person's delete. No content is compared.
func (st *step) oldEpoch(c *mailboxes.ProviderClaim) (int, error) {
	if c.Date.IsZero() || !st.admitted(c.Date) {
		return fateKeep, nil
	}
	fe, err := st.readFold(st.folderHMAC(c.Occurrence.Folder))
	if err != nil {
		return 0, err
	}
	// Delete only if: the folder's cursor names a later epoch than the
	// copy's, made by a reset, and that epoch's enumeration has finished.
	// Whatever is not known (no cursor, a cursor still at the copy's epoch
	// because the change was seen before the poll's EXAMINE, an
	// enumeration under way) waits, keeping the copy (the third review of
	// #310, H1).
	if fe.c != nil && fe.c.UIDValidity > c.Occurrence.UIDValidity && fe.c.Reset && fe.c.BackfillDone {
		return fateDelete, nil
	}
	return fateWait, nil
}

// proofs are the slots a deletion's gone write carries: the nonce of the
// pass that decided it, so its replay after a cut skips the message.
func (st *step) proofs(w *work) (checkedIn, reconciledIn string) {
	switch w.pass {
	case passUnit:
		return w.nonce, ""
	case passReconcile:
		return "", w.nonce
	}
	return "", ""
}

// commit is a check's decision on ev.
func (st *step) commit(w *work, ev providers.Evidence) error {
	imp := st.e.cfg.Importer
	c := w.c
	if st.gone(ev) && ev.Proof == providers.ProofGreaterValidity {
		switch fate, err := st.oldEpoch(c); {
		case err != nil:
			return err
		case fate == fateWait:
			return errWait
		case fate == fateKeep:
			back := mailboxes.ClaimWrite{To: mailboxes.ClaimStored, CheckedAt: c.CheckedAt, CheckedIn: c.CheckedIn, ReconciledIn: c.ReconciledIn}
			if err := imp.Transit(st.ctx, st.box, c, back); err != nil {
				return st.refused(w, err)
			}
			if err := imp.Retain(st.ctx, st.box, c); err != nil {
				return st.refused(w, err)
			}
			st.e.count("old_epoch_kept")
			w.terminal = true
			return nil
		}
	}
	if st.gone(ev) {
		if err := imp.Transit(st.ctx, st.box, c, mailboxes.ClaimWrite{To: mailboxes.ClaimDeleting, CheckedAt: st.e.now()}); err != nil {
			return st.refused(w, err)
		}
		checked, reconciled := st.proofs(w)
		if err := imp.FinishIn(st.ctx, st.box, c, checked, reconciled); err != nil {
			return err
		}
		st.e.count("deleted")
		w.terminal = true
		if st.kind == contracts.MailboxOutlook {
			return st.dropAway(w)
		}
		return nil
	}
	back := mailboxes.ClaimWrite{To: mailboxes.ClaimStored, CheckedAt: st.e.now()}
	switch w.pass {
	case passUnit:
		back.CheckedIn, back.ReconciledIn = w.nonce, c.ReconciledIn
	case passReconcile:
		back.CheckedIn, back.ReconciledIn = c.CheckedIn, w.nonce
	case passAway:
		back.CheckedIn, back.ReconciledIn = c.CheckedIn, c.ReconciledIn
	}
	var wrote *store.Entry
	handoff := false
	if st.kind == contracts.MailboxOutlook && ev.Fact == providers.FactPresent {
		// The copy stays: its away# entry, naming it with a fresh
		// generation, is written before the claim goes back stored (K1);
		// deleted after the step's handoff only when the message is in a
		// folder included and live whose fold# holds a completed round
		// (L1, O1).
		prev := w.awayEnt
		if w.op != opAway {
			p, _, err := st.readAway(awayKey(c.Key))
			if err != nil {
				return err
			}
			prev = p
		}
		ent, err := st.writeAway(c, prev)
		if err != nil {
			if errors.Is(err, store.ErrConflict) || errors.Is(err, store.ErrExists) {
				return errWait
			}
			return err
		}
		wrote = ent
		handoff, err = st.liveFolder(ev.Parent)
		if err != nil {
			return err
		}
	}
	if err := imp.Transit(st.ctx, st.box, c, back); err != nil {
		return st.refused(w, err)
	}
	w.terminal = true
	if wrote != nil && handoff {
		st.mu.Lock()
		st.handoffs = append(st.handoffs, wrote)
		st.mu.Unlock()
	}
	return nil
}

// dropAway deletes a deleted copy's away# entry at the version and value
// read after the checking write, only when it names this copy (K1).
func (st *step) dropAway(w *work) error {
	ent, a := w.awayEnt, w.away
	if w.op != opAway {
		var err error
		if ent, a, err = st.readAway(awayKey(w.c.Key)); err != nil {
			return err
		}
	}
	if ent == nil || a == nil || a.Message != w.c.Message {
		return nil
	}
	return st.deleteAway(ent)
}

// liveFolder says whether a Graph folder is one this step's listing
// includes, this step's sync read showed live, and whose fold#, read by
// this step after its sync read, holds a completed round for that folder
// (L1, O1). A fold# pending, missing or inconsistent keeps the entry.
func (st *step) liveFolder(folder string) (bool, error) {
	if folder == "" || st.classOf(folder) != providers.ClassIncluded {
		return false, nil
	}
	h := st.folderHMAC(folder)
	st.mu.Lock()
	live := false
	if st.sync != nil {
		for _, f := range st.sync.Folders {
			if f.Folder == h {
				live = f.Included && f.Cursor && f.Live
			}
		}
	}
	st.mu.Unlock()
	if !live {
		return false, nil
	}
	fe, err := st.readFold(h)
	if err != nil {
		return false, err
	}
	return fe.c != nil && fe.c.Complete(folder), nil
}

// one does w whole: its claim, then its reads.
func (st *step) one(w *work) error {
	if err := st.open(w); err != nil {
		return err
	}
	return st.finish(w)
}
