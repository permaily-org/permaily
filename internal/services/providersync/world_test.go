package providersync_test

import (
	"bytes"
	"context"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/inbox"
	"github.com/permaily-org/permaily/internal/keys"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/gmail/gmailtest"
	"github.com/permaily-org/permaily/internal/providers/imap/imaptest"
	"github.com/permaily-org/permaily/internal/providers/providerstest"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/services/mailboxes/mailboxestest"
	"github.com/permaily-org/permaily/internal/services/notices"
	"github.com/permaily-org/permaily/internal/services/providersync"
	"github.com/permaily-org/permaily/internal/services/providersync/providersynctest"
	"github.com/permaily-org/permaily/internal/store"
)

// The engine's tests (ADR 0042, "Tests"): "two enclaves" are two engines,
// each over its own mailboxes service, sharing one store
// (providersynctest.Store, with its cuts) and one store of commits, under
// a played clock. No interleaving rests on a sleep: a cut stops a store
// call, a provider's Before hook stops a provider call, and the clock moves
// only when a test moves it, or when a wait of the engine's (a bucket's)
// plays it forward.

var start = time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)

var bg = context.Background()

type ctxT = context.Context

// playClock is a played clock: timers fire when it is advanced; in auto
// mode a wait (Sleep) advances it by what it waits.
type playClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []*playTimer
	auto   bool
}

type playTimer struct {
	at      time.Time
	f       func()
	stopped bool
}

func (c *playClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *playClock) AfterFunc(d time.Duration, f func()) func() bool {
	c.mu.Lock()
	t := &playTimer{at: c.now.Add(d), f: f}
	if d <= 0 {
		c.mu.Unlock()
		go f()
		return func() bool { return false }
	}
	c.timers = append(c.timers, t)
	c.mu.Unlock()
	return func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		was := !t.stopped
		t.stopped = true
		return was
	}
}

func (c *playClock) Sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	c.mu.Lock()
	auto := c.auto
	c.mu.Unlock()
	if auto {
		c.Advance(d)
		return ctx.Err()
	}
	done := make(chan struct{})
	stop := c.AfterFunc(d, func() { close(done) })
	defer stop()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Advance moves the clock by d and fires the timers it passes, in order.
func (c *playClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	var due []*playTimer
	keep := c.timers[:0]
	for _, t := range c.timers {
		switch {
		case t.stopped:
		case !t.at.After(c.now):
			t.stopped = true
			due = append(due, t)
		default:
			keep = append(keep, t)
		}
	}
	c.timers = keep
	c.mu.Unlock()
	slices.SortFunc(due, func(a, b *playTimer) int { return a.at.Compare(b.at) })
	for _, t := range due {
		t.f()
	}
}

func (c *playClock) setAuto(on bool) {
	c.mu.Lock()
	c.auto = on
	c.mu.Unlock()
}

// lazyScheduler is the mailboxes service's Scheduler before its engine
// exists (the engine needs the service's Importer).
type lazyScheduler struct {
	mu sync.Mutex
	e  *providersync.Engine
}

func (l *lazyScheduler) get() *providersync.Engine {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.e
}

func (l *lazyScheduler) Schedule(ctx context.Context, mailbox string, kind contracts.MailboxKind) error {
	if e := l.get(); e != nil {
		return e.Schedule(ctx, mailbox, kind)
	}
	return nil
}

func (l *lazyScheduler) Unschedule(ctx context.Context, mailbox string) error {
	if e := l.get(); e != nil {
		return e.Unschedule(ctx, mailbox)
	}
	return nil
}

// lazySync is the service's SyncViewer.
type lazySync struct{ l *lazyScheduler }

func (s lazySync) SyncView(ctx context.Context, b inbox.Box, kind contracts.MailboxKind) (contracts.MailboxState, contracts.MailboxSync, error) {
	return s.l.get().SyncView(ctx, b, kind)
}

