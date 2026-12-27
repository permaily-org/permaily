package providersync

import (
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
)

// runGmail is a Gmail step: the live stream first, then a reset's
// enumeration or the backfill, then a reconciliation, one unit with effects
// at most; it says whether there is more to do.
func (st *step) runGmail() (bool, error) {
	more, stop, err := st.gmailLive()
	if err != nil || stop {
		return more, err
	}
	st.mu.Lock()
	resync, backfill := st.sync.Resync, st.sync.Backfill
	st.mu.Unlock()
	if resync != nil && st.sync.Phase == PhaseResyncing {
		more, err := st.gmailList(true)
		if err != nil || more {
			return more, err
		}
	} else if backfill != nil && !backfill.Done {
		more, err := st.gmailList(false)
		if err != nil || more {
			return more, err
		}
	}
	more, err = st.reconcile()
	if err != nil {
		return false, err
	}
	st.mu.Lock()
	enumerated := st.sync.Resync == nil
	st.mu.Unlock()
	st.maybeEndPhase(enumerated)
	return more, nil
}

// gmailLimit is the history page size this enclave asks a mailbox.
func (e *Engine) gmailLimit(mailbox string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	if n, ok := e.limits[mailbox]; ok {
		return n
	}
	return providers.GmailHistoryMax
}

// setLimit keeps the page size to ask of a scope (key) after a page past
// its bound; the whole size, full, is what an absent key means, so it is
// not kept (the fourteenth review, R14.3: one stayed for each folder that
// ever met such a page, deleted since). A folder deleted before it recovers
// leaves its own, within memoMax in all.
func (e *Engine) setLimit(key string, n, full int) {
	if n >= full {
		e.mu.Lock()
		defer e.mu.Unlock()
		delete(e.limits, key)
		return
	}
	keepIn(e, &e.limits, key, n)
}

// gmailLive follows Gmail's history from the cursor (ADR 0042, "Gmail,
// live"): records in order, the cursor moved to each record's id once every
// effect of it is terminal, written at the end of the step and at least
// every CursorEveryRecords records, and to the response's historyId after
// the last page. It answers whether the step ends here (stop), and
// whether the poll goes on after it (more).
func (st *step) gmailLive() (more, stop bool, err error) {
	if st.ps.gmailRead {
		// Read to its end in this poll: a later step's calls go to the
		// listing and the reconciliation (the fifth review of #310, the
		// slow lives: at 14 to 24 seconds a call, a step has room for one
		// or two).
		return false, false, nil
	}
	scope := providers.Scope{Kind: contracts.MailboxGmail}
	st.mu.Lock()
	cursor := st.sync.GmailHistory
	st.mu.Unlock()
	limit := st.e.gmailLimit(st.id())
	token := ""
	passed := 0
	for {
		if !st.mayStart() {
			// No call fits: the step ends, the poll goes on.
			st.setCursor(cursor)
			return true, true, st.alive()
		}
		// A history page this enclave read from this very position, a
		// unit of it still pending, is not read again within KeepFor (H7):
		// at a slow pace a step had room for the page or for a body, never
		// both, and read the page again for every message (found by the
		// slow lives on fresh seeds, Gmail 15222). Its records only
		// propose: each effect is decided on its own reads.
		pk := st.id() + "\x00gmail-history"
		var page providers.Page
		var err error
		if kp, ok := st.e.keptPageOf(pk); ok && !kp.round && kp.link == historyLink(cursor, token) {
			page = kp.page
			st.e.count("page_kept")
		} else {
			page, err = st.src.Live(st.ctx, providers.LiveRequest{Scope: scope, From: providers.Position{HistoryID: cursor, PageToken: token}, Limit: limit})
		}
		keep := func() {
			// Kept from where the next step reads it, the units before
			// skipped (rec <= cursor).
			if n := len(page.Units); n > 0 {
				st.e.keepPage(pk, keptPage{link: historyLink(cursor, token), page: page, at: st.e.now()})
			}
		}
		switch {
		case errors.Is(err, providers.ErrReset):
			return true, true, st.resetGmail()
		case errors.Is(err, providers.ErrPageTooLarge):
			if limit <= 1 {
				// No smaller request reads it: a reset of the scope.
				st.e.setLimit(st.id(), providers.GmailHistoryMax, providers.GmailHistoryMax)
				return true, true, st.resetGmail()
			}
			limit = max(1, limit/2)
			st.e.setLimit(st.id(), limit, providers.GmailHistoryMax)
			continue
		case errors.Is(err, providers.ErrInvalid) && token != "":
			// A page token that no longer works restarts that listing
			// from its beginning (a ruling of this build).
			token = ""
			continue
		case err != nil:
			return false, false, err
		}
		for _, u := range page.Units {
			rec, perr := strconv.ParseUint(u.ID, 10, 64)
			if perr != nil || rec == 0 {
				return false, false, providers.ErrInvalid
			}
			if rec <= cursor {
				continue
			}
			res, err := st.gmailUnit(u)
			if err != nil {
				return false, false, err
			}
			if !res.done {
				// The cursor stays before the unit; a unit that waits on
				// another worker's younger claim ends this poll, one cut by
				// the step's time goes on in the next step.
				st.setCursor(cursor)
				if res.waiting && !st.cut.Load() {
					st.e.dropPage(pk)
					return false, true, nil
				}
				// Cut by the step's time (an effect with no call left is
				// no other worker's): the poll's next step goes on from the
				// kept page; it ended the poll, one message a poll at a
				// slow pace (Gmail 15222).
				keep()
				return true, true, nil
			}
			cursor = rec
			st.setCursor(cursor)
			st.mu.Lock()
			st.sync.Unit = nil
			st.mu.Unlock()
			if res.effects {
				keep()
				return true, true, nil
			}
			if passed++; passed%CursorEveryRecords == 0 {
				if err := st.writeSync(); err != nil {
					return false, false, err
				}
			}
		}
		if page.Done {
			if page.Head.HistoryID > cursor {
				cursor = page.Head.HistoryID
				st.setCursor(cursor)
			}
			st.ps.gmailRead = true
			st.e.dropPage(pk)
			return false, false, nil
		}
		st.e.dropPage(pk)
		token = page.Next.PageToken
	}
}

