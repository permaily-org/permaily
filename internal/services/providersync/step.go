package providersync

import (
	"fmt"
	"strconv"

	"sync/atomic"

	"time"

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
	// syncPos is the sync state's positions as last read or written (W1);
	// syncUnit its unit's.
	syncPos, syncUnit string
	// syncText is the sync entry's text as last read or written: a step
	// whose state still marshals to it changed nothing to write (end).
	syncText []byte
	// cut says mayStart said no: the step's time ran out with work left;
	// both sides of a Graph step's turns set it (an atomic: the race
	// detector found the two writes, the deep import's test under -race).
	cut   atomic.Bool
	dirty bool
	// reserve is what its end writes need at the store's pace
	// (reserveWrites).
	reserve atomic.Int64
	// counted says the step moved a count (tally): one its end write
	// must keep, or a walk is owed (lostCounts).
	counted bool
	// folds are the fold# entries this step read, by the folder's HMAC.
	folds map[string]*foldEntry
	// tokenAt: when the access token this step reads with was refreshed.
	tokenAt time.Time
	// begun: this step began a reconciliation that has checked no claim
	// yet, so it checks every one after whatever the step has read so far
	// (a folder gone, read before it, is paid by it).
	begun bool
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
	// listBegan is when the listing in list began: its walk's first
	// request, or this step's read of it whole.
	listBegan time.Time
	// effects counts the effects this step started.
	effects int
	// reincluded are folders included again; orphans fold# entries whose
	// folder has no cursor and no listing; foldersDone that every folder's
	// history was listed.
	reincluded []string
	orphans    []string
	// cutTurn is the IMAP folder's turn (historyTurns) that a visit was cut
	// in, "" for none, and cutHistory whose turn it was.
	cutTurn     string
	cutHistory  bool
	foldersDone bool
	foldMu      sync.Mutex
}

// foldEntry is a folder's cursor as read, and the version it is at (0: not
// there yet).
// foldText is a fold# entry's plain text at a version (nil: none there).
type foldText struct {
	plain   []byte
	version uint64
}

type foldEntry struct {
	key     string
	c       *FolderCursor
	version uint64
	dirty   bool
	gone    bool
}

// errSyncLost is a sync write that met another version: the step writes
// nothing more of it.
var errSyncLost = errors.New("providersync: the sync state changed under the step")

// alive is the step's context's error: every store call and every effect
// is checked against it first (T196), and none starts once less than
// StepCutoff is left.
func (st *step) alive() error { return st.ctx.Err() }

// mayStart says whether a new effect, or another provider call, may start:
// it fits in the step before StepCutoff at the pace this mailbox's calls
// take, never taken as more than CallTimeout, so a step always has room for
// one. A call started with less would outrun the step's deadline and lose
// all of its work, step after step, at a sustained latency past StepCutoff
// (the fifth review of #310, the simulation's slow lives).
// A step that says no has run out of time with work left (cut), and the
// poll goes on with another step, within PollBudget and the lease: at a
// pace of two calls a step a poll would otherwise do one step's work.
// callsFit says n calls fit the step before StepCutoff at its pace, a
// call never counted as more than CallTimeout.
func (st *step) callsFit(n int) bool {
	per := time.Duration(0)
	if st.budget != nil {
		per = min(st.budget.perCall(), providers.CallTimeout)
	}
	return st.alive() == nil && st.ctx.left()-st.cutoff() >= time.Duration(n)*per
}

func (st *step) mayStart() bool {
	per := time.Duration(0)
	if st.budget != nil {
		per = min(st.budget.perCall(), providers.CallTimeout)
	}
	if st.alive() != nil || st.ctx.left()-st.cutoff() < per {
		st.cut.Store(true)
		return false
	}
	return true
}

// WritesReserve is the most a step keeps free for its end writes: half of
// what it has.
const WritesReserve = 30 * time.Second

// cutoff is what a step keeps free for its end: StepCutoff, or what its
// end writes need when that is more.
func (st *step) cutoff() time.Duration { return max(StepCutoff, time.Duration(st.reserve.Load())) }

// reserveWrites sets aside the time of the step's end writes before it
// visits one folder more: each changed fold#, that folder's, the sync entry
// and what goes with it, at the pace of the enclave's last such write (not
// of a read: a store answers reads in 5 ms and writes in 500, R15.1). In a wide
// mailbox at 500 ms a store call a step visited thirty folders and had ten
// seconds to write them: the writes failed, the rotation's place with
// them, and every poll visited the same folders again, told OK (found with
// the fourteenth review's R14.2: TestAWideMailboxAtTheSlowRow). At an
// ordinary pace it is far under StepCutoff and changes nothing. It never
// takes more than WritesReserve: a step whose folds are all changed before
// its first visit still visits one. The step's own goroutine only.
func (st *step) reserveWrites() {
	n := 0
	for _, f := range st.folds {
		if f.dirty && !f.gone && f.c != nil {
			n++
		}
	}
	need := time.Duration(n+4) * min(time.Duration(st.e.writePace.Load()), time.Second)
	if st.kind == contracts.MailboxOutlook {
		// The visit's own wait for Graph's rate, which no pace counts.
		need += time.Minute / GraphMailboxPerMinute
	}
	st.reserve.Store(int64(min(need, WritesReserve)))
}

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
		st.sync, st.syncVer, st.syncOK, st.syncText = nil, 0, true, nil
		return false, nil
	}
	if err != nil {
		return false, err
	}
	st.syncVer, st.syncOK, st.syncText = ent.Version, true, nil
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
	st.sync, st.syncText = s, plain
	st.syncPos, st.syncUnit = syncPositions(s), unitKey(s.Unit)
	return true, nil
}

