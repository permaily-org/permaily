package providersync

import (
	"context"
	"errors"
	"time"

	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
)

// The counts (ADR 0042, the third review of #310, the counts' ruling): the
// claims are their one durable truth. Each claim holds what it contributes
// (mailboxes.ProviderClaim.Counts: its outcome, its size, its origin), in
// its own writes; a total is what a walk of the claims says (Tally); what
// sync keeps (ImportCounts) is a running estimate, moved by each step's own
// claim writes and replaced by the walk.

// TallyPages is how many pages of claims (mailboxes' List, at most
// TallyPage each) a step's walk reads, before any other work of the step.
// TallyEvery is how long after a walk ended the next begins: whatever a
// lost write cost the estimate (a crash between a step's fold# and sync
// writes leaves no trace), it is right again within it.
//
// TallyShare is the time a step gives the walk: it stops reading pages once
// it has had it, so the step always has room for its checkpoint (the end
// write) and for its provider work (the fourth review of #310, R4).
// ResultFor is how long after the import ended its result is still
// replaced by each walk that completes; frozen after it (R5).
const (
	TallyPages = 20
	TallyPage  = 100
	TallyEvery = 4 * time.Hour
	TallyShare = 10 * time.Second
	ResultFor  = 24 * time.Hour
)

// tallyPage is the walk's page: TallyPage, smaller in tests that need
// walks of many pages.
var tallyPage = TallyPage

// tallying is the step's importer: every claim write it makes moves the
// running estimate by what that claim's contribution changed, once the
// write is made (a write refused changes nothing of the claim).
type tallying struct {
	mailboxes.Importer
	st *step
}

func (st *step) imp() tallying { return tallying{st.e.cfg.Importer, st} }

// around runs a write of c and counts what it changed of c's contribution.
func (t tallying) around(c *mailboxes.ProviderClaim, f func() error) error {
	before := c.Counts()
	err := f()
	t.st.tally(c.Key, c.Counts().Less(before))
	if err == nil {
		t.st.ps.noteClaim(c)
	} else if errors.Is(err, mailboxes.ErrDeletionLimited) {
		// Includes an interrupted import that needs a deleting write
		// inside Import. Count attempts, never identifiers.
		if t.st.ps != nil {
			t.st.ps.deletionsDeferred.Store(true)
		}
		t.st.e.count("deletions_deferred")
	}
	return err
}

// noteClaim notes a claim the poll wrote: ended (a copy published, a
// refusal, a gone), durable progress; left importing, checking or deleting,
// work the poll left undone until a later write ends it (W1: a claim taken
// over at every poll and never ended is no progress).
func (ps *pollState) noteClaim(c *mailboxes.ProviderClaim) {
	if ps == nil || c == nil {
		return
	}
	ps.claimsMu.Lock()
	defer ps.claimsMu.Unlock()
	if ps.open == nil {
		ps.open = map[string]bool{}
	}
	if c.Terminal() || c.Deleted {
		delete(ps.open, c.Key)
		ps.progressed.Store(true)
		return
	}
	ps.open[c.Key] = true
}

// markLost decides a claim whose mark met another version (I6) by what
// the claim holds now, read again: ended (this step's own mark, its answer
// lost), the poll's progress; another version not ended, another writer's
// to end, a wait by design, not work this poll left undone; the very
// version this step wrote, nobody else's: still undone (X2, the ninth
// review). A read that fails leaves it undone.
func (st *step) markLost(w *work) {
	ps, c := st.ps, w.c
	if ps == nil || c == nil {
		return
	}
	now, err := st.imp().Read(st.ctx, st.box, c.Occurrence)
	switch {
	case err != nil:
	case now.Terminal():
		ps.noteClaim(now)
	case now.Version != c.Version:
		ps.claimsMu.Lock()
		delete(ps.open, c.Key)
		ps.claimsMu.Unlock()
	}
}

// claimsOpen says the poll left a claim it wrote unfinished.
func (ps *pollState) claimsOpen() bool {
	ps.claimsMu.Lock()
	defer ps.claimsMu.Unlock()
	return len(ps.open) > 0
}

// acquired counts a claim's acquisition: only a takeover of a gone or
// excluded claim writes over what an earlier claim contributed.
func (t tallying) acquired(c *mailboxes.ProviderClaim, err error) (*mailboxes.ProviderClaim, error) {
	if err == nil && c.Acquired == mailboxes.AcquiredFresh {
		t.st.tally(c.Key, c.Counts().Less(c.Replaced))
	}
	if err == nil {
		t.st.ps.noteClaim(c)
	}
	return c, err
}

