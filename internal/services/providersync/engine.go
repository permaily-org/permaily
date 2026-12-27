package providersync

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/envelope"
	"github.com/permaily-org/permaily/internal/inbox"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/services/notices"
	"github.com/permaily-org/permaily/internal/store"
)

// Keys derives a key for one purpose from the root secret (the schedule's
// seal and the due index's signature).
type Keys interface {
	Derive(ctx context.Context, purpose string) ([]byte, error)
}

// Config is what the engine is given; pull request 9 composes it.
type Config struct {
	// Entries keeps the schedule, the due index, and each provider
	// mailbox's sync, fold# and away# entries (the claims are the
	// Importer's).
	Entries store.Entries
	Keys    Keys
	// Importer and Grants are the mailboxes service's (Service.Importer(),
	// *Service): the step's strict reads, the claims and their effects, the
	// grant.
	Importer mailboxes.Importer
	Grants   mailboxes.GrantStore
	// Adapters reach each kind's provider; a kind without one is polled
	// as provider_off.
	Adapters map[contracts.MailboxKind]providers.Adapter
	// Tokens refreshes a Gmail or Outlook grant's access token.
	Tokens providers.Tokens
	// Notices queues "Permaily can't read one of your mailboxes" (ADR
	// 0042, "Notices by mail"); nil queues nothing.
	Notices notices.Queue
	// IMAPHosts is the image's closed list: an IMAP mailbox whose host is
	// not on it is provider_off, and each host's failure domain bounds the
	// sessions to it.
	IMAPHosts []providers.IMAPHost
	// Ready says whether a kind's operator secret is installed and matches
	// the image (Google's for Gmail; Microsoft's for Outlook): a kind not
	// ready is provider_off, polled for nothing. Nil: every kind is.
	Ready func(contracts.MailboxKind) bool
	// Reader is the inbox's reader on the same storage: it finishes a
	// person's delete whose claim was written Deleted and whose copy is
	// still there (an answer lost after the claim's write). Nil finishes
	// none.
	Reader inbox.Reader
	// Index lists mailbox identifiers from ADR 0026's index after after,
	// at most limit, in order: the repair's walk.
	Index func(ctx context.Context, after string, limit int) ([]string, error)
	// Pool is the memory pool; New makes one when nil.
	Pool *Pool
	// Clock is the engine's time; SystemClock when nil.
	Clock Clock
	// Log takes counts and fixed kinds only: never an identifier, an
	// address, a folder, a subject or a token.
	Log *slog.Logger
}

// ErrConfig is a Config missing what the engine needs.
var ErrConfig = errors.New("providersync: the engine's configuration is incomplete")

