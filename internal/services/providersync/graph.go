package providersync

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/inbox"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/store"
)

// The most a Graph step opens of a unit's live items and of the pass's
// copies kept away before reading its listing. Within them a step opens
// what its requests can finish (graphShares), so few claims are left for
// ClaimStale to free.
const (
	graphLiveBatch = 32
	graphPassBatch = 32
)

// graphShares sizes a step's Graph effects to the requests it can still
// start: what the mailbox's bucket holds now and earns before the step's
// cutoff, less the listing read after the claim writes, the pass taking
// half while it is due (K4, N2). perItem is what one of live's items asks.
func (st *step) graphShares(perItem int, passDue bool) (live, pass int) {
	tokens, rate := st.e.budgets.mailboxBucket(st.id(), contracts.MailboxOutlook).available()
	left := max(0, st.ctx.left()-st.cutoff())
	// float64(x*y): never fused into the sum, on any platform (bucket.refill).
	r := int(tokens+float64(rate*left.Seconds())) - (1 + len(providers.GraphExcludedWellKnown))
	if per := st.budget.perCall(); per > 0 {
		// And what its time can finish at the pace its calls have taken:
		// a slow Graph must not be asked for more than the step can wait
		// for (found by T187's horizon at 2 seconds a request).
		r = min(r, int(left/per)-(1+len(providers.GraphExcludedWellKnown)))
	}
	r = max(r, 2)
	if passDue {
		pass = (r + 1) / 2
		r -= pass
	}
	return min(graphLiveBatch, max(1, r/perItem)), min(graphPassBatch, max(1, pass))
}

// roleGone marks a Graph folder's fold# whose folder a complete discovery
// no longer lists, written before the reconciliation that checks its
// messages' copies starts; once that reconciliation completes, its fold#
// and then its entry are deleted (ADR 0042, "Graph's folder changes").
const roleGone = "gone"

// awayDone marks sync.away's pass as having passed its last entry; the next
// starts AwayEvery after the last began.
const awayDone = "~"

