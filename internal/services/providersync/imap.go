package providersync

import (
	"errors"
	"fmt"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/store"
)

// imapLimit is the slice an IMAP step asks of a folder: IMAPSlice, halved
// after an answer past its bound closed the session (ADR 0042, "The client
// and its bounds", T123), and resumed by the next session.
func (e *Engine) imapLimit(key string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	if n, ok := e.limits[key]; ok {
		return n
	}
	return providers.IMAPSlice
}

// runIMAP is an IMAP step (ADR 0042, "IMAP, live"): LIST once a poll; new
// folders baselined; at most FoldersPerPoll folders a poll from
// sync.next_folder in rotation, each its new UIDs a slice at a time, its
// backfill and, at most hourly, its presence; then a reconciliation. One
// unit with effects at most.
func (st *step) runIMAP() (bool, error) {
	if !st.ps.reconcileShared && st.mayStart() {
		// The reconciliation's share, once a poll, first: at a slow pace
		// the listing and the folders' turns take every call of a poll,
		// and one owed would never end (the fifth review of #310, the slow
		// lives). Its checks need no listing.
		st.ps.reconcileShared = true
		if _, err := st.reconcile(); err != nil {
			return false, err
		}
	}
	if err := st.discover(false); err != nil {
		return false, err
	}
	toBaseline, lost, err := st.reconcileFolders()
	if err != nil {
		return false, err
	}
	if lost {
		return true, st.imapLost()
	}
	if err := st.dropOrphans(); err != nil {
		return false, err
	}
	if len(toBaseline) > 0 {
		return true, st.baseline(toBaseline)
	}
	if err := st.reincludeIMAP(); err != nil {
		return false, err
	}
	// The rotation moves on after every visit, a bounded slice of a
	// backlog included, so no folder's backlog holds the others (F10); a
	// folder is settled for this poll once a visit leaves it nothing to do
	// (or waiting), and a poll settles at most FoldersPerPoll of them.
	if err := st.imapEnumerated(); err != nil {
		return false, err
	}
	most := min(FoldersPerPoll, len(st.sync.Folders))
	if st.ps.settled == nil {
		st.ps.settled = map[string]bool{}
	}
	for skipped := 0; st.settledCount() < most; {
		st.reserveWrites()
		if !st.mayStart() {
			return false, nil
		}
		st.mu.Lock()
		n := len(st.sync.Folders)
		at := st.sync.NextFolder % max(n, 1)
		f := st.sync.Folders[at]
		st.sync.NextFolder = (at + 1) % max(n, 1)
		st.dirty = true
		st.mu.Unlock()
		if st.ps.settled[f.Folder] {
			if skipped++; skipped >= n {
				break
			}
			continue
		}
		skipped = 0
		done, effected, err := st.imapVisit(f)
		if err != nil {
			return false, err
		}
		if st.cut.Load() && !done {
			// The step's time ended in the visit: the next step, of this
			// poll or the next, begins with this folder, its slice kept
			// (Graph's keptFirst for IMAP: at a slow server's pace a unit
			// cut in one step waited for the rotation to come round), but
			// once in a row only, so a folder cut every time holds no one.
			if st.e.rewind(st.id(), f.Folder) {
				st.mu.Lock()
				st.sync.NextFolder = at
				st.mu.Unlock()
				if k := st.cutTurn; k != "" {
					// It goes on with the turn that was cut, not the other
					// one: at 5 s a command a step has room for the
					// session and one call, and a history whose slice was
					// just read lost the next step to the folder's live,
					// then its slice to the other enclave's polls, and never
					// reached a body (IMAP 100424).
					keepIn(st.e, &st.e.historyTurns, k, st.cutHistory)
				}
			}
			return true, nil
		}
		st.e.rewind(st.id(), "")
		if done || !effected {
			st.ps.settled[f.Folder] = true
		}
		if effected {
			return true, nil
		}
	}
	more, err := st.reconcile()
	if err != nil {
		return false, err
	}
	return more, st.imapEnumerated()
}