// Engine is the poller (ADR 0042, "Sync"). It implements mailboxes.Scheduler
// and mailboxes.SyncViewer; Run is its passes, its deep pass and its repair.
type Engine struct {
	cfg     Config
	clock   Clock
	log     *slog.Logger
	name    string
	started time.Time
	budgets *budgets
	pool    *Pool

	keyMu    sync.Mutex
	schedKey []byte
	dueKey   []byte

	mu sync.Mutex
	// What admission holds (due.go), and what this enclave knows of each
	// mailbox (its account, learned at its first poll).
	ready    *admission
	accounts map[string]string
	short    scanPos
	deep     scanPos
	tokens   map[string]heldToken
	counts   map[string]int64
	// limits are the page sizes asked of a scope after one past its bound;
	// unreadable the reads in a row of one message that came back outside
	// their shape (in memory only, keyed by an HMAC-free composite never
	// logged).
	limits     map[string]int
	unreadable map[string]int
	// refused: when a mailbox's last body read was refused with a 401
	// (D33).
	refused map[string]time.Time
	// owedFinish: deletions this enclave committed and could not end, by
	// mailbox (finishOwed).
	owedFinish map[string]map[providers.Occurrence]owedTry
	// personDone are the claims the person deleted whose copy this
	// enclave found gone (or deleted): looked at once.
	personDone map[string]bool
	// walks are the Graph mailboxes' walks of their folders (F11).
	walks map[string]*graphWalks
	// seen is when this enclave last polled each mailbox: one it has not
	// polled for ForgetAfter is forgotten (G10).
	seen map[string]time.Time
	// walkBytes is what the kept walks are estimated to hold, at most
	// WalkBytes (G10).
	walkBytes int64
	// kept are what a slow Graph's steps keep for the next (the third
	// review, H7): a pending page per folder, a folder's parent (a link of
	// its ancestry, the fifth review of #310, S2), a message's parent read
	// before its body; each for KeepFor, bounded by memoMax.
	keptPages map[string]keptPage
	// keptPageBytes is what keptPages hold, within KeptPageBytes.
	keptPageBytes int64
	keptLinks     map[string]keptPlace
	keptParents   map[string]keptPlace
	// tallyOwed are the mailboxes a step of which moved a count it could
	// not write (its end write of sync failed): the next step walks the
	// claims (walkTally).
	tallyOwed map[string]bool
	// tallyRest is when a mailbox's walk last failed or outran its share:
	// it waits a poll before it reads again (S3).
	tallyRest map[string]time.Time
	// scheduleRetry are the due entries whose schedule a pass could not
	// read: the next pass considers them first (U4).
	scheduleRetry map[string]store.Entry
	// retryFrom is where the next pass's retries begin (V4).
	retryFrom string
	// leaseWait are due mailboxes met under another holder's lease, at
	// most ReadyMax (weigh, retryLeases).
	leaseWait map[string]leaseWaiter
	// writePace is how long the last conditional write of an entry took
	// (wrote).
	writePace atomic.Int64
	// since is when each mailbox this enclave holds ready, or polls, began
	// to be so (stuck, the 6f defence).
	since map[string]time.Time
	// overrun says a poll of the mailbox was counted past its bound.
	overrun map[string]bool
	// resetsOwed are the IMAP folders whose reset a step found and had no
	// time to baseline, with the UIDVALIDITY of the cursor that met it: the
	// next step baselines them first, without the read that found it, if
	// the cursor is still that epoch.
	resetsOwed map[string]uint32
	// historyTurns are the IMAP folders whose next visit goes to their
	// backfill before their live: a folder with history to read gives it
	// every other visit, across polls.
	historyTurns map[string]bool
	// rewound is the IMAP folder each mailbox's rotation began again with
	// last, a visit of it cut (rewind).
	rewound map[string]string
	work    sync.WaitGroup
}

// heldToken is an access token held in memory, never written anywhere.
type heldToken struct {
	token   providers.Secret
	expires time.Time
	// at: when it was refreshed; auth: the authorisation it came from
	// (mailboxes.AuthOf: kept by a refresh's rotation, replaced by a
	// reconnection; V3).
	at   time.Time
	auth string
}

var (
	_ mailboxes.Scheduler  = (*Engine)(nil)
	_ mailboxes.SyncViewer = (*Engine)(nil)
)

// New is the engine over cfg.
func New(cfg Config) (*Engine, error) {
	if cfg.Entries == nil || cfg.Keys == nil || cfg.Importer == nil || cfg.Grants == nil {
		return nil, ErrConfig
	}
	if cfg.Clock == nil {
		cfg.Clock = SystemClock{}
	}
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	if cfg.Pool == nil {
		cfg.Pool = NewPool(cfg.Clock)
	}
	now := cfg.Clock.Now().UTC()
	return &Engine{
		cfg: cfg, clock: cfg.Clock, log: cfg.Log, name: random(16), started: now,
		budgets: newBudgets(cfg.Clock, now), pool: cfg.Pool, ready: newAdmission(),
		accounts: map[string]string{}, tokens: map[string]heldToken{}, counts: map[string]int64{}, limits: map[string]int{}, unreadable: map[string]int{}, refused: map[string]time.Time{}, owedFinish: map[string]map[providers.Occurrence]owedTry{}, personDone: map[string]bool{}, walks: map[string]*graphWalks{}, seen: map[string]time.Time{},
		keptPages: map[string]keptPage{}, keptLinks: map[string]keptPlace{}, keptParents: map[string]keptPlace{},
	}, nil
}

func (e *Engine) now() time.Time { return e.clock.Now().UTC() }

// Pool is the engine's memory pool, which the egress's connections and the
// connect routes reserve from too (pull request 9).
func (e *Engine) Pool() *Pool { return e.pool }

// random is n random bytes in hex (crypto/rand, which never fails).
func random(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// count adds one to a fixed kind of the hourly log line.
func (e *Engine) count(kind string) {
	e.mu.Lock()
	e.counts[kind]++
	e.mu.Unlock()
}

// Counts are the fixed kinds counted since the engine started (the hourly
// log line's).
func (e *Engine) Counts() map[string]int64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make(map[string]int64, len(e.counts))
	for k, v := range e.counts {
		out[k] = v
	}
	return out
}