// syncPositions is what of the sync state moves a mailbox's work forward:
// Gmail's live position, a reset's or a backfill's page, the
// reconciliation's, the walk's and the pass's positions (W1); its unit is
// unitMoved's.
func syncPositions(s *SyncState) string {
	if s == nil {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d|", s.GmailHistory)
	if r := s.Resync; r != nil {
		fmt.Fprintf(&b, "|r%s%s%d", r.Page.Link, r.Page.PageToken, r.Page.HistoryID)
	}
	if f := s.Backfill; f != nil {
		fmt.Fprintf(&b, "|b%s%s%t", f.Page.Link, f.Page.PageToken, f.Done)
	}
	// A pass begun is no progress by itself; its position moving is.
	if r := s.Reconcile; r != nil && r.After != "" {
		b.WriteString("|c" + r.After)
	}
	if a := s.Away; a != nil && a.After != "" {
		b.WriteString("|a" + a.After)
	}
	if t := s.Tally; t != nil && t.After != "" {
		b.WriteString("|t" + t.After)
	}
	return b.String()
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
	st.syncVer, st.dirty, st.syncText = ent.Version, false, plain
	if p, u := syncPositions(st.sync), unitKey(st.sync.Unit); p != st.syncPos || unitMoved(st.syncUnit, u) {
		// A position of the sync state moved: durable progress (W1).
		st.syncPos, st.syncUnit = p, u
		st.progress()
	}
	return nil
}

// ---- fold# entries ----

func foldKey(hmacHex string) string { return mailboxes.KeyFold + hmacHex }

// readFold reads a folder's cursor by its HMAC: a foldEntry with c nil
// when there is none or it does not open (a loss). The step's lock guards
// its maps, never a store read: the two sides of a Graph step's turns read
// at once, and one waiting on a slow read must not hold the other (the
// fifth review of #310). Two reads of one folder at once keep the first.
func (st *step) readFold(h string) (*foldEntry, error) {
	st.foldMu.Lock()
	f, ok := st.folds[h]
	t, kept := st.ps.foldText(h)
	st.foldMu.Unlock()
	if ok {
		return f, nil
	}
	if err := st.alive(); err != nil {
		return nil, err
	}
	key := foldKey(h)
	f = &foldEntry{key: key}
	if kept {
		// Read or written by an earlier step of this poll.
		f.version = t.version
		if t.plain != nil {
			f.c, _ = UnmarshalFold(t.plain)
		}
	} else {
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
					t, kept = foldText{plain: plain, version: ent.Version}, true
				}
			}
			if f.c == nil {
				st.e.count("fold_unreadable")
			}
		}
	}
	st.foldMu.Lock()
	defer st.foldMu.Unlock()
	if first, ok := st.folds[h]; ok {
		return first, nil
	}
	if st.folds == nil {
		st.folds = map[string]*foldEntry{}
	}
	st.folds[h] = f
	if kept {
		st.ps.keepFold(h, t)
	}
	return f, nil
}

// listFolds lists every fold# entry (at most MaxFolders, three pages of a
// query each) and keeps each one's text for the poll's steps, so a folder's
// cursor is read by its listing's page, not by a read of its own: at a
// slow store eighty folders' reads, one by one, took every step of a poll
// and the inbox waited (the sixth review, U3). What a later write of the
// poll kept is newer and stays; a write that meets another version
// forgets it, and it is read again.
func (st *step) listFolds() (map[string]bool, error) {
	// The listing's position is the poll's: a step cut while it lists goes
	// on from it in the next, rather than from its first page (the seventh
	// review, V1: 120 folders at 31 s a query never listed).
	fl := st.ps.foldList
	if fl == nil {
		fl = &foldListing{keys: map[string]bool{}}
		st.ps.foldList = fl
	}
	for fl.pages < 3 {
		if err := st.alive(); err != nil {
			return nil, err
		}
		page, err := st.e.cfg.Entries.ListEntries(st.ctx, st.partition(), mailboxes.KeyFold, fl.after, 100)
		if err != nil {
			return nil, err
		}
		fl.pages++
		for _, ent := range page {
			h := strings.TrimPrefix(ent.Key, mailboxes.KeyFold)
			fl.keys[h] = true
			fl.after = ent.Key
			plain, err := envelope.OpenText(st.box.Box.Key, ent.Value, st.aad(PurposeFold, ent.Key))
			if err != nil {
				continue // read on its own, and counted, by readFold
			}
			if _, err := UnmarshalFold(plain); err != nil {
				continue
			}
			st.foldMu.Lock()
			if t, ok := st.ps.foldText(h); !ok || t.version < ent.Version {
				st.ps.keepFold(h, foldText{plain: plain, version: ent.Version})
			}
			st.foldMu.Unlock()
		}
		if len(page) < 100 {
			break
		}
	}
	st.ps.foldList = nil
	return fl.keys, nil
}

