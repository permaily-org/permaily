package providersync

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
)

// reconcile walks one page of the reconciliation (ADR 0042, "Resets", 3;
// G4): every provider claim of the mailbox in key order, ReconcilePage at
// a time from sync.reconcile.after, each checked by its own evidence
// through the deletion order and deleted only on it, each terminal write
// carrying the reconciliation's nonce in reconciled_in, and a claim found
// terminal with it skipped (I7, J3). It is independent of what the
// enumeration listed. It says whether there is more to walk.
func (st *step) reconcile() (bool, error) {
	st.mu.Lock()
	r := st.sync.Reconcile
	var nonce, after string
	if r != nil {
		nonce, after = r.Nonce, r.After
	}
	st.mu.Unlock()
	if r == nil || !st.mayStart() {
		return false, nil
	}
	// From here on it has checked claims: a folder this step finds gone
	// later is not paid by it (R17.1).
	st.begun = false
	page, err := st.imp().List(st.ctx, st.box, "", after, ReconcilePage)
	if err != nil {
		return false, err
	}
	var ws []*work
	owed := map[providers.Occurrence]bool{}
	for i := range page {
		c := &page[i]
		if err := st.finishPersons(c); err != nil {
			// The position stops before it until it is finished (F8).
			owed[c.Occurrence] = true
			continue
		}
		switch {
		case !claimHeld(c):
			// Nothing held: excluded, gone, or the person deleted the copy.
		case c.State == mailboxes.ClaimStored && c.Kept:
			// An old IMAP epoch's copy its reset kept (G2): checked by
			// nothing more, until its retention or the person's delete.
		case c.State == mailboxes.ClaimStored && c.ReconciledIn == nonce:
			// Checked by this reconciliation already, unchanged since.
		case st.oldEpochWaits(c):
			// An old IMAP epoch's copy whose new epoch's enumeration is not
			// done: its decision waits on that (oldEpoch), so it is not
			// opened and checked again in every step meanwhile, which at a
			// slow server's pace took the calls the enumeration needed (the
			// fifth review of #310, the slow lives). The position stops
			// before it.
			owed[c.Occurrence] = true
		default:
			ws = append(ws, &work{o: c.Occurrence, op: opCheck, pass: passReconcile, nonce: nonce, since: r.StartedAt})
		}
	}
	if err := st.decideBatch(ws); err != nil {
		return false, err
	}
	// The position moves past every claim up to the first not terminal.
	next := after
	waiting := owed
	for _, w := range ws {
		if !w.terminal && !w.unplaced {
			waiting[w.o] = true
		}
	}
	stopped := false
	for i := range page {
		if waiting[page[i].Occurrence] {
			stopped = true
			break
		}
		next = page[i].Key
	}
	st.mu.Lock()
	if st.sync.Reconcile != nil && st.sync.Reconcile.Nonce == nonce && next != after {
		st.sync.Reconcile.After = next
		st.dirty = true
	}
	walked := !stopped && len(page) < ReconcilePage
	ends := walked && st.sync.Resync == nil && st.sync.Reconcile != nil && st.sync.Reconcile.Nonce == nonce
	st.mu.Unlock()
	if ends && st.kind == contracts.MailboxOutlook {
		if paid, err := st.payDebts(nonce, r.StartedAt); err != nil || !paid {
			return true, err
		}
	}
	st.mu.Lock()
	if ends {
		// The enumeration completed and the walk passed its last claim:
		// one write clears it (Resets, 4).
		st.sync.Reconcile = nil
		if st.sync.Tally == nil {
			// A reconciliation is followed by a walk of the claims, whose
			// totals it may have moved (the counts' ruling).
			st.sync.Tally = &Tally{StartedAt: st.e.now()}
		}
		st.dirty = true
		st.e.count("reconciled")
	}
	st.mu.Unlock()
	return !walked && !stopped, nil
}