// runGraph is a Graph step (ADR 0042, "Graph, live", "Graph's folder
// changes"): the folders' delta from their cursors in rotation, a round's
// later pages read with Enumerate; a unit's candidates' claims written,
// then the listing read after them, then each candidate's reads, the
// hourly pass over copies kept away sharing the requests; then the
// listing's changes (folders new, included again, gone) and a
// reconciliation.
func (st *step) runGraph() (bool, error) {
	if st.ps.foldKeys == nil {
		hs, err := st.listFolds()
		if err != nil {
			return false, err
		}
		st.ps.foldKeys = hs
	}
	if err := st.owedResets(); err != nil {
		return false, err
	}
	if st.ps.list == nil {
		// The first step of a poll discovers before it reads.
		if err := st.listFolders(); err != nil {
			return false, err // errDiscovering: the walk goes on in the next step (F11)
		}
		st.ps.list = st.list
		if done, err := st.graphFolders(); err != nil || done {
			return done, err
		}
	}
	if done, effected, err := st.keptFirst(); err != nil {
		return false, err
	} else if effected && !done {
		return true, nil
	}
	if !st.ps.reconcileShared && st.mayStart() {
		// The reconciliation's share, once a poll, after a kept page's
		// import (H7) and before the deltas: at a slow pace those take
		// every step of a poll, and one owed would never end (the fifth
		// review of #310, the slow lives).
		st.ps.reconcileShared = true
		if _, err := st.graphReconcile(); err != nil {
			return false, err
		}
	}
	if !st.ps.walkShared && st.mayStart() {
		// Discovery's share, once a poll, before the deltas, taken by a
		// step a call fits in (a share taken with no time left was lost to
		// the poll, and a new folder never found at a slow pace): a wide
		// mailbox's deltas would otherwise leave the refresh walk nothing,
		// and a new folder would never be found (the third review, H2).
		st.ps.walkShared = true
		if err := st.refreshWalk(); err != nil {
			return false, err
		}
	}
	more, effected, err := st.graphRotation()
	if err != nil {
		return false, err
	}
	if !effected {
		// graphTurns lists the folders after its claim writes (G6): one
		// listing a step, not one before them too (T187's horizon).
		p, err := st.graphTurns(nil)
		if err != nil {
			return false, err
		}
		effected = p
	}
	if st.list == nil {
		if err := st.listFolders(); err != nil {
			return false, err
		}
	}
	st.ps.list = st.list
	if done, err := st.graphFolders(); err != nil || done {
		return true, err
	}
	if !effected {
		m, err := st.graphReconcile()
		if err != nil {
			return false, err
		}
		more = more || m
	}
	if !more {
		// What the step's work left, once it has none left: a refresh walk
		// at the end of every step took a slow Graph's calls from the
		// poll's later steps, and at 20 s a call a poll copied one message
		// (the ninth review, X1). Discovery's share at the poll's start
		// still moves it every poll (H2).
		if err := st.refreshWalk(); err != nil {
			return false, err
		}
	}
	done, err := st.graphRoundsDone()
	if err != nil {
		return false, err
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
	return more || effected, nil
}

// graphReconcile is a turn of the reconciliation; before it completes, the
// folders it retires are dropped and the debts it paid cleared (payDebts).
func (st *step) graphReconcile() (bool, error) { return st.reconcile() }

// graphOld says a Graph delta item's date is older than the admission
// rule's lower bounds (connected_at less the history and ConnectMargin,
// and now less the retention); a date missing or ahead is not.
func (st *step) graphOld(date time.Time) bool {
	if date.IsZero() || date.After(st.e.now().Add(clockSkew)) {
		return false
	}
	from := st.box.ConnectedAt.AddDate(0, 0, -st.box.HistoryDays).Add(-ConnectMargin)
	return date.Before(from) || date.Before(st.e.now().AddDate(0, 0, -st.box.RetentionDays))
}

// passOver marks fe's fold# as having passed over an addition for its
// place now, written with the cursor that moves past it.
func (st *step) passOver(fe *foldEntry) {
	fe.c.PassedOver = st.e.now()
	fe.dirty = true
}

// passedOverRounds gives its add-only round to each folder whose fold#
// passed over additions for place before this step's listing began, and
// that the listing places included: a listing older than the mark says
// nothing of where the folder went after it (the sixth review, U2).
func (st *step) passedOverRounds() {
	if st.list == nil || st.listBegan.IsZero() {
		return
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	for h, at := range st.ps.passedOver {
		i, ok := st.folderOf(h)
		if !ok || !st.listBegan.After(at) {
			continue
		}
		if st.sync.Folders[i].Included && !slices.Contains(st.reincluded, h) {
			st.reincluded = append(st.reincluded, h)
		}
		delete(st.ps.passedOver, h)
	}
}

// graphFolders brings sync.folders up to this step's listing (folders new
// baselined, a lost cursor reset, folders included again given a fresh
// round, folders gone marked and reconciled). It answers done when it
// wrote and the step should end.
func (st *step) graphFolders() (bool, error) {
	toBaseline, lost, err := st.reconcileFolders()
	if err != nil {
		return false, err
	}
	if lost {
		return true, st.graphLost()
	}
	if err := st.dropOrphans(); err != nil {
		return false, err
	}
	st.passedOverRounds()
	for _, h := range st.reincluded {
		fe, err := st.readFold(h)
		if err != nil {
			return false, err
		}
		if fe.c != nil && fe.c.Delta != "" {
			// A folder newly included or reparented: an add-only round,
			// whose imports take over the excluded and gone claims (H4),
			// over its live position kept: what the old delta served and
			// a unit had not decided, and every removal, still come from
			// it, so no reconciliation is owed (U11: a round that blanked
			// the position lost a live addition its snapshot's admission
			// refused by date, Outlook 40489).
			if !fe.c.Round || fe.c.Backfill != "" || !fe.c.PassedOver.IsZero() {
				// One given already is not written again (R14.2).
				fe.c.Backfill, fe.c.Round, fe.c.PassedOver = "", true, time.Time{}
				if err := st.writeFold(fe); err != nil {
					return false, err
				}
			}
			st.mu.Lock()
			if i, ok := st.folderOf(h); ok {
				st.sync.Folders[i].Live = false
				st.dirty = true
			}
			st.mu.Unlock()
			continue
		}
		if fe.c != nil {
			// Its first round not done: begun again whole. Its new
			// snapshot drops what changed since its last read: a
			// reconciliation is owed from the round's end (R8).
			if fe.c.Delta != "" || fe.c.Backfill != "" || fe.c.Unit != nil || fe.c.LiveUnit != nil || !fe.c.RoundOwed || !fe.c.PassedOver.IsZero() {
				// One begun again already is not written again (R14.2).
				fe.c.Delta, fe.c.Backfill, fe.c.Unit, fe.c.LiveUnit, fe.c.RoundOwed, fe.c.PassedOver = "", "", nil, nil, true, time.Time{}
				if err := st.writeFold(fe); err != nil {
					return false, err
				}
			}
			st.mu.Lock()
			if i, ok := st.folderOf(h); ok {
				st.sync.Folders[i].Live = false
				st.dirty = true
			}
			st.mu.Unlock()
		}
	}
	st.reincluded = nil
	if err := st.markGoneFolders(); err != nil {
		return false, err
	}
	if len(toBaseline) > 0 {
		return true, st.baseline(toBaseline)
	}
	return false, nil
}

// graphLost resets after a lost checkpoint: every Graph folder with a
// cursor gets a new round in its fold# first (a lost one is baselined
// again as new), then the sync write clears their live and starts the
// reconciliation of every Graph claim (L1).
func (st *step) graphLost() error {
	for _, f := range st.cursored() {
		if !st.ps.foldKeys[f.Folder] {
			continue
		}
		fe, err := st.readFold(f.Folder)
		if err != nil {
			return err
		}
		if fe.c == nil {
			continue
		}
		if err := st.blankFold(fe); err != nil {
			return err
		}
	}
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

// markGoneFolders marks the fold# of each folder with a cursor that a
// complete discovery no longer lists, then starts a reconciliation of the
// mailbox's Graph claims, whose evidence for its messages is
// ErrorItemNotFound; a folder listed again loses its mark. With
// notFoundIsEvidence false nothing is started: a folder's absence deletes
// nothing (T207).
func (st *step) markGoneFolders() error {
	if !st.list.Complete {
		return nil
	}
	listed := map[string]string{}
	for _, f := range st.list.Folders {
		listed[st.folderHMAC(f.ID)] = f.WellKnown
	}
	// The mark names the reconciliation it is written for, drawn before
	// the mark; a marked folder whose reconciliation is not the one
	// running (a cut between the mark and the write that starts it, or a
	// reconciliation that completed before its fold# could be dropped)
	// starts it again (F3).
	nonce := random(16)
	running, began := st.running()
	started := false
	var unpaid []*foldEntry
	for _, f := range st.cursored() {
		fe, err := st.readFold(f.Folder)
		if err != nil {
			return err
		}
		if fe.c == nil {
			continue
		}
		role, isListed := listed[f.Folder]
		if !isListed && st.caps.NotFoundIsEvidence && fe.c.Role != roleGone {
			if !st.mayStart() {
				// No call fits: judged by a later step.
				continue
			}
			// A walk that spans steps can miss a folder that moved while
			// it ran: "not listed" is no absence. The folder is read
			// directly, and only its own absence retires it (G1).
			there, err := st.folderThere(fe.c.FolderID)
			if err != nil {
				return err
			}
			if there {
				continue
			}
		}
		switch {
		case isListed && fe.c.Role == roleGone:
			// Listed again: unmarked only on its own read, since a walk
			// done hours ago (a slow mailbox's refresh walk spans hours)
			// may still list a folder deleted for good; unmarked and
			// marked again in turn, it started a reconciliation each time
			// (found by the slow lives on fresh seeds, Outlook 15472). No
			// call left: the mark stays.
			if !st.mayStart() {
				continue
			}
			there, err := st.folderThere(fe.c.FolderID)
			if err != nil {
				return err
			}
			if there {
				fe.c.Role, fe.c.GoneIn = role, ""
				fe.dirty = true
			}
		case isListed || !st.caps.NotFoundIsEvidence:
		case fe.c.Role == roleGone:
			// Marked already: nothing is owed when the reconciliation
			// running pays the mark; another starts below otherwise.
			if !st.pays(running, began, fe.c.GoneIn, fe.c.OwedAt) {
				unpaid = append(unpaid, fe)
			}
		case running != "" && st.begun:
			// A reconciliation this step began (a reset's debt) and has not
			// taken a turn of checks every claim after this read: it pays
			// the mark, which is not started again (found by the slow
			// lives, Outlook 458: each restarted the other's every poll,
			// and none ever ended). One that took its turn before this
			// read may have checked the folder's copies while they were
			// there: another starts (R17.1).
			fe.c.Role, fe.c.GoneIn, fe.c.OwedAt = roleGone, running, st.e.now()
			if err := st.writeFold(fe); err != nil {
				return err
			}
		default:
			fe.c.Role, fe.c.GoneIn, fe.c.OwedAt = roleGone, nonce, st.e.now()
			if err := st.writeFold(fe); err != nil {
				return err
			}
			started = true
		}
	}
	if !started && len(unpaid) > 0 && running != "" && st.begun {
		// Begun by this step, no claim checked yet: it pays them.
		return st.nameDebts(unpaid, running, began)
	}
	if started || len(unpaid) > 0 {
		// A folder gone restarts nothing: no folder's live is cleared (G9).
		now := st.e.now()
		st.mu.Lock()
		st.beginReconcile(now, nil, false)
		st.sync.Reconcile.Nonce = nonce
		st.mu.Unlock()
		if err := st.writeSync(); err != nil {
			return err
		}
		return st.nameDebts(unpaid, nonce, now)
	}
	return nil
}

// owedResets pays the reconciliation a Graph folder's reset owes when a cut
// lost the write that started it (G4): a fold# naming a reset whose
// reconciliation is not the one running, and not done, starts it again;
// before one completes, the debts it pays are cleared (payDebts).
// It reads every folder's fold#, once a poll, not once a step: at a slow
// store a step's time would go to these reads and none to the provider
// (the fifth review of #310, S3); a debt found a poll later is paid a poll
// later, and nothing waits on it.
func (st *step) owedResets() error {
	if st.ps.debtsRead {
		return nil
	}
	st.ps.debtsRead = true
	running, began := st.running()
	var owed []string
	var debts []*foldEntry
	for _, f := range st.cursored() {
		fe, err := st.readFold(f.Folder)
		if err != nil {
			return err
		}
		if fe.c != nil && !fe.c.PassedOver.IsZero() {
			// Additions passed over for place: judged against the step's
			// listing (passedOverRounds).
			if st.ps.passedOver == nil {
				st.ps.passedOver = map[string]time.Time{}
			}
			st.ps.passedOver[f.Folder] = fe.c.PassedOver
		}
		if fe.c == nil || fe.c.ResetIn == "" {
			continue
		}
		debts = append(debts, fe)
		if !st.pays(running, began, fe.c.ResetIn, fe.c.OwedAt) {
			owed = append(owed, f.Folder)
		}
	}
	if len(owed) == 0 {
		return nil
	}
	// Started again from its beginning, once, by one write: it pays every
	// debt older than itself by its time alone, and only one as recent as
	// ClockSkew is named to it. Every debt was named first, one write each:
	// in a mailbox of two hundred folders at a slow store the step ended
	// before the write that starts it, and every poll named them all again
	// (the sixteenth review of #310, R16.1).
	nonce, now := random(16), st.e.now()
	st.mu.Lock()
	st.beginReconcile(now, owed, false)
	st.sync.Reconcile.Nonce = nonce
	st.mu.Unlock()
	st.e.count("reset_owed")
	if err := st.writeSync(); err != nil {
		return err
	}
	return st.nameDebts(debts, nonce, now)
}

// nameDebts writes the reconciliation nonce, begun at began after these
// debts and marks were read, in each one its time does not show it pays.
// The time of a debt does not move, or a restart later would never cover
// it; only one of unknown time takes this one's. What the step has no time
// for is older than ClockSkew at a later poll, which starts another once.
func (st *step) nameDebts(debts []*foldEntry, nonce string, began time.Time) error {
	for _, fe := range debts {
		if st.covers(nonce, began, fe.c.OwedAt) {
			continue
		}
		if !st.callsFit(0) { // a store write alone, no provider's call
			st.cut.Store(true)
			return nil
		}
		if fe.c.ResetIn != "" {
			fe.c.ResetIn = nonce
		}
		if fe.c.Role == roleGone {
			fe.c.GoneIn = nonce
		}
		if fe.c.OwedAt.IsZero() || fe.c.OwedAt.After(began.Add(mailboxes.ClockSkew)) {
			fe.c.OwedAt = began
		}
		if err := st.writeFold(fe); err != nil {
			return err
		}
	}
	return nil
}

// pays says the reconciliation running pays the debt or the mark that
// names name, written at owed: it is the one named, or began after it.
func (st *step) pays(running string, began time.Time, name string, owed time.Time) bool {
	return running != "" && name == running || st.covers(running, began, owed)
}

// running is the reconciliation running and when it began.
func (st *step) running() (string, time.Time) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.sync.Reconcile == nil {
		return "", time.Time{}
	}
	return st.sync.Reconcile.Nonce, st.sync.Reconcile.StartedAt
}

// covers says the running reconciliation began after a debt written at
// owed, by more than ClockSkew: a debt of unknown time is not covered.
func (st *step) covers(running string, began, owed time.Time) bool {
	return running != "" && !owed.IsZero() && began.After(owed.Add(mailboxes.ClockSkew))
}

// payDebts drops the folders gone and clears the resets' debts that a
// reconciliation which passed its last claim pays (G4), before the write
// that ends it: each is a write of its own, so what a step has no time for
// is the next step's, and the reconciliation ends once none is left
// (R16.1). It says whether none is.
func (st *step) payDebts(nonce string, began time.Time) (bool, error) {
	if st.list == nil {
		// The folders it retires are judged on this step's listing.
		if err := st.listFolders(); err != nil {
			return false, err
		}
	}
	if done, err := st.dropGoneFolders(nonce, began); err != nil || !done {
		return false, err
	}
	for _, f := range st.cursored() {
		fe, err := st.readFold(f.Folder)
		if err != nil {
			return false, err
		}
		if fe.c == nil || fe.c.ResetIn == "" || !st.pays(nonce, began, fe.c.ResetIn, fe.c.OwedAt) {
			continue
		}
		if !st.callsFit(0) { // a store write alone, no provider's call
			st.cut.Store(true)
			return false, nil
		}
		fe.c.ResetIn = ""
		if err := st.writeFold(fe); err != nil {
			return false, err
		}
		st.progress()
	}
	return true, nil
}

// folderThere reads a Graph folder directly when the step's listing came
// from a walk that spans steps (G1): false only on its own absence. A
// listing read whole in this step is one snapshot, and its word stands.
func (st *step) folderThere(id string) (bool, error) {
	fw, ok := st.src.(providers.FolderWalker)
	if !ok {
		return false, nil
	}
	_, err := fw.Parent(st.ctx, id)
	switch {
	case errors.Is(err, providers.ErrNotFound):
		return false, nil
	case err != nil:
		return false, err
	}
	return true, nil
}

// dropGoneFolders deletes, once a reconciliation passed its last claim, the
// fold# of each folder whose mark it pays and still not listed, then its
// entry. It says whether none is left.
func (st *step) dropGoneFolders(nonce string, began time.Time) (bool, error) {
	if st.list == nil || !st.list.Complete {
		return true, nil
	}
	listed := map[string]bool{}
	for _, f := range st.list.Folders {
		listed[st.folderHMAC(f.ID)] = true
	}
	for _, f := range st.cursored() {
		if listed[f.Folder] {
			continue
		}
		fe, err := st.readFold(f.Folder)
		if err != nil {
			return false, err
		}
		if fe.c == nil || fe.c.Role != roleGone || !st.pays(nonce, began, fe.c.GoneIn, fe.c.OwedAt) {
			continue
		}
		if !st.mayStart() {
			return false, nil
		}
		if there, err := st.folderThere(fe.c.FolderID); err != nil {
			return false, err
		} else if there {
			// Back, or moved while a walk ran: its position stays (G1).
			fe.c.Role, fe.c.GoneIn = "", ""
			fe.dirty = true
			continue
		}
		if err := st.deleteFold(fe); err != nil {
			if errors.Is(err, store.ErrConflict) {
				continue
			}
			return false, err
		}
		st.progress()
		delete(st.ps.foldKeys, f.Folder)
		st.removeFolder(f.Folder)
	}
	return true, nil
}

// graphRoundsDone says every included folder with a cursor has a completed
// round (the backfill, a reset's or a folder's new one).
func (st *step) graphRoundsDone() (bool, error) {
	for _, f := range st.cursored() {
		if !f.Included {
			continue
		}
		fe, err := st.readFold(f.Folder)
		if err != nil {
			return false, err
		}
		if fe.c != nil && fe.c.Role != roleGone && (fe.c.Delta == "" || fe.c.Backfill != "" || fe.c.Round) {
			return false, nil
		}
	}
	return true, nil
}

// keptFirst takes first, before discovery's share and the other folders'
// deltas, the folder whose pending unit is the oldest: at the pace of a slow
// Graph, its import has the step's whole time (H7), and its next turn in a
// wide mailbox would come after what was kept for it is forgotten (R15.3).
func (st *step) keptFirst() (done, effected bool, err error) {
	if h := st.ps.first; h != "" {
		st.ps.first = ""
		for _, f := range st.cursored() {
			if f.Folder == h {
				return st.graphFolder(f)
			}
		}
	}
	if st.ps.keptFirst {
		return true, false, nil
	}
	st.ps.keptFirst = true
	var oldest *FolderState
	var since time.Time
	for _, f := range st.cursored() {
		fe, err := st.readFold(f.Folder)
		if err != nil {
			return false, false, err
		}
		if fe.c == nil || fe.c.Role == roleGone {
			continue
		}
		for _, u := range []*UnitStart{fe.c.Unit, fe.c.LiveUnit} {
			if u != nil && (oldest == nil || u.StartedAt.Before(since)) {
				oldest, since = &f, u.StartedAt
			}
		}
	}
	if oldest == nil {
		return true, false, nil
	}
	return st.graphFolder(*oldest)
}

// graphRotation reads the folders with a cursor in turn from
// sync.next_folder: each one's page, its unit worked on; it stops at the
// first unit with effects. The rotation moves on after every page, so no
// folder's long round holds the others' deltas (F10's sibling); a folder
// is settled for this poll once a visit leaves it nothing to do.
func (st *step) graphRotation() (more, effected bool, err error) {
	if st.ps.settled == nil {
		st.ps.settled = map[string]bool{}
	}
	st.mu.Lock()
	n := len(st.sync.Folders)
	st.mu.Unlock()
	for i := 0; i < n && st.settledCount() < n; i++ {
		st.reserveWrites()
		if !st.mayStart() {
			return false, false, nil
		}
		st.mu.Lock()
		at := st.sync.NextFolder % max(n, 1)
		f := st.sync.Folders[at]
		st.mu.Unlock()
		st.advance(at)
		if !f.Cursor || st.ps.settled[f.Folder] {
			st.ps.settled[f.Folder] = true
			continue
		}
		done, eff, err := st.graphFolder(f)
		if err != nil {
			return false, false, err
		}
		if done || !eff {
			st.ps.settled[f.Folder] = true
		}
		if eff {
			return true, true, nil
		}
	}
	return false, false, nil
}

func (st *step) advance(at int) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if n := len(st.sync.Folders); n > 0 {
		st.sync.NextFolder = (at + 1) % n
		st.dirty = true
	}
}

// graphFolder reads one page of a folder: a round's (Enumerate, from its
// backfill link or the start) or its delta's (Live, from its delta link).
func (st *step) graphFolder(f FolderState) (done, effected bool, err error) {
	fe, err := st.readFold(f.Folder)
	if err != nil {
		return false, false, err
	}
	if fe.c == nil || fe.c.Role == roleGone {
		return true, false, nil
	}
	if fe.c.Round && fe.c.Delta != "" && !st.ps.liveRead[f.Folder] {
		// An add-only round over a live position kept: a page of the live
		// delta first, once a poll, then the round's share, so new mail
		// does not wait behind a long round (the ninth review, X4). U11's
		// order holds: a removal the old delta brings is decided as any
		// (a round's import of that message ends gone on its body's
		// not-found), one message in both is one claim, and a reset of
		// either clears both (graphReset).
		if st.ps.liveRead == nil {
			st.ps.liveRead = map[string]bool{}
		}
		st.ps.liveRead[f.Folder] = true
		done, effected, err := st.graphPage(fe, f, true)
		if err != nil || effected || !done {
			return false, effected, err
		}
	}
	return st.graphPage(fe, f, false)
}

// graphPage reads one page of a folder and works on its units: the round's
// (or the first) when there is one, else the live delta's; live reads the
// live delta during an add-only round, moving only its position.
func (st *step) graphPage(fe *foldEntry, f FolderState, live bool) (done, effected bool, err error) {
	round := !live && (fe.c.Delta == "" || fe.c.Backfill != "" || fe.c.Round)
	scope := providers.Scope{Kind: contracts.MailboxOutlook, Folder: fe.c.FolderID}
	var page providers.Page
	link := fe.c.Delta
	if round {
		link = fe.c.Backfill
	}
	// A page this enclave read from the same position, whose unit is still
	// pending, is not read again for KeepFor: its unit replays from it
	// (H7). Every claim and every effect's evidence is read in the step.
	pk := st.id() + "\x00" + f.Folder
	if live {
		pk += "\x00live"
	}
	kp, kept := st.e.keptPageOf(pk)
	kept = kept && kp.round == round && kp.link == link
	pageAt := kp.at
	if kept {
		page = kp.page
		st.e.count("page_kept")
	} else if round {
		st.budget.importMode(true)
		page, err = st.src.Enumerate(st.ctx, providers.EnumerateRequest{Scope: scope, From: providers.Position{Link: fe.c.Backfill}})
		st.budget.importMode(false)
	} else {
		page, err = st.src.Live(st.ctx, providers.LiveRequest{Scope: scope, From: providers.Position{Link: fe.c.Delta}, Limit: providers.GraphPageSize})
	}
	if !kept {
		pageAt = st.e.now()
	}
	if err == nil && !kept {
		n := 0
		for _, u := range page.Units {
			n += len(u.Changes)
		}
		if n > 0 && n <= keptPageChanges {
			st.e.keepPage(pk, keptPage{round: round, link: link, page: page, at: st.e.now()})
		} else {
			st.e.dropPage(pk)
		}
	}
	// A round read again from its first page over a unit an earlier
	// attempt began (but this very kept page's own), or found unfinished
	// while sync says its folder's round ended (an older checkpoint): what
	// came between is not in this snapshot, and a reconciliation is owed
	// from the round's end, never inferred from the pages' content (D1,
	// R8). Written with the unit's start, before any effect of this
	// attempt. A reconciliation starts no round, so it cannot loop.
	again := round && !fe.c.Round && link == "" && fe.c.Unit != nil && (!kept || kp.unit != fe.c.Unit.Nonce)
	behind := round && !fe.c.Round && f.Live
	if err == nil && (again || behind) && !fe.c.RoundOwed {
		fe.c.RoundOwed = true
		fe.dirty = true
		st.e.count("round_restarted")
	}
	switch {
	case errors.Is(err, providers.ErrReset), errors.Is(err, providers.ErrPageTooLarge), errors.Is(err, providers.ErrContinuationRefused):
		// The provider lost the position, a page no smaller request reads,
		// or a continuation that does not bind: that folder resyncs.
		return false, true, st.graphReset(fe, f)
	case errors.Is(err, providers.ErrNotFound):
		return true, false, nil
	case err != nil:
		return false, false, err
	}
	// The unit's slot: the round's (or the folder's) own, or, for the live
	// delta read during an add-only round, the live one (R10.4).
	slot := &fe.c.Unit
	if live {
		slot = &fe.c.LiveUnit
	}
	// A unit begun from an earlier reading of this page and resumed now
	// moves the cursor where that reading said (U10).
	var resumedFrom *UnitStart
	if s := *slot; s != nil && s.After != "" {
		for _, u := range page.Units {
			if s.ID == st.unitID("graph\x00"+fe.c.FolderID, u) && s.Digest == st.unitDigest(u) {
				resumedFrom = s
			}
		}
	}
	for _, u := range page.Units {
		res, err := st.graphUnit(fe, f, u, round, pageAt, page, slot)
		if err != nil {
			return false, false, err
		}
		if !res.done && *slot != nil {
			st.e.notePageUnit(pk, (*slot).Nonce)
		}
		if !res.done && st.cut.Load() {
			// A unit the step's time cut, or an import it deferred: the
			// poll's next step begins with it, the step's whole time its
			// own (H7; the fifth review of #310, the slow lives).
			st.ps.first = f.Folder
			return false, true, nil
		}
		if !res.done && res.waiting {
			// Another worker's younger claim: this folder waits for a
			// later poll. A delta page is not kept for it: kept while the
			// unit waits, it stood for the folder's live read for an hour,
			// and new mail behind it waited that long (found by the
			// simulation, Outlook 6284); read again from its link, it
			// brings what came since. A round's page stays kept: read
			// again from its first page, a round owes a reconciliation.
			if !round {
				st.e.dropPage(pk)
			}
			return true, false, nil
		}
		if !res.done {
			return false, true, nil
		}
		effected = effected || res.effects
	}
	// Used up: the page is not kept past its last unit (R9).
	st.e.dropPage(pk)
	*slot = nil
	fe.dirty = true
	if resumedFrom != nil {
		page.Done = resumedFrom.AfterDone
		page.Next.Link, page.Head.Link = resumedFrom.After, resumedFrom.After
	}
	if live {
		// The live position moves; the round's stays where it is.
		fe.c.Delta = page.Next.Link
		if page.Done {
			fe.c.Delta = page.Head.Link
		}
		return true, effected, nil
	}
	if page.Done && fe.c.Round {
		// An add-only round's end: its snapshot's own delta link is
		// thrown away, the live position kept goes on (U11).
		// A live unit pending is taken up by the folder's live reads from
		// here, as the folder's own unit.
		fe.c.Round, fe.c.Backfill, fe.c.LiveUnit = false, "", nil
		st.mu.Lock()
		if i, ok := st.folderOf(f.Folder); ok && st.sync.Folders[i].Included {
			st.sync.Folders[i].Live = true
			st.dirty = true
		}
		st.mu.Unlock()
		return true, effected, nil
	}
	if page.Done {
		fe.c.Delta, fe.c.Backfill = page.Head.Link, ""
		if round && fe.c.RoundOwed {
			// A round started again owes a reconciliation from its end, a
			// debt as a reset's, paid by owedResets (D1).
			fe.c.RoundOwed = false
			fe.c.ResetIn, fe.c.OwedAt = random(16), st.e.now()
		}
		if round {
			// Its first completed round: live from the end write that
			// follows this fold# write (K2, O1).
			st.mu.Lock()
			if i, ok := st.folderOf(f.Folder); ok && st.sync.Folders[i].Included {
				st.sync.Folders[i].Live = true
				st.dirty = true
			}
			st.mu.Unlock()
		}
		return true, effected, nil
	}
	if round {
		fe.c.Backfill = page.Next.Link
	} else {
		fe.c.Delta = page.Next.Link
	}
	return false, true, nil
}

// graphReset starts a folder's resync: its new round written to its fold#
// first, then the sync write that clears its live and starts the
// reconciliation of every Graph claim of the mailbox (ADR 0042, "Resets",
// 1; L1).
func (st *step) graphReset(fe *foldEntry, f FolderState) error {
	// The reconciliation the reset owes is named in the very write that
	// blanks the folder's position (G4): a cut before the sync write that
	// starts it leaves a fold# whose debt a later step pays (owedResets).
	nonce := random(16)
	fe.c.Delta, fe.c.Backfill, fe.c.Unit, fe.c.LiveUnit, fe.c.ResetIn, fe.c.OwedAt, fe.c.Round = "", "", nil, nil, nonce, st.e.now(), false
	if err := st.writeFold(fe); err != nil {
		return err
	}
	st.mu.Lock()
	st.beginReconcile(st.e.now(), []string{f.Folder}, false)
	st.sync.Reconcile.Nonce = nonce
	if st.sync.Resync == nil {
		st.sync.Resync = &Resync{StartedAt: st.e.now()}
	}
	st.mu.Unlock()
	st.ps.outcome = providers.OutcomeReset
	return st.writeSync()
}

// graphUnit works on one Graph page. A round's addition not held is
// imported under the admission rule; a delta's change of a message not
// held is a live addition (its parent read before its body); a removal of
// a message held is a candidate. A folder not included reads its delta
// for removals only.
func (st *step) graphUnit(fe *foldEntry, f FolderState, u providers.Unit, round bool, pageAt time.Time, page providers.Page, slot **UnitStart) (unitResult, error) {
	if !f.Included && hasAdditions(u) {
		// The folder is excluded as discovery last saw it, which may be
		// older than this page: before additions are passed over, its
		// place is read with links read after the unit began, and one
		// included now has them decided as an included folder's (R2's
		// rule; found by the simulation: a folder moved back from Deleted
		// Items lost a message its delta served). The unit began when its
		// page was read, or at its stored start; a place its step's time
		// did not settle has the unit wait, its start written so the
		// links read count for the next step (the fifth review, S2).
		if st.list == nil {
			if err := st.listFolders(); err != nil {
				return unitResult{}, err
			}
		}
		scope := "graph\x00" + fe.c.FolderID
		since, begun := pageAt, false
		if s := *slot; s != nil && s.ID == st.unitID(scope, u) && s.Digest == st.unitDigest(u) && s.After != "" {
			since, begun = s.StartedAt, true
		}
		c, settled, err := st.placeOf(nil, fe.c.FolderID, since)
		if err != nil {
			return unitResult{}, err
		}
		if !settled {
			if !begun {
				after, afterDone := page.Next.Link, false
				if page.Done {
					after, afterDone = page.Head.Link, true
				}
				*slot = &UnitStart{ID: st.unitID(scope, u), Digest: st.unitDigest(u), Nonce: random(16), StartedAt: since, After: after, AfterDone: afterDone}
				if err := st.writeFold(fe); err != nil {
					return unitResult{}, err
				}
			}
			return unitResult{}, nil
		}
		f.Included = c == providers.ClassIncluded
		if !f.Included {
			// Its additions are passed over on this read: the fold# that
			// moves past them says so (D40, found by the simulation on
			// fresh seeds, Outlook 19190: a step's end write lost after
			// its fold# moved, the folder moved back under the inbox, and
			// the message it had received meanwhile was never copied).
			st.passOver(fe)
		}
	}
	var made []*work
	defer func() {
		// An addition refused for this folder's own place (the message's
		// parent is this folder, excluded itself or through an ancestor,
		// read in the step), whatever discovery said (the sixth review,
		// U2: a folder moved out at its delta read and back before the
		// next listing lost the message; a refusal decided on links read
		// after the unit's start is one too). A message whose parent is
		// another folder marks nothing: this folder's next delta, or that
		// folder's own, serves it (U2 corrected: someone filing new mail
		// as it arrives made the inbox a round and a reconciliation every
		// hour).
		for _, w := range made {
			if w.placeRefused && w.parent == fe.c.FolderID {
				st.passOver(fe)
				return
			}
		}
	}()
	after, afterDone := page.Next.Link, false
	if page.Done {
		after, afterDone = page.Head.Link, true
	}
	return st.runUnit(unitRun{
		scope: "graph\x00" + fe.c.FolderID, u: u, start: *slot, after: after, afterDone: afterDone,
		placeMarked: !fe.c.PassedOver.IsZero(),
		write: func(s *UnitStart) error {
			*slot = s
			return st.writeFold(fe)
		},
		items: func(ch providers.Change, c *mailboxes.ProviderClaim, resumed bool) *work {
			held := claimHeld(c)
			if ch.Kind == providers.ChangeRemoved {
				if held {
					return &work{o: ch.Occurrence, op: opCheck}
				}
				return nil
			}
			if !f.Included {
				// Passed over, unless a claim of it is left unfinished: an
				// import or a check its worker left, which this unit is
				// the one event to name again, is decided now on its own
				// reads, a refusal keeping a published copy, never a
				// removal without evidence (the sixth review, U6).
				if c == nil || c.Deleted {
					return nil
				}
				switch c.State {
				case mailboxes.ClaimImporting:
					// Judged as a listed import, by its date, unless its claim
					// was told live: passed over, it was never told live here
					// (the eighth review's 49293: taken as live, one dated
					// outside the window was stored).
					return &work{o: ch.Occurrence, op: opImport, adm: importAdmission(admitInfo{listed: true}, ch, c), size: ch.Size, settleOnly: true, from: fe.c.FolderID}
				case mailboxes.ClaimChecking:
					return &work{o: ch.Occurrence, op: opCheck, settleOnly: true}
				}
				return nil
			}
			if c != nil && c.State == mailboxes.ClaimStored {
				return nil
			}
			if round {
				if !held && !toldLive(c) && !st.preAdmit(ch.Date, false) {
					return nil
				}
				// A claim that remembers a live origin keeps it, whatever the
				// date, when the round takes it over again (R10.3, a).
				w := &work{o: ch.Occurrence, op: opImport, adm: importAdmission(admitInfo{listed: true}, ch, c), size: ch.Size, listedParent: listedParent(ch, fe), prior: c, from: fe.c.FolderID}
				made = append(made, w)
				return w
			}
			// A delta item after the first round is added or only changed,
			// Graph does not say which (a read flag comes back too). One no
			// claim holds and none was told live is judged by its date with
			// the admission rule's lower bounds, before any claim or read;
			// a date missing or ahead proves nothing old: today. An import
			// already claimed is finished as today. Live only when dated at
			// or after connecting (or missing, or ahead); else history, so
			// no webhook is told (the eighth round's 49293: a touched
			// three-year-old message was copied as live).
			if !held && !toldLive(c) && (c == nil || c.State != mailboxes.ClaimImporting) && st.graphOld(ch.Date) {
				return nil
			}
			live := ch.Date.IsZero() || !ch.Date.Before(st.box.ConnectedAt) || toldLive(c)
			w := &work{o: ch.Occurrence, op: opImport, adm: importAdmission(admitInfo{live: live, graphLive: true}, ch, c), size: ch.Size, listedParent: listedParent(ch, fe), prior: c, from: fe.c.FolderID}
			made = append(made, w)
			return w
		},
		batch: func(ws []*work) error {
			_, err := st.graphTurns(ws)
			return err
		},
	})
}

// graphPlaced places an import's listed parent before its claim is
// written (the ninth review, X9; Outlook 53661: an import past
// MaxFolderDepth claimed before its place was read, the step ended halfway
// down the chain every poll, the other enclave refused it as gone, and
// this one claimed it again). The first judgement takes the links this
// enclave read within KeepFor, reading only those missing, so a chain read
// in parts goes on where the last poll stopped; a place not settled puts
// the import off with no claim (a wait by design). Kept links only let an
// import go on: a place they judge excluded is read again in this step,
// and only then is a claim already excluded or gone left as it is (no
// takeover); an unknown place goes on to the import's own judgement.
func (st *step) graphPlaced(w *work) (bool, error) {
	if _, walks := st.src.(providers.FolderWalker); w.listedParent == "" || !walks {
		// A source whose folders are listed whole places a parent by its
		// listing alone, as the import's own reads do; nothing to read
		// first (and the listing is not read again for each item: it is
		// not kept as places, and a step of 2,400 items read it 2,400
		// times, unbounded in memory, found by T187).
		return true, nil
	}
	st.mu.Lock()
	listed := st.places != nil
	st.mu.Unlock()
	if !listed {
		// The step's listing, which the ancestry walks from: read once a
		// step; every parent is placed again after the claim writes.
		if err := st.listFolders(); errors.Is(err, errDiscovering) {
			w.waited = true
			return false, nil
		} else if err != nil {
			return false, err
		}
	}
	class, settled, err := st.placeOf(w, w.listedParent, time.Time{})
	if err == nil && settled && class == providers.ClassExcluded {
		class, settled, err = st.readPlace(w, w.listedParent, st.sinceOf(w))
	}
	switch {
	case err != nil:
		return false, err
	case !settled:
		// Its links being read is a wait by design; a step whose time ran
		// out before it could read them put the import off (X2).
		w.waited = !st.cut.Load()
		return false, nil
	case class == providers.ClassExcluded && w.prior != nil && !w.prior.Deleted &&
		(w.prior.State == mailboxes.ClaimExcluded || w.prior.State == mailboxes.ClaimGone):
		// Refused for its place as any other: the folder's own place leaves
		// its mark on the fold# that moves past it (the tenth review, R10.1:
		// a folder under junk at the delta read and back before discovery
		// looked, the delta moved past the message with no passed_over).
		w.terminal, w.placeRefused, w.parent = true, true, w.listedParent
		return false, nil
	}
	return true, nil
}

// listedParent is a Graph item's parent as listed: its own, else the
// folder whose page listed it.
func listedParent(ch providers.Change, fe *foldEntry) string {
	if ch.Parent != "" {
		return ch.Parent
	}
	return fe.c.FolderID
}

// hasAdditions says a unit lists a message added or changed.
func hasAdditions(u providers.Unit) bool {
	for _, ch := range u.Changes {
		if ch.Kind != providers.ChangeRemoved {
			return true
		}
	}
	return false
}

// graphTurns does a step's Graph effects: up to graphLiveBatch of live's
// and, while the hourly pass over copies kept away is due, up to
// graphPassBatch of the pass's, each claim written first, then the
// listing read after them, then their reads, the pass and live work
// alternating request by request, the pass first, a turn one side cannot
// use going to the other (K4, N2). It answers whether any effect ran.
func (st *step) graphTurns(live []*work) (bool, error) {
	perItem := 3
	if len(live) > 0 && live[0].adm.listed {
		perItem = 2
	}
	liveMost, passMost := st.graphShares(perItem, st.awayDue())
	if len(live) > liveMost {
		live = live[:liveMost]
	}
	away, err := st.awayBatch(passMost)
	if err != nil {
		return false, err
	}
	var openedLive, openedAway []*work
	for _, w := range live {
		if !st.mayStart() {
			break
		}
		if w.op == opImport {
			if ok, err := st.graphPlaced(w); err != nil {
				return false, err
			} else if !ok {
				continue
			}
		}
		if w.op == opImport && w.c == nil && !st.callsFit(2) {
			// An import's claim is written only when its body and the
			// parent after it fit: written and cut, it is a fresh claim
			// that every attempt waits on until stale. The next step
			// begins with this folder (the fifth review of #310, the slow
			// lives).
			st.cut.Store(true)
			break
		}
		if err := st.open(w); errors.Is(err, errWait) {
			w.waited = true
		} else if err != nil {
			return false, err
		}
		if w.opened && !w.terminal {
			openedLive = append(openedLive, w)
		}
	}
	for _, a := range away {
		if !st.mayStart() {
			break
		}
		if err := st.openAway(a); err != nil && !errors.Is(err, errWait) {
			return false, err
		}
		if a.w != nil && a.w.opened && !a.w.terminal {
			openedAway = append(openedAway, a.w)
		}
	}
	if len(openedLive)+len(openedAway) > 0 || st.list == nil {
		// The ancestry of this step, read after every claim write.
		if err := st.listFolders(); err != nil {
			return false, err
		}
	}
	t := newTurns(len(openedAway) > 0, len(openedLive) > 0)
	var wg sync.WaitGroup
	errs := make([]error, 2)
	side := func(n int, ws []*work) {
		defer wg.Done()
		defer t.leave(n)
		defer st.e.recovered(&errs[n])
		for _, w := range ws {
			w.src = &turnSource{Source: st.src, t: t, side: n}
			err := st.finish(w)
			if errors.Is(err, errWait) {
				w.waited = true
				continue
			}
			if err != nil {
				errs[n] = err
				return
			}
		}
	}
	wg.Add(2)
	go side(sidePass, openedAway)
	go side(sideLive, openedLive)
	wg.Wait()
	st.passAdvance(away)
	for _, err := range errs {
		if err != nil {
			return true, err
		}
	}
	return len(openedLive)+len(openedAway) > 0 || len(away) > 0, nil
}

// awayItem is one entry of the pass, its claim found by its key.
type awayItem struct {
	key string
	w   *work
	// done: the entry needs nothing more of this pass.
	done bool
}

// awayBatch is the next entries of the hourly pass, from sync.away.after,
// when it is due (sync.away.started_at an hour ago or more, or a pass
// unfinished).
func (st *step) awayBatch(most int) ([]*awayItem, error) {
	now := st.e.now()
	due := st.awayDue()
	st.mu.Lock()
	a := st.sync.Away
	var after string
	if a != nil && a.After != awayDone {
		after = a.After
	}
	st.mu.Unlock()
	if !due {
		return nil, nil
	}
	if err := st.alive(); err != nil {
		return nil, err
	}
	page, err := st.e.cfg.Entries.ListEntries(st.ctx, st.partition(), mailboxes.KeyAway, after, most)
	if err != nil {
		return nil, err
	}
	st.mu.Lock()
	if a == nil || a.After == awayDone {
		st.sync.Away = &AwayPass{StartedAt: now}
		st.dirty = true
	}
	if len(page) == 0 {
		st.sync.Away.After = awayDone
		st.dirty = true
	}
	st.mu.Unlock()
	var out []*awayItem
	for _, ent := range page {
		out = append(out, &awayItem{key: ent.Key})
	}
	return out, nil
}

// awayDue says the hourly pass is due: its last began AwayEvery ago or
// more, or it has not passed its last entry.
func (st *step) awayDue() bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	a := st.sync.Away
	return a == nil || a.After != awayDone || st.e.now().Sub(a.StartedAt) >= AwayEvery
}