// imapEnumerated ends the resync, and the phase, once every included
// folder's enumeration is done. Every step looks, before its rotation too:
// at a slow server's pace the rotation takes every step of every poll and
// would never reach its end (the fifth review of #310, the slow lives).
func (st *step) imapEnumerated() error {
	done, err := st.imapBackfillsDone()
	if err != nil {
		return err
	}
	st.foldersDone = done
	st.mu.Lock()
	if st.sync.Resync != nil && done {
		st.sync.Resync = nil
		st.dirty = true
	}
	enumerated := st.sync.Resync == nil
	st.mu.Unlock()
	st.maybeEndPhase(enumerated)
	return nil
}

// imapLost resets after a lost checkpoint (a cursor whose fold# is gone):
// that folder is baselined again as new, and every IMAP claim of the
// mailbox is reconciled, grouped by the folder and UIDVALIDITY sealed in
// each (G4, G5).
func (st *step) imapLost() error {
	st.mu.Lock()
	for i := range st.sync.Folders {
		if st.sync.Folders[i].Cursor && !st.ps.foldKeys[st.sync.Folders[i].Folder] {
			st.sync.Folders[i].Cursor = false
		}
	}
	st.beginResync(st.e.now())
	st.sync.Resync = &Resync{StartedAt: st.e.now()}
	st.mu.Unlock()
	st.ps.outcome = providers.OutcomeReset
	return st.writeSync()
}

// reincludeIMAP gives a folder that became included again an add-only
// enumeration below its current position (H4).
func (st *step) reincludeIMAP() error {
	for _, h := range st.reincluded {
		fe, err := st.readFold(h)
		if err != nil {
			return err
		}
		if fe.c == nil {
			continue
		}
		st.enumerateAgain(fe)
	}
	st.reincluded = nil
	return nil
}

// enumerateAgain gives a folder an add-only enumeration below its current
// position (H4), which takes over what its place refused.
func (st *step) enumerateAgain(fe *foldEntry) {
	if c := fe.c; c.BaselineUIDNext == c.UIDNext && c.Backlog == 0 && c.BackfillDone == (c.UIDNext <= 1) && c.PassedOver.IsZero() &&
		c.EnumRetention == st.box.RetentionDays && st.e.now().Sub(c.EnumBegan) < KeepFor {
		// Given one already, which has read nothing yet: not written again,
		// so a step cut while it gives one to every folder of a wide mailbox
		// (its state lost) goes on at the next poll where it stopped
		// (R14.2's IMAP twin).
		return
	}
	fe.c.BaselineUIDNext, fe.c.Backlog, fe.c.BackfillDone = fe.c.UIDNext, 0, fe.c.UIDNext <= 1
	fe.c.EnumBegan, fe.c.EnumRetention, fe.c.PassedOver = st.e.now(), st.box.RetentionDays, time.Time{}
	fe.dirty = true
}

