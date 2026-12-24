package providersync

import (
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"sync"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/envelope"
	"github.com/permaily-org/permaily/internal/inbox"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/store"
)

// step is one step of one mailbox's poll: its context, its box, its
// session, and the sync state and cursors it read and writes back, each at
// the version it read or wrote in this step.
type step struct {
	e      *Engine
	ctx    *deadlineCtx
	box    mailboxes.ProviderBox
	kind   contracts.MailboxKind
	ps     *pollState
	src    providers.Source
	caps   providers.Capabilities
	budget *stepBudget

	mu sync.Mutex
	// sync is the state as read or last written, at syncVer; syncOK says
	// every write of it so far succeeded (one that met another version
	// ends the step's writes of it).
	sync    *SyncState
	syncVer uint64
	syncOK  bool
	dirty   bool
	// folds are the fold# entries this step read, by the folder's HMAC.
	folds map[string]*foldEntry
	// handoffs are away# entries this step wrote that it deletes once its
	// end sync write has succeeded (L1).
	handoffs []*store.Entry
	// list is this step's folder discovery (Graph, IMAP).
	list *providers.FolderList
	// places are the Graph parents this step placed by reading their
	// ancestry again (placeOf), when its listing came from a walk that
	// spans steps; walked says this step gave the walk its share (F11).
	places map[string]providers.Class
	walked bool
	// effects counts the effects this step started.
	effects int
	// reincluded are folders included again; orphans fold# entries whose
	// folder has no cursor and no listing; reconciled says this step
	// completed a reconciliation; foldersDone that every folder's history
	// was listed.
	reincluded []string
	orphans    []string
	reconciled bool
	// reconciledNonce is the nonce of the reconciliation this step
	// completed.
	reconciledNonce string
	foldersDone     bool
	foldMu          sync.Mutex
}

// foldEntry is a folder's cursor as read, and the version it is at (0: not
// there yet).
type foldEntry struct {
	key     string
	c       *FolderCursor
	version uint64
	dirty   bool
	gone    bool
	// base is the counts the entry held as last read or written, so a
	// write moves sync's fold totals by what changed (G6).
	base FoldCounts
}

// errSyncLost is a sync write that met another version: the step writes
// nothing more of it.
var errSyncLost = errors.New("providersync: the sync state changed under the step")

// alive is the step's context's error: every store call and every effect
// is checked against it first (T196), and none starts once less than
// StepCutoff is left.
func (st *step) alive() error { return st.ctx.Err() }

// mayStart says whether a new effect may start: StepCutoff left at least.
func (st *step) mayStart() bool { return st.alive() == nil && st.ctx.left() >= StepCutoff }

func (st *step) id() string { return st.box.Box.MailboxID }

// derive is a key of the mailbox's for one purpose.
func (st *step) derive(purpose string) []byte {
	// A 32-byte key from a 32-byte one: hkdf fails only past 255 blocks.
	k, _ := hkdf.Key(sha256.New, st.box.Box.Key, nil, purpose, sha256.Size)
	return k
}

// mac is the HMAC of v under the mailbox's key for purpose, n bytes in hex.
func (st *step) mac(purpose, v string, n int) string {
	m := hmac.New(sha256.New, st.derive(purpose))
	m.Write([]byte(v))
	return hex.EncodeToString(m.Sum(nil)[:n])
}

// folderHMAC names a folder in sync.folders and its fold# key.
func (st *step) folderHMAC(folder string) string {
	return st.mac("permaily fold v1", folder, FolderHMACBytes)
}

// unitID and unitDigest bind a unit's progress to its identity and to what
// its page lists (ADR 0042, "Units and progress").
func (st *step) unitID(scope string, u providers.Unit) string {
	return st.mac("permaily unit id v1", scope+"\x00"+u.ID, 32)
}

func (st *step) unitDigest(u providers.Unit) string {
	return st.mac("permaily unit digest v1", string(u.Canonical()), 32)
}

func (st *step) partition() string { return inbox.Partition(st.id()) }