// keys derives the schedule's sealing key and the due index's signing key
// once.
func (e *Engine) keys(ctx context.Context) (sched, due []byte, err error) {
	e.keyMu.Lock()
	defer e.keyMu.Unlock()
	if e.schedKey == nil {
		s, err := e.cfg.Keys.Derive(ctx, PurposeSchedule)
		if err != nil {
			return nil, nil, err
		}
		d, err := e.cfg.Keys.Derive(ctx, purposeDue)
		if err != nil {
			return nil, nil, err
		}
		e.schedKey, e.dueKey = s, d
	}
	return e.schedKey, e.dueKey, nil
}

// purposeDue signs a due minute's entry, which holds nothing but its key.
const purposeDue = "providers-due"

// ---- the schedule and the due index ----

type schedEntry struct {
	s *Schedule
	e *store.Entry
}

func scheduleAAD(partition, key string) []byte { return envelope.AAD(PurposeSchedule, partition, key) }

// readSchedule reads a mailbox's schedule entry: store.ErrNotFound when
// there is none, ErrCodec when it does not open.
func (e *Engine) readSchedule(ctx context.Context, mailbox string) (*schedEntry, error) {
	key, _, err := e.keys(ctx)
	if err != nil {
		return nil, err
	}
	ent, err := e.cfg.Entries.GetEntry(ctx, SchedulePartition(mailbox), mailbox)
	if err != nil {
		return nil, err
	}
	plain, err := envelope.OpenText(key, ent.Value, scheduleAAD(ent.Partition, ent.Key))
	if err != nil {
		return nil, ErrCodec
	}
	s, err := UnmarshalSchedule(plain)
	if err != nil {
		return nil, err
	}
	return &schedEntry{s: s, e: ent}, nil
}

// putSchedule writes s at the version of ent (0 and nil: a new entry).
func (e *Engine) putSchedule(ctx context.Context, mailbox string, s *Schedule, version uint64) (*store.Entry, error) {
	key, _, err := e.keys(ctx)
	if err != nil {
		return nil, err
	}
	plain, err := MarshalSchedule(s)
	if err != nil {
		return nil, err
	}
	p := SchedulePartition(mailbox)
	sealed, err := envelope.SealText(key, plain, scheduleAAD(p, mailbox))
	if err != nil {
		return nil, err
	}
	ent := &store.Entry{Partition: p, Key: mailbox, Value: sealed, Version: version, UpdatedAt: e.now()}
	began := e.now()
	if err := e.cfg.Entries.PutEntry(ctx, ent); err != nil {
		return nil, err
	}
	e.wrote(began)
	return ent, nil
}

// wrote notes how long a conditional write of an entry, begun at began,
// took: what the next step sets aside for its own (reserveWrites). A
// poll's lease is one, so a new enclave knows before its first step.
func (e *Engine) wrote(began time.Time) { e.writePace.Store(int64(e.now().Sub(began))) }

func dueAAD(partition, key string) []byte { return envelope.AAD(purposeDue, partition, key) }

// putDue writes a due minute for mailbox, signed and holding nothing but
// its key; one there already is as good.
func (e *Engine) putDue(ctx context.Context, mailbox string, at time.Time) error {
	_, key, err := e.keys(ctx)
	if err != nil {
		return err
	}
	p := DuePartition(at)
	sealed, err := envelope.SealText(key, nil, dueAAD(p, mailbox))
	if err != nil {
		return err
	}
	minute := at.UTC().Truncate(time.Minute)
	err = e.cfg.Entries.PutEntry(ctx, &store.Entry{Partition: p, Key: mailbox, Value: sealed, ExpiresAt: minute.Add(DueLife), UpdatedAt: e.now()})
	if errors.Is(err, store.ErrExists) {
		return nil
	}
	return err
}

// dueOpens says whether a due entry was written by this deployment for its
// partition and key.
func (e *Engine) dueOpens(ctx context.Context, ent *store.Entry) bool {
	_, key, err := e.keys(ctx)
	if err != nil {
		return false
	}
	_, err = envelope.OpenText(key, ent.Value, dueAAD(ent.Partition, ent.Key))
	return err == nil
}