// imapVisit is one folder's turn. It answers done when the folder has
// nothing more this poll, effected when a unit with effects ran.
func (st *step) imapVisit(f FolderState) (done, effected bool, err error) {
	if !f.Cursor {
		return true, false, nil
	}
	fe, err := st.readFold(f.Folder)
	if err != nil {
		return false, false, err
	}
	if fe.c == nil {
		return true, false, nil
	}
	listed := false
	for _, l := range st.list.Folders {
		if l.ID == fe.c.Name {
			listed = true
		}
	}
	if !listed {
		return st.imapMissing(fe, f)
	}
	if !fe.c.MissingSince.IsZero() || fe.c.MissingAfter != "" || fe.c.MissingHeld {
		// A later disappearance starts a new walk. Claims added while
		// the folder is back can sort before the old position.
		fe.c.MissingSince = time.Time{}
		fe.c.MissingAfter, fe.c.MissingHeld = "", false
		fe.dirty = true
	}
	if f.Included && !fe.c.PassedOver.IsZero() && st.listBegan.After(fe.c.PassedOver) {
		// Additions refused for this folder's place before this step's
		// listing began, which places it included: an add-only
		// enumeration (the ninth review, X7, U2's twin; a listing older
		// than the mark says nothing of where the folder went after it).
		st.enumerateAgain(fe)
	}
	st.e.mu.Lock()
	epoch, owed := st.e.resetsOwed[st.id()+"\x00"+fe.key]
	if owed && epoch != fe.c.UIDValidity {
		// Another step reset it since (another enclave's): what was owed
		// is paid, and a reset of the new epoch is no reset (found by the
		// slow lives on fresh seeds, IMAP 16067: an enclave back hours
		// later baselined the new epoch again, and every claim of the
		// folder was reconciled once more).
		delete(st.e.resetsOwed, st.id()+"\x00"+fe.key)
		owed = false
	}
	st.e.mu.Unlock()
	if owed {
		return false, true, st.imapReset(fe)
	}
	presenceDue := st.e.now().Sub(fe.c.PresenceCheckedAt) >= PresenceEvery
	historyFirst, first := false, true
	st.cutTurn = ""
	if f.Included && (!fe.c.BackfillDone || presenceDue) {
		// Every other visit of a folder with history to read, or a
		// presence check due, goes to that first: at a slow server's pace
		// a poll has room for a call or so a folder, and its live would
		// take them all (the fifth review of #310, the slow lives).
		k := st.id() + "\x00" + fe.key
		st.e.mu.Lock()
		historyFirst = st.e.historyTurns[k]
		st.e.mu.Unlock()
		keepIn(st.e, &st.e.historyTurns, k, !historyFirst)
		defer func() {
			// Cut in the part its turn put first, and not after it.
			if first && err == nil && !done && st.cut.Load() {
				st.cutTurn, st.cutHistory = k, historyFirst
			}
		}()
	}
	liveRead := false
	live := func() (done, effected bool, err error) {
		// Once a visit: after the history or presence check that came
		// first, or before them.
		if !f.Included || liveRead {
			return true, false, nil
		}
		liveRead = true
		return st.imapLive(fe)
	}
	if !historyFirst {
		if done, effected, err := live(); err != nil || effected || !done {
			return done, effected, err
		}
		first = false
	}
	if f.Included && !fe.c.BackfillDone {
		if done, effected, err := st.imapBackfill(fe); err != nil || effected || !done {
			return done, effected, err
		}
	}
	if presenceDue {
		if done, effected, err := st.imapPresence(fe); err != nil || effected || !done {
			return done, effected, err
		}
	}
	return live()
}

// imapLive reads a folder's new UIDs from its cursor a slice at a time;
// the cursor moves past the last UID whose effect is terminal (G3).
func (st *step) imapLive(fe *foldEntry) (done, effected bool, err error) {
	key := st.id() + "\x00" + fe.key
	for {
		if !st.mayStart() {
			return false, false, nil
		}
		limit := st.e.imapLimit(key)
		scope := providers.Scope{Kind: contracts.MailboxIMAP, Folder: fe.c.Name}
		from := providers.Position{UIDValidity: fe.c.UIDValidity, UIDNext: fe.c.UIDNext}
		pk := key + "\x00live"
		page, err := st.imapPage(pk, false, from, func() (providers.Page, error) {
			return st.src.Live(st.ctx, providers.LiveRequest{Scope: scope, From: from, Limit: limit})
		})
		switch {
		case errors.Is(err, providers.ErrReset):
			return false, true, st.imapReset(fe)
		case errors.Is(err, providers.ErrPageTooLarge):
			// The session closed: the next one asks for half (T123).
			st.e.setLimit(key, max(1, limit/2), providers.IMAPSlice)
			return false, true, nil
		case errors.Is(err, providers.ErrNotFound):
			return true, false, nil
		case err != nil:
			return false, false, err
		}
		for _, u := range page.Units {
			res, err := st.imapUnit(fe, u, false)
			if err != nil {
				return false, false, err
			}
			if !res.done && res.waiting {
				return true, false, nil
			}
			if !res.done {
				return false, true, nil
			}
			fe.c.UIDNext, fe.c.Unit = max(fe.c.UIDNext, page.Next.UIDNext), nil
			fe.dirty = true
			st.e.dropPage(pk)
			if res.effects {
				return false, true, nil
			}
		}
		if len(page.Units) == 0 && page.Next.UIDNext > fe.c.UIDNext {
			fe.c.UIDNext = page.Next.UIDNext
			fe.dirty = true
		}
		if page.Done {
			if page.Head.UIDNext > fe.c.UIDNext {
				fe.c.UIDNext = page.Head.UIDNext
				fe.dirty = true
			}
			if page.Head.ModSeq != 0 && page.Head.ModSeq != fe.c.HighestModSeq {
				fe.c.HighestModSeq = page.Head.ModSeq
				fe.dirty = true
			}
			if limit < providers.IMAPSlice {
				st.e.setLimit(key, min(providers.IMAPSlice, limit*2), providers.IMAPSlice)
			}
			return true, false, nil
		}
	}
}