func (st *step) aad(purpose, key string) []byte { return envelope.AAD(purpose, st.id(), key) }

// ---- the sync entry ----

// readSync reads the sync state: found false when there is none. One that
// does not open is read as lost at its version, so the write that makes
// it again replaces it.
func (st *step) readSync() (found bool, err error) {
	if err := st.alive(); err != nil {
		return false, err
	}
	ent, err := st.e.cfg.Entries.GetEntry(st.ctx, st.partition(), mailboxes.KeySync)
	if errors.Is(err, store.ErrNotFound) {
		st.sync, st.syncVer, st.syncOK = nil, 0, true
		return false, nil
	}
	if err != nil {
		return false, err
	}
	st.syncVer, st.syncOK = ent.Version, true
	plain, err := envelope.OpenText(st.box.Box.Key, ent.Value, st.aad(PurposeSync, mailboxes.KeySync))
	if err != nil {
		st.e.count("sync_unreadable")
		return false, nil
	}
	s, err := UnmarshalSyncOf(plain, st.kind)
	if err != nil {
		st.e.count("sync_unreadable")
		return false, nil
	}
	st.sync = s
	return true, nil
}

// writeSync writes the sync state at the version this step read or wrote:
// errSyncLost when another wrote it first; an ambiguous answer ends the
// step's writes too.
func (st *step) writeSync() error {
	if !st.syncOK {
		return errSyncLost
	}
	if err := st.alive(); err != nil {
		st.syncOK = false
		return err
	}
	plain, err := MarshalSync(st.sync)
	if err != nil {
		return err
	}
	sealed, err := envelope.SealText(st.box.Box.Key, plain, st.aad(PurposeSync, mailboxes.KeySync))
	if err != nil {
		return err
	}
	ent := &store.Entry{Partition: st.partition(), Key: mailboxes.KeySync, Value: sealed, Version: st.syncVer, UpdatedAt: st.e.now()}
	if err := st.e.cfg.Entries.PutEntry(st.ctx, ent); err != nil {
		st.syncOK = false
		if errors.Is(err, store.ErrConflict) || errors.Is(err, store.ErrExists) {
			return errSyncLost
		}
		return err
	}
	st.syncVer, st.dirty = ent.Version, false
	return nil
}

// ---- fold# entries ----

func foldKey(hmacHex string) string { return mailboxes.KeyFold + hmacHex }

// readFold reads a folder's cursor by its HMAC: a foldEntry with c nil
// when there is none or it does not open (a loss).
func (st *step) readFold(h string) (*foldEntry, error) {
	st.foldMu.Lock()
	defer st.foldMu.Unlock()
	if f, ok := st.folds[h]; ok {
		return f, nil
	}
	if err := st.alive(); err != nil {
		return nil, err
	}
	key := foldKey(h)
	f := &foldEntry{key: key}
	ent, err := st.e.cfg.Entries.GetEntry(st.ctx, st.partition(), key)
	switch {
	case errors.Is(err, store.ErrNotFound):
	case err != nil:
		return nil, err
	default:
		f.version = ent.Version
		if plain, err := envelope.OpenText(st.box.Box.Key, ent.Value, st.aad(PurposeFold, key)); err == nil {
			if c, err := UnmarshalFold(plain); err == nil {
				f.c = c
				if c.Counts != nil {
					f.base = *c.Counts
				}
			}
		}
		if f.c == nil {
			st.e.count("fold_unreadable")
		}
	}
	if st.folds == nil {
		st.folds = map[string]*foldEntry{}
	}
	st.folds[h] = f
	return f, nil
}

// listFolds lists every fold# entry's HMAC (at most MaxFolders, two pages).
func (st *step) listFolds() (map[string]bool, error) {
	out := map[string]bool{}
	after := ""
	for range 3 {
		if err := st.alive(); err != nil {
			return nil, err
		}
		page, err := st.e.cfg.Entries.ListEntries(st.ctx, st.partition(), mailboxes.KeyFold, after, 100)
		if err != nil {
			return nil, err
		}
		for _, ent := range page {
			out[strings.TrimPrefix(ent.Key, mailboxes.KeyFold)] = true
			after = ent.Key
		}
		if len(page) < 100 {
			return out, nil
		}
	}
	return out, nil
}