// Schedule implements mailboxes.Scheduler: the mailbox's schedule entry,
// due now, and a due minute of now, when it has none.
func (e *Engine) Schedule(ctx context.Context, mailbox string, kind contracts.MailboxKind) error {
	if !kind.FromProvider() || !validMailbox(mailbox) {
		return providers.ErrInvalid
	}
	now := e.now()
	_, err := e.putSchedule(ctx, mailbox, &Schedule{V: 1, Kind: kind, NextDue: now}, 0)
	if errors.Is(err, store.ErrExists) {
		return nil
	}
	if err != nil {
		return err
	}
	return e.putDue(ctx, mailbox, now)
}

// Unschedule implements mailboxes.Scheduler: the schedule entry deleted;
// its due minutes expire (one found later is dropped as it is read).
func (e *Engine) Unschedule(ctx context.Context, mailbox string) error {
	err := e.cfg.Entries.DeleteEntry(ctx, SchedulePartition(mailbox), mailbox)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	return err
}

// validMailbox is a mailbox identifier's shape: "mbx_" and 26 base32
// characters.
func validMailbox(id string) bool {
	if len(id) != 30 || id[:4] != "mbx_" {
		return false
	}
	for _, c := range id[4:] {
		if (c < 'a' || c > 'z') && (c < '2' || c > '7') {
			return false
		}
	}
	return true
}

// kindReady says whether this enclave reads kind now: an adapter for it and
// its operator secret installed.
func (e *Engine) kindReady(kind contracts.MailboxKind) bool {
	if _, ok := e.cfg.Adapters[kind]; !ok {
		return false
	}
	return e.cfg.Ready == nil || e.cfg.Ready(kind)
}

// imapHost is the closed list's entry for an IMAP host's identifier.
func (e *Engine) imapHost(id string) (providers.IMAPHost, bool) {
	for _, h := range e.cfg.IMAPHosts {
		if h.ID == id {
			return h, true
		}
	}
	return providers.IMAPHost{}, false
}

// Run runs the passes over the due index every passEvery, the deep pass
// and the repair hourly, until ctx ends, then waits for the polls in
// flight.
func (e *Engine) Run(ctx context.Context) {
	defer e.work.Wait()
	var lastDeep, lastRepair time.Time
	for ctx.Err() == nil {
		now := e.now()
		deep := now.Sub(lastDeep) >= DeepEvery
		if deep {
			lastDeep = now
		}
		if !e.Pass(ctx, deep) {
			// A deep pass that ended on an error: the next pass again.
			lastDeep = time.Time{}
		}
		if now.Sub(lastRepair) >= RepairEvery {
			lastRepair = now
			pending := e.deepPending()
			e.Repair(ctx)
			if pending && !e.deepPending() {
				// The repair's own passes ended the deep pass: the next in
				// an hour, not now again.
				lastDeep = e.now()
			}
			e.pruneIdle(now)
			e.logCounts()
		}
		if e.clock.Sleep(ctx, passEvery) != nil {
			return
		}
	}
}

// passEvery is how often a pass reads the due index.
const passEvery = 15 * time.Second

// logCounts writes the hourly line: counts by fixed kind, nothing else.
func (e *Engine) logCounts() {
	counts := e.Counts()
	attrs := []any{}
	for _, k := range slices.Sorted(maps.Keys(counts)) {
		attrs = append(attrs, k, counts[k])
	}
	e.log.Info("providersync", attrs...)
}

// readFailed counts one more read of o in mailbox that came back outside
// its shape, and answers how many in a row.
func (e *Engine) readFailed(mailbox string, o providers.Occurrence) int {
	k := mailbox + "\x00" + string(o.Kind) + "\x00" + o.Scope() + "\x00" + o.Identifier()
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, ok := e.unreadable[k]; !ok && len(e.unreadable) >= memoMax {
		e.unreadable = map[string]int{}
		e.counts["memo_forgotten"]++
	}
	e.unreadable[k]++
	return e.unreadable[k]
}

// memoMax bounds each of the engine's memories of single messages (its
// failed reads, a person's delete found finished): past it the memory is
// forgotten whole and counted (F16). Forgetting costs at most a message's
// wait of RawTriesMax reads more, or one store read more.
const memoMax = 4096

// rememberPerson remembers that the person's delete of the claim at k
// needs nothing more in this enclave.
func (e *Engine) rememberPerson(k string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.personDone[k] && len(e.personDone) >= memoMax {
		e.personDone = map[string]bool{}
		e.counts["memo_forgotten"]++
	}
	e.personDone[k] = true
}