// tokens always answers the played provider's access token, valid for a
// long time, and counts its refreshes.
type tokens struct {
	mu sync.Mutex
	// token is the access token answered; the fake's when empty.
	token string
	n     int
	err   error
	queue []providerstest.TokenAnswer
}

func (k *tokens) Refresh(ctx context.Context, r providers.Refresh, b providers.Budget) (providers.Refreshed, error) {
	if err := b.Charge(ctx, 1); err != nil {
		return providers.Refreshed{}, err
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	k.n++
	if len(k.queue) > 0 {
		a := k.queue[0]
		k.queue = k.queue[1:]
		return a.Refreshed, a.Err
	}
	if k.err != nil {
		return providers.Refreshed{}, k.err
	}
	tok := providerstest.FakeAccessToken
	if k.token != "" {
		tok = k.token
	}
	return providers.Refreshed{AccessToken: providers.NewSecret(tok), ExpiresAt: start.AddDate(1, 0, 0)}, nil
}

func (k *tokens) count() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.n
}

func (k *tokens) answer(a ...providerstest.TokenAnswer) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.queue = append(k.queue, a...)
}

// queue records the notices the engine queues, as notices.Queue (a
// notice not Fresh refused, as the real queue does).
type queue struct {
	mu    sync.Mutex
	clock *playClock
	got   []notices.Notice
	keys  map[string]bool
	fail  error
}

func (q *queue) Enqueue(_ context.Context, n notices.Notice) error {
	if err := n.Check(); err != nil || !n.Fresh(q.clock.Now()) {
		return notices.ErrInvalid
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.fail != nil {
		return q.fail
	}
	q.got = append(q.got, n)
	if q.keys == nil {
		q.keys = map[string]bool{}
	}
	q.keys[n.Key] = true
	return nil
}

func (q *queue) all() []notices.Notice {
	q.mu.Lock()
	defer q.mu.Unlock()
	return slices.Clone(q.got)
}

func (q *queue) distinct() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.keys)
}

// logs is a log sink both enclaves write to.
type logs struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logs) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *logs) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// world is one deployment: a store, a played clock, the played provider of
// one kind, and its enclaves.
type world struct {
	t        *testing.T
	st       *providersynctest.Store
	commits  *store.MemoryCommits
	keys     *keys.Local
	clock    *playClock
	accounts *mailboxestest.Accounts
	fake     *providerstest.Fake
	kind     contracts.MailboxKind
	tokens   *tokens
	queue    *queue
	logs     *logs
	cfg      providers.Config
	ready    func(contracts.MailboxKind) bool
	// history is how many days back a mailbox made by connect reads.
	history int
	// hooks change what the played provider answers, per method.
	hooks hooks
	// real, when set, is a played server and its real adapter, in place of
	// the fake (real_test.go).
	real *played
	// realID is the mailbox a real-adapter test connected.
	realID string
}

// hooks are a test's changes to the played provider's answers: each, when
// set, answers in place of the fake (which it may call through src).
type hooks struct {
	mu        sync.Mutex
	live      func(src providers.Source, ctx context.Context, r providers.LiveRequest) (providers.Page, error)
	enumerate func(src providers.Source, ctx context.Context, r providers.EnumerateRequest) (providers.Page, error)
	raw       func(src providers.Source, ctx context.Context, o providers.Occurrence, buf []byte) (providers.Fetched, error)
	evidence  func(src providers.Source, ctx context.Context, s providers.Scope, os []providers.Occurrence) ([]providers.Evidence, error)
	folders   func(src providers.Source, ctx context.Context) (providers.FolderList, error)
}

func (h *hooks) set(f func(h *hooks)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	f(h)
}

func (h *hooks) get() hooks {
	h.mu.Lock()
	defer h.mu.Unlock()
	return hooks{live: h.live, enumerate: h.enumerate, raw: h.raw, evidence: h.evidence, folders: h.folders}
}

// hookedAdapter is the fake's adapter with the world's hooks.
type hookedAdapter struct {
	providers.Adapter
	h *hooks
}