// openAway finds an away# entry's claim and writes its checking (both
// slots carried, K5). An entry whose claim holds nothing for its copy is
// deleted as read; one whose claim waits is left for the next pass.
func (st *step) openAway(a *awayItem) error {
	claimKey := inbox.KeySeen + strings.TrimPrefix(a.key, mailboxes.KeyAway)
	c, err := st.claimByKey(claimKey)
	if err != nil {
		return err
	}
	if c == nil {
		// The claim expired: the entry expires with it.
		a.done = true
		return nil
	}
	a.w = &work{o: c.Occurrence, op: opAway, pass: passAway}
	if err := st.finishPersons(c); err != nil {
		return errWait
	}
	if !claimHeld(c) {
		ent, v, err := st.readAway(a.key)
		if err != nil {
			return err
		}
		// Only an entry naming the very copy whose claim ended (or one
		// that does not open) is cleaned: one naming another copy may be
		// a restore's, written before its claim goes back stored (F7);
		// such an entry expires with its claim.
		if ent != nil && (v == nil || v.Message == c.Message) {
			if err := st.deleteAway(ent); err != nil {
				return err
			}
		}
		a.done, a.w.terminal = true, true
		return nil
	}
	if c.State == mailboxes.ClaimStored && !st.awayCheckKept(a.key) {
		// Looked at first, in the pass's turns, nothing written (awayLook).
		a.w.c, a.w.look, a.w.awayKey = c, true, a.key
		a.w.opened = true
		return nil
	}
	st.forgetAwayCheck(a.key)
	err = st.open(a.w)
	if err == nil && a.w.terminal {
		a.done = true
	}
	return err
}

