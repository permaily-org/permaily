package providersync

import (
	"errors"
	"maps"
	"slices"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/store"
)

// The folders of a Graph or IMAP mailbox in sync.folders and fold# (ADR
// 0042, "Folders", "Resets"): each folder listed is named by its HMAC,
// whether it is included, whether it has a cursor (its first fold# written
// before the sync write that set it, and no claim made from it before that
// write succeeded, I7) and, for Graph, whether its first round completed.

// discover reads the step's folder discovery once a poll (IMAP's LIST) or
// once a step (Graph's listing, which classifies its additions), and the
// mailbox's fold# keys once a poll.
func (st *step) discover(everyStep bool) error {
	if everyStep || st.ps.list == nil {
		if err := st.listFolders(); err != nil {
			return err
		}
		st.ps.list, st.ps.listBegan = st.list, st.listBegan
	} else {
		// With when it began: a step without it judged no folder's passed
		// over additions (imapVisit), and a folder whose turn always came
		// in a poll's second step never had them enumerated (found by the
		// simulation, IMAP 112418: its old epoch's copies and the
		// reconciliation waited thirty days).
		st.list, st.listBegan = st.ps.list, st.ps.listBegan
	}
	if st.ps.foldKeys == nil {
		hs, err := st.listFolds()
		if err != nil {
			return err
		}
		st.ps.foldKeys = hs
	}
	return nil
}

// folderOf finds a folder of sync.folders by its HMAC.
// settledCount is how many of the folders the sync entry still names this
// poll's rotation settled: a folder dropped in the poll, counted, ended the
// rotation before a folder still to visit (found by the simulation on fresh
// seeds, IMAP 17378: the inbox was not read in that poll, and its message
// waited; Graph's rotation the same, the sixth review's U7).
func (st *step) settledCount() int {
	st.mu.Lock()
	defer st.mu.Unlock()
	n := 0
	for _, f := range st.sync.Folders {
		if st.ps.settled[f.Folder] {
			n++
		}
	}
	return n
}

func (st *step) folderOf(h string) (int, bool) {
	for i, f := range st.sync.Folders {
		if f.Folder == h {
			return i, true
		}
	}
	return -1, false
}