// historyLink is the position a kept Gmail history page is read from.
func historyLink(cursor uint64, token string) string {
	return strconv.FormatUint(cursor, 10) + "\x00" + token
}

// setCursor moves Gmail's live position.
func (st *step) setCursor(cursor uint64) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.sync.GmailHistory != cursor {
		st.sync.GmailHistory = cursor
		st.dirty = true
	}
}

// gmailUnit works on one history record. A change of a message not held
// whose entry's labels are excluded fetches nothing; any other is claimed
// and read (an unknown class means read the provider). A held message
// deleted, or whose entry's labels are excluded or unknown, is a candidate,
// its labels read after its checking write; one whose labels stay included
// needs nothing.
func (st *step) gmailUnit(u providers.Unit) (unitResult, error) {
	return st.runUnit(unitRun{
		scope:       "live",
		u:           u,
		start:       st.sync.Unit,
		write:       st.writeSyncUnit,
		placeMarked: true,
		items: func(ch providers.Change, c *mailboxes.ProviderClaim, _ bool) *work {
			held := c != nil && c.State != mailboxes.ClaimExcluded && c.State != mailboxes.ClaimGone
			removedOrOut := ch.Kind == providers.ChangeRemoved || ch.Class == providers.ClassExcluded
			switch {
			case tooLarge(c):
				// A Gmail message's bytes never change: one too large stays
				// so, and a label change downloads nothing again (D2).
				return nil
			case !held && removedOrOut:
				return nil
			case !held:
				// messageAdded is new mail, admitted always; a label's
				// change of a message no claim holds is judged by the date
				// its body says, as a listed import is (the eighth round's
				// 49293 ruling: Gmail's changes too).
				// A claim that remembers a live origin keeps it, whatever the
				// date (R10.3, a: taken over from excluded or gone, the claim
				// is written with the origin the work says).
				added := ch.Kind == providers.ChangeAdded
				return &work{o: ch.Occurrence, op: opImport, adm: importAdmission(admitInfo{live: added, labelled: !added}, ch, c), size: ch.Size}
			case c.State == mailboxes.ClaimStored:
				if removedOrOut || ch.Class != providers.ClassIncluded {
					return &work{o: ch.Occurrence, op: opCheck}
				}
				return nil
			case removedOrOut:
				return &work{o: ch.Occurrence, op: opCheck}
			}
			return &work{o: ch.Occurrence, op: opImport, adm: importAdmission(admitInfo{live: ch.Kind == providers.ChangeAdded}, ch, c), size: ch.Size}
		},
	})
}

// writeSyncUnit writes a Gmail unit's start into the sync state.
func (st *step) writeSyncUnit(u *UnitStart) error {
	st.mu.Lock()
	st.sync.Unit = u
	st.dirty = true
	st.mu.Unlock()
	return st.writeSync()
}

// resetGmail is Gmail's reset (a 404 on the history position, a page no
// smaller request reads): a new baseline first, from which the live stream
// goes on at once, then the enumeration and the reconciliation (ADR 0042,
// "Resets").
func (st *step) resetGmail() error {
	base, err := st.src.Baseline(st.ctx, providers.Scope{Kind: contracts.MailboxGmail})
	if err != nil {
		return err
	}
	now := st.e.now()
	st.mu.Lock()
	st.sync.GmailHistory = base.HistoryID
	st.beginResync(now)
	st.sync.Resync = &Resync{Baseline: base, StartedAt: now}
	st.mu.Unlock()
	st.ps.outcome = providers.OutcomeReset
	return st.writeSync()
}