// imapPage is a folder's slice from a position: the one this enclave kept
// from that very position, within KeepFor, when every change of it is
// included (a kept value only admits), else read now, and kept while a
// unit of it is pending. At a slow server's pace a step has room for its
// session and one call more, so a slice read in one step is worked on in
// the next, a message's body a step (the fifth review of #310, the
// simulation's slow lives; Graph's kept pages, H7, for IMAP).
func (st *step) imapPage(k string, enumerate bool, from providers.Position, read func() (providers.Page, error)) (providers.Page, error) {
	pos := fmt.Sprintf("%d:%d", from.UIDValidity, from.UIDNext)
	if kp, ok := st.e.keptPageOf(k); ok && kp.round == enumerate && kp.link == pos && allIncluded(kp.page) {
		st.e.count("page_kept")
		return kp.page, nil
	}
	page, err := read()
	if err != nil {
		return page, err
	}
	n := 0
	for _, u := range page.Units {
		n += len(u.Changes)
	}
	if n > 0 && n <= keptPageChanges {
		st.e.keepPage(k, keptPage{round: enumerate, link: pos, page: page, at: st.e.now()})
	} else {
		st.e.dropPage(k)
	}
	return page, nil
}

// allIncluded says every change of a page was read in an included place.
func allIncluded(p providers.Page) bool {
	for _, u := range p.Units {
		for _, ch := range u.Changes {
			if ch.Class != providers.ClassIncluded {
				return false
			}
		}
	}
	return true
}

// imapBackfill reads one slice of a folder's history below its baseline,
// admitted by date.
func (st *step) imapBackfill(fe *foldEntry) (done, effected bool, err error) {
	if !st.mayStart() {
		return false, false, nil
	}
	key := st.id() + "\x00" + fe.key
	limit := st.e.imapLimit(key)
	scope := providers.Scope{Kind: contracts.MailboxIMAP, Folder: fe.c.Name}
	from := providers.Position{UIDValidity: fe.c.UIDValidity, UIDNext: max(fe.c.Backlog, 1)}
	pk := key + "\x00enumerate"
	page, err := st.imapPage(pk, true, from, func() (providers.Page, error) {
		st.budget.importMode(true)
		defer st.budget.importMode(false)
		return st.src.Enumerate(st.ctx, providers.EnumerateRequest{Scope: scope, From: from, Below: fe.c.BaselineUIDNext, Limit: limit})
	})
	switch {
	case errors.Is(err, providers.ErrReset):
		return false, true, st.imapReset(fe)
	case errors.Is(err, providers.ErrPageTooLarge):
		st.e.setLimit(key, max(1, limit/2), providers.IMAPSlice)
		return false, true, nil
	case errors.Is(err, providers.ErrNotFound):
		return true, false, nil
	case err != nil:
		return false, false, err
	}
	if r := st.box.RetentionDays; fe.c.EnumRetention > 0 && r < fe.c.EnumRetention {
		// The page admits within the retention now: the enumeration keeps
		// the shortest any of its pages admitted within, for oldEpoch (the
		// fifth review of #310, S1).
		fe.c.EnumRetention, fe.dirty = r, true
	}
	for _, u := range page.Units {
		res, err := st.imapUnit(fe, u, true)
		if err != nil {
			return false, false, err
		}
		if !res.done && res.waiting {
			return true, false, nil
		}
		if !res.done {
			return false, true, nil
		}
		fe.c.Backlog, fe.c.Unit = min(max(fe.c.Backlog, page.Next.UIDNext), fe.c.BaselineUIDNext), nil
		fe.dirty = true
		st.e.dropPage(pk)
		if res.effects && !page.Done {
			return false, true, nil
		}
	}
	if page.Done {
		fe.c.BackfillDone = true
		fe.dirty = true
		return true, len(page.Units) > 0, nil
	}
	return false, false, nil
}