// writeFold writes a folder's cursor at the version read or written.
func (st *step) writeFold(f *foldEntry) error {
	if err := st.alive(); err != nil {
		return err
	}
	plain, err := MarshalFold(f.c)
	if err != nil {
		return err
	}
	sealed, err := envelope.SealText(st.box.Box.Key, plain, st.aad(PurposeFold, f.key))
	if err != nil {
		return err
	}
	ent := &store.Entry{Partition: st.partition(), Key: f.key, Value: sealed, Version: f.version, UpdatedAt: st.e.now()}
	if err := st.e.cfg.Entries.PutEntry(st.ctx, ent); err != nil {
		return err
	}
	f.version, f.dirty = ent.Version, false
	st.foldCounted(f)
	return nil
}

// foldCounted moves sync's fold totals by what a written fold#'s counts
// changed (G6): the fold# holds them for good; the totals are a hint the
// next poll's first step sums again (sumFolds).
func (st *step) foldCounted(f *foldEntry) {
	now := FoldCounts{}
	if f.c != nil && f.c.Counts != nil {
		now = *f.c.Counts
	}
	if now == f.base {
		return
	}
	d := FoldCounts{now.Examined - f.base.Examined, now.Stored - f.base.Stored, now.Skipped - f.base.Skipped, now.Bytes - f.base.Bytes, now.TooLarge - f.base.TooLarge, now.TooComplex - f.base.TooComplex}
	f.base = now
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.sync == nil {
		return
	}
	t := FoldCounts{}
	if st.sync.FoldTotals != nil {
		t = *st.sync.FoldTotals
	}
	t = t.add(d)
	st.sync.FoldTotals = &t
	st.dirty = true
}