// awayLook looks at a copy kept away before any write, in the pass's turns:
// the entry read, then the message's evidence. One still there whose folder
// this step reads included and live with a completed round has its watcher
// handed off, the entry deleted at the version read once the step's end
// write succeeds (L1, O1), as its check would; one still there otherwise
// needs nothing written this hour, which is what its check would conclude,
// its writes aside (the fifth review of #310: a copy whose handoff never
// fit a slow step after its checking write, or whose folders a reset left
// not live, was written checking and back stored every hour for ever).
// One proved gone, or whose entry changed, is checked by the next step as
// before, its checking write then the evidence read after it deciding: a
// look never ends a copy.
func (st *step) awayLook(w *work) error {
	ent, a, err := st.readAway(w.awayKey)
	if err != nil {
		return err
	}
	if ent == nil || a == nil || a.Message != w.c.Message {
		st.keepAwayCheck(w.awayKey)
		return errWait
	}
	w.lookedAt = st.e.now()
	ev, err := st.evidence(w, providers.Scope{Kind: st.kind, Folder: st.scopeFolder(w.o)}, w.o)
	if err != nil {
		return err
	}
	if st.gone(ev) {
		st.keepAwayCheck(w.awayKey)
		return errWait
	}
	if ev.Fact == providers.FactPresent {
		handoff, err := st.liveFolder(w, ev.Parent)
		if err != nil {
			return err
		}
		if handoff {
			st.mu.Lock()
			st.handoffs = append(st.handoffs, ent)
			st.mu.Unlock()
		}
	}
	// No fact keeps the watcher too, as its check would.
	w.terminal = true
	return nil
}