// oweFinish remembers a deletion committed whose finish failed.
func (e *Engine) oweFinish(mailbox string, o providers.Occurrence) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.owedFinish == nil {
		e.owedFinish = map[string]map[providers.Occurrence]owedTry{}
	}
	m := e.owedFinish[mailbox]
	if m == nil {
		if len(e.owedFinish) >= memoMax {
			e.owedFinish = map[string]map[providers.Occurrence]owedTry{}
			e.counts["memo_forgotten"]++
		}
		m = map[providers.Occurrence]owedTry{}
		e.owedFinish[mailbox] = m
	}
	if _, ok := m[o]; !ok && len(m) < memoMax {
		m[o] = owedTry{}
	}
}

// triedFinish counts a try of an owed finish that waited, and forgets it
// past OwedTriesMax (the next walk names it again).
func (e *Engine) triedFinish(mailbox string, o providers.Occurrence) {
	e.mu.Lock()
	defer e.mu.Unlock()
	m := e.owedFinish[mailbox]
	t, ok := m[o]
	if !ok {
		return
	}
	t.tries++
	m[o] = t
	if t.tries >= OwedTriesMax {
		delete(m, o)
		e.counts["owed_given_up"]++
	}
}

// owedTry is a claim owed its finish: how many tries waited, and when the
// first began.
type owedTry struct {
	tries int
	since time.Time
}

// owedSince is when the first try of an owed finish began, now if this is
// it. The place of its message is judged by the links read since then, as a
// unit's since its start: judged by those of one try, a message under three
// folders or more that its kept links refuse was read again from nothing at
// every try, two links at 20 s a call, and never ended (Outlook 441: 830
// takeovers in thirty days).
func (e *Engine) owedSince(mailbox string, o providers.Occurrence, now time.Time) time.Time {
	e.mu.Lock()
	defer e.mu.Unlock()
	t, ok := e.owedFinish[mailbox][o]
	if !ok {
		return now
	}
	if t.since.IsZero() {
		t.since = now
		e.owedFinish[mailbox][o] = t
	}
	return t.since
}

// OwedTriesMax bounds the tries, one a poll, of a claim the walk owes a
// takeover whose tries wait for time or place: the deepest place
// (MaxFolderDepth links), the Evidence before it and a body and the parent
// after it are twelve calls; a try is a poll's first step, two calls at the
// slowest pace allowed at least, so six polls, half of KeepFor, settle one
// that can end, its links kept between; twice that, then the next walk.
const OwedTriesMax = 12

// owedFinishes are a mailbox's deletions owed their finish.
func (e *Engine) owedFinishes(mailbox string) []providers.Occurrence {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []providers.Occurrence
	for o := range e.owedFinish[mailbox] {
		out = append(out, o)
	}
	return out
}

// finished forgets a deletion owed its finish.
func (e *Engine) finished(mailbox string, o providers.Occurrence) {
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.owedFinish[mailbox], o)
}

// bodyRefused notes a body's read refused with a 401 now, and answers the
// one before it when it was lately (within two polls): a token refreshed
// since then and refused again is no invalidated token (D33).
func (e *Engine) bodyRefused(mailbox string, now time.Time) (time.Time, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.refused == nil {
		e.refused = map[string]time.Time{}
	}
	prev, ok := e.refused[mailbox]
	e.refused[mailbox] = now
	return prev, ok && now.Sub(prev) <= 2*PollEvery+PollJitter
}

// readOK forgets the failed reads of o.
func (e *Engine) readOK(mailbox string, o providers.Occurrence) {
	k := mailbox + "\x00" + string(o.Kind) + "\x00" + o.Scope() + "\x00" + o.Identifier()
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.unreadable, k)
}

// KeepFor is how long a slow Graph's step keeps for the next what need
// not be read again in it (H7): a folder's page, the place of a folder (the
// first half of a message's ancestry), a message's parent read before its
// body. What authorises an effect is read again in its step: the parent
// after the body, and every claim. keptPageChanges bounds a kept page.
const (
	KeepFor = time.Hour
	// UnauthorizedRefreshes bounds the refreshes 401s make in one poll
	// (D33): past them the poll ends unauthorized.
	UnauthorizedRefreshes = 3
	keptPageChanges       = 128
	keptChangeBytes       = 512
)

type keptPage struct {
	round bool
	link  string
	page  providers.Page
	at    time.Time
	// unit is the nonce of the unit begun from this very page, so its
	// replay is known for the same read (R8); bytes its estimate (R9).
	unit  string
	bytes int64
}