func (t tallying) Claim(ctx context.Context, b mailboxes.ProviderBox, o providers.Occurrence) (*mailboxes.ProviderClaim, error) {
	return t.acquired(t.Importer.Claim(ctx, b, o))
}

func (t tallying) ClaimAs(ctx context.Context, b mailboxes.ProviderBox, o providers.Occurrence, origin string, date time.Time) (*mailboxes.ProviderClaim, error) {
	return t.acquired(t.Importer.ClaimAs(ctx, b, o, origin, date))
}

func (t tallying) Retain(ctx context.Context, b mailboxes.ProviderBox, c *mailboxes.ProviderClaim) error {
	return t.around(c, func() error { return t.Importer.Retain(ctx, b, c) })
}

func (t tallying) Transit(ctx context.Context, b mailboxes.ProviderBox, c *mailboxes.ProviderClaim, w mailboxes.ClaimWrite) error {
	return t.around(c, func() error {
		if w.To == mailboxes.ClaimDeleting && t.st.deletionsHeld() {
			return mailboxes.ErrDeletionLimited
		}
		return t.Importer.Transit(ctx, b, c, w)
	})
}

func (t tallying) Import(ctx context.Context, b mailboxes.ProviderBox, c *mailboxes.ProviderClaim, m mailboxes.ImportMessage) error {
	return t.around(c, func() error { return t.Importer.Import(ctx, b, c, m) })
}

func (t tallying) Keep(ctx context.Context, b mailboxes.ProviderBox, c *mailboxes.ProviderClaim, checkedIn string) (bool, error) {
	var kept bool
	err := t.around(c, func() error {
		var err error
		kept, err = t.Importer.Keep(ctx, b, c, checkedIn)
		return err
	})
	return kept, err
}

func (t tallying) Finish(ctx context.Context, b mailboxes.ProviderBox, c *mailboxes.ProviderClaim) error {
	return t.around(c, func() error { return t.Importer.Finish(ctx, b, c) })
}

func (t tallying) FinishIn(ctx context.Context, b mailboxes.ProviderBox, c *mailboxes.ProviderClaim, checkedIn, reconciledIn string) error {
	return t.around(c, func() error { return t.Importer.FinishIn(ctx, b, c, checkedIn, reconciledIn) })
}

