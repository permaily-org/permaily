package providersync

import (
	"context"
	"errors"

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
		default:
			ws = append(ws, &work{o: c.Occurrence, op: opCheck, pass: passReconcile, nonce: nonce})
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
	if walked && st.sync.Resync == nil && st.sync.Reconcile != nil && st.sync.Reconcile.Nonce == nonce {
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
		st.reconciled, st.reconciledNonce = true, nonce
	}
	st.mu.Unlock()
	return !walked && !stopped, nil
}

// decideBatch does the checks and imports of ws: every claim written first
// (as many as the step may start), then, for Graph, the step's folder
// listing read after those writes, then each one's reads and its terminal
// write; an IMAP folder's checks share one Evidence (a UID SEARCH of their
// UIDs under the folder's UIDVALIDITY).
func (st *step) decideBatch(ws []*work) error {
	var opened []*work
	for _, w := range ws {
		if !st.mayStart() {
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

// imapChecks reads the evidence of IMAP checks one folder at a time, each
// group's UIDs in one Evidence, and commits each; imports among them are
// read one by one.
func (st *step) imapChecks(ws []*work) error {
	groups := map[string][]*work{}
	var order []string
	for _, w := range ws {
		if w.op == opImport {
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
		if err := st.alive(); err != nil {
			return err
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
			err := st.commit(w, evs[i])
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

// listFolders reads this step's folder discovery: Graph's through a walk
// that spans steps when its source can (walkFolders), else whole.
func (st *step) listFolders() error {
	if err := st.alive(); err != nil {
		return err
	}
	if fw, ok := st.src.(providers.FolderWalker); ok {
		return st.walkFolders(fw)
	}
	l, err := st.src.Folders(st.ctx)
	if err != nil {
		return err
	}
	st.mu.Lock()
	st.list = &l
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
			cur = &providers.FolderWalk{}
			st.e.mu.Lock()
			gw.cur = cur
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
		}
		if cur.Done {
			last, cur = cur, nil
			st.e.count("folders_walked")
		}
		st.e.mu.Lock()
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
	st.mu.Lock()
	st.list = &l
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
		gw.cur = &providers.FolderWalk{}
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
		gw.last, gw.cur = cur, nil
		st.e.mu.Unlock()
		st.e.count("folders_walked")
	}
	return nil
}

// placeOf places a Graph message's parent read in this step: with a walk
// that spans steps, each of its ancestors is read again now, up to an
// excluded well-known folder of this step's lookups (excluded) or the root
// (included); a folder gone, a chain past MaxFolderDepth or the root itself
// is unknown. Once a step a folder; with a whole listing, classOf.
func (st *step) placeOf(w *work, folder string) (providers.Class, error) {
	// A folder's place this enclave read in an earlier step, within
	// KeepFor: the first half of the ancestry, which the parent read
	// after the body completes (H7). Only a place that admits is kept, so
	// a kept place never refuses: an exclusion, and a removal, is always
	// read in the step that writes it (the fourth review of #310, R2).
	st.e.mu.Lock()
	kp, kept := st.e.keptPlaces[st.id()+"\x00"+folder]
	st.e.mu.Unlock()
	if kept && kp.class == providers.ClassIncluded && st.e.now().Sub(kp.at) < KeepFor {
		return kp.class, nil
	}
	return st.readPlace(w, folder)
}

// readPlace is a folder's place read in this step: its ancestry, each
// parent read now, up to a well-known folder or the root.
func (st *step) readPlace(w *work, folder string) (providers.Class, error) {
	fw, ok := st.source(w).(interface {
		Parent(ctx context.Context, id string) (string, error)
	})
	st.mu.Lock()
	places, list := st.places, st.list
	c, known := places[folder]
	st.mu.Unlock()
	if !ok || places == nil || list == nil {
		return st.classOf(folder), nil
	}
	if known {
		return c, nil
	}
	pk := st.id() + "\x00" + folder
	root := list.Root()
	class := providers.ClassUnknown
	cur := folder
	for depth := 0; depth <= providers.MaxFolderDepth && root != ""; depth++ {
		if list.WellKnownOf(cur) != "" {
			class = providers.ClassExcluded
			break
		}
		if cur == root {
			if depth > 0 {
				class = providers.ClassIncluded
			}
			break
		}
		p, err := fw.Parent(st.ctx, cur)
		if errors.Is(err, providers.ErrNotFound) {
			break
		}
		if err != nil {
			return providers.ClassUnknown, err
		}
		cur = p
	}
	st.mu.Lock()
	st.places[folder] = class
	st.mu.Unlock()
	if class == providers.ClassIncluded {
		keepIn(st.e, &st.e.keptPlaces, pk, keptPlace{class: class, at: st.e.now()})
	}
	return class, nil
}