// pageBytes estimates what a kept page holds: every string it holds (its
// two positions' links and tokens, its units' ids, its
// changes' kinds, identifiers, folders, parents and labels), keptChangeBytes
// of fixed size a change, and keptChangeBytes more (the fifth review of
// #310, S5).
func pageBytes(p providers.Page) int64 {
	n := int64(keptChangeBytes)
	for _, pos := range []providers.Position{p.Next, p.Head} {
		n += int64(len(pos.Link) + len(pos.PageToken))
	}
	for _, u := range p.Units {
		n += int64(len(u.ID))
		for _, ch := range u.Changes {
			n += keptChangeBytes + int64(len(ch.Occurrence.Kind)+len(ch.Occurrence.ID)+len(ch.Occurrence.Folder)+len(ch.Parent))
			for _, l := range ch.Labels {
				n += int64(len(l))
			}
		}
	}
	return n
}

// keepPage keeps a page, inside KeptPageBytes for every mailbox: the pages
// kept longest ago go first (R9).
func (e *Engine) keepPage(k string, p keptPage) {
	// The page, and what keeps it: its map key, the request's link and
	// the unit's nonce (the sixth review, U9).
	p.bytes = pageBytes(p.page) + int64(len(k)+len(p.link)+len(p.unit))
	if p.bytes > KeptPageBytes {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.keptPages == nil {
		e.keptPages = map[string]keptPage{}
	}
	if old, ok := e.keptPages[k]; ok {
		e.keptPageBytes -= old.bytes
		delete(e.keptPages, k)
	}
	e.keptPages[k] = p
	e.keptPageBytes += p.bytes
	e.evictPagesLocked(k)
}

// keptPageOf is a page kept for k within KeepFor; one expired is dropped.
func (e *Engine) keptPageOf(k string) (keptPage, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	p, ok := e.keptPages[k]
	if ok && e.now().Sub(p.at) >= KeepFor {
		e.keptPageBytes -= p.bytes
		delete(e.keptPages, k)
		ok = false
	}
	return p, ok
}

// dropPage forgets a kept page, used up or replaced.
func (e *Engine) dropPage(k string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if p, ok := e.keptPages[k]; ok {
		e.keptPageBytes -= p.bytes
		delete(e.keptPages, k)
	}
}

// notePageUnit records the unit begun from a kept page.
func (e *Engine) notePageUnit(k, nonce string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if p, ok := e.keptPages[k]; ok && p.unit == "" {
		// Counted with the page (U9), and the bound kept: the pages kept
		// longest ago, this one aside, go first (V6).
		p.unit = nonce
		p.bytes += int64(len(nonce))
		e.keptPageBytes += int64(len(nonce))
		e.keptPages[k] = p
		e.evictPagesLocked(k)
	}
}

// evictPagesLocked forgets the pages kept longest ago, but keep's, until
// the kept pages are within KeptPageBytes; the caller holds e.mu.
func (e *Engine) evictPagesLocked(keep string) {
	for e.keptPageBytes > KeptPageBytes {
		oldest := ""
		for k, q := range e.keptPages {
			if k != keep && (oldest == "" || q.at.Before(e.keptPages[oldest].at)) {
				oldest = k
			}
		}
		if oldest == "" {
			// It alone is over the bound (a page at the cap and its
			// nonce): it goes too (the eighth review, W7).
			oldest = keep
			if _, ok := e.keptPages[oldest]; !ok {
				return
			}
		}
		e.keptPageBytes -= e.keptPages[oldest].bytes
		delete(e.keptPages, oldest)
		e.counts["page_forgotten"]++
	}
}

type keptPlace struct {
	value string
	class providers.Class
	at    time.Time
}

// keep keeps v at k in m, bounded by memoMax and counted when forgotten.
func keepIn[V any](e *Engine, m *map[string]V, k string, v V) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if *m == nil {
		*m = map[string]V{}
	}
	if _, ok := (*m)[k]; !ok && len(*m) >= memoMax {
		clear(*m)
		e.counts["memo_forgotten"]++
	}
	(*m)[k] = v
}

// ForgetAfter is how long an enclave keeps what it holds of a mailbox it
// does not poll (G10): its account, access token, page sizes, walks of its
// folders, buckets and memos of single messages.
const ForgetAfter = 24 * time.Hour