// imapUnit works on one slice: each UID not held is claimed and fetched;
// one admitted whose known size is past MaxMessageBytes is claimed and
// excluded too large, never fetched (fetch), its claim counting it.
func (st *step) imapUnit(fe *foldEntry, u providers.Unit, listed bool) (unitResult, error) {
	name := "imap"
	if listed {
		name = "imap-list"
	}
	var made []*work
	defer func() {
		// An IMAP body's class is its folder's own, read in the session
		// (a LIST of its own when the step's listing is an earlier
		// step's): a refusal is for this folder's place, and the fold#
		// that moves past it says so (X7, IMAP 59859: the folder took
		// \Junk between the page and the body and lost it before the next
		// listing, and the message was never copied).
		for _, w := range made {
			if w.placeRefused {
				st.passOver(fe)
				return
			}
		}
	}()
	return st.runUnit(unitRun{
		scope: name + "\x00" + fe.c.Name, u: u, start: fe.c.Unit, placeMarked: !fe.c.PassedOver.IsZero(),
		write: func(s *UnitStart) error {
			fe.c.Unit = s
			return st.writeFold(fe)
		},
		items: func(ch providers.Change, c *mailboxes.ProviderClaim, resumed bool) *work {
			if c != nil && c.State == mailboxes.ClaimStored {
				return nil
			}
			// A move also assigns a new UID. Judge it by INTERNALDATE
			// before claiming or fetching the body, just as a Graph change.
			// A listing still has its stricter bounds. An unfinished claim
			// must be settled, and a live origin already recorded for this
			// occurrence survives a retry (R10.3).
			past := listed || ch.Occurrence.UID < fe.c.BaselineUIDNext
			var admit, live bool
			if past {
				admit = st.preAdmit(ch.Date, fe.c.Reset)
			} else {
				admit, live = st.changeAdmission(ch.Date)
			}
			if !admit && !claimHeld(c) && !toldLive(c) {
				return nil
			}
			adm := importAdmission(admitInfo{live: live, listed: past, reset: fe.c.Reset}, ch, c)
			w := &work{o: ch.Occurrence, op: opImport, adm: adm, size: ch.Size}
			made = append(made, w)
			return w
		},
	})
}

// preAdmit applies the admission rule to a listing's date before any claim
// or fetch: a message not admitted, or history once a bound stopped it
// (never a reset's enumeration), is skipped, with no claim.
func (st *step) preAdmit(date time.Time, reset bool) bool {
	ok := st.admitted(date)
	if ok && date.Before(st.box.ConnectedAt.Add(-ConnectMargin)) && !reset && !st.historyOpen() {
		ok = false
	}
	return ok
}