// keepAwayCheck keeps, within KeepFor, that an away# entry's look found its
// check owed, so the next step checks it with no look first.
func (st *step) keepAwayCheck(key string) {
	keepIn(st.e, &st.e.keptParents, st.id()+"\x00awaycheck\x00"+key, keptPlace{at: st.e.now()})
}

func (st *step) awayCheckKept(key string) bool {
	st.e.mu.Lock()
	defer st.e.mu.Unlock()
	kp, ok := st.e.keptParents[st.id()+"\x00awaycheck\x00"+key]
	return ok && st.e.now().Sub(kp.at) < KeepFor
}

func (st *step) forgetAwayCheck(key string) {
	st.e.mu.Lock()
	defer st.e.mu.Unlock()
	delete(st.e.keptParents, st.id()+"\x00awaycheck\x00"+key)
}

// claimByKey reads the provider claim at key: List from just before it.
func (st *step) claimByKey(key string) (*mailboxes.ProviderClaim, error) {
	before := key[:len(key)-1] + string(key[len(key)-1]-1) + "~"
	page, err := st.imp().List(st.ctx, st.box, "", before, 1)
	if err != nil {
		return nil, err
	}
	if len(page) == 0 || page[0].Key != key {
		return nil, nil
	}
	return &page[0], nil
}