// forget drops everything this enclave holds of a mailbox (G10).
func (e *Engine) forget(mailbox string) {
	e.mu.Lock()
	delete(e.accounts, mailbox)
	delete(e.ready.domainOf, mailbox) // R14.4
	delete(e.tokens, mailbox)
	delete(e.refused, mailbox)
	delete(e.owedFinish, mailbox)
	delete(e.seen, mailbox)
	if gw := e.walks[mailbox]; gw != nil {
		e.walkBytes -= walkBytesOf(gw)
		delete(e.walks, mailbox)
	}
	for k := range e.limits {
		if strings.HasPrefix(k, mailbox) {
			delete(e.limits, k)
		}
	}
	for k := range e.unreadable {
		if strings.HasPrefix(k, mailbox+"\x00") {
			delete(e.unreadable, k)
		}
	}
	for k := range e.personDone {
		if strings.HasPrefix(k, mailbox+"\x00") {
			delete(e.personDone, k)
		}
	}
	delete(e.rewound, mailbox)
	delete(e.scheduleRetry, mailbox)
	for k := range e.resetsOwed {
		if strings.HasPrefix(k, mailbox+"\x00") {
			delete(e.resetsOwed, k)
		}
	}
	for k := range e.historyTurns {
		if strings.HasPrefix(k, mailbox+"\x00") {
			delete(e.historyTurns, k)
		}
	}
	for _, m := range []map[string]keptPlace{e.keptLinks, e.keptParents} {
		for k := range m {
			if strings.HasPrefix(k, mailbox+"\x00") {
				delete(m, k)
			}
		}
	}
	for k, p := range e.keptPages {
		if strings.HasPrefix(k, mailbox+"\x00") {
			e.keptPageBytes -= p.bytes
			delete(e.keptPages, k)
		}
	}
	delete(e.tallyOwed, mailbox)
	delete(e.tallyRest, mailbox)
	e.counts["mailbox_forgotten"]++
	e.mu.Unlock()
	e.budgets.forget(mailbox)
}

// WalkBytes bounds the walks of Graph folders an enclave keeps, inside its
// providers' memory beside the pool's classes (MemoryBytes, G10); a walk is
// estimated at walkFolderBytes a folder found. KeptPageBytes bounds the
// delta pages kept between steps (H7, R9).
const (
	WalkBytes       = 4 << 20
	walkFolderBytes = 1 << 10
	KeptPageBytes   = 4 << 20
)

// MemoryBytes is the providers' memory an enclave accounts for: the pool's
// classes, the kept walks and the kept pages; inside ProviderBytes.
func MemoryBytes() int64 { return PoolBytes() + WalkBytes + KeptPageBytes }

func walkBytesOf(gw *graphWalks) int64 {
	n := int64(0)
	for _, w := range []*providers.FolderWalk{gw.cur, gw.last} {
		if w != nil {
			n += int64(w.Folders+1) * walkFolderBytes
		}
	}
	return n
}

// keptWalk accounts a mailbox's walks after they changed, before (its
// estimate then): past WalkBytes, the walks of the mailboxes polled
// longest ago are forgotten, counted, and walked again when needed.
func (e *Engine) keptWalk(mailbox string, before int64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	gw := e.walks[mailbox]
	if gw == nil {
		return
	}
	e.walkBytes += walkBytesOf(gw) - before
	for e.walkBytes > WalkBytes {
		oldest, at := "", time.Time{}
		for m := range e.walks {
			if m != mailbox && (oldest == "" || e.seen[m].Before(at)) {
				oldest, at = m, e.seen[m]
			}
		}
		if oldest == "" {
			// Its own walks alone past the bound: kept, since a walk is at
			// most MaxFolders folders.
			return
		}
		e.walkBytes -= walkBytesOf(e.walks[oldest])
		delete(e.walks, oldest)
		e.counts["walk_forgotten"]++
	}
}

// pruneIdle forgets every mailbox this enclave has not polled for
// ForgetAfter (hourly, with the repair).
func (e *Engine) pruneIdle(now time.Time) {
	e.mu.Lock()
	var idle []string
	for m, at := range e.seen {
		if now.Sub(at) >= ForgetAfter {
			idle = append(idle, m)
		}
	}
	e.mu.Unlock()
	for _, m := range idle {
		e.forget(m)
	}
}

// Wait waits for every poll this engine started.
func (e *Engine) Wait() { e.work.Wait() }