// imapReset is a folder's reset (a changed UIDVALIDITY): a new cursor for
// the new epoch, whose enumeration lists it whole under the admission rule,
// and a reconciliation of the claims, grouped by the epoch sealed in each,
// so the old epoch's copies go on its greater UIDVALIDITY (T36).
func (st *step) imapReset(fe *foldEntry) error {
	key := st.id() + "\x00" + fe.key
	if !st.mayStart() {
		// No call fits after the one that found the reset: the next step
		// baselines first (the fifth review of #310, the slow lives).
		keepIn(st.e, &st.e.resetsOwed, key, fe.c.UIDValidity)
		return nil
	}
	st.e.mu.Lock()
	delete(st.e.resetsOwed, key)
	st.e.mu.Unlock()
	scope := providers.Scope{Kind: contracts.MailboxIMAP, Folder: fe.c.Name}
	base, err := st.src.Baseline(st.ctx, scope)
	if err != nil {
		return err
	}
	// The reconciliation of the old epoch is written before the new epoch
	// is: a cut between the two finds the old epoch in fold# and resets
	// again, never a new epoch whose old one nothing reconciles (F3).
	st.mu.Lock()
	st.beginResync(st.e.now())
	st.sync.Resync = &Resync{StartedAt: st.e.now()}
	st.mu.Unlock()
	st.ps.outcome = providers.OutcomeReset
	if err := st.writeSync(); err != nil {
		return err
	}
	fe.c = &FolderCursor{V: 1, Name: fe.c.Name, UIDValidity: base.UIDValidity, BaselineUIDNext: base.UIDNext, UIDNext: base.UIDNext, HighestModSeq: base.ModSeq, BackfillDone: base.UIDNext <= 1, Reset: true,
		EnumBegan: st.e.now(), EnumRetention: st.box.RetentionDays}
	return st.writeFold(fe)
}

// imapPresence is a folder's presence check (ADR 0042, "Presence", at most
// hourly): its claims listed by their scope (the folder and its
// UIDVALIDITY), then UID SEARCH of their UIDs; a UID absent from a search
// completed with its tagged OK under that UIDVALIDITY was expunged, and its
// copy goes (IMAP's evidence cannot be reversed, so its deletion commits
// deleting at the version read). A failed or cut search is evidence for
// nothing.
func (st *step) imapPresence(fe *foldEntry) (done, effected bool, err error) {
	prefix := providers.IMAPScope(fe.c.Name, fe.c.UIDValidity)
	// A pass cut by time resumes after the last page it decided (F9).
	after := fe.c.PresenceAfter
	for {
		if !st.mayStart() {
			return false, effected, nil
		}
		page, err := st.imp().List(st.ctx, st.box, prefix, after, ClaimPage)
		if err != nil {
			return false, effected, err
		}
		var stored []mailboxes.ProviderClaim
		for _, c := range page {
			// An old epoch's copy its reset kept is checked by nothing
			// more (G2), this pass included.
			if c.State == mailboxes.ClaimStored && !c.Deleted && !c.Kept {
				stored = append(stored, c)
			}
		}
		if err := st.settleClaims(page); err != nil {
			return false, effected, err
		}
		if len(stored) > 0 {
			gone, err := st.imapAbsent(fe.c.Name, stored)
			if errors.Is(err, mailboxes.ErrDeletionLimited) {
				// Done for this poll only. Neither the page's position nor
				// PresenceCheckedAt advances. The next poll asks again.
				return true, effected || gone > 0, nil
			}
			if err != nil {
				return false, effected, err
			}
			effected = effected || gone > 0
		}
		if len(page) < ClaimPage {
			fe.c.PresenceCheckedAt, fe.c.PresenceAfter = st.e.now(), ""
			fe.dirty = true
			return true, effected, nil
		}
		after = page[len(page)-1].Key
		fe.c.PresenceAfter = after
		fe.dirty = true
	}
}