// foldListing is a poll's listing of the fold# prefix under way: the last
// key read, the keys so far and the pages read.
type foldListing struct {
	after string
	keys  map[string]bool
	pages int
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
	h := strings.TrimPrefix(f.key, foldKey(""))
	st.foldMu.Lock()
	before, had := st.ps.foldText(h)
	st.foldMu.Unlock()
	began := st.e.now()
	if err := st.e.cfg.Entries.PutEntry(st.ctx, ent); err != nil {
		st.foldMu.Lock()
		st.ps.forgetFold(h)
		st.foldMu.Unlock()
		return err
	}
	st.e.wrote(began)
	f.version, f.dirty = ent.Version, false
	if !had || positionsMoved(before.plain, f.c) {
		// A cursor or a unit moved: durable progress; a time written
		// again (a presence check's) is none (W1).
		st.progress()
	}
	st.foldMu.Lock()
	st.ps.keepFold(h, foldText{plain: plain, version: ent.Version})
	st.foldMu.Unlock()
	return nil
}

// foldText is a fold# entry as this poll last read or wrote it; the
// caller holds the step's foldMu.
func (ps *pollState) foldText(h string) (foldText, bool) {
	if ps == nil {
		return foldText{}, false
	}
	t, ok := ps.folds[h]
	return t, ok
}

// keepFold keeps a fold# entry for the poll's later steps, within
// FoldTextBytes in all: past it, an entry is read on its own when used.
func (ps *pollState) keepFold(h string, t foldText) {
	if ps == nil {
		return
	}
	if ps.folds == nil {
		ps.folds = map[string]foldText{}
	}
	old := len(ps.folds[h].plain)
	if ps.foldBytes-old+len(t.plain) > FoldTextBytes {
		ps.forgetFold(h)
		return
	}
	ps.foldBytes += len(t.plain) - old
	ps.folds[h] = t
}

// forgetFold drops one, after a write that failed or a delete.
func (ps *pollState) forgetFold(h string) {
	if ps != nil {
		ps.foldBytes -= len(ps.folds[h].plain)
		delete(ps.folds, h)
	}
}

// FoldTextBytes bounds the fold# texts a poll keeps across its steps: they
// take the place of the fold listing page's decoded share in the poll's
// page reservation (PageBytes, 4 MiB a page decoded), however large
// MaxFoldBytes is (W3).
const FoldTextBytes = 4 << 20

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
	st.foldMu.Lock()
	st.ps.forgetFold(strings.TrimPrefix(f.key, foldKey("")))
	st.foldMu.Unlock()
	if ent.Version != f.version {
		return store.ErrConflict
	}
	if err := st.e.cfg.Entries.DeleteEntryAt(st.ctx, ent); err != nil {
		return err
	}
	f.gone = true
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

// positionsMoved says the cursor c moves a position the text before held:
// a round's page, a unit, a UID, a backlog, a backfill's end, a role.
func positionsMoved(before []byte, c *FolderCursor) bool {
	b, err := UnmarshalFold(before)
	if err != nil {
		return true
	}
	// A Graph delta link is new at every read, changes or none: no
	// progress by itself (what its changes ended is, as claims).
	return b.Backfill != c.Backfill || b.Round != c.Round || unitMoved(unitKey(b.Unit), unitKey(c.Unit)) || unitMoved(unitKey(b.LiveUnit), unitKey(c.LiveUnit)) ||
		b.UIDValidity != c.UIDValidity || b.UIDNext != c.UIDNext || b.Backlog != c.Backlog || b.BackfillDone != c.BackfillDone ||
		b.Role != c.Role
}

// unitKey is a unit start's identity and prefix ("" for none).
func unitKey(u *UnitStart) string {
	if u == nil {
		return ""
	}
	return u.ID + u.Digest + u.Nonce + "|" + strconv.Itoa(u.Prefix)
}

// unitMoved says a stored unit ended, gave way to another, or kept a longer
// prefix of changes that needed nothing (R10.2): progress. A unit begun,
// its start written where none was with no prefix, is none by itself: its
// effects are (the ninth review, X2: a unit begun whose import never fit
// its step made the poll OK).
func unitMoved(before, after string) bool {
	if before == after {
		return false
	}
	if before == "" {
		return !strings.HasSuffix(after, "|0")
	}
	return true
}

// progress notes the poll's durable progress (W1).
func (st *step) progress() {
	if st.ps != nil {
		st.ps.progressed.Store(true)
	}
}