// tally moves the estimate by d, a change of the claim at key that this
// step wrote; and a walk's sum too when the walk has read past that key
// (ahead of it, the walk reads the claim as it is). Written by the step's
// end write; a count never goes below zero.
func (st *step) tally(key string, d mailboxes.ClaimCounts) {
	if d == (mailboxes.ClaimCounts{}) {
		return
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	s := st.sync
	if s == nil {
		return
	}
	s.Import.Stored, s.Import.Bytes = max(0, s.Import.Stored+d.Stored), max(0, s.Import.Bytes+d.Bytes)
	s.TooLarge, s.TooComplex = max(0, s.TooLarge+d.TooLarge), max(0, s.TooComplex+d.TooComplex)
	st.counted = true
	if t := s.Tally; t != nil && key <= t.After {
		t.add(d)
		t.Stored, t.Bytes, t.TooLarge, t.TooComplex = max(0, t.Stored), max(0, t.Bytes), max(0, t.TooLarge), max(0, t.TooComplex)
	}
	st.dirty = true
}

// oweTally begins a walk of the claims, written with the step's end write,
// unless one is under way: a count may have been lost (a unit replayed
// over a claim an earlier step of it made terminal, whose end write may
// have failed).
func (st *step) oweTally() {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.sync != nil && st.sync.Tally == nil {
		st.sync.Tally = &Tally{StartedAt: st.e.now()}
		st.dirty = true
	}
}

// lostCounts remembers, in the enclave's memory, that this step moved a
// count its end write did not keep: the next step walks the claims.
func (st *step) lostCounts() {
	st.mu.Lock()
	counted := st.counted
	st.mu.Unlock()
	if !counted {
		return
	}
	keepIn(st.e, &st.e.tallyOwed, st.id(), true)
	st.e.count("tally_owed")
}

// importEnded says the history import is over: its phase left, or a
// resync that returns to it is not owed.
func importEnded(s *SyncState) bool {
	return s.Phase != PhaseImporting && s.PhaseBefore != PhaseImporting
}

// walkTally moves the walk of the claims on by at most TallyPages pages,
// before the step's other work, so no claim write of this step comes
// between a page's read and the position the walk keeps. One begins when
// the import has ended and its result is not counted yet, TallyEvery after
// the last ended, and when a count may have been lost. At its end, the
// walk's sum replaces the estimate, and the first that ends after the
// import is the import's result, frozen (ImportCounts).
func (st *step) walkTally() error {
	st.mu.Lock()
	s := st.sync
	if s == nil {
		st.mu.Unlock()
		return nil
	}
	st.e.mu.Lock()
	owed := st.e.tallyOwed[st.id()]
	delete(st.e.tallyOwed, st.id())
	st.e.mu.Unlock()
	// TallyEvery after the last walk ended, or after the import began when
	// none has (R7).
	since := s.TalliedAt
	if since.IsZero() {
		since = s.Import.StartedAt
	}
	due := !since.IsZero() && st.e.now().Sub(since) >= TallyEvery
	if s.Tally == nil && (owed || due || importEnded(s) && s.Import.Result == nil) {
		s.Tally = &Tally{StartedAt: st.e.now()}
		st.dirty = true
	}
	walking := s.Tally != nil
	st.mu.Unlock()
	st.e.mu.Lock()
	rest, resting := st.e.tallyRest[st.id()]
	st.e.mu.Unlock()
	if !walking || resting && st.e.now().Sub(rest) < PollEvery || st.ctx.left() < StepCutoff+TallyShare {
		// None due, one that failed or outran its share resting a poll, or
		// not enough of the step left: provider work goes first.
		return nil
	}
	// The walk runs under its own context, ended at its share on the
	// step's clock, so one read that waits never takes the step (the fifth
	// review of #310, S3); one that fails or outruns it rests the walk.
	ctx, cancel := withDeadline(st.ctx, st.e.clock, st.e.now().Add(TallyShare))
	defer cancel()
	if err := st.walkPages(ctx); err != nil {
		keepIn(st.e, &st.e.tallyRest, st.id(), st.e.now())
		st.e.count("tally_rested")
		return st.alive()
	}
	return nil
}

// walkPages reads the walk's pages under ctx, the walk's own.
func (st *step) walkPages(ctx context.Context) error {
	st.mu.Lock()
	s := st.sync
	st.mu.Unlock()
	for range TallyPages {
		if ctx.Err() != nil {
			// Its share spent between two pages: the position read so far
			// is the end write's (R4).
			return nil
		}
		st.mu.Lock()
		after := s.Tally.After
		st.mu.Unlock()
		page, err := st.e.cfg.Importer.List(ctx, st.box, "", after, tallyPage)
		if err != nil {
			return err
		}
		st.mu.Lock()
		t := s.Tally
		for i := range page {
			t.add(page[i].Counts())
			t.After = page[i].Key
			if c := &page[i]; !c.Deleted && st.leftOver(c) {
				// A claim its worker left unfinished, which no event may
				// name again (its message deleted or moved where no unit
				// reads it): this step takes it over (finishOwed), so a
				// deletion stopped after its commit is finished, and an
				// import's published copy decided, within TallyEvery and
				// the walk (D35, U6).
				st.e.oweFinish(st.id(), c.Occurrence)
			}
		}
		st.dirty = true
		done := len(page) < tallyPage
		if done {
			w := t.counts()
			s.Tally, s.TalliedAt = nil, st.e.now()
			s.Import.Stored, s.Import.Bytes, s.TooLarge, s.TooComplex = w.Stored, w.Bytes, w.TooLarge, w.TooComplex
			// The import's result: the first walk after it ended, replaced
			// by every walk that completes within ResultFor of it, frozen
			// after (R5: no total is exact across enclaves; each is as of
			// its walk, off by what changed during it).
			switch r := s.Import.Result; {
			case r == nil && importEnded(s):
				s.Import.Result = &ImportResult{Stored: w.Stored, Bytes: w.Bytes, TooLarge: w.TooLarge, TooComplex: w.TooComplex, At: st.e.now()}
			case r != nil && st.e.now().Sub(r.At) < ResultFor:
				r.Stored, r.Bytes, r.TooLarge, r.TooComplex = w.Stored, w.Bytes, w.TooLarge, w.TooComplex
			}
			st.e.count("tally_done")
		}
		st.mu.Unlock()
		if done {
			return nil
		}
	}
	return nil
}

// leftOver says the walk of the claims takes c over: a deletion committed
// and stale (D35), or an import or a check stale for a whole TallyEvery,
// so its own unit, and the reconciliation, had their turns first (an
// import taken over as soon as it was stale broke one still under way:
// Outlook 6284; the sixth review, U6).
func (st *step) leftOver(c *mailboxes.ProviderClaim) bool {
	age := st.e.now().Sub(c.ClaimedAt)
	switch c.State {
	case mailboxes.ClaimDeleting:
		return age >= mailboxes.ClaimStale
	case mailboxes.ClaimImporting, mailboxes.ClaimChecking:
		return age >= TallyEvery
	}
	return false
}
