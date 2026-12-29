package providersync

import (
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
	// live: new mail. A new IMAP UID and a Graph delta item can both be
	// moves, so their provider date decides (changeAdmission).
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
	// labelled: a Gmail label's change of a message no copy holds, judged
	// at its body by its date (changeAdmission).
	labelled bool
}

// importAdmission is the one rule for an import's admission (the
// eleventh review, R11.2): what the change gives (live, listed, labelled,
// its date) and what the claim found says, whatever the path: a claim told
// live keeps live, so a takeover from excluded or gone, which writes the
// origin the work says, does not write it away (R10.3, a); a date the
// change does not give is the listing's own to give later, never the
// claim's here (the body read takes the claim's when it must). Every place
// that makes an import's work goes through it.
func importAdmission(base admitInfo, ch providers.Change, c *mailboxes.ProviderClaim) admitInfo {
	if toldLive(c) {
		base.live = true
	}
	if base.date.IsZero() {
		base.date = ch.Date
	}
	return base
}

// work is one message a step works on.
type work struct {
	o     providers.Occurrence
	op    op
	pass  pass
	adm   admitInfo
	nonce string
	size  int64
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
	// waited: its claim or its reads met errWait; unplaced: because no
	// listing places the message's parent.
	waited   bool
	unplaced bool
	// placeRefused: refused (or rejected) for its place, read in the step,
	// its parent then parent.
	placeRefused bool
	parent       string
	// owed: a takeover the walk of the claims owed (finishOwed).
	owed bool
	// settleOnly: a claim an excluded folder's unit found left unfinished,
	// decided if it can be, never what holds the unit (U6).
	settleOnly bool
	// parentFirst: its kept place is excluded, so its parent is read again
	// before any body, as a live addition's is.
	parentFirst bool
	// listedParent: a Graph item's parent as its page listed it; prior:
	// its claim as the unit read it (nil: none). Placed before any claim
	// is written (X9, graphPlaced).
	listedParent string
	prior        *mailboxes.ProviderClaim
	// from: the Graph folder whose page made it, whose delta reports the
	// message's removal from it later; "" for a pass's or a walk's work.
	from string
	// debt: its effect is terminal but leaves an obligation the step's end
	// write keeps (a copy handed to the away pass): no unit prefix passes
	// it (R11.1).
	debt bool
	// since is when its unit began (its unit's start, a reconciliation's),
	// openedAt when its claim write in this step was done: what a link of
	// a folder's ancestry must be read after to refuse, or remove (S2).
	since    time.Time
	openedAt time.Time
	// lookedAt: when the hourly pass looked at its copy in this step,
	// before its checking write (awayLook): its handoff is decided on the
	// links read since then, in this step.
	lookedAt time.Time
	// look: the hourly pass's look at the copy of the away# entry awayKey,
	// nothing written (awayLook).
	look    bool
	awayKey string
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
	c, err := st.imp().Read(st.ctx, st.box, w.o)
	if errors.Is(err, store.ErrNotFound) {
		w.terminal = true
		return nil
	}
	if err != nil {
		return err
	}
	w.c = c
	if c.Deleted || c.Kept {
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
	imp := st.imp()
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
			w.opened, w.openedAt = true, st.e.now()
			return nil
		}
		// New, fresh or stale: an import's reads are owed.
		w.op = opImport
		w.opened, w.openedAt = true, st.e.now()
		return nil
	}
	return errWait
}