// sumFolds sums every fold#'s counts into sync's fold totals: once at the
// first step of each Graph or IMAP poll (G6).
func (st *step) sumFolds() error {
	sum := FoldCounts{}
	for h := range st.ps.foldKeys {
		fe, err := st.readFold(h)
		if err != nil {
			return err
		}
		if fe.c != nil && fe.c.Counts != nil {
			sum = sum.add(*fe.c.Counts)
		}
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.sync.FoldTotals == nil && sum == (FoldCounts{}) || st.sync.FoldTotals != nil && *st.sync.FoldTotals == sum {
		return nil
	}
	st.sync.FoldTotals = &sum
	st.dirty = true
	return nil
}

// totals are the mailbox's counts: sync's own, its fold totals, and what
// this step's fold# entries counted and have not written yet.
func (st *step) totals() FoldCounts {
	st.mu.Lock()
	t := countsOf(st.sync)
	if st.sync.FoldTotals != nil {
		t = t.add(*st.sync.FoldTotals)
	}
	st.mu.Unlock()
	st.foldMu.Lock()
	defer st.foldMu.Unlock()
	for _, f := range st.folds {
		if f.c != nil && f.c.Counts != nil {
			c := *f.c.Counts
			t = t.add(FoldCounts{c.Examined - f.base.Examined, c.Stored - f.base.Stored, c.Skipped - f.base.Skipped, c.Bytes - f.base.Bytes, c.TooLarge - f.base.TooLarge, c.TooComplex - f.base.TooComplex})
		}
	}
	return t
}

// deleteFold deletes a folder's cursor as read.
func (st *step) deleteFold(f *foldEntry) error {
	if err := st.alive(); err != nil {
		return err
	}
	ent, err := st.e.cfg.Entries.GetEntry(st.ctx, st.partition(), f.key)
	if errors.Is(err, store.ErrNotFound) {
		f.gone = true
		return nil
	}
	if err != nil {
		return err
	}
	if ent.Version != f.version {
		return store.ErrConflict
	}
	if err := st.e.cfg.Entries.DeleteEntryAt(st.ctx, ent); err != nil {
		return err
	}
	f.gone = true
	// A folder gone keeps its counts: they move to sync's own, written
	// by the step's end (a cut there loses them once for that folder).
	if f.c != nil && f.c.Counts != nil {
		c := *f.c.Counts
		st.mu.Lock()
		s := st.sync
		s.Import.Examined += c.Examined
		s.Import.Stored += c.Stored
		s.Import.Skipped += c.Skipped
		s.Import.Bytes += c.Bytes
		s.TooLarge += c.TooLarge
		s.TooComplex += c.TooComplex
		if s.FoldTotals != nil {
			t := *s.FoldTotals
			t.Examined, t.Stored, t.Skipped = max(0, t.Examined-c.Examined), max(0, t.Stored-c.Stored), max(0, t.Skipped-c.Skipped)
			t.Bytes, t.TooLarge, t.TooComplex = max(0, t.Bytes-c.Bytes), max(0, t.TooLarge-c.TooLarge), max(0, t.TooComplex-c.TooComplex)
			s.FoldTotals = &t
		}
		st.dirty = true
		st.mu.Unlock()
	}
	return nil
}

// ---- away# entries ----

// awayKey is the away# key of a claim: away# and the claim's key after
// seen#.
func awayKey(claimKey string) string {
	return mailboxes.KeyAway + strings.TrimPrefix(claimKey, inbox.KeySeen)
}

// readAway reads an away# entry: nil when there is none, or when it does
// not open (nothing can be decided of it, and it expires with its claim).
func (st *step) readAway(key string) (*store.Entry, *Away, error) {
	if err := st.alive(); err != nil {
		return nil, nil, err
	}
	ent, err := st.e.cfg.Entries.GetEntry(st.ctx, st.partition(), key)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	plain, err := envelope.OpenText(st.box.Box.Key, ent.Value, st.aad(PurposeAway, key))
	if err != nil {
		return ent, nil, nil
	}
	a, err := UnmarshalAway(plain)
	if err != nil {
		return ent, nil, nil
	}
	return ent, a, nil
}

// writeAway writes the away# entry of c naming its current copy with a
// fresh generation, at the version of prev (nil: a new entry), and answers
// the entry as written.
func (st *step) writeAway(c *mailboxes.ProviderClaim, prev *store.Entry) (*store.Entry, error) {
	if err := st.alive(); err != nil {
		return nil, err
	}
	key := awayKey(c.Key)
	plain, err := MarshalAway(&Away{Message: c.Message, Generation: random(16)})
	if err != nil {
		return nil, err
	}
	sealed, err := envelope.SealText(st.box.Box.Key, plain, st.aad(PurposeAway, key))
	if err != nil {
		return nil, err
	}
	ent := &store.Entry{Partition: st.partition(), Key: key, Value: sealed, ExpiresAt: c.ExpiresAt.Add(ClaimLifeAfterCopy), UpdatedAt: st.e.now()}
	if prev != nil {
		ent.Version = prev.Version
	}
	if err := st.e.cfg.Entries.PutEntry(st.ctx, ent); err != nil {
		return nil, err
	}
	return ent, nil
}

// deleteAway deletes an away# entry at the exact version and value read or
// written (K1): a newer one stays.
func (st *step) deleteAway(ent *store.Entry) error {
	if err := st.alive(); err != nil {
		return err
	}
	err := st.e.cfg.Entries.DeleteEntryAt(st.ctx, ent)
	if errors.Is(err, store.ErrConflict) || errors.Is(err, store.ErrNotFound) {
		st.e.count("away_kept")
		return nil
	}
	return err
}

// handoff deletes, once this step's end sync write has succeeded, the
// away# entries it wrote for copies found in a folder included and live
// (L1, O1).
//
// end calls it only after that write succeeded.
func (st *step) handoff() {
	for _, ent := range st.handoffs {
		if st.deleteAway(ent) != nil {
			return
		}
	}
	st.handoffs = nil
}