// gmailList reads one page of a reset's enumeration (q=after: of now less
// the retention and a day) or of the backfill (q=after: of connected_at
// less the history and a day), its page token kept so a cut resumes, and
// admits what it lists by the admission rule. It says whether there is
// more to list.
func (st *step) gmailList(resync bool) (bool, error) {
	st.mu.Lock()
	var from providers.Position
	var after time.Time
	scopeName := "backfill"
	if resync {
		scopeName = "resync"
		from = st.sync.Resync.Page
		after = st.e.now().AddDate(0, 0, -st.box.RetentionDays).Add(-24 * time.Hour)
	} else {
		from, after = st.sync.Backfill.Page, st.sync.Backfill.After
	}
	st.mu.Unlock()
	// A bound stopped the history: the page under way is read once more,
	// so the claims an earlier attempt of its unit opened end through a
	// refusal rather than staying importing; nothing else is claimed, and
	// the backfill is done (D6).
	closed := !resync && !st.historyOpen()
	// The page this enclave read from the same position, its units still
	// pending, is not read again within KeepFor: at a slow pace a step had
	// room for the listing or for a body, never both, and read the listing
	// again every step (the fifth review of #310, the slow lives). Its ids
	// only propose: each is admitted on its body's read.
	pk := st.id() + "\x00gmail-" + scopeName
	// The listing it belongs to: a resync's start, the backfill's bound;
	// a new listing from its first page is never answered by an older
	// one's kept page.
	pos := from.PageToken
	st.mu.Lock()
	if resync {
		pos += fmt.Sprintf("\x00%d\x00%s", st.sync.Resync.Baseline.HistoryID, st.sync.Resync.StartedAt)
	} else {
		pos += "\x00" + st.sync.Backfill.After.String()
	}
	st.mu.Unlock()
	var page providers.Page
	var err error
	if kp, ok := st.e.keptPageOf(pk); ok && kp.round == resync && kp.link == pos {
		page = kp.page
		st.e.count("page_kept")
	} else {
		if !st.mayStart() {
			return false, nil
		}
		st.budget.importMode(true)
		page, err = st.src.Enumerate(st.ctx, providers.EnumerateRequest{Scope: providers.Scope{Kind: contracts.MailboxGmail}, From: from, After: after, Limit: ClaimPage})
		st.budget.importMode(false)
		if err == nil {
			n := 0
			for _, u := range page.Units {
				n += len(u.Changes)
			}
			if n > 0 && n <= keptPageChanges {
				st.e.keepPage(pk, keptPage{round: resync, link: pos, page: page, at: st.e.now()})
			} else {
				st.e.dropPage(pk)
			}
		}
	}
	if errors.Is(err, providers.ErrInvalid) && from.PageToken != "" {
		// A token that no longer works restarts the enumeration.
		st.setListPage(resync, providers.Position{})
		return true, nil
	}
	if err != nil {
		return false, err
	}
	effected := false
	for _, u := range page.Units {
		u.ID = scopeName + ":" + u.ID
		res, err := st.runUnit(unitRun{
			scope: scopeName, u: u, start: st.sync.Unit, write: st.writeSyncUnit, placeMarked: true,
			items: func(ch providers.Change, c *mailboxes.ProviderClaim, _ bool) *work {
				// Only a stored claim is passed over: excluded and gone
				// ones are taken over by the import, and an unfinished one
				// (importing, checking, deleting) is finished, or waited
				// for while young, before the page moves on.
				// Nor is one excluded too large (D2), nor, by the backfill,
				// one excluded too complex: the backfill is no later change
				// of the message, whose bytes never change, and taking it
				// over only to leave it to the live stream would erase why.
				if c != nil && c.State == mailboxes.ClaimStored || closed && !claimHeld(c) || tooLarge(c) || !resync && excludedAs(c, mailboxes.ExcludedTooComplex) {
					return nil
				}
				return &work{o: ch.Occurrence, op: opImport, adm: importAdmission(admitInfo{listed: true, gmailBackfill: !resync}, ch, c), size: ch.Size}
			},
		})
		if err != nil {
			return false, err
		}
		if !res.done {
			return !res.waiting, nil
		}
		effected = effected || res.effects
	}
	st.e.dropPage(pk)
	st.mu.Lock()
	st.sync.Unit = nil
	st.dirty = true
	st.mu.Unlock()
	if page.Done || closed {
		st.mu.Lock()
		if resync {
			// The enumeration completed; the reconciliation may end it.
			st.sync.Resync = nil
		} else {
			st.sync.Backfill.Done = true
			st.sync.Backfill.Page = providers.Position{}
		}
		st.mu.Unlock()
		return effected, nil
	}
	st.setListPage(resync, page.Next)
	return true, nil
}

func (st *step) setListPage(resync bool, p providers.Position) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if resync {
		st.sync.Resync.Page = p
	} else {
		st.sync.Backfill.Page = p
	}
	st.dirty = true
}

// tooLarge says a claim ended its message excluded as too large.
func tooLarge(c *mailboxes.ProviderClaim) bool { return excludedAs(c, mailboxes.ExcludedTooLarge) }

// excludedAs says a claim ended its message excluded for why.
func excludedAs(c *mailboxes.ProviderClaim, why string) bool {
	return c != nil && !c.Deleted && c.State == mailboxes.ClaimExcluded && c.ExcludedWhy == why
}