// oldEpochWaits says c is an old IMAP epoch's copy whose included folder's
// new epoch, made by a reset, has not finished its enumeration, or passed
// over additions for its place (X7).
func (st *step) oldEpochWaits(c *mailboxes.ProviderClaim) bool {
	if c.Occurrence.Kind != contracts.MailboxIMAP {
		return false
	}
	h := st.folderHMAC(c.Occurrence.Folder)
	st.mu.Lock()
	i, listed := st.folderOf(h)
	included := listed && st.sync.Folders[i].Included
	st.mu.Unlock()
	if !included {
		// No enumeration reads it: oldEpoch keeps the copy at once (D5).
		return false
	}
	fe, err := st.readFold(h)
	return err == nil && fe.c != nil && fe.c.UIDValidity != c.Occurrence.UIDValidity && fe.c.Reset && (!fe.c.BackfillDone || !fe.c.PassedOver.IsZero())
}

// decideBatch does the checks and imports of ws: every claim written first
// (as many as the step may start), then, for Graph, the step's folder
// listing read after those writes, then each one's reads and its terminal
// write; an IMAP folder's checks share one Evidence (a UID SEARCH of their
// UIDs under the folder's UIDVALIDITY).
func (st *step) decideBatch(ws []*work) error {
	if st.kind == contracts.MailboxIMAP {
		// A folder's checks at a time, their claims written just before
		// the one Evidence that decides them: written all first, a slow
		// step had no time left for any Evidence, and every claim was
		// written checking again in every step (the fifth review of #310,
		// the slow lives).
		groups := map[string][]*work{}
		var order []string
		for _, w := range ws {
			if _, ok := groups[w.o.Folder]; !ok {
				order = append(order, w.o.Folder)
			}
			groups[w.o.Folder] = append(groups[w.o.Folder], w)
		}
		for _, folder := range order {
			if !st.mayStart() {
				return nil
			}
			var opened []*work
			began := st.e.now()
			for _, w := range groups[folder] {
				if !st.openFits(began, len(opened)) {
					break
				}
				err := st.open(w)
				if errors.Is(err, errWait) {
					continue
				}
				if err != nil {
					return err
				}
				if w.opened && !w.terminal {
					opened = append(opened, w)
				}
			}
			if len(opened) == 0 {
				continue
			}
			if err := st.imapChecks(opened); err != nil {
				return err
			}
		}
		return nil
	}
	var opened []*work
	calls := 0
	for _, w := range ws {
		n := st.callsOf(w)
		if !st.callsFit(calls + n) {
			// Each claim written checking is owed its Evidence in this
			// step, a stale import whose parent is kept its body and the
			// parent after it: written beyond what fits, a slow step left
			// them checking, each taken over and written again once stale
			// (found by the slow lives, Outlook 611; the import's body
			// uncounted, it was taken over at every poll and never
			// decided, and its reconciliation never ended: Outlook 19936).
			st.cut.Store(true)
			break
		}
		err := st.open(w)
		if errors.Is(err, errWait) {
			continue
		}
		if err != nil {
			return err
		}
		if w.opened && !w.terminal {
			opened = append(opened, w)
			calls += n
		}
	}
	if len(opened) == 0 {
		return nil
	}
	if st.kind == contracts.MailboxOutlook {
		if err := st.listFolders(); err != nil {
			return err
		}
	}
	if st.kind == contracts.MailboxIMAP {
		return st.imapChecks(opened)
	}
	for _, w := range opened {
		err := st.finish(w)
		if errors.Is(err, errWait) {
			continue
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// openFits says one claim more of an IMAP folder's may be opened after n
// since began: what is left of the step holds the one Evidence and the end
// of every claim opened, taken as twice what opening one has cost
// (a read and a write to open; at most a copy looked at and a write to
// end). At 500 ms a store call a page of 100 claims took 100 s to open, a
// step had no time left for any evidence, and every poll opened the same
// ones again (the fifteenth review, R15.2). The first is always opened.
func (st *step) openFits(began time.Time, n int) bool {
	if n == 0 {
		return true
	}
	call := time.Duration(0)
	if st.budget != nil {
		call = min(st.budget.perCall(), providers.CallTimeout)
	}
	each := st.e.now().Sub(began) / time.Duration(n)
	if st.ctx.left()-st.cutoff() >= call+2*each*time.Duration(n+1) {
		return true
	}
	st.cut.Store(true)
	return false
}

// imapChecks reads the evidence of IMAP checks one folder at a time, each
// group's UIDs in one Evidence, and commits each; imports among them are
// read one by one.
func (st *step) imapChecks(ws []*work) error {
	groups := map[string][]*work{}
	var order []string
	for _, w := range ws {
		if w.op == opImport && w.c != nil && w.c.Acquired == mailboxes.AcquiredStale && !st.keptPresent(w.o) {
			// An import taken over stale: its folder's one Evidence says
			// first whether its message is still there (an old epoch's
			// occurrence never is), so a body is read only for one that
			// is, and a gone one ends on that Evidence, never on a read
			// that fails and then an Evidence that no longer fits the step
			// (found by the slow lives).
			if _, ok := groups[w.o.Folder]; !ok {
				order = append(order, w.o.Folder)
			}
			groups[w.o.Folder] = append(groups[w.o.Folder], w)
			continue
		}
		if w.op == opImport {
			if !st.callsFit(2) {
				// Its body's read (an EXAMINE and a FETCH) does not fit: it
				// waits, its claim taken over once stale (begun, it outran
				// the step every time, and the folder's checks never had
				// their evidence; found by the slow lives).
				continue
			}
			err := st.finish(w)
			if errors.Is(err, errWait) {
				continue
			}
			if err != nil {
				return err
			}
			continue
		}
		if _, ok := groups[w.o.Folder]; !ok {
			order = append(order, w.o.Folder)
		}
		groups[w.o.Folder] = append(groups[w.o.Folder], w)
	}
	for _, folder := range order {
		g := groups[folder]
		occs := make([]providers.Occurrence, len(g))
		for i, w := range g {
			occs[i] = w.o
		}
		if !st.mayStart() {
			// No call fits: these checks wait, their claims taken over
			// once stale (an Evidence begun would outrun the step, D17).
			return st.alive()
		}
		evs, err := st.src.Evidence(st.ctx, providers.Scope{Kind: st.kind, Folder: folder}, occs)
		if err != nil {
			// Cut or failed: evidence for nothing; the checks wait.
			return err
		}
		if len(evs) != len(g) {
			return providers.ErrInvalid
		}
		for i, w := range g {
			if evs[i].Occurrence != w.o {
				return providers.ErrInvalid
			}
			var err error
			switch {
			case w.op == opImport && st.gone(evs[i]):
				err = st.notFoundAtImport(w, &evs[i])
			case w.op == opImport:
				// There: its body is read now, or first by the next attempt
				// when no call is left for it (a kept value that only
				// admits).
				if evs[i].Fact == providers.FactPresent {
					st.keepPresent(w.o)
				}
				if !st.mayStart() {
					continue
				}
				err = st.finish(w)
			default:
				err = st.commit(w, evs[i])
			}
			if errors.Is(err, errWait) {
				continue
			}
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// callsOf is what deciding w costs this step: its Evidence, or, for a
// Graph import whose parent an earlier step kept, its body and the parent
// read after it (placeFirst).
func (st *step) callsOf(w *work) int {
	if _, kept := st.keptParent(w); kept {
		return 2
	}
	return 1
}

// listFolders reads this step's folder discovery: Graph's through a walk
// that spans steps when its source can (walkFolders), else whole.
func (st *step) listFolders() error {
	if err := st.alive(); err != nil {
		return err
	}
	if fw, ok := st.src.(providers.FolderWalker); ok {
		return st.walkFolders(fw)
	}
	began := st.e.now()
	l, err := st.src.Folders(st.ctx)
	if err != nil {
		return err
	}
	st.mu.Lock()
	st.list, st.listBegan = &l, began
	st.mu.Unlock()
	return nil
}

// errDiscovering is a Graph step whose mailbox has no walk of its folders
// done yet: the walk goes on in the next steps, and nothing is classified
// meanwhile (F11).
var errDiscovering = errors.New("providersync: the folders are still being discovered")

// WalkShare is how many listing requests a step gives a walk of its
// folders once one is done (the next walk, refreshing it); a mailbox with
// none done gives its walk the step until StepCutoff, WalkChunk requests at
// a time.
const (
	WalkShare = 8
	WalkChunk = 5
)

// graphWalks are an enclave's walks of one mailbox's folders: the one in
// progress and the last done.
type graphWalks struct {
	cur, last *providers.FolderWalk
	// began: when cur's first request was sent, and last's; done: a walk
	// of this mailbox ended in this enclave once (a walk again, after one
	// was forgotten, is no progress: W1).
	began, lastBegan time.Time
	done             bool
	// known: the well-known folders the last listing found, given to
	// each walk that begins so it does not look them up again (X1).
	known []providers.KnownFolder
	// at: the last step of this enclave that used them. Walks an enclave
	// has not used within KeepFor are forgotten and walked again: a walk
	// hours old taken for the listing reset folders another enclave had
	// already passed and reconciled every claim again (found by the
	// simulation, Outlook 991). A shorter gap keeps them (D30: forgetting
	// or freezing them at every change of enclave cost more than it saved).
	at time.Time
}

// walkFolders is a Graph step's discovery when it spans steps (the review
// of #310, F11): a mailbox of many folders needs more listing requests
// than one step may send. The walk in progress goes on, a share of each
// step (the whole step while none is done); this step's listing is the
// last walk done, every folder classified with this step's well-known
// lookups; the place of every parent the step uses is read again in the
// step (placeOf). The walks are the enclave's memory, bounded; one lost is
// walked again.
func (st *step) walkFolders(fw providers.FolderWalker) error {
	id := st.id()
	st.e.mu.Lock()
	gw := st.e.walks[id]
	if gw == nil {
		if len(st.e.walks) >= memoMax {
			st.e.walks, st.e.walkBytes = map[string]*graphWalks{}, 0
			st.e.counts["memo_forgotten"]++
		}
		gw = &graphWalks{}
		st.e.walks[id] = gw
	}
	if now := st.e.now(); !gw.at.IsZero() && now.Sub(gw.at) > KeepFor {
		st.e.walkBytes -= walkBytesOf(gw)
		gw.cur, gw.last, gw.known = nil, nil, nil
		st.e.counts["walk_stale"]++
	}
	gw.at = st.e.now()
	cur, last := gw.cur, gw.last
	before := walkBytesOf(gw)
	st.e.mu.Unlock()
	defer st.e.keptWalk(id, before)
	if !st.walked && last == nil {
		// No walk done yet: this one has the step (G3); a refresh walk, once
		// one is done, has only what the step's work leaves (refreshWalk).
		st.walked = true
		if cur == nil {
			// The walk is the enclave's from before its first request, so
			// a deadline, a throttle or an error keeps what it read (G3).
			st.e.mu.Lock()
			cur = &providers.FolderWalk{Known: gw.known}
			gw.cur, gw.began = cur, st.e.now()
			st.e.mu.Unlock()
		}
		for sent := 0; !cur.Done && st.mayStart() && (last == nil || sent < WalkShare); {
			// Chunks the step's time can finish at the pace its calls have
			// taken: one while that pace is not known yet.
			n := 1
			if per := st.budget.perCall(); per > 0 {
				n = max(1, min(WalkChunk, int((st.ctx.left()-StepCutoff)/per)))
			}
			if last != nil {
				n = min(n, WalkShare-sent)
			}
			before := cur.Requests
			err := fw.Walk(st.ctx, cur, n)
			sent += max(1, cur.Requests-before)
			if err != nil {
				return err
			}
			// The first walk's requests move its discovery toward its end
			// (W1).
			st.e.mu.Lock()
			first := !gw.done
			st.e.mu.Unlock()
			if first {
				st.progress()
			}
		}
		st.e.mu.Lock()
		if cur.Done {
			last, cur = cur, nil
			gw.lastBegan, gw.done = gw.began, true
			st.e.counts["folders_walked"]++
		}
		gw.cur, gw.last = cur, last
		st.e.mu.Unlock()
	}
	if last == nil {
		return errDiscovering
	}
	st.mu.Lock()
	listed := st.places != nil
	st.mu.Unlock()
	if listed {
		// Once a step: the well-known folders' ids never change (I2), and
		// every parent the step uses is placed again after its claim
		// writes (placeOf), which is what reading the listing again after
		// them gave (G6).
		return nil
	}
	if !st.mayStart() {
		return errDiscovering
	}
	l, err := fw.Listing(st.ctx, last)
	if err != nil {
		return err
	}
	var known []providers.KnownFolder
	for _, f := range l.Folders {
		if f.WellKnown != "" {
			known = append(known, providers.KnownFolder{Name: f.WellKnown, ID: f.ID, Parent: f.Parent})
		}
	}
	st.e.mu.Lock()
	began := gw.lastBegan
	gw.known = known
	st.e.mu.Unlock()
	st.mu.Lock()
	st.list, st.listBegan = &l, began
	st.places = map[string]providers.Class{}
	st.mu.Unlock()
	return nil
}

// refreshWalk gives the walk that refreshes a mailbox's folders what this
// step's work left: at most WalkShare requests, as many as its time can
// finish, at the end of the step, so a slow Graph's work comes first (G3).
func (st *step) refreshWalk() error {
	fw, ok := st.src.(providers.FolderWalker)
	if !ok || st.walked {
		return nil
	}
	st.walked = true
	st.e.mu.Lock()
	gw := st.e.walks[st.id()]
	if gw == nil || gw.last == nil {
		st.e.mu.Unlock()
		return nil
	}
	if gw.cur == nil {
		gw.cur, gw.began = &providers.FolderWalk{Known: gw.known}, st.e.now()
	}
	cur := gw.cur
	before := walkBytesOf(gw)
	st.e.mu.Unlock()
	defer st.e.keptWalk(st.id(), before)
	for sent := 0; !cur.Done && st.mayStart() && sent < WalkShare; {
		n := 1
		if per := st.budget.perCall(); per > 0 {
			n = int((st.ctx.left() - StepCutoff) / per)
		}
		n = min(n, WalkShare-sent, WalkChunk)
		if n < 1 {
			break
		}
		before := cur.Requests
		err := fw.Walk(st.ctx, cur, n)
		sent += max(1, cur.Requests-before)
		if err != nil {
			return err
		}
	}
	if cur.Done {
		st.e.mu.Lock()
		gw.last, gw.cur, gw.lastBegan, gw.done = cur, nil, gw.began, true
		st.e.mu.Unlock()
		st.e.count("folders_walked")
	}
	return nil
}

// A folder's place is its ancestry, link by link: each link a folder's
// parent as a step of this enclave read it, and when, kept for KeepFor, so
// every step that reads one moves the walk forward, at any pace (the fifth
// review of #310, S2). A link's read time says what it may decide:
//
//   - to admit, links within KeepFor (placeOf): a kept link only admits;
//   - to refuse for place, or to pass over additions (placeOf), only links
//     read at or after since, when the unit being decided began;
//   - to remove a published copy (readPlace), only links read after the
//     checking write of this step.
//
// A folder moved after its link was read is a change of the walk's
// listing, read again by discovery, and of the folder's own delta.

// placeOf places a Graph folder to admit, or refuse, what the unit that
// began at since decides; settled says the class may be acted on, false
// when the step's time ended first (its links stay for the next).
func (st *step) placeOf(w *work, folder string, since time.Time) (providers.Class, bool, error) {
	return st.ancestry(w, folder, since, false)
}

// readPlace places a Graph folder with links read at or after since only,
// in this step (the handoff of a copy's watcher, a removal).
func (st *step) readPlace(w *work, folder string, since time.Time) (providers.Class, bool, error) {
	return st.ancestry(w, folder, since, true)
}

// sinceOf is when w's unit began: its unit's start, else its claim write
// in this step, else now.
func (st *step) sinceOf(w *work) time.Time {
	switch {
	case w != nil && !w.since.IsZero():
		return w.since
	case w != nil && !w.openedAt.IsZero():
		return w.openedAt
	}
	return st.e.now()
}

// linkOf is a folder's parent read within KeepFor; "" when it was gone.
func (st *step) linkOf(folder string) (keptPlace, bool) {
	st.e.mu.Lock()
	defer st.e.mu.Unlock()
	l, ok := st.e.keptLinks[st.id()+"\x00"+folder]
	return l, ok && st.e.now().Sub(l.at) < KeepFor
}

// ancestry follows folder's links up to an excluded well-known folder of
// this step's lookups (excluded) or the root (included); a folder gone, a
// chain past MaxFolderDepth or the root itself is unknown. Links missing,
// or too old for the answer they give, are read now while a call may start.
func (st *step) ancestry(w *work, folder string, since time.Time, strict bool) (providers.Class, bool, error) {
	fw, ok := st.source(w).(interface {
		Parent(ctx context.Context, id string) (string, error)
	})
	st.mu.Lock()
	listed, list := st.places != nil, st.list
	st.mu.Unlock()
	if !ok || !listed || list == nil {
		return st.classOf(folder), true, nil
	}
	root := list.Root()
	// walk follows the links; fresh: only links read at or after since.
	walk := func(fresh bool) (class providers.Class, oldest time.Time, missing string) {
		cur := folder
		seen := map[string]bool{}
		for depth := 0; depth <= providers.MaxFolderDepth && root != ""; depth++ {
			if seen[cur] {
				// A folder its own ancestor: no place.
				return providers.ClassUnknown, oldest, ""
			}
			seen[cur] = true
			if list.WellKnownOf(cur) != "" {
				return providers.ClassExcluded, oldest, ""
			}
			if cur == root {
				if depth > 0 {
					return providers.ClassIncluded, oldest, ""
				}
				return providers.ClassUnknown, oldest, ""
			}
			l, ok := st.linkOf(cur)
			if !ok || fresh && l.at.Before(since) {
				return providers.ClassUnknown, oldest, cur
			}
			if oldest.IsZero() || l.at.Before(oldest) {
				oldest = l.at
			}
			if l.value == "" {
				return providers.ClassUnknown, oldest, ""
			}
			cur = l.value
		}
		if root != "" {
			// A chain past MaxFolderDepth: a folder no listing lists, so
			// not imported (partial_folders), as a refusal for its place
			// that keeps a published copy. Unknown, its import waited at
			// every takeover and held its unit, and the messages behind
			// it were never copied (found by the slow lives on fresh
			// seeds, Outlook 29985: one claim taken over 9,351 times).
			return providers.ClassExcluded, oldest, ""
		}
		return providers.ClassUnknown, oldest, ""
	}
	for range 2 * (providers.MaxFolderDepth + 2) {
		class, oldest, missing := walk(strict)
		if missing == "" && (class == providers.ClassIncluded || oldest.IsZero() || !oldest.Before(since)) {
			return class, true, nil
		}
		if missing == "" {
			// Kept links that do not admit, read before since: read again.
			if class, _, missing = walk(true); missing == "" {
				return class, true, nil
			}
		}
		if !st.mayStart() {
			st.e.count("place_unsettled")
			return providers.ClassUnknown, false, nil
		}
		p, err := fw.Parent(st.ctx, missing)
		if errors.Is(err, providers.ErrNotFound) {
			p, err = "", nil
		}
		if err != nil {
			return providers.ClassUnknown, false, err
		}
		st.e.mu.Lock()
		prev, known := st.e.keptLinks[st.id()+"\x00"+missing]
		st.e.mu.Unlock()
		if !known || prev.value != p {
			// A link learnt anew moves a place toward its end: a deep
			// place read a link a poll is no stalled import (W1); one read
			// again, the same, is none.
			st.progress()
		}
		keepIn(st.e, &st.e.keptLinks, st.id()+"\x00"+missing, keptPlace{value: p, at: st.e.now()})
	}
	return providers.ClassUnknown, false, nil
}

// keepPresent keeps, within KeepFor, that an IMAP occurrence a stale import
// waits on was there at its folder's Evidence, so the next attempt reads its
// body first: at a slow pace the Evidence and the body did not fit one step.
// It only admits: the body's read decides.
func (st *step) keepPresent(o providers.Occurrence) {
	keepIn(st.e, &st.e.keptParents, st.id()+"\x00present\x00"+simplePresentKey(o), keptPlace{at: st.e.now()})
}

// keptPresent says keepPresent kept o within KeepFor.
func (st *step) keptPresent(o providers.Occurrence) bool {
	st.e.mu.Lock()
	defer st.e.mu.Unlock()
	kp, ok := st.e.keptParents[st.id()+"\x00present\x00"+simplePresentKey(o)]
	return ok && st.e.now().Sub(kp.at) < KeepFor
}

// forgetPresent forgets what keepPresent kept of o.
func (st *step) forgetPresent(o providers.Occurrence) {
	st.e.mu.Lock()
	defer st.e.mu.Unlock()
	delete(st.e.keptParents, st.id()+"\x00present\x00"+simplePresentKey(o))
}

func simplePresentKey(o providers.Occurrence) string {
	return fmt.Sprintf("%s\x00%d\x00%d", o.Folder, o.UIDValidity, o.UID)
}