// settleClaims decides the claims a pass over a folder finds with an effect
// in flight: a deleting one older than ClaimStale is finished, a checking
// or importing one older than ClaimStale taken over and decided on this
// step's own reading; a younger one is left to its worker. No unit names
// them, so without this a deletion stopped after its commit would leave
// its copy readable.
func (st *step) settleClaims(cs []mailboxes.ProviderClaim) error {
	for _, c := range cs {
		if err := st.finishPersons(&c); err != nil {
			// Owed: the pass that listed it runs again.
			return err
		}
		if c.State == mailboxes.ClaimStored || !claimHeld(&c) {
			continue
		}
		if !st.mayStart() {
			return nil
		}
		w := &work{o: c.Occurrence, op: opCheck, pass: passUnit}
		if err := st.one(w); err != nil && !errors.Is(err, errWait) {
			return err
		}
	}
	return nil
}

// imapAbsent asks the server about stored claims of one folder and deletes
// the copies its evidence proves gone, each at the version read.
func (st *step) imapAbsent(folder string, claims []mailboxes.ProviderClaim) (int, error) {
	if st.deletionsHeld() {
		return 0, mailboxes.ErrDeletionLimited
	}
	occs := make([]providers.Occurrence, len(claims))
	for i := range claims {
		occs[i] = claims[i].Occurrence
	}
	if err := st.alive(); err != nil {
		return 0, err
	}
	evs, err := st.src.Evidence(st.ctx, providers.Scope{Kind: contracts.MailboxIMAP, Folder: folder}, occs)
	if err != nil {
		return 0, err
	}
	if len(evs) != len(claims) {
		return 0, providers.ErrInvalid
	}
	n := 0
	for i := range claims {
		if evs[i].Occurrence != occs[i] || !st.gone(evs[i]) {
			continue
		}
		c := claims[i]
		if evs[i].Proof == providers.ProofGreaterValidity {
			switch fate, err := st.oldEpoch(&c, evs[i].UIDValidity); {
			case err != nil:
				return n, err
			case fate == fateWait:
				continue
			case fate == fateKeep:
				err := st.imp().Retain(st.ctx, st.box, &c)
				if errors.Is(err, store.ErrConflict) || errors.Is(err, mailboxes.ErrTransition) {
					// Changed meanwhile: a person's delete is finished (H9).
					if err := st.rereadPersons(c.Occurrence); err != nil {
						return n, err
					}
					continue
				}
				if err != nil {
					return n, err
				}
				st.e.count("old_epoch_kept")
				continue
			}
		}
		err := st.imp().Transit(st.ctx, st.box, &c, mailboxes.ClaimWrite{To: mailboxes.ClaimDeleting, CheckedAt: st.e.now()})
		if errors.Is(err, store.ErrConflict) || errors.Is(err, store.ErrExists) || errors.Is(err, mailboxes.ErrClaimTooOld) || errors.Is(err, mailboxes.ErrTransition) {
			// Another write came first, or the person deleted the copy: the
			// claim is read again, and a person's delete met so is finished
			// here, the pass held while it fails (the third review, H9).
			if err := st.rereadPersons(c.Occurrence); err != nil {
				return n, err
			}
			continue
		}
		if err != nil {
			return n, err
		}
		if err := st.imp().Finish(st.ctx, st.box, &c); err != nil {
			return n, err
		}
		st.e.count("deleted")
		n++
	}
	return n, nil
}

// rereadPersons reads a claim whose write met another again, and finishes
// a person's delete found so (H9); an error holds the pass.
func (st *step) rereadPersons(o providers.Occurrence) error {
	again, err := st.imp().Read(st.ctx, st.box, o)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return st.finishPersons(again)
}