// reconcileFolders brings sync.folders up to this step's discovery:
// folders new to it added (only baselined, never a loss), and those gone
// from it that never had a cursor dropped; a folder's class
// followed; a fold# without its cursor given it, or deleted when a
// complete discovery no longer lists the folder; a cursor whose fold# is
// gone is a lost checkpoint, which resets. It answers the HMACs of
// included folders without a cursor, to baseline.
func (st *step) reconcileFolders() (toBaseline []providers.Folder, lost bool, err error) {
	l := st.list
	byHMAC := map[string]providers.Folder{}
	for _, f := range l.Folders {
		byHMAC[st.folderHMAC(f.ID)] = f
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	s := st.sync
	if s.PartialFolders != !l.Complete {
		s.PartialFolders = !l.Complete
		st.dirty = true
	}
	if l.Complete || len(s.Folders) >= providers.MaxFolders {
		// A folder that never got a cursor (an excluded one) and that
		// discovery no longer lists leaves the list before the new ones
		// enter it: nothing else retires it, and in a long-lived mailbox
		// the deleted ones filled MaxFolders, so a new included folder was
		// refused for good (the thirteenth review, R13.1). The row holds
		// nothing: listed again, the folder is a new one, as any folder
		// without a cursor; so an incomplete discovery (a folder too deep,
		// for ever) drops them too, only once their room is needed, since
		// what it lists may change from one to the next. One with a cursor
		// is retired by its own read (markGoneFolders, imapMissing).
		kept := make([]FolderState, 0, len(s.Folders))
		for _, f := range s.Folders {
			if _, listed := byHMAC[f.Folder]; listed || f.Cursor {
				kept = append(kept, f)
			}
		}
		if len(kept) < len(s.Folders) {
			s.Folders = kept
			if s.NextFolder > len(kept) {
				s.NextFolder = 0
			}
			st.dirty = true
		}
	}
	for _, f := range l.Folders {
		h := st.folderHMAC(f.ID)
		i, ok := st.folderOf(h)
		included := f.Class == providers.ClassIncluded
		if !ok {
			if len(s.Folders) >= providers.MaxFolders {
				continue
			}
			s.Folders = append(s.Folders, FolderState{Folder: h, Included: included})
			st.dirty = true
			i = len(s.Folders) - 1
		}
		fs := &s.Folders[i]
		if fs.Included != included {
			fs.Included = included
			st.dirty = true
			if included && fs.Cursor {
				st.reincluded = append(st.reincluded, h)
			}
		}
		if !fs.Cursor && st.ps.foldKeys[h] {
			// A fold# whose expectation was not written yet: set it now,
			// before any effect of the folder (I7).
			fs.Cursor = true
			st.dirty = true
		}
		if included && !fs.Cursor {
			toBaseline = append(toBaseline, f)
		}
	}
	for i := range s.Folders {
		fs := &s.Folders[i]
		if fs.Cursor && !st.ps.foldKeys[fs.Folder] {
			lost = true
		}
	}
	if l.Complete {
		// A fold# whose folder has no cursor and no listing: deleted.
		for _, h := range slices.Sorted(maps.Keys(st.ps.foldKeys)) {
			if _, listed := byHMAC[h]; listed {
				continue
			}
			if i, ok := st.folderOf(h); ok && s.Folders[i].Cursor {
				continue
			}
			st.orphans = append(st.orphans, h)
		}
	}
	return toBaseline, lost, nil
}

// dropOrphans deletes the fold# entries whose folder never got its cursor
// and that a complete discovery no longer lists (I7): no claim was made
// from them.
func (st *step) dropOrphans() error {
	for _, h := range st.orphans {
		fe, err := st.readFold(h)
		if err != nil {
			return err
		}
		if fe.version == 0 {
			continue
		}
		if err := st.deleteFold(fe); err != nil && !errors.Is(err, store.ErrConflict) {
			return err
		}
		delete(st.ps.foldKeys, h)
	}
	st.orphans = nil
	return nil
}

// baseline writes a new folder's first fold# from its baseline (IMAP:
// UIDVALIDITY, UIDNEXT and HIGHESTMODSEQ; Graph: a round from the start),
// then the sync write that sets its cursor (I7).
func (st *step) baseline(folders []providers.Folder) error {
	for _, f := range folders {
		if !st.mayStart() {
			break
		}
		h := st.folderHMAC(f.ID)
		fe, err := st.readFold(h)
		if err != nil {
			return err
		}
		if fe.c == nil {
			c, err := st.firstCursor(f)
			if errors.Is(err, providers.ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			st.mu.Lock()
			resyncing := st.sync.Resync != nil
			st.mu.Unlock()
			if st.kind == contracts.MailboxIMAP && resyncing {
				// Baselined by the resync a lost checkpoint started: a
				// reset's cursor (G4), whose enumeration admits as a
				// reset's does and lets an old epoch's copy go (H1).
				c.Reset = true
			}
			fe.c = c
			if err := st.writeFold(fe); err != nil {
				if errors.Is(err, store.ErrExists) || errors.Is(err, store.ErrConflict) {
					st.foldMu.Lock()
					delete(st.folds, h)
					st.ps.forgetFold(h)
					st.foldMu.Unlock()
					continue
				}
				return err
			}
		}
		st.ps.foldKeys[h] = true
		st.mu.Lock()
		if i, ok := st.folderOf(h); ok {
			st.sync.Folders[i].Cursor = true
			st.dirty = true
		}
		st.mu.Unlock()
	}
	return st.writeSync()
}

// firstCursor is a folder's first fold#.
func (st *step) firstCursor(f providers.Folder) (*FolderCursor, error) {
	if st.kind == contracts.MailboxOutlook {
		return &FolderCursor{V: 1, FolderID: f.ID, Role: f.WellKnown}, nil
	}
	if err := st.alive(); err != nil {
		return nil, err
	}
	base, err := st.src.Baseline(st.ctx, providers.Scope{Kind: st.kind, Folder: f.ID})
	if err != nil {
		return nil, err
	}
	c := &FolderCursor{
		V: 1, Name: f.ID, UIDValidity: base.UIDValidity, BaselineUIDNext: base.UIDNext, UIDNext: base.UIDNext,
		HighestModSeq: base.ModSeq, BackfillDone: base.UIDNext <= 1,
		EnumBegan: st.e.now(), EnumRetention: st.box.RetentionDays,
	}
	return c, nil
}

// cursored is the folders of sync.folders with a cursor, in their order.
func (st *step) cursored() []FolderState {
	st.mu.Lock()
	defer st.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(st.sync.Folders), func(f FolderState) bool { return !f.Cursor })
}

// removeFolder takes a folder out of sync.folders, after its fold# was
// deleted (a cut between the two leaves a cursor without fold#, which
// reconciles once more, harmlessly).
func (st *step) removeFolder(h string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if i, ok := st.folderOf(h); ok {
		st.sync.Folders = slices.Delete(st.sync.Folders, i, i+1)
		if st.sync.NextFolder > len(st.sync.Folders) {
			st.sync.NextFolder = 0
		}
		st.dirty = true
	}
}

// claimHeld says whether a claim holds a copy or an effect in flight.
func claimHeld(c *mailboxes.ProviderClaim) bool {
	return c != nil && !c.Deleted && c.State != mailboxes.ClaimExcluded && c.State != mailboxes.ClaimGone
}