func (a hookedAdapter) Open(ctx context.Context, c providers.Credential, b providers.Budget) (providers.Source, error) {
	src, err := a.Adapter.Open(ctx, c, b)
	if err != nil {
		return nil, err
	}
	return hookedSource{Source: src, h: a.h}, nil
}

type hookedSource struct {
	providers.Source
	h *hooks
}

func (s hookedSource) Live(ctx context.Context, r providers.LiveRequest) (providers.Page, error) {
	if f := s.h.get().live; f != nil {
		return f(s.Source, ctx, r)
	}
	return s.Source.Live(ctx, r)
}

func (s hookedSource) Enumerate(ctx context.Context, r providers.EnumerateRequest) (providers.Page, error) {
	if f := s.h.get().enumerate; f != nil {
		return f(s.Source, ctx, r)
	}
	return s.Source.Enumerate(ctx, r)
}

func (s hookedSource) Raw(ctx context.Context, o providers.Occurrence, buf []byte) (providers.Fetched, error) {
	if f := s.h.get().raw; f != nil {
		return f(s.Source, ctx, o, buf)
	}
	return s.Source.Raw(ctx, o, buf)
}

func (s hookedSource) Evidence(ctx context.Context, sc providers.Scope, os []providers.Occurrence) ([]providers.Evidence, error) {
	if f := s.h.get().evidence; f != nil {
		return f(s.Source, ctx, sc, os)
	}
	return s.Source.Evidence(ctx, sc, os)
}

func (s hookedSource) Folders(ctx context.Context) (providers.FolderList, error) {
	if f := s.h.get().folders; f != nil {
		return f(s.Source, ctx)
	}
	return s.Source.Folders(ctx)
}

func newWorld(t *testing.T, kind contracts.MailboxKind) *world {
	t.Helper()
	k, err := keys.NewLocal()
	if err != nil {
		t.Fatal(err)
	}
	c := &playClock{now: start, auto: true}
	w := &world{
		t: t, st: providersynctest.NewStore(t), commits: store.NewMemoryCommits(), keys: k, clock: c,
		accounts: mailboxestest.NewAccounts(), kind: kind, tokens: &tokens{}, queue: &queue{clock: c}, logs: &logs{}, history: 30,
	}
	w.st.Now = c.Now
	w.fake = providerstest.NewFake(t, kind)
	w.cfg = providers.Closed()
	w.cfg.Open, w.cfg.GoogleClientID = true, "client.apps.googleusercontent.com"
	if kind == contracts.MailboxOutlook {
		w.cfg.OutlookOpen, w.cfg.MicrosoftClientID = true, "00000000-0000-0000-0000-000000000000"
	}
	w.st.Forbid(providerstest.FakeAccessToken, providerstest.FakeAppPassword)
	return w
}

// enclave is one enclave: its mailboxes service and its engine.
type enclave struct {
	*providersync.Engine
	mb   *mailboxes.Service
	pool *providersync.Pool
}

// enclave starts an enclave of the world, its buckets filled by a minute
// of the clock (they start empty, G16).
func (w *world) enclave() *enclave {
	w.t.Helper()
	return w.enclaveWith(nil)
}