// passAdvance moves the pass's position past every entry of its batch up
// to the first whose check did not end.
func (st *step) passAdvance(items []*awayItem) {
	if len(items) == 0 {
		return
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	for _, a := range items {
		if !a.done && (a.w == nil || !a.w.terminal) {
			return
		}
		st.sync.Away.After = a.key
		st.dirty = true
	}
}

// The two sides of a Graph step's requests after its fixed calls.
const (
	sidePass = 0
	sideLive = 1
)

// turns alternates the requests of the pass and of live work, the pass
// first, one request at a time; a side with nothing left leaves its turns
// to the other (K4, N2).
type turns struct {
	mu     sync.Mutex
	cond   *sync.Cond
	turn   int
	active [2]bool
	busy   bool
}

func newTurns(pass, live bool) *turns {
	t := &turns{active: [2]bool{pass, live}, turn: sidePass}
	if !pass {
		t.turn = sideLive
	}
	t.cond = sync.NewCond(&t.mu)
	return t
}

func (t *turns) take(side int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for t.busy || (t.active[1-side] && t.turn != side) {
		t.cond.Wait()
	}
	t.busy = true
}

func (t *turns) give(side int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.busy = false
	if t.active[1-side] {
		t.turn = 1 - side
	}
	t.cond.Broadcast()
}

// shared says the other side still takes turns: each request of this side
// waits for one of the other's.
func (t *turns) shared(side int) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.active[1-side]
}

func (t *turns) leave(side int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.active[side] = false
	t.turn = 1 - side
	t.cond.Broadcast()
}

// turnSource is a step's Source as one side of turns uses it: each request
// waits for that side's turn.
type turnSource struct {
	providers.Source
	t    *turns
	side int
}

func (s *turnSource) Evidence(ctx context.Context, sc providers.Scope, o []providers.Occurrence) ([]providers.Evidence, error) {
	s.t.take(s.side)
	defer s.t.give(s.side)
	return s.Source.Evidence(ctx, sc, o)
}

// Parent reads a folder's parent in this side's turn (placeOf).
func (s *turnSource) Parent(ctx context.Context, id string) (string, error) {
	fw, ok := s.Source.(providers.FolderWalker)
	if !ok {
		return "", providers.ErrInvalid
	}
	s.t.take(s.side)
	defer s.t.give(s.side)
	return fw.Parent(ctx, id)
}

func (s *turnSource) Raw(ctx context.Context, o providers.Occurrence, buf []byte) (providers.Fetched, error) {
	s.t.take(s.side)
	defer s.t.give(s.side)
	return s.Source.Raw(ctx, o, buf)
}