// checking moves a stored claim to checking at the version read, carrying
// the other pass's slot (both, for the away pass).
func (st *step) checking(w *work) error {
	if st.deletionsHeld() {
		return errWait
	}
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
	if err := st.imp().Transit(st.ctx, st.box, c, cw); err != nil {
		if errors.Is(err, mailboxes.ErrClaimTooOld) {
			w.terminal = true
			return nil
		}
		return st.refused(w, err)
	}
	st.mu.Lock()
	st.effects++
	st.mu.Unlock()
	w.opened, w.openedAt = true, st.e.now()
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
	if w.look {
		return st.awayLook(w)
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
	imp := st.imp()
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
			st.e.oweFinish(st.id(), w.o)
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
		kept, err := st.imp().Keep(st.ctx, st.box, w.c, w.nonce)
		switch {
		case errors.Is(err, mailboxes.ErrMarkLost):
			st.markLost(w)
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
	// A read that failed counts toward RawTriesMax: a step toward the
	// claim's end, as a link learnt is (W1).
	st.progress()
	if n < RawTriesMax {
		return errWait
	}
	st.e.count("unreadable")
	return st.refuse(w, mailboxes.ClaimExcluded, mailboxes.ExcludedTooComplex)
}

// notFoundAtImport ends an import the provider answered does not exist
// (ev, when the answer was itself the evidence read: Graph's parent; nil
// for a body's read). A claim made new or taken fresh holds nothing
// published: gone. A stale takeover may hold what its stopped writer
// published, and a body that cannot be read is no evidence about it (an
// IMAP server answers so for a UID under a greater UIDVALIDITY): the
// evidence about that one message is read, and only what proves it gone
// ends the claim, an old epoch's copy under G2's rule (oldEpoch); anything
// else waits (D4; a Graph 404 that is no evidence waits, T207).
func (st *step) notFoundAtImport(w *work, ev *providers.Evidence) error {
	if w.c.Acquired != mailboxes.AcquiredStale {
		return st.reject(w, mailboxes.ClaimGone, "")
	}
	if ev == nil {
		if !st.mayStart() {
			// No call left for the Evidence a gone body needs: it waits,
			// and the next attempt asks that Evidence first.
			st.forgetPresent(w.o)
			return errWait
		}
		e, err := st.evidence(w, providers.Scope{Kind: st.kind, Folder: st.scopeFolder(w.o)}, w.o)
		if err != nil {
			return err
		}
		ev = &e
	}
	if !st.gone(*ev) || ev.Fact != providers.FactNotFound {
		return errWait
	}
	if ev.Proof == providers.ProofGreaterValidity {
		switch fate, err := st.oldEpoch(w.c, ev.UIDValidity); {
		case err != nil:
			return err
		case fate == fateWait:
			return errWait
		case fate == fateKeep:
			// A copy published stays, retained (G2); staged parts alone go.
			if err := st.refuse(w, mailboxes.ClaimExcluded, mailboxes.ExcludedPlace); err != nil {
				return err
			}
			if w.c.State == mailboxes.ClaimStored && !w.c.Kept {
				if err := st.imp().Retain(st.ctx, st.box, w.c); err != nil {
					return st.refused(w, err)
				}
				st.e.count("old_epoch_kept")
			}
			return nil
		}
	}
	return st.reject(w, mailboxes.ClaimGone, "")
}

// graphParent reads a Graph message's parentFolderId now and places it
// with this step's listing.
func (st *step) graphParent(w *work) (providers.Evidence, providers.Class, bool, error) {
	ev, err := st.evidence(w, providers.Scope{Kind: st.kind, Folder: st.scopeFolder(w.o)}, w.o)
	if err != nil {
		return ev, providers.ClassUnknown, false, err
	}
	if ev.Fact != providers.FactPresent {
		return ev, providers.ClassUnknown, true, nil
	}
	c, settled, err := st.placeOf(w, ev.Parent, st.sinceOf(w))
	return ev, c, settled, err
}

// keptParent is a message's parent an earlier step of this enclave read
// before its body, within KeepFor (H7).
func (st *step) keptParent(w *work) (string, bool) {
	st.e.mu.Lock()
	defer st.e.mu.Unlock()
	kp, ok := st.e.keptParents[st.id()+"\x00"+w.o.ID]
	return kp.value, ok && st.e.now().Sub(kp.at) < KeepFor
}

// keepParent keeps a message's parent read now for the next step (H7).
func (st *step) keepParent(w *work, parent string) {
	keepIn(st.e, &st.e.keptParents, st.id()+"\x00"+w.o.ID, keptPlace{value: parent, at: st.e.now()})
}

// placeFirst reads before the body, at a slow Graph's pace, what placing
// the message's parent needs: the parent, then each link of its ancestry
// not kept, each kept as it is read, so every step moves it forward. The
// body is read once the place is settled and the body and the parent after
// it fit in the step; otherwise the import waits (H7; the fifth review of
// #310, S2: a chain at MaxFolderDepth at 24 seconds a call).
func (st *step) placeFirst(w *work, per time.Duration) error {
	if ts, ok := w.src.(*turnSource); ok && ts.t.shared(ts.side) {
		// The hourly pass takes every other request of the step (K4): each
		// of the import's calls waits for one of the pass's. Counted as
		// one, the body was read with no time left for the parent after
		// it, every time (found by the slow lives on fresh seeds, Outlook
		// 13587: the message's import, and the one behind it in its unit,
		// never ended in thirty days).
		per *= 2
	}
	fits := func(n int) bool { return st.ctx.left()-st.cutoff() >= time.Duration(n)*per }
	parent, kept := st.keptParent(w)
	if !kept {
		if fits(3) {
			// The body, the parent after it and its place, as usual.
			return nil
		}
		if !fits(1) {
			st.e.count("import_deferred")
			st.cut.Store(true)
			return errWait
		}
		ev, err := st.evidence(w, providers.Scope{Kind: st.kind, Folder: st.scopeFolder(w.o)}, w.o)
		if err != nil {
			return err
		}
		if ev.Fact == providers.FactNotFound {
			return st.notFoundAtImport(w, &ev)
		}
		if ev.Fact != providers.FactPresent {
			st.e.count("import_deferred")
			st.cut.Store(true)
			return errWait
		}
		parent = ev.Parent
		st.keepParent(w, parent)
	}
	class, settled, err := st.placeOf(w, parent, st.sinceOf(w))
	if err != nil {
		return err
	}
	if settled && class == providers.ClassExcluded && fits(1) {
		// Placed excluded: refused on its parent read again now, before
		// any body, as a live addition is (J7): one call, not two. Two,
		// its refusal never fit a slow step once its place was past
		// MaxFolderDepth (Outlook 29985).
		w.parentFirst = true
		return nil
	}
	if !settled || !fits(2) {
		st.e.count("import_deferred")
		st.cut.Store(true)
		return errWait
	}
	return nil
}

// classOf places a Graph folder with this step's listing.
func (st *step) classOf(folder string) providers.Class {
	if st.list == nil {
		return providers.ClassUnknown
	}
	return st.list.ClassOf(folder)
}

// toldLive says c was claimed from a live read: a claim that existed when
// a position was lost is finished by the reset whatever its date (the
// owner's ruling on choice 36, the fifth review of #310), never refused by
// the listing that follows.
func toldLive(c *mailboxes.ProviderClaim) bool {
	return c != nil && c.Origin == mailboxes.OriginLive
}

// fetch reads an import's message after its claim's importing write and
// stores, excludes or finds it gone (ADR 0042, "Storing", "Per provider").
func (st *step) fetch(w *work) error {
	if st.kind == contracts.MailboxIMAP && w.size > providers.MaxMessageBytes {
		// Its known size is past the bound (IMAP's listing): not fetched,
		// its claim excluded too large, which is what counts it.
		return st.refuse(w, mailboxes.ClaimExcluded, mailboxes.ExcludedTooLarge)
	}
	if w.adm.listed && !w.adm.live && !w.adm.date.IsZero() && !toldLive(w.c) && !st.preAdmit(w.adm.date, w.adm.reset) {
		// Its listing's date refuses it, or the history's bounds stopped:
		// not read; a claim an earlier attempt opened ends through a
		// refusal, never left importing over its staged parts (D6).
		return st.refuse(w, mailboxes.ClaimExcluded, mailboxes.ExcludedPlace)
	}
	if st.kind == contracts.MailboxIMAP && w.c != nil && w.c.Acquired == mailboxes.AcquiredStale && !st.keptPresent(w.o) {
		// An import taken over stale asks its folder first whether its
		// message is still there: a gone one ends on that Evidence (an old
		// epoch's occurrence never is there), one there is kept, so a step
		// with no call left for its body leaves the next to begin with it.
		// A body read first and found gone needs an Evidence after it,
		// which at a slow pace never fit one step (found by the slow
		// lives: the claim taken over every step for a month).
		if !st.mayStart() {
			return errWait
		}
		ev, err := st.evidence(w, providers.Scope{Kind: st.kind, Folder: st.scopeFolder(w.o)}, w.o)
		if err != nil {
			return err
		}
		if st.gone(ev) {
			return st.notFoundAtImport(w, &ev)
		}
		if ev.Fact == providers.FactPresent {
			st.keepPresent(w.o)
		}
		if !st.mayStart() {
			return errWait
		}
	}
	if st.kind == contracts.MailboxOutlook && st.budget != nil {
		// A body and the parent after it, at the pace this step's calls
		// take, must end inside the step: otherwise the step reads now what
		// the next can keep (the parent and its ancestry's links) and the
		// import waits for it, rather than being cut and starting over (H7).
		if per := st.budget.perCall(); per > 0 {
			if err := st.placeFirst(w, per); err != nil {
				return err
			}
		}
	}
	if w.adm.graphLive || w.parentFirst {
		// A live addition's parent before its body (J7, choice 50); one an
		// earlier step of this enclave read, within KeepFor, is not read
		// again (H7): the parent read after the body decides.
		var ev providers.Evidence
		var class providers.Class
		var err error
		kept, settled := false, true
		if parent, ok := st.keptParent(w); ok {
			// Kept, a parent only spares the read when it places the
			// message included: anything else is read again now, since
			// only fresh evidence decides an exclusion (and, for a stale
			// takeover, a deletion).
			if c, ok, perr := st.placeOf(w, parent, st.sinceOf(w)); perr == nil && ok && c == providers.ClassIncluded {
				ev, class, kept = providers.Evidence{Occurrence: w.o, Fact: providers.FactPresent, Parent: parent}, c, true
			}
		}
		if !kept {
			ev, class, settled, err = st.graphParent(w)
		}
		if err != nil {
			return err
		}
		switch {
		case !settled:
			// Its place not read to its end in the step's time: the parent
			// is kept, with the links read, and the import waits (S2).
			st.keepParent(w, ev.Parent)
			return errWait
		case ev.Fact == providers.FactNotFound:
			return st.notFoundAtImport(w, &ev)
		case class == providers.ClassExcluded && st.gone(ev):
			w.placeRefused, w.parent = true, ev.Parent
			return st.reject(w, mailboxes.ClaimExcluded, mailboxes.ExcludedPlace)
		case class == providers.ClassExcluded:
			// A child of junk, say: excluded, but no evidence (choice 48).
			w.placeRefused, w.parent = true, ev.Parent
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
	if errors.Is(err, providers.ErrUnauthorized) {
		// A body refused with a token refreshed since the last body
		// refused (lately): the poll ends unauthorized unless a later body
		// is read (D33). One refused with an older token is its refresh's
		// to mend (a token the provider invalidated).
		if prev, ok := st.e.bodyRefused(st.id(), st.e.now()); ok && !st.tokenAt.Before(prev) {
			st.ps.last401.Store(true)
		}
	}
	switch {
	case errors.Is(err, providers.ErrNotFound) && st.kind != contracts.MailboxIMAP:
		// A Gmail 404, a Graph ErrorItemNotFound: the very answer its
		// Evidence would give, read now, after the claim's write, so asked
		// no second time (that second call never fit a slow step, and the
		// claim was taken over every poll: the fifth review of #310, the
		// slow lives). An IMAP UID absent from its FETCH proves nothing:
		// its folder's search does.
		ev := providers.Evidence{Occurrence: w.o, Fact: providers.FactNotFound, Proof: providers.ProofNotFound}
		return st.notFoundAtImport(w, &ev)
	case errors.Is(err, providers.ErrNotFound):
		return st.notFoundAtImport(w, nil)
	case errors.Is(err, providers.ErrTooLarge):
		return st.refuse(w, mailboxes.ClaimExcluded, mailboxes.ExcludedTooLarge)
	case errors.Is(err, providers.ErrInvalid), err == nil && len(got.Body) == 0 && w.size != 0:
		// An answer outside its shape, or an empty body where the listing
		// said there was one: never stored, never terminal by itself.
		return st.unreadable(w)
	case err != nil:
		return err
	}
	st.e.readOK(st.id(), w.o)
	st.ps.last401.Store(false)
	class := got.Class
	date := got.Date
	if st.kind == contracts.MailboxIMAP && !w.c.Date.IsZero() {
		// The UID listing requires INTERNALDATE. The body FETCH may omit
		// it. A later read of the same UID cannot turn a move into new
		// mail by leaving it out.
		date = w.c.Date
	}
	// Gmail's labels in the answer are evidence (an excluded label); an
	// IMAP folder's class is not, nor a Graph parent below an excluded
	// well-known folder (choice 48).
	evidence := st.kind == contracts.MailboxGmail
	if st.kind == contracts.MailboxOutlook {
		// The parent after the body and before Store.
		ev, c, settled, err := st.graphParent(w)
		if err != nil {
			return err
		}
		if ev.Fact == providers.FactNotFound {
			return st.notFoundAtImport(w, &ev)
		}
		if !settled {
			// Its place not read to its end in the step's time: the next
			// step starts from the parent and the links read (S2).
			st.keepParent(w, ev.Parent)
			return errWait
		}
		class, date, evidence = c, w.adm.date, st.gone(ev)
		w.parent = ev.Parent
		if date.IsZero() && (!w.adm.listed || w.owed) {
			// No listing dated it (a reconciliation or a pass finishing a
			// stale import): the date its claim stored (G8, replacing F5's
			// Date header, which a sender writes).
			date = w.c.Date
		}
	}
	switch class {
	case providers.ClassExcluded:
		w.placeRefused = true
		if !evidence {
			return st.refuse(w, mailboxes.ClaimExcluded, mailboxes.ExcludedPlace)
		}
		return st.reject(w, mailboxes.ClaimExcluded, mailboxes.ExcludedPlace)
	case providers.ClassIncluded:
	default:
		// Unknown: not stored, the unit waits (an unknown raw is not
		// stored; a parent the listing does not place is not terminal).
		// A reconciliation passes over it, its folder's to finish once a
		// listing places it (found by the simulation: a reconciliation
		// held for ever; ending it lost mail a later listing placed).
		w.unplaced = class == providers.ClassUnknown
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
	if (w.adm.labelled || !w.adm.live && !w.adm.listed) && !toldLive(w.c) {
		// A label's change of a message no copy holds, or a stale import a
		// takeover finishes with nothing of how it was listed (a claims
		// walk, a reconciliation): its claim not told live, its date
		// decides by the same four lines (R10.3; Gmail 61934: a label's
		// change cut by a throttle, its stale claim finished by the walk,
		// copied an old message the rule refuses).
		admit, live := st.changeAdmission(date)
		if !admit {
			return st.refuse(w, mailboxes.ClaimExcluded, mailboxes.ExcludedPlace)
		}
		if live {
			origin = mailboxes.OriginLive
		}
	}
	if w.adm.listed && !w.adm.live && !toldLive(w.c) {
		if !st.admitted(date) {
			return st.refuse(w, mailboxes.ClaimExcluded, mailboxes.ExcludedPlace)
		}
		if date.Before(st.box.ConnectedAt.Add(-ConnectMargin)) && !w.adm.reset && !st.historyOpen() {
			return st.refuse(w, mailboxes.ClaimExcluded, mailboxes.ExcludedPlace)
		}
	}
	if st.kind == contracts.MailboxOutlook {
		if err := st.watchImport(w); err != nil {
			return err
		}
	}
	err = st.imp().Import(st.ctx, st.box, w.c, mailboxes.ImportMessage{Raw: got.Body, Origin: origin, Date: date, CheckedIn: w.nonce})
	switch {
	case err == nil:
		if w.c.State != mailboxes.ClaimStored {
			return errWait
		}
		w.terminal = true
		st.e.count("stored")
		return nil
	case errors.Is(err, mailboxes.ErrTooComplex), errors.Is(err, providers.ErrTooLarge):
		// Refused by the preflight or its bound; a stale takeover over an
		// earlier writer's published copy keeps it, stored (F1), and the
		// person is not told it could not be copied: its claim, excluded
		// or not, is what counts it.
		w.terminal = true
		return nil
	case errors.Is(err, mailboxes.ErrImportBusy):
		return providers.ErrBusy
	case errors.Is(err, mailboxes.ErrMarkLost):
		// A mark that met another version (no fallback, I6): not
		// terminal, the unit is taken again.
		st.markLost(w)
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

// uncheck gives back the copy without certifying this check. The other
// pass's proof, if any, still stands.
func (st *step) uncheck(c *mailboxes.ProviderClaim) error {
	return st.imp().Transit(st.ctx, st.box, c, mailboxes.ClaimWrite{
		To: mailboxes.ClaimStored, CheckedAt: c.CheckedAt, CheckedIn: c.CheckedIn, ReconciledIn: c.ReconciledIn,
	})
}

// refused answers a write of w's claim the service refused: another write
// came first (ErrConflict, the person's delete among them), or the claim
// allows no write (ErrTransition: the person deleted the copy). The claim
// is read again: one the person deleted is done; another conflict waits
// for the next step, which reads it afresh.
func (st *step) refused(w *work, err error) error {
	if errors.Is(err, mailboxes.ErrDeletionLimited) {
		// Leave a takeover importing (its publication may be incomplete).
		// A check with no unit or pass to retry it must stay unfinished
		// too, so the claims walk can find it even after a restart.
		if w.c.State != mailboxes.ClaimChecking || w.owed || w.settleOnly {
			return errWait
		}
		// Its unit or pass stays here. Release the copy for a fresh check.
		if err = st.uncheck(w.c); err == nil {
			return errWait
		}
	}
	if !errors.Is(err, store.ErrConflict) && !errors.Is(err, store.ErrExists) && !errors.Is(err, mailboxes.ErrTransition) {
		return err
	}
	c, rerr := st.imp().Read(st.ctx, st.box, w.o)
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

// changeAdmission judges an event that need not be an arrival: a Gmail
// label change, a Graph delta item or an IMAP UID above the baseline.
// Outside the lower bounds the message stays out. Before connecting it
// is history. A missing or future date proves nothing old on this path.
// A backfill still needs a date within both bounds (admitted).
func (st *step) changeAdmission(date time.Time) (admit, live bool) {
	switch {
	case date.IsZero() || date.After(st.e.now().Add(clockSkew)):
		return true, true
	case !st.admitted(date):
		return false, false
	}
	return true, !date.Before(st.box.ConnectedAt)
}

// historyOpen says whether history is still admitted: no bound has
// stopped it, as the sync state read or written says. A stop is decided
// and written only at a step's start (stopHistory), before any refusal it
// causes, so the person is always told why older mail was not copied (D7).
func (st *step) historyOpen() bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.sync.Import.StoppedWhy == ""
}

// stopHistory decides the import's bounds (choice 10) at the step's start,
// before any work, and writes a stop it finds at once; a step that cannot
// write it ends. The time bound is the import's own: once it has ended,
// the time since it began bounds nothing (a folder discovered later is
// admitted by its date, ADR 0042, "The admission rule"). A bound reached
// within a step is decided by the next: the bounds may be passed by what
// one step imports.
func (st *step) stopHistory() error {
	st.mu.Lock()
	s := st.sync
	why := ""
	importing := s.Phase == PhaseImporting || s.PhaseBefore == PhaseImporting
	switch {
	case s.Import.StoppedWhy != "":
	case s.Import.Stored >= HistoryMessagesMax:
		why = StoppedMessages
	case s.Import.Bytes >= HistoryBytesMax:
		why = StoppedBytes
	case importing && !s.Import.StartedAt.IsZero() && st.e.now().Sub(s.Import.StartedAt) >= HistoryTimeMax:
		why = StoppedTime
	}
	if why != "" {
		s.Import.StoppedWhy = why
		st.dirty = true
	}
	st.mu.Unlock()
	if why == "" {
		return nil
	}
	st.e.count("history_stopped")
	return st.writeSync()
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
// person's delete, as does one in a folder no enumeration reads now (D5).
// No content is compared.
func (st *step) oldEpoch(c *mailboxes.ProviderClaim, observed uint32) (int, error) {
	if c.Date.IsZero() || !st.admitted(c.Date) {
		return fateKeep, nil
	}
	h := st.folderHMAC(c.Occurrence.Folder)
	st.mu.Lock()
	i, listed := st.folderOf(h)
	excluded := listed && !st.sync.Folders[i].Included
	st.mu.Unlock()
	if excluded {
		// No enumeration reads a folder excluded (or whose class is
		// unknown) now, so there is none to wait for: the copy is kept at
		// once and the pass goes on (D5).
		return fateKeep, nil
	}
	fe, err := st.readFold(h)
	if err != nil {
		return 0, err
	}
	// Delete only if: the evidence names the epoch it observed, the
	// folder's cursor is that very epoch, made by a reset, and its
	// enumeration has finished. Anything else waits, keeping the copy: no
	// epoch observed, a cursor of another epoch (the server moved again
	// during the check, the fourth review of #310, R1), an enumeration
	// under way (H1), or one that refused additions for the folder's own
	// place not yet judged by a later listing (X7, IMAP 56203: the folder
	// was junk for six minutes at the new epoch's body read, and the old
	// copy went while the message was back and uncopied).
	if observed != 0 && fe.c != nil && fe.c.UIDValidity == observed && fe.c.Reset && fe.c.BackfillDone && fe.c.PassedOver.IsZero() {
		// Every page of that enumeration admitted the message only if it
		// was dated no later than the enumeration's start, less ClockSkew
		// (the upper bound only grows), and within the shorter of the
		// retention then and now, judged now (the lower bound only rises).
		// Anything else may have been refused by a page, and no copy will
		// come: the old one is kept (D14; the fifth review of #310, S1).
		retention := st.box.RetentionDays
		if fe.c.EnumRetention > 0 && fe.c.EnumRetention < retention {
			retention = fe.c.EnumRetention
		}
		if fe.c.EnumBegan.IsZero() || c.Date.After(fe.c.EnumBegan.Add(-clockSkew)) || c.Date.Before(st.e.now().AddDate(0, 0, -retention)) {
			return fateKeep, nil
		}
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
	imp := st.imp()
	c := w.c
	if st.gone(ev) && ev.Proof == providers.ProofGreaterValidity {
		fate, err := st.oldEpoch(c, ev.UIDValidity)
		if err != nil {
			return err
		}
		if fate != fateDelete {
			// Back stored with the proofs it had: retained (G2), or left
			// for a later check, never held in checking meanwhile.
			if err := st.uncheck(c); err != nil {
				return st.refused(w, err)
			}
			if fate == fateWait {
				return errWait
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
			st.e.oweFinish(st.id(), w.o)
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
	if st.kind == contracts.MailboxOutlook {
		// The copy stays: its away# entry, naming it with a fresh
		// generation, is written before the claim goes back stored (K1);
		// deleted after the step's handoff only when the message is in a
		// folder included and live whose fold# holds a completed round
		// (L1, O1). A check that got no fact keeps its watcher too, so
		// the hourly pass is the later event that names it (found by the
		// simulation: such a copy was never checked again).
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
		handoff, err = st.liveFolder(w, ev.Parent)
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
		// Its away# entry goes with the step's end write: a debt a unit's
		// prefix must not pass before it is durable (R11.1).
		w.debt = true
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

// watchImport gives the copy about to be stored its away# entry when no
// delta would report its message's removal: its parent, read after the
// body, is not the folder whose page listed it, and that parent has no
// completed round yet (a folder made, or back in an included place, since
// the last listing). Purged before that folder's first round, the message
// was named by nothing again and its copy stayed readable until its
// retention (found by the simulation, Outlook 2169). Written before the
// copy, so no cut leaves one without; the hourly pass hands it to the
// folder once live, or deletes the entry of an import that ended with no
// copy.
func (st *step) watchImport(w *work) error {
	if w.parent == w.from {
		return nil
	}
	if reported, err := st.reportsRemovals(w.parent); err != nil || reported {
		return err
	}
	prev, _, err := st.readAway(awayKey(w.c.Key))
	if err != nil {
		return err
	}
	if _, err := st.writeAway(w.c, prev); errors.Is(err, store.ErrConflict) || errors.Is(err, store.ErrExists) {
		return errWait
	} else if err != nil {
		return err
	}
	st.e.count("import_watched")
	return nil
}

// liveFolder says whether a Graph folder is one whose place this step read
// is included, this step's sync read showed live, and whose fold#, read by
// this step after its sync read, holds a completed round for that folder
// (L1, O1). A fold# pending, missing or inconsistent keeps the entry.
func (st *step) liveFolder(w *work, folder string) (bool, error) {
	if folder == "" {
		return false, nil
	}
	// The handoff removes the copy's watcher: decided on the folder's
	// place read in this step, never a kept one or the walk's listing
	// (R2's rule; found by the simulation once Graph's walk was played).
	since := w.openedAt
	if !w.lookedAt.IsZero() && w.lookedAt.Before(since) {
		since = w.lookedAt
	}
	if c, settled, err := st.readPlace(w, folder, st.sinceOf(&work{openedAt: since})); err != nil || !settled || c != providers.ClassIncluded {
		return false, err
	}
	return st.reportsRemovals(folder)
}

// reportsRemovals says whether this step's sync read showed a Graph folder
// included and live and its fold# holds a completed round for it: its delta
// reports every later removal from it.
func (st *step) reportsRemovals(folder string) (bool, error) {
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