func (w *world) enclaveWith(change func(*providersync.Config)) *enclave {
	w.t.Helper()
	lazy := &lazyScheduler{}
	records := &store.Anchored{Records: w.st.Memory, Commits: w.commits, OnlyNewest: true, Strict: true, Now: w.clock.Now}
	mb, err := mailboxes.New(mailboxes.Config{
		Records: records, Storage: w.st, Keys: w.keys, Accounts: w.accounts, Notifier: &mailboxestest.Notices{},
		Domain: "inbox.permaily.test", Now: w.clock.Now, Providers: w.cfg, Scheduler: lazy, Sync: lazySync{lazy},
		Log: slog.New(slog.NewJSONHandler(w.logs, nil)),
	})
	if err != nil {
		w.t.Fatal(err)
	}
	cfg := providersync.Config{
		Entries: w.st, Keys: w.keys, Importer: mb.Importer(), Grants: mb,
		Adapters: map[contracts.MailboxKind]providers.Adapter{w.kind: hookedAdapter{Adapter: w.fake.Adapter(), h: &w.hooks}},
		Tokens:   w.tokens, Notices: w.queue, Clock: w.clock, Ready: w.ready,
		IMAPHosts: []providers.IMAPHost{{ID: providerstest.FakeIMAPHost, Brand: "Fastmail", Host: "imap.fastmail.com", FailureDomain: "fastmail"}},
		Index:     w.index,
		Reader:    inbox.NewReaderAt(w.st, w.clock.Now),
		Log:       slog.New(slog.NewJSONHandler(w.logs, nil)),
	}
	if w.real != nil {
		// The real adapter as pull request 9 composes it: unwrapped, so
		// its optional interfaces (providers.FolderWalker) reach the engine.
		cfg.Adapters[w.kind] = w.real.adapter
		cfg.IMAPHosts = append(cfg.IMAPHosts, providers.IMAPHost{ID: imaptest.HostID, Brand: "Played", Host: imaptest.HostName, FailureDomain: "played"})
	}
	if change != nil {
		change(&cfg)
	}
	e, err := providersync.New(cfg)
	if err != nil {
		w.t.Fatal(err)
	}
	lazy.mu.Lock()
	lazy.e = e
	lazy.mu.Unlock()
	return &enclave{Engine: e, mb: mb, pool: e.Pool()}
}

// index lists the mailboxes index (ADR 0026's "mailboxes" partition), as
// pull request 9 composes it.
func (w *world) index(ctx context.Context, after string, limit int) ([]string, error) {
	page, err := w.st.Memory.ListEntries(ctx, "mailboxes", "", after, limit)
	if err != nil {
		return nil, err
	}
	out := make([]string, len(page))
	for i, e := range page {
		out[i] = e.Key
	}
	return out, nil
}

// fill lets the buckets fill: they start empty when an enclave starts.
func (w *world) fill() { w.clock.Advance(time.Minute) }

const account = "acc_ada"

func caller() mailboxes.Caller {
	return mailboxes.Caller{Account: account, ConfirmedUntil: start.AddDate(1, 0, 0)}
}

// subject is the played mailbox's provider account.
func (w *world) subject() providers.Subject {
	switch w.kind {
	case contracts.MailboxOutlook:
		return providers.Subject{Kind: contracts.MailboxOutlook, Tenant: "tid-1", Object: "oid-1"}
	case contracts.MailboxIMAP:
		if w.real != nil {
			return providers.Subject{Kind: contracts.MailboxIMAP, Host: imaptest.HostID, ID: strings.ToLower(imaptest.Username)}
		}
		return providers.Subject{Kind: contracts.MailboxIMAP, Host: providerstest.FakeIMAPHost, ID: strings.ToLower(providerstest.FakeIMAPUser)}
	}
	return providers.Subject{Kind: contracts.MailboxGmail, ID: "google-sub-1"}
}

// grant is the grant connecting writes.
func (w *world) grant() mailboxes.Grant {
	switch w.kind {
	case contracts.MailboxIMAP:
		if w.real != nil {
			a := imaptest.Account()
			return mailboxes.Grant{IMAP: &a, GrantedAt: w.clock.Now()}
		}
		return mailboxes.Grant{IMAP: &providers.IMAPAccount{Host: providerstest.FakeIMAPHost, Username: providerstest.FakeIMAPUser, AppPassword: providers.NewSecret(providerstest.FakeAppPassword)}, GrantedAt: w.clock.Now()}
	case contracts.MailboxOutlook:
		return mailboxes.Grant{RefreshToken: providers.NewSecret("M.refresh-token"), Scopes: []string{"mail.read"}, GrantedAt: w.clock.Now()}
	}
	return mailboxes.Grant{RefreshToken: providers.NewSecret("1//refresh-token"), Scopes: []string{"https://www.googleapis.com/auth/gmail.readonly"}, GrantedAt: w.clock.Now()}
}

