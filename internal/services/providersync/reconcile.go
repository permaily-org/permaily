package providersync

import (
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
	page, err := st.e.cfg.Importer.List(st.ctx, st.box, "", after, ReconcilePage)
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
		if !w.terminal {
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
		st.dirty = true
		st.e.count("reconciled")
		st.reconciled = true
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

// listFolders reads this step's folder discovery.
func (st *step) listFolders() error {
	if err := st.alive(); err != nil {
		return err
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