// imapMissing is a folder missing from this step's LIST (G5): a complete
// LIST marks it missing_since; missing again from a complete LIST at least
// MissingFor later makes its claims candidates, decided by EXAMINE of their
// exact folder and UIDVALIDITY (a greater UIDVALIDITY or NONEXISTENT proves
// the epoch gone; anything else is no evidence). Neither LIST nor the
// stored time is evidence. Once it holds no claim, its fold# and then its
// entry go.
func (st *step) imapMissing(fe *foldEntry, f FolderState) (done, effected bool, err error) {
	if !st.list.Complete {
		return true, false, nil
	}
	now := st.e.now()
	if fe.c.MissingSince.IsZero() {
		fe.c.MissingSince = now
		// Older cursors could clear only the time on reappearance.
		fe.c.MissingAfter, fe.c.MissingHeld = "", false
		fe.dirty = true
		return true, false, nil
	}
	if now.Sub(fe.c.MissingSince) < MissingFor {
		return true, false, nil
	}
	// The walk of the folder's claims goes on from where it stopped, a
	// page a visit; the folder goes only once a whole walk met no held
	// claim (F9).
	prefix := providers.IMAPScope(fe.c.Name, fe.c.UIDValidity)
	from := fe.c.MissingAfter
	page, err := st.imp().List(st.ctx, st.box, prefix, from, ClaimPage)
	if err != nil {
		return false, false, err
	}
	var held []mailboxes.ProviderClaim
	for _, c := range page {
		// A person's delete met here is finished, the walk staying here
		// while it fails (G5).
		if err := st.finishPersons(&c); err != nil {
			return false, false, err
		}
		// A retained old-epoch copy belongs to the person until its
		// expiry. It neither needs an EXAMINE nor keeps the folder alive.
		if claimHeld(&c) && !c.Kept {
			held = append(held, c)
		}
	}
	walked := len(page) < ClaimPage
	sawHeld := fe.c.MissingHeld || len(held) > 0
	if walked && !sawHeld {
		if err := st.deleteFold(fe); err != nil {
			if errors.Is(err, store.ErrConflict) {
				return true, false, nil
			}
			return false, false, err
		}
		delete(st.ps.foldKeys, f.Folder)
		st.removeFolder(f.Folder)
		return true, true, nil
	}
	if err := st.settleClaims(held); err != nil {
		return false, false, err
	}
	var stored []mailboxes.ProviderClaim
	for _, c := range held {
		if c.State == mailboxes.ClaimStored && !c.Deleted {
			stored = append(stored, c)
		}
	}
	n := 0
	if len(stored) > 0 {
		if !st.mayStart() {
			return false, false, nil
		}
		n, err = st.imapAbsent(fe.c.Name, stored)
		if errors.Is(err, mailboxes.ErrDeletionLimited) {
			// Retry this page with fresh EXAMINE evidence next poll.
			return true, n > 0, nil
		}
		if err != nil {
			return false, n > 0, err
		}
	}
	if walked {
		fe.c.MissingAfter, fe.c.MissingHeld = "", false
	} else {
		fe.c.MissingAfter, fe.c.MissingHeld = page[len(page)-1].Key, sawHeld
	}
	fe.dirty = true
	return walked, n > 0 || !walked, nil
}

// imapBackfillsDone says every included folder with a cursor has listed its
// history (or a bound stopped it).
func (st *step) imapBackfillsDone() (bool, error) {
	st.mu.Lock()
	phase := st.sync.Phase
	stopped := st.sync.Import.StoppedWhy != ""
	st.mu.Unlock()
	if phase == PhaseSyncing {
		return true, nil
	}
	// A bound ends the history import, but never a reset's enumeration,
	// which admits the new epoch's mail dated after connecting too.
	if stopped && phase != PhaseResyncing {
		return true, nil
	}
	for _, f := range st.cursored() {
		if !f.Included {
			continue
		}
		fe, err := st.readFold(f.Folder)
		if err != nil {
			return false, err
		}
		if fe.c != nil && !fe.c.BackfillDone {
			return false, nil
		}
	}
	return true, nil
}

// rewind says the rotation may begin again with folder, a visit of it cut:
// not twice in a row for the same folder. An empty folder, a visit not cut,
// forgets the last.
func (e *Engine) rewind(mailbox, folder string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.rewound == nil {
		e.rewound = map[string]string{}
	}
	if folder == "" {
		delete(e.rewound, mailbox)
		return false
	}
	if e.rewound[mailbox] == folder {
		delete(e.rewound, mailbox)
		return false
	}
	e.rewound[mailbox] = folder
	return true
}