// connect makes a provider mailbox through the mailboxes service, Gmail's
// baseline read from the played provider first (H6).
func (w *world) connect(e *enclave) string {
	w.t.Helper()
	n := mailboxes.NewProvider{
		Kind: w.kind, Subject: w.subject(), HistoryDays: w.history, Label: "Mail", Grant: w.grant(),
		Standing: func(context.Context) error { return nil },
	}
	if w.kind == contracts.MailboxGmail {
		n.Baseline = func(context.Context) (uint64, error) {
			adapter, cred := w.fake.Adapter(), w.fake.Credential()
			if w.real != nil {
				adapter, cred = w.real.adapter, providers.Credential{Kind: contracts.MailboxGmail, AccessToken: providers.NewSecret(gmailtest.AccessToken)}
			}
			src, err := adapter.Open(bg, cred, &providerstest.Budget{})
			if err != nil {
				return 0, err
			}
			defer src.Close()
			p, err := src.Baseline(bg, providers.Scope{Kind: contracts.MailboxGmail})
			return p.HistoryID, err
		}
	}
	m, err := e.mb.ConnectProvider(bg, caller(), n)
	if err != nil {
		w.t.Fatalf("connect: %v", err)
	}
	return m.ID
}

// poll runs one poll of the mailbox in e and fails the test when it does
// not end with want ("" for any).
func (w *world) poll(e *enclave, id string, want ...providers.Outcome) providers.Outcome {
	w.t.Helper()
	got := e.PollNow(bg, id)
	if len(want) > 0 && !slices.Contains(want, got) {
		w.t.Fatalf("poll: %q, want one of %v", got, want)
	}
	return got
}

// settle polls until a poll changes nothing more, at most n times.
func (w *world) settle(e *enclave, id string, n int) {
	w.t.Helper()
	for range n {
		w.poll(e, id)
		w.clock.Advance(providersync.PollEvery)
	}
}

// messages are the copies a mailbox holds.
func (w *world) messages(id string) []store.Message {
	w.t.Helper()
	var out []store.Message
	before := ""
	for {
		msgs, err := w.st.ListMessages(bg, id, 1000, before)
		if err != nil {
			w.t.Fatal(err)
		}
		out = append(out, msgs...)
		if len(msgs) < 1000 {
			return out
		}
		before = msgs[len(msgs)-1].ID
	}
}

// box opens the mailbox as a step does.
func (w *world) box(e *enclave, id string) mailboxes.ProviderBox {
	w.t.Helper()
	b, err := e.mb.Importer().OpenProvider(bg, id)
	if err != nil {
		w.t.Fatalf("open: %v", err)
	}
	return b
}

// claim reads the claim of o.
func (w *world) claim(e *enclave, id string, o providers.Occurrence) *mailboxes.ProviderClaim {
	w.t.Helper()
	c, err := e.mb.Importer().Read(bg, w.box(e, id), o)
	if err != nil {
		return nil
	}
	return c
}

// count counts the provider calls of a method the fake answered.
func (w *world) calls(method string) int {
	n := 0
	for _, c := range w.fake.Calls() {
		if c.Method == method {
			n++
		}
	}
	return n
}

// occurrenceStored says whether the claim of o is stored with a copy that
// is there.
func (w *world) stored(e *enclave, id string, o providers.Occurrence) bool {
	w.t.Helper()
	c := w.claim(e, id, o)
	if c == nil || c.State != mailboxes.ClaimStored {
		return false
	}
	_, err := w.st.Item(bg, id, c.Message)
	return err == nil
}

// body reads a copy's raw bytes.
func (w *world) body(id, message string) []byte {
	w.t.Helper()
	_, raw, err := w.st.GetMessage(bg, id, message)
	if err != nil {
		return nil
	}
	return raw
}
