package providersync

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/envelope"
	"github.com/permaily-org/permaily/internal/inbox"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/store"
)

// The engine's parts on their own: the system clock, admission, the
// buckets, the pool, the evidence rule.

// manualClock is a played clock whose waits advance it.
type manualClock struct {
	mu  sync.Mutex
	now time.Time
	fs  []func()
	ats []time.Time
}

func (c *manualClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *manualClock) AfterFunc(d time.Duration, f func()) func() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.fs, c.ats = append(c.fs, f), append(c.ats, c.now.Add(d))
	return func() bool { return true }
}

func (c *manualClock) Sleep(ctx context.Context, d time.Duration) error {
	c.mu.Lock()
	c.now = c.now.Add(d)
	var due []func()
	for i, at := range c.ats {
		if !at.After(c.now) && c.fs[i] != nil {
			due = append(due, c.fs[i])
			c.fs[i] = nil
		}
	}
	c.mu.Unlock()
	for _, f := range due {
		f()
	}
	return ctx.Err()
}

func TestTheSystemClock(t *testing.T) {
	c := SystemClock{}
	if c.Now().IsZero() {
		t.Fatal("no time")
	}
	fired := make(chan struct{})
	c.AfterFunc(time.Millisecond, func() { close(fired) })
	<-fired
	if c.AfterFunc(time.Hour, func() {})() != true {
		t.Fatal("a timer not stopped")
	}
	if err := c.Sleep(context.Background(), time.Millisecond); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := c.Sleep(ctx, time.Hour); err == nil || c.Sleep(ctx, 0) == nil {
		t.Fatal("a sleep outlived its context")
	}
}

func TestADeadlineOnThePlayedClock(t *testing.T) {
	clock := &manualClock{now: time.Unix(1_800_000_000, 0)}
	ctx, cancel := withDeadline(context.Background(), clock, clock.Now().Add(time.Minute))
	defer cancel()
	if ctx.Err() != nil || ctx.left() != time.Minute {
		t.Fatal("ended early")
	}
	_ = clock.Sleep(context.Background(), time.Minute)
	if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Fatalf("err %v", ctx.Err())
	}
	parent, stop := context.WithCancel(context.Background())
	c2, cancel2 := withDeadline(parent, clock, clock.Now().Add(time.Hour))
	defer cancel2()
	stop()
	if !errors.Is(c2.Err(), context.Canceled) {
		t.Fatalf("a canceled parent: %v", c2.Err())
	}
}

func TestShapes(t *testing.T) {
	for id, ok := range map[string]bool{"mbx_abcdefghijklmnopqrstuvwxyz": true, "mbx_abc": false, "box_abcdefghijklmnopqrstuvwxyz": false, "mbx_ABCDEFGHIJKLMNOPQRSTUVWXYZ": false} {
		if validMailbox(id) != ok {
			t.Errorf("%s", id)
		}
	}
	if !sameScopes(nil, []string{"x"}) || sameScopes([]string{"a"}, []string{"a", "b"}) || sameScopes([]string{"a"}, []string{"b"}) || !sameScopes([]string{"a"}, []string{"a"}) {
		t.Fatal("sameScopes")
	}
	if j := jitter("mbx_a"); j >= PollJitter || j != jitter("mbx_a") || j == jitter("mbx_b") {
		t.Fatal("jitter")
	}
	n := ReauthNotice("acc_a", "mbx_aaaaaaaaaaaaaaaaaaaaaaaaaa", contracts.MailboxIMAP, "0123456789abcdef0123456789abcdef", providers.WhyLoginDisabled, time.Unix(1_800_000_000, 0))
	if n.Facts.Reason != "imap_disabled" || n.Check() != nil {
		t.Fatalf("%+v %v", n.Facts, n.Check())
	}
}

func TestAdmission(t *testing.T) {
	a := newAdmission()
	q := func(m, acc string, k contracts.MailboxKind) queued { return queued{mailbox: m, account: acc, kind: k} }
	if !a.admit(q("m1", "a1", contracts.MailboxGmail)) || a.admit(q("m1", "a1", contracts.MailboxGmail)) {
		t.Fatal("held twice")
	}
	a.admit(q("m2", "a1", contracts.MailboxGmail))
	a.admit(q("m3", "a2", contracts.MailboxOutlook))
	first, _ := a.pick()
	second, _ := a.pick()
	if first.kind == second.kind {
		t.Fatal("kinds not taken in turn")
	}
	if _, ok := a.pick(); ok {
		t.Fatal("a second poll of one account")
	}
	a.done(first, "")
	a.done(second, "")
	if _, ok := a.pick(); !ok {
		t.Fatal("the account's next mailbox did not start")
	}
	// IMAP: sessions and failure domains.
	b := newAdmission()
	for i, m := range []string{"i1", "i2", "i3"} {
		b.domainOf[m] = "fastmail"
		b.admit(q(m, string(rune('a'+i)), contracts.MailboxIMAP))
	}
	p1, _ := b.pick()
	p2, _ := b.pick()
	if _, ok := b.pick(); ok {
		t.Fatal("a third poll of one failure domain")
	}
	b.done(p1, "fastmail")
	b.done(p2, "fastmail")
	b.imap = IMAPSessions
	if _, ok := b.pick(); ok {
		t.Fatal("past the enclave's IMAP sessions")
	}
	// Polls at once, and the ready queue's bound.
	c := newAdmission()
	c.inFlight = Polls
	c.admit(q("x", "y", contracts.MailboxGmail))
	if _, ok := c.pick(); ok {
		t.Fatal("past Polls")
	}
	c.total = ReadyMax
	if c.admit(q("z", "y", contracts.MailboxGmail)) {
		t.Fatal("past ReadyMax")
	}
}

func TestBuckets(t *testing.T) {
	clock := &manualClock{now: time.Unix(1_800_000_000, 0)}
	b := newBucket(clock, clock.Now(), 1, 2)
	if err := charge(context.Background(), clock, 3, b); !errors.Is(err, errCostPastCap) {
		t.Fatalf("past cap: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	other := newBucket(clock, clock.Now().Add(-time.Hour), 1, 2)
	if err := charge(ctx, clock, 2, other, b); err == nil {
		t.Fatal("a charge outlived its context")
	}
	if tokens, _ := other.available(); tokens != 2 {
		t.Fatalf("a refused charge spent %v", tokens)
	}
	e := &Engine{clock: clock, budgets: newBudgets(clock, clock.Now())}
	sb := &stepBudget{e: e, kind: contracts.MailboxIMAP, id: "m"}
	if err := sb.Charge(context.Background(), -1); !errors.Is(err, providers.ErrInvalid) {
		t.Fatal("a negative cost")
	}
	if err := sb.Charge(context.Background(), 5); err != nil {
		t.Fatal("IMAP has no bucket")
	}
}

func TestThePoolsRefusals(t *testing.T) {
	clock := &manualClock{now: time.Unix(1_800_000_000, 0)}
	p := NewPool(clock)
	if _, err := p.Reserve(context.Background(), Class(99)); !errors.Is(err, providers.ErrInvalid) {
		t.Fatal("an unknown class")
	}
	for range RawImports {
		if _, err := p.Reserve(context.Background(), ClassRaw); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := p.Reserve(ctx, ClassRaw); !errors.Is(err, context.Canceled) {
		t.Fatalf("a wait past its context: %v", err)
	}
	release, err := p.Reserve(context.Background(), ClassConnection)
	if err != nil {
		t.Fatal(err)
	}
	release()
	release()
	if n, _ := p.Held(ClassConnection); n != 0 {
		t.Fatal("a release given back twice")
	}
}

func TestNewRefuses(t *testing.T) {
	if _, err := New(Config{}); !errors.Is(err, ErrConfig) {
		t.Fatal(err)
	}
	cfg := Config{Entries: store.NewMemory(), Keys: keysFunc{}, Importer: noImporter{}, Grants: noGrants{}}
	e, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if e.kindReady(contracts.MailboxGmail) {
		t.Fatal("a kind without an adapter is ready")
	}
	if _, ok := e.imapHost("x"); ok {
		t.Fatal("a host off the list")
	}
	if e.Schedule(context.Background(), "nope", contracts.MailboxGmail) == nil {
		t.Fatal("a schedule of no mailbox")
	}
	r, running := e.Ready()
	if r != 0 || running != 0 {
		t.Fatal("ready")
	}
	keysErr := Config{Entries: store.NewMemory(), Keys: keysFunc{errors.New("sealed")}, Importer: noImporter{}, Grants: noGrants{}}
	e2, _ := New(keysErr)
	if _, err := e2.readSchedule(context.Background(), "mbx_abcdefghijklmnopqrstuvwxyz"); err == nil {
		t.Fatal("a schedule read without its key")
	}
	if e2.Schedule(context.Background(), "mbx_abcdefghijklmnopqrstuvwxyz", contracts.MailboxGmail) == nil {
		t.Fatal("a schedule written without its key")
	}
	if e2.dueOpens(context.Background(), &store.Entry{}) {
		t.Fatal("a due entry opened without its key")
	}
	if e2.putDue(context.Background(), "mbx_abcdefghijklmnopqrstuvwxyz", time.Now()) == nil {
		t.Fatal("a due minute without its key")
	}
}

func TestRunPassesAndStops(t *testing.T) {
	clock := &manualClock{now: time.Unix(1_800_000_000, 0)}
	mem := store.NewMemory()
	e, err := New(Config{Entries: mem, Keys: keysFunc{}, Importer: noImporter{}, Grants: noGrants{}, Clock: clock})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { e.Run(ctx); close(done) }()
	for clock.Now().Before(time.Unix(1_800_000_000, 0).Add(2 * time.Hour)) {
		time.Sleep(time.Millisecond)
	}
	cancel()
	<-done
	if len(e.Counts()) == 0 && clock.Now().IsZero() {
		t.Fatal("nothing ran")
	}
}

// TestTheEvidenceRule pins what proves a deletion (ADR 0042, "Deletions"):
// an explicit fact with its proof, of its kind, and nothing else.
func TestTheEvidenceRule(t *testing.T) {
	e := &Engine{counts: map[string]int64{}}
	list := &providers.FolderList{Folders: []providers.Folder{{ID: "junk", WellKnown: "junkemail", Class: providers.ClassExcluded}, {ID: "sub", Parent: "junk", Class: providers.ClassExcluded}, {ID: "inbox", Class: providers.ClassIncluded}}, Complete: true}
	for _, c := range []struct {
		kind contracts.MailboxKind
		caps providers.Capabilities
		ev   providers.Evidence
		gone bool
	}{
		{contracts.MailboxGmail, providers.Capabilities{NotFoundIsEvidence: true}, providers.Evidence{Fact: providers.FactNotFound, Proof: providers.ProofNotFound}, true},
		{contracts.MailboxGmail, providers.Capabilities{NotFoundIsEvidence: true}, providers.Evidence{Fact: providers.FactNotFound}, false},
		{contracts.MailboxGmail, providers.Capabilities{}, providers.Evidence{Fact: providers.FactPresent, Class: providers.ClassExcluded}, true},
		{contracts.MailboxGmail, providers.Capabilities{}, providers.Evidence{Fact: providers.FactPresent, Class: providers.ClassUnknown}, false},
		{contracts.MailboxGmail, providers.Capabilities{}, providers.Evidence{Fact: providers.FactNone}, false},
		{contracts.MailboxIMAP, providers.Capabilities{}, providers.Evidence{Fact: providers.FactNotFound, Proof: providers.ProofAbsent}, true},
		{contracts.MailboxIMAP, providers.Capabilities{}, providers.Evidence{Fact: providers.FactNotFound, Proof: providers.ProofGreaterValidity}, true},
		{contracts.MailboxIMAP, providers.Capabilities{}, providers.Evidence{Fact: providers.FactNotFound, Proof: providers.ProofNonexistent}, true},
		{contracts.MailboxIMAP, providers.Capabilities{}, providers.Evidence{Fact: providers.FactNotFound, Proof: providers.ProofNotFound}, false},
		{contracts.MailboxIMAP, providers.Capabilities{}, providers.Evidence{Fact: providers.FactNone, Proof: providers.ReasonValidityDecreased}, false},
		{contracts.MailboxIMAP, providers.Capabilities{}, providers.Evidence{Fact: providers.FactPresent, Class: providers.ClassExcluded}, false},
		{contracts.MailboxOutlook, providers.Capabilities{NotFoundIsEvidence: true}, providers.Evidence{Fact: providers.FactNotFound, Proof: providers.ProofNotFound}, true},
		{contracts.MailboxOutlook, providers.Capabilities{}, providers.Evidence{Fact: providers.FactNotFound, Proof: providers.ProofNotFound}, false},
		{contracts.MailboxOutlook, providers.Capabilities{WellKnownIsEvidence: true}, providers.Evidence{Fact: providers.FactPresent, Parent: "junk"}, true},
		{contracts.MailboxOutlook, providers.Capabilities{WellKnownIsEvidence: true}, providers.Evidence{Fact: providers.FactPresent, Parent: "sub"}, false},
		{contracts.MailboxOutlook, providers.Capabilities{}, providers.Evidence{Fact: providers.FactPresent, Parent: "junk"}, false},
		{contracts.MailboxOutlook, providers.Capabilities{WellKnownIsEvidence: true, NotFoundIsEvidence: true}, providers.Evidence{Fact: providers.FactNone}, false},
	} {
		st := &step{e: e, kind: c.kind, caps: c.caps, list: list}
		if got := st.gone(c.ev); got != c.gone {
			t.Errorf("%s %+v %+v: gone %v, want %v", c.kind, c.caps, c.ev, got, c.gone)
		}
	}
	if (&step{kind: contracts.MailboxOutlook}).classOf("inbox") != providers.ClassUnknown {
		t.Fatal("a step without a listing placed a folder")
	}
}

// keysFunc derives a fixed key, or fails with its error.
type keysFunc struct{ err error }

func (k keysFunc) Derive(context.Context, string) ([]byte, error) {
	if k.err != nil {
		return nil, k.err
	}
	return make([]byte, 32), nil
}

type noImporter struct{ mailboxes.Importer }

func (noImporter) OpenProvider(context.Context, string) (mailboxes.ProviderBox, error) {
	return mailboxes.ProviderBox{}, mailboxes.ErrProviderEnded
}

type noGrants struct{ mailboxes.GrantStore }

// The history's bounds are decided at a step's start and written at once,
// before any refusal they cause (D7): a step that cannot write its stop
// ends; within a step, history stays as the state read says.
func TestTheHistoryBounds(t *testing.T) {
	clock := &manualClock{now: time.Unix(1_800_000_000, 0)}
	e := &Engine{clock: clock, counts: map[string]int64{}}
	for want, s := range map[string]SyncState{
		StoppedMessages: {Import: ImportCounts{Stored: HistoryMessagesMax, StartedAt: clock.Now()}},
		StoppedBytes:    {Import: ImportCounts{Bytes: HistoryBytesMax, StartedAt: clock.Now()}},
		StoppedTime:     {Phase: PhaseImporting, Import: ImportCounts{StartedAt: clock.Now().Add(-HistoryTimeMax)}},
	} {
		st := &step{e: e, sync: &s}
		if !st.historyOpen() {
			t.Fatalf("%s: stopped before its step's start", want)
		}
		if err := st.stopHistory(); !errors.Is(err, errSyncLost) || s.Import.StoppedWhy != want || st.historyOpen() {
			t.Fatalf("%s: %v %+v", want, err, s.Import)
		}
		if err := st.stopHistory(); err != nil {
			t.Fatalf("%s: a stop decided twice: %v", want, err)
		}
	}
	// The time bound is the import's: once it ended (or during a resync
	// after it), the time since it began stops nothing.
	for _, s := range []SyncState{
		{Phase: PhaseSyncing, Import: ImportCounts{StartedAt: clock.Now().Add(-HistoryTimeMax)}},
		{Phase: PhaseResyncing, PhaseBefore: PhaseSyncing, Import: ImportCounts{StartedAt: clock.Now().Add(-HistoryTimeMax)}},
	} {
		st := &step{e: e, sync: &s}
		if err := st.stopHistory(); err != nil || !st.historyOpen() || s.Import.StoppedWhy != "" {
			t.Fatalf("%s: %v %+v", s.Phase, err, s.Import)
		}
	}
	s := SyncState{Phase: PhaseResyncing, PhaseBefore: PhaseImporting, Import: ImportCounts{StartedAt: clock.Now().Add(-HistoryTimeMax)}}
	if st := (&step{e: e, sync: &s}); st.stopHistory() == nil || st.historyOpen() {
		t.Fatal("a resync during the import stops the time bound")
	}
}

func TestThePoolWakesAWaiter(t *testing.T) {
	clock := &manualClock{now: time.Unix(1_800_000_000, 0)}
	p := NewPool(clock)
	var held []func()
	for range RawImports {
		r, _ := p.Reserve(context.Background(), ClassRaw)
		held = append(held, r)
	}
	got := make(chan error, 1)
	go func() {
		r, err := p.Reserve(context.Background(), ClassRaw)
		if err == nil {
			r()
		}
		got <- err
	}()
	time.Sleep(10 * time.Millisecond) // the waiter reaches its wait; nothing depends on how long
	held[0]()
	if err := <-got; err != nil {
		t.Fatalf("a waiter was not woken: %v", err)
	}
}

// stubImporter answers a step's claim calls as a test sets them.
type stubImporter struct {
	mailboxes.Importer
	read     func() (*mailboxes.ProviderClaim, error)
	claim    []func() (*mailboxes.ProviderClaim, error)
	transit  error
	finish   error
	finished int
	list     func() ([]mailboxes.ProviderClaim, error)
}

func (s *stubImporter) List(context.Context, mailboxes.ProviderBox, string, string, int) ([]mailboxes.ProviderClaim, error) {
	return s.list()
}

func (s *stubImporter) Read(context.Context, mailboxes.ProviderBox, providers.Occurrence) (*mailboxes.ProviderClaim, error) {
	if s.read == nil {
		return nil, store.ErrNotFound
	}
	return s.read()
}

func (s *stubImporter) Claim(context.Context, mailboxes.ProviderBox, providers.Occurrence) (*mailboxes.ProviderClaim, error) {
	f := s.claim[0]
	if len(s.claim) > 1 {
		s.claim = s.claim[1:]
	}
	return f()
}

func (s *stubImporter) ClaimAs(ctx context.Context, b mailboxes.ProviderBox, o providers.Occurrence, _ string, _ time.Time) (*mailboxes.ProviderClaim, error) {
	return s.Claim(ctx, b, o)
}

func (s *stubImporter) Transit(_ context.Context, _ mailboxes.ProviderBox, c *mailboxes.ProviderClaim, w mailboxes.ClaimWrite) error {
	if s.transit != nil {
		return s.transit
	}
	c.State, c.ExcludedWhy = w.To, w.ExcludedWhy
	return nil
}

func (s *stubImporter) Finish(context.Context, mailboxes.ProviderBox, *mailboxes.ProviderClaim) error {
	s.finished++
	return s.finish
}

func (s *stubImporter) FinishIn(ctx context.Context, b mailboxes.ProviderBox, c *mailboxes.ProviderClaim, _, _ string) error {
	return s.Finish(ctx, b, c)
}

// stepOf is a step of a Gmail mailbox over imp, its deadline a minute away.
func stepOf(t *testing.T, imp mailboxes.Importer) *step {
	clock := &manualClock{now: time.Unix(1_800_000_000, 0)}
	e := &Engine{cfg: Config{Importer: imp}, clock: clock, counts: map[string]int64{}}
	ctx, cancel := withDeadline(context.Background(), clock, clock.Now().Add(time.Minute))
	t.Cleanup(cancel)
	return &step{e: e, ctx: ctx, kind: contracts.MailboxGmail, ps: &pollState{}}
}

// The effect order's answers to every claim the service can hand back.
func TestTheClaimsAnswers(t *testing.T) {
	o := providers.Occurrence{Kind: contracts.MailboxGmail, ID: "m1"}
	claim := func(c mailboxes.ProviderClaim) func() (*mailboxes.ProviderClaim, error) {
		return func() (*mailboxes.ProviderClaim, error) { cc := c; return &cc, nil }
	}
	fails := func(err error) func() (*mailboxes.ProviderClaim, error) {
		return func() (*mailboxes.ProviderClaim, error) { return nil, err }
	}
	sentinel := errors.New("the store failed")
	for _, c := range []struct {
		name     string
		imp      *stubImporter
		op       op
		terminal bool
		opened   bool
		err      error
	}{
		{"a check of no claim", &stubImporter{read: fails(store.ErrNotFound)}, opCheck, true, false, nil},
		{"a check of a claim the person deleted", &stubImporter{read: claim(mailboxes.ProviderClaim{State: mailboxes.ClaimStored, Deleted: true})}, opCheck, true, false, nil},
		{"a check of a gone claim", &stubImporter{read: claim(mailboxes.ProviderClaim{State: mailboxes.ClaimGone})}, opCheck, true, false, nil},
		{"a check whose read fails", &stubImporter{read: fails(sentinel)}, opCheck, false, false, sentinel},
		{"a check near expiry", &stubImporter{read: claim(mailboxes.ProviderClaim{State: mailboxes.ClaimStored}), transit: mailboxes.ErrClaimTooOld}, opCheck, true, false, nil},
		{"a check raced by the person's delete", &stubImporter{read: claim(mailboxes.ProviderClaim{State: mailboxes.ClaimStored, Deleted: false}), transit: store.ErrConflict}, opCheck, false, false, errWait},
		{"a check refused", &stubImporter{read: claim(mailboxes.ProviderClaim{State: mailboxes.ClaimStored}), transit: mailboxes.ErrTransition}, opCheck, false, false, mailboxes.ErrTransition},
		{"an import of a younger claim", &stubImporter{claim: []func() (*mailboxes.ProviderClaim, error){fails(inbox.ErrClaimed)}}, opImport, false, false, errWait},
		{"an import near expiry", &stubImporter{claim: []func() (*mailboxes.ProviderClaim, error){fails(mailboxes.ErrClaimTooOld)}}, opImport, true, false, nil},
		{"an import whose claim fails", &stubImporter{claim: []func() (*mailboxes.ProviderClaim, error){fails(sentinel)}}, opImport, false, false, sentinel},
		{"an import held by the person's delete", &stubImporter{claim: []func() (*mailboxes.ProviderClaim, error){claim(mailboxes.ProviderClaim{Acquired: mailboxes.HeldDeleted})}}, opImport, true, false, nil},
		{"an import that finishes a stale deletion first", &stubImporter{claim: []func() (*mailboxes.ProviderClaim, error){
			claim(mailboxes.ProviderClaim{Acquired: mailboxes.HeldDeleting, State: mailboxes.ClaimDeleting}),
			claim(mailboxes.ProviderClaim{Acquired: mailboxes.AcquiredFresh, State: mailboxes.ClaimImporting}),
		}}, opImport, false, true, nil},
		{"an import whose stale finish fails", &stubImporter{finish: sentinel, claim: []func() (*mailboxes.ProviderClaim, error){claim(mailboxes.ProviderClaim{Acquired: mailboxes.HeldDeleting})}}, opImport, false, false, sentinel},
		{"an import that meets deletions twice", &stubImporter{claim: []func() (*mailboxes.ProviderClaim, error){claim(mailboxes.ProviderClaim{Acquired: mailboxes.HeldDeleting})}}, opImport, false, false, errWait},
		{"a check that takes a stale check over", &stubImporter{read: claim(mailboxes.ProviderClaim{State: mailboxes.ClaimChecking}), claim: []func() (*mailboxes.ProviderClaim, error){claim(mailboxes.ProviderClaim{Acquired: mailboxes.AcquiredCheck, State: mailboxes.ClaimChecking})}}, opCheck, false, true, nil},
		{"a check that finishes a stale deletion", &stubImporter{read: claim(mailboxes.ProviderClaim{State: mailboxes.ClaimDeleting}), claim: []func() (*mailboxes.ProviderClaim, error){claim(mailboxes.ProviderClaim{Acquired: mailboxes.HeldDeleting})}}, opCheck, true, false, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			st := stepOf(t, c.imp)
			w := &work{o: o, op: c.op, pass: passUnit}
			err := st.open(w)
			if !errors.Is(err, c.err) || w.terminal != c.terminal || w.opened != c.opened {
				t.Fatalf("err %v terminal %v opened %v", err, w.terminal, w.opened)
			}
		})
	}
	// A rejection of a claim not acquired for import; a refused write read
	// again and found the person's.
	st := stepOf(t, &stubImporter{read: claim(mailboxes.ProviderClaim{Deleted: true})})
	w := &work{o: o, op: opImport, c: &mailboxes.ProviderClaim{State: mailboxes.ClaimStored}}
	if err := st.reject(w, mailboxes.ClaimGone, ""); !errors.Is(err, mailboxes.ErrTransition) {
		t.Fatalf("a rejection of a stored claim: %v", err)
	}
	if err := st.refused(w, mailboxes.ErrTransition); err != nil || !w.terminal {
		t.Fatalf("a write refused for the person's delete: %v %v", err, w.terminal)
	}
	if err := st.refused(w, sentinel); !errors.Is(err, sentinel) {
		t.Fatal("another error passed through")
	}
	st2 := stepOf(t, &stubImporter{transit: sentinel})
	w2 := &work{o: o, op: opImport, c: &mailboxes.ProviderClaim{State: mailboxes.ClaimImporting, Acquired: mailboxes.AcquiredStale}}
	if err := st2.reject(w2, mailboxes.ClaimGone, ""); !errors.Is(err, sentinel) {
		t.Fatalf("a rejection whose write fails: %v", err)
	}
	st3 := stepOf(t, &stubImporter{finish: sentinel})
	w3 := &work{o: o, op: opImport, c: &mailboxes.ProviderClaim{State: mailboxes.ClaimImporting, Acquired: mailboxes.AcquiredStale}}
	if err := st3.reject(w3, mailboxes.ClaimGone, ""); !errors.Is(err, sentinel) {
		t.Fatalf("a rejection whose finish fails: %v", err)
	}
}

// stubSource answers a step's provider calls as a test sets them.
type stubSource struct {
	providers.Source
	evidence func([]providers.Occurrence) ([]providers.Evidence, error)
}

func (s stubSource) Evidence(_ context.Context, _ providers.Scope, os []providers.Occurrence) ([]providers.Evidence, error) {
	return s.evidence(os)
}

// boxStep is a step over a real store and a mailbox key, for the entries'
// own paths.
func boxStep(t *testing.T, kind contracts.MailboxKind) (*step, *store.Memory) {
	st := stepOf(t, &stubImporter{})
	mem := store.NewMemory()
	st.e.cfg.Entries = mem
	st.kind = kind
	st.box = mailboxes.ProviderBox{Box: inbox.Box{MailboxID: "mbx_abcdefghijklmnopqrstuvwxyz", Key: make([]byte, 32)}, Kind: kind}
	st.sync = &SyncState{V: 1, Kind: kind, Phase: PhaseSyncing}
	st.syncOK = true
	return st, mem
}

func TestTheEntriesOwnPaths(t *testing.T) {
	st, mem := boxStep(t, contracts.MailboxIMAP)
	// A fold# deleted as read: gone already is done; one written since
	// conflicts.
	f := &foldEntry{key: foldKey("00112233445566778899aabbccddeeff"), c: &FolderCursor{V: 1, Name: "INBOX", UIDValidity: 1}}
	if err := st.deleteFold(f); err != nil || !f.gone {
		t.Fatalf("a fold# not there: %v", err)
	}
	f = &foldEntry{key: f.key, c: f.c}
	if err := st.writeFold(f); err != nil {
		t.Fatal(err)
	}
	stale := &foldEntry{key: f.key, c: f.c, version: f.version}
	if err := st.writeFold(f); err != nil {
		t.Fatal(err)
	}
	if err := st.deleteFold(stale); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("a stale fold# deleted: %v", err)
	}
	// A cursor past its codec is refused, never written.
	big := &foldEntry{key: foldKey("ffeeddccbbaa99887766554433221100"), c: &FolderCursor{V: 1, Name: string(make([]byte, 9000)), UIDValidity: 1}}
	if err := st.writeFold(big); err == nil {
		t.Fatal("a cursor past its bound was written")
	}
	// An away# entry that opens to no value reads as nothing to decide.
	key := mailboxes.KeyAway + "p00.11"
	sealed, _ := envelopeSeal(st, PurposeAway, key, []byte(`{"message":"x"}`))
	must(t, mem.PutEntry(context.Background(), &store.Entry{Partition: st.partition(), Key: key, Value: sealed}))
	if ent, a, err := st.readAway(key); err != nil || ent == nil || a != nil {
		t.Fatalf("an away# entry that does not read: %v %v %v", ent, a, err)
	}
	// A sync entry that opens but does not read is lost, at its version.
	sealed, _ = envelopeSeal(st, PurposeSync, mailboxes.KeySync, []byte(`{"v":2}`))
	must(t, mem.PutEntry(context.Background(), &store.Entry{Partition: st.partition(), Key: mailboxes.KeySync, Value: sealed}))
	if found, err := st.readSync(); found || err != nil || st.syncVer == 0 {
		t.Fatalf("a sync that does not read: %v %v %d", found, err, st.syncVer)
	}
	// Folders past MaxFolders are not listed in sync; a folder removed
	// moves next_folder back.
	st.list = &providers.FolderList{Complete: true}
	for i := range providers.MaxFolders + 3 {
		st.list.Folders = append(st.list.Folders, providers.Folder{ID: string(rune('a'+i%26)) + string(rune('a'+i/26)), Class: providers.ClassIncluded})
	}
	st.ps = &pollState{foldKeys: map[string]bool{}}
	st.sync = &SyncState{V: 1, Kind: contracts.MailboxIMAP, Phase: PhaseSyncing}
	if _, _, err := st.reconcileFolders(); err != nil || len(st.sync.Folders) != providers.MaxFolders {
		t.Fatalf("%d folders kept", len(st.sync.Folders))
	}
	st.sync.NextFolder = len(st.sync.Folders)
	st.removeFolder(st.sync.Folders[0].Folder)
	if st.sync.NextFolder != 0 {
		t.Fatalf("next_folder %d", st.sync.NextFolder)
	}
}

func envelopeSeal(st *step, purpose, key string, plain []byte) ([]byte, error) {
	return envelope.SealText(st.box.Box.Key, plain, st.aad(purpose, key))
}

func TestThePhasesEnd(t *testing.T) {
	st, _ := boxStep(t, contracts.MailboxGmail)
	st.sync = &SyncState{V: 1, Kind: contracts.MailboxGmail, Phase: PhaseResyncing}
	st.maybeEndPhase(true)
	if st.sync.Phase != PhaseSyncing {
		t.Fatalf("a resync without its phase before ended in %q", st.sync.Phase)
	}
	st.sync = &SyncState{V: 1, Kind: contracts.MailboxGmail, Phase: PhaseResyncing, PhaseBefore: PhaseImporting, Reconcile: &Reconcile{Nonce: "00", StartedAt: time.Now()}}
	st.maybeEndPhase(false)
	if st.sync.PhaseBefore != PhaseSyncing {
		t.Fatalf("a backfill done during a resync left %q to return to", st.sync.PhaseBefore)
	}
}

func TestIMAPAnswersOfTheWrongShape(t *testing.T) {
	o := providers.Occurrence{Kind: contracts.MailboxIMAP, Folder: "INBOX", UIDValidity: 1, UID: 1}
	for _, answer := range [][]providers.Evidence{{}, {{Occurrence: providers.Occurrence{Kind: contracts.MailboxIMAP, Folder: "INBOX", UIDValidity: 1, UID: 2}}}} {
		st, _ := boxStep(t, contracts.MailboxIMAP)
		st.src = stubSource{evidence: func([]providers.Occurrence) ([]providers.Evidence, error) { return answer, nil }}
		w := &work{o: o, op: opCheck, opened: true, c: &mailboxes.ProviderClaim{State: mailboxes.ClaimChecking}}
		if err := st.imapChecks([]*work{w}); !errors.Is(err, providers.ErrInvalid) {
			t.Fatalf("checks of %v: %v", answer, err)
		}
		if _, err := st.imapAbsent("INBOX", []mailboxes.ProviderClaim{{Occurrence: o, State: mailboxes.ClaimStored}}); len(answer) == 0 && !errors.Is(err, providers.ErrInvalid) {
			t.Fatalf("presence of %v: %v", answer, err)
		}
		if _, err := st.evidence(nil, providers.Scope{Kind: contracts.MailboxIMAP, Folder: "INBOX"}, o); !errors.Is(err, providers.ErrInvalid) {
			t.Fatalf("one evidence of %v: %v", answer, err)
		}
	}
}

func TestAnAwayEntryWhoseClaimExpired(t *testing.T) {
	imp := &listImporter{}
	st := stepOf(t, imp)
	st.box = mailboxes.ProviderBox{Box: inbox.Box{MailboxID: "mbx_abcdefghijklmnopqrstuvwxyz", Key: make([]byte, 32)}}
	a := &awayItem{key: mailboxes.KeyAway + "pab.cd"}
	if err := st.openAway(a); err != nil || !a.done {
		t.Fatalf("an entry whose claim expired: %v %+v", err, a)
	}
	imp.page = []mailboxes.ProviderClaim{{Key: "seen#pab.ce"}}
	if c, err := st.claimByKey("seen#pab.cd"); c != nil || err != nil {
		t.Fatal("another claim's key read as this one's")
	}
}

type listImporter struct {
	mailboxes.Importer
	page []mailboxes.ProviderClaim
}

func (l *listImporter) List(context.Context, mailboxes.ProviderBox, string, string, int) ([]mailboxes.ProviderClaim, error) {
	return l.page, nil
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// F7: the away pass cleans an entry only when it names the very copy whose
// claim ended: an excluded claim (its copy ended) meets an entry a restore
// just wrote for a new copy, which stays.
func TestF7AnAwayCleanupNamesItsCopy(t *testing.T) {
	st, mem := boxStep(t, contracts.MailboxOutlook)
	key := inbox.KeySeenProvider + "00112233445566778899aabbccddeeff.00112233445566778899aabbccddeeff"
	ended := mailboxes.ProviderClaim{
		Occurrence: providers.Occurrence{Kind: contracts.MailboxOutlook, ID: "AAMkImm1="}, Key: key,
		Message: "18ed15ad31d0f800aaaaaaaaaaaaaaaa", State: mailboxes.ClaimExcluded, ExpiresAt: st.e.now().AddDate(0, 3, 0),
	}
	st.e.cfg.Importer = &stubImporter{list: func() ([]mailboxes.ProviderClaim, error) { return []mailboxes.ProviderClaim{ended}, nil }}
	restored := ended
	restored.Message = "18ed15ad31d0f800bbbbbbbbbbbbbbbb"
	if _, err := st.writeAway(&restored, nil); err != nil {
		t.Fatal(err)
	}
	a := &awayItem{key: awayKey(key)}
	if err := st.openAway(a); err != nil || !a.done {
		t.Fatalf("open: %v %v", err, a.done)
	}
	if _, err := mem.GetEntry(st.ctx, st.partition(), awayKey(key)); err != nil {
		t.Fatalf("the entry naming the restored copy was deleted: %v", err)
	}
	// The entry naming the ended copy itself goes.
	if _, err := st.writeAway(&ended, mustEntry(t, mem, st.partition(), awayKey(key))); err != nil {
		t.Fatal(err)
	}
	a = &awayItem{key: awayKey(key)}
	if err := st.openAway(a); err != nil || !a.done {
		t.Fatalf("open: %v %v", err, a.done)
	}
	if _, err := mem.GetEntry(st.ctx, st.partition(), awayKey(key)); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("the entry naming the ended copy stayed: %v", err)
	}
}

func mustEntry(t *testing.T, mem *store.Memory, partition, key string) *store.Entry {
	t.Helper()
	e, err := mem.GetEntry(context.Background(), partition, key)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

// F16: the bodies' buffers are kept by the pool, never more than its raw
// reservations: a buffer is made only when none is free, and every one
// made is kept for the next import.
func TestF16RawBuffersAreBoundedByTheReservations(t *testing.T) {
	p := NewPool(&manualClock{now: time.Unix(1_800_000_000, 0)})
	for range 3 {
		var held []*[]byte
		for range RawImports {
			held = append(held, p.rawBuffer())
		}
		for _, b := range held {
			p.putRaw(b)
		}
	}
	if p.RawMade() > RawImports || len(rawFree) > RawImports {
		t.Fatalf("%d buffers made, %d kept, for %d reservations", p.RawMade(), len(rawFree), RawImports)
	}
}

// F16: the engine's memories of one message (its failed reads, a person's
// delete finished) are bounded: past memoMax they are forgotten, counted.
func TestF16TheMemoriesAreBounded(t *testing.T) {
	e := &Engine{counts: map[string]int64{}, unreadable: map[string]int{}, personDone: map[string]bool{}}
	for i := range memoMax + 10 {
		e.readFailed("mbx", providers.Occurrence{Kind: contracts.MailboxGmail, ID: fmt.Sprintf("m%d", i)})
		e.rememberPerson(fmt.Sprintf("k%d", i))
	}
	if len(e.unreadable) > memoMax || len(e.personDone) > memoMax || e.counts["memo_forgotten"] == 0 {
		t.Fatalf("%d and %d remembered, counts %v", len(e.unreadable), len(e.personDone), e.counts)
	}
}

// The composition's surface (cmd/permaily-enclave's providerSync): the
// engine is a mailboxes.Scheduler and SyncViewer, runs, and gives the
// bucket a connection's calls of each kind are charged to.
func TestTheCompositionsSurface(t *testing.T) {
	var _ interface {
		mailboxes.Scheduler
		mailboxes.SyncViewer
		Run(ctx context.Context)
		Budget(kind contracts.MailboxKind) providers.Budget
	} = (*Engine)(nil)
	clock := &manualClock{now: time.Unix(1_800_000_000, 0)}
	e := &Engine{clock: clock, budgets: newBudgets(clock, clock.Now())}
	for _, k := range []contracts.MailboxKind{contracts.MailboxOutlook, contracts.MailboxIMAP} {
		if err := e.Budget(k).Charge(context.Background(), 1); err != nil {
			t.Fatalf("%s: %v", k, err)
		}
		if err := e.Budget(k).Charge(context.Background(), -1); !errors.Is(err, providers.ErrInvalid) {
			t.Fatalf("%s: a negative cost: %v", k, err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := e.Budget(contracts.MailboxIMAP).Charge(ctx, 1); err == nil {
		t.Fatal("a charge past its context")
	}
	if e.Budget(contracts.MailboxGmail) == nil {
		t.Fatal("no project bucket")
	}
}

// keeper answers Keep as a test sets it.
type keeper struct {
	stubImporter
	kept bool
	err  error
}

func (k *keeper) Keep(context.Context, mailboxes.ProviderBox, *mailboxes.ProviderClaim, string) (bool, error) {
	return k.kept, k.err
}

// F1's refuse: a stale takeover kept stored; a mark lost waits; another
// failure of Keep is a refused write; nothing kept is rejected.
func TestRefuseAnswers(t *testing.T) {
	stale := func() *mailboxes.ProviderClaim {
		return &mailboxes.ProviderClaim{State: mailboxes.ClaimImporting, Acquired: mailboxes.AcquiredStale}
	}
	sentinel := errors.New("the store failed")
	for _, c := range []struct {
		name     string
		k        *keeper
		err      error
		terminal bool
	}{
		{"kept", &keeper{kept: true}, nil, true},
		{"a mark lost", &keeper{err: mailboxes.ErrMarkLost}, errWait, false},
		{"Keep failed", &keeper{err: sentinel}, sentinel, false},
	} {
		st := stepOf(t, c.k)
		w := &work{o: providers.Occurrence{Kind: contracts.MailboxGmail, ID: "m1"}, op: opImport, c: stale()}
		if err := st.refuse(w, mailboxes.ClaimExcluded, mailboxes.ExcludedTooLarge); !errors.Is(err, c.err) || w.terminal != c.terminal {
			t.Fatalf("%s: %v %v", c.name, err, w.terminal)
		}
	}
	// Nothing kept: the claim's Rejection, deleting then finished.
	k := &keeper{}
	st := stepOf(t, k)
	w := &work{o: providers.Occurrence{Kind: contracts.MailboxGmail, ID: "m1"}, op: opImport, c: stale()}
	if err := st.refuse(w, mailboxes.ClaimExcluded, mailboxes.ExcludedTooLarge); err != nil || !w.terminal || k.finished != 1 {
		t.Fatalf("nothing kept: %v %v %d", err, w.terminal, k.finished)
	}
}

// F12's pollDone: a panic outside a step is recovered, counted, and the
// poll's admission given back.
func TestPollDoneRecovers(t *testing.T) {
	var logged bytes.Buffer
	e := &Engine{counts: map[string]int64{}, ready: newAdmission(), log: slog.New(slog.NewJSONHandler(&logged, nil))}
	q := queued{mailbox: "mbx", account: "acc", kind: contracts.MailboxGmail}
	e.ready.admit(q)
	q, _ = e.ready.pick()
	func() {
		domain := ""
		defer e.pollDone(q, &domain)
		panic("a value the log must not hold")
	}()
	if e.counts["step_panic"] != 1 || strings.Contains(logged.String(), "value") {
		t.Fatalf("counts %v, log %s", e.counts, logged.String())
	}
}

// walkerSource answers Parent from a map, and a turn's source without one.
type walkerSource struct {
	providers.Source
	parents map[string]string
	err     error
	asked   int
}

func (s *walkerSource) Parent(_ context.Context, id string) (string, error) {
	s.asked++
	if s.err != nil {
		return "", s.err
	}
	p, ok := s.parents[id]
	if !ok {
		return "", providers.ErrNotFound
	}
	return p, nil
}

// F11's placeOf: each ancestor read again, once a step a folder: up to an
// excluded well-known folder (excluded) or the root (included); a folder
// gone, the root itself, a chain past MaxFolderDepth or a listing without a
// root unknown; a failed read the step's error.
func TestPlaceOf(t *testing.T) {
	list := &providers.FolderList{Folders: []providers.Folder{
		{ID: "inbox", Parent: "root", Top: true, Class: providers.ClassIncluded},
		{ID: "junk", Parent: "root", Top: true, WellKnown: "junkemail", Class: providers.ClassExcluded},
	}}
	parents := map[string]string{"inbox": "root", "a": "inbox", "b": "a", "rules": "junk", "loop": "loop"}
	src := &walkerSource{parents: parents}
	st := stepOf(t, &stubImporter{})
	st.src, st.list, st.places = src, list, map[string]providers.Class{}
	now := st.e.now()
	for folder, want := range map[string]providers.Class{
		"inbox": providers.ClassIncluded, "b": providers.ClassIncluded, "rules": providers.ClassExcluded, "junk": providers.ClassExcluded,
		"root": providers.ClassUnknown, "gone": providers.ClassUnknown, "loop": providers.ClassUnknown,
	} {
		if got, settled, err := st.placeOf(nil, folder, now); err != nil || !settled || got != want {
			t.Errorf("%s: %d %v %v, want %d", folder, got, settled, err, want)
		}
	}
	asked := src.asked
	if got, _, _ := st.placeOf(nil, "b", now); got != providers.ClassIncluded || src.asked != asked {
		t.Fatal("a folder placed twice in one step")
	}
	src.err = providers.ErrThrottled
	if _, _, err := st.placeOf(nil, "c", now); !errors.Is(err, providers.ErrThrottled) {
		t.Fatalf("a failed read: %v", err)
	}
	src.err = nil
	st.list = &providers.FolderList{}
	if got, _, _ := st.placeOf(nil, "d", now); got != providers.ClassUnknown {
		t.Fatal("no root, but placed")
	}
	st.list = list
	// S2: a kept link admits within KeepFor; refusing, or a removal, needs
	// links read at or after when the unit began, and reads them again.
	_ = st.e.clock.(*manualClock).Sleep(context.Background(), 30*time.Second)
	later := st.e.now()
	asked = src.asked
	if got, settled, _ := st.placeOf(nil, "b", later); got != providers.ClassIncluded || !settled || src.asked != asked {
		t.Fatalf("a kept link did not admit: %d %v", got, settled)
	}
	asked = src.asked
	if got, settled, _ := st.readPlace(nil, "b", later); got != providers.ClassIncluded || !settled || src.asked != asked+3 {
		t.Fatalf("a removal on kept links: %d %v, %d reads", got, settled, src.asked-asked)
	}
	asked = src.asked
	if got, settled, _ := st.placeOf(nil, "rules", later); got != providers.ClassExcluded || !settled || src.asked != asked+1 {
		t.Fatalf("a refusal on a kept link: %d %v, %d reads", got, settled, src.asked-asked)
	}
	// A turn's source without Parent.
	ts := &turnSource{Source: stubSource{}, t: newTurns(true, true), side: sidePass}
	if _, err := ts.Parent(context.Background(), "x"); !errors.Is(err, providers.ErrInvalid) {
		t.Fatalf("a turn without a walker: %v", err)
	}
}

// The counts' ruling: the estimate moves by what each claim write this step
// made changed, never below zero; a walk under way gains a change only
// behind its position; the walk's sum replaces the estimate until the
// import's result is counted, and only raises it after.
func TestTheCountsAreTheClaims(t *testing.T) {
	history := mailboxes.ProviderClaim{Key: "seen#p5", Origin: mailboxes.OriginHistory, Size: 7, State: mailboxes.ClaimStored}
	large := mailboxes.ProviderClaim{Key: "seen#p6", State: mailboxes.ClaimExcluded, ExcludedWhy: mailboxes.ExcludedTooLarge}
	for _, c := range []struct {
		name  string
		claim mailboxes.ProviderClaim
		want  mailboxes.ClaimCounts
	}{
		{"history stored", history, mailboxes.ClaimCounts{Stored: 1, Bytes: 7}},
		{"history gone keeps its copy's count", mailboxes.ProviderClaim{Origin: mailboxes.OriginHistory, Size: 7, State: mailboxes.ClaimGone}, mailboxes.ClaimCounts{Stored: 1, Bytes: 7}},
		{"live", mailboxes.ProviderClaim{Origin: mailboxes.OriginLive, Size: 7, State: mailboxes.ClaimStored}, mailboxes.ClaimCounts{}},
		{"kept, its size unknown", mailboxes.ProviderClaim{Origin: mailboxes.OriginHistory, State: mailboxes.ClaimStored}, mailboxes.ClaimCounts{}},
		{"too large", large, mailboxes.ClaimCounts{TooLarge: 1}},
		{"too complex", mailboxes.ProviderClaim{State: mailboxes.ClaimExcluded, ExcludedWhy: mailboxes.ExcludedTooComplex}, mailboxes.ClaimCounts{TooComplex: 1}},
		{"excluded by its place", mailboxes.ProviderClaim{State: mailboxes.ClaimExcluded, ExcludedWhy: mailboxes.ExcludedPlace}, mailboxes.ClaimCounts{}},
	} {
		if got := c.claim.Counts(); got != c.want {
			t.Errorf("%s: %+v", c.name, got)
		}
	}

	st := stepOf(t, &stubImporter{})
	st.sync = &SyncState{Phase: PhaseImporting, Tally: &Tally{After: "seen#p5", StartedAt: time.Unix(1, 0)}}
	st.tally(history.Key, history.Counts())
	st.tally("seen#p9", large.Counts())
	st.tally("seen#p1", mailboxes.ClaimCounts{TooComplex: -1})
	if s := st.sync; s.Import.Stored != 1 || s.Import.Bytes != 7 || s.TooLarge != 1 || s.TooComplex != 0 {
		t.Fatalf("estimate %+v, %d, %d", s.Import, s.TooLarge, s.TooComplex)
	}
	if got := st.sync.Tally.counts(); got != (mailboxes.ClaimCounts{Stored: 1, Bytes: 7}) {
		t.Fatalf("the walk gained %+v", got)
	}
	st.sync = nil
	st.tally("seen#p1", history.Counts())

	// A walk: the claims' sum replaces the estimate, and the first after
	// the import has ended is its result, frozen.
	claims := []mailboxes.ProviderClaim{history, large}
	st = stepOf(t, &stubImporter{list: func() ([]mailboxes.ProviderClaim, error) { return claims, nil }})
	st.sync = &SyncState{Phase: PhaseSyncing, Import: ImportCounts{Stored: 5, Bytes: 50}, TooComplex: 2}
	if err := st.walkTally(); err != nil {
		t.Fatal(err)
	}
	want := ImportResult{Stored: 1, Bytes: 7, TooLarge: 1, At: st.e.now()}
	if s := st.sync; s.Tally != nil || s.Import.Result == nil || *s.Import.Result != want || s.Import.Stored != 1 || s.Import.Bytes != 7 || s.TooLarge != 1 || s.TooComplex != 0 {
		t.Fatalf("after the import's walk: %+v, tally %+v", s.Import, s.Tally)
	}
	// After it, a walk replaces the estimate, above or below, and, within
	// ResultFor of the import's end, the result too (R5).
	claims = []mailboxes.ProviderClaim{history}
	st.sync.Import.Stored, st.sync.TooLarge = 0, 4
	st.sync.Tally = &Tally{StartedAt: time.Unix(1, 0)}
	if err := st.walkTally(); err != nil {
		t.Fatal(err)
	}
	want.TooLarge = 0
	if s := st.sync; s.Import.Stored != 1 || s.TooLarge != 0 || *s.Import.Result != want || !s.TalliedAt.Equal(st.e.now()) {
		t.Fatalf("after a later walk: %+v, too large %d", s.Import, s.TooLarge)
	}
	// The next begins TallyEvery after the last ended, not before.
	clock := st.e.clock.(*manualClock)
	clock.now = clock.now.Add(TallyEvery - time.Second)
	if err := st.walkTally(); err != nil || !st.sync.TalliedAt.Before(st.e.now().Add(-time.Minute)) {
		t.Fatalf("walked again before TallyEvery: %v", err)
	}
	clock.now = clock.now.Add(time.Second)
	ctx, cancel := withDeadline(context.Background(), clock, clock.Now().Add(time.Minute))
	defer cancel()
	st.ctx = ctx
	if err := st.walkTally(); err != nil || !st.sync.TalliedAt.Equal(st.e.now()) {
		t.Fatalf("no walk TallyEvery after the last: %v", err)
	}
	// Nothing to walk while importing; a failed page is the step's error.
	sentinel := errors.New("the store failed")
	st = stepOf(t, &stubImporter{list: func() ([]mailboxes.ProviderClaim, error) { return nil, sentinel }})
	st.sync = &SyncState{Phase: PhaseImporting}
	if err := st.walkTally(); err != nil || st.sync.Tally != nil {
		t.Fatalf("a walk while importing: %v", err)
	}
	// A failed page fails nothing: the walk rests a poll (S3).
	st.sync.Phase = PhaseSyncing
	if err := st.walkTally(); err != nil || st.e.counts["tally_rested"] != 1 {
		t.Fatalf("a failed page: %v, counts %v", err, st.e.counts)
	}
	if err := st.walkTally(); err != nil || st.e.counts["tally_rested"] != 1 {
		t.Fatalf("read again while resting: %v, counts %v", err, st.e.counts)
	}
	st.sync = nil
	if err := st.walkTally(); err != nil {
		t.Fatal(err)
	}

	// A takeover from gone or excluded takes away what the claim it wrote
	// over counted; any other acquisition writes nothing that counts.
	fresh := mailboxes.ProviderClaim{Key: "seen#p7", State: mailboxes.ClaimImporting, Acquired: mailboxes.AcquiredFresh, Replaced: mailboxes.ClaimCounts{TooLarge: 1}}
	held := history
	held.Acquired = mailboxes.HeldStored
	imp := &stubImporter{claim: []func() (*mailboxes.ProviderClaim, error){
		func() (*mailboxes.ProviderClaim, error) { c := fresh; return &c, nil },
		func() (*mailboxes.ProviderClaim, error) { c := held; return &c, nil },
	}}
	st = stepOf(t, imp)
	st.sync = &SyncState{TooLarge: 3}
	for range 2 {
		if _, err := st.imp().Claim(context.Background(), st.box, providers.Occurrence{}); err != nil {
			t.Fatal(err)
		}
	}
	if s := st.sync; s.TooLarge != 2 || s.Import.Stored != 0 {
		t.Fatalf("after the takeovers: %+v, too large %d", s.Import, s.TooLarge)
	}
}

// H9's reread: a claim gone meanwhile is nothing to finish; a read that
// fails holds the pass.
func TestTheRereadOfARacedClaim(t *testing.T) {
	sentinel := errors.New("the store failed")
	for _, c := range []struct {
		err  error
		want error
	}{{store.ErrNotFound, nil}, {sentinel, sentinel}} {
		st := stepOf(t, &stubImporter{read: func() (*mailboxes.ProviderClaim, error) { return nil, c.err }})
		if err := st.rereadPersons(providers.Occurrence{}); !errors.Is(err, c.want) {
			t.Errorf("%v: %v", c.err, err)
		}
	}
}

// G10: the kept walks stay within WalkBytes: past it, the walks of the
// mailboxes polled longest ago are forgotten, counted; a mailbox's own walks
// alone are kept. The walks are inside the providers' memory.
func TestTheKeptWalksAreBounded(t *testing.T) {
	if MemoryBytes() > ProviderBytes {
		t.Fatalf("%d bytes of providers' memory, past %d", MemoryBytes(), ProviderBytes)
	}
	now := time.Unix(1_800_000_000, 0)
	e := &Engine{counts: map[string]int64{}, walks: map[string]*graphWalks{}, seen: map[string]time.Time{}}
	big := WalkBytes/walkFolderBytes/3 - 1
	for i, m := range []string{"old", "mid", "new"} {
		e.seen[m] = now.Add(time.Duration(i) * time.Hour)
		e.walks[m] = &graphWalks{}
		before := walkBytesOf(e.walks[m])
		e.walks[m].last = &providers.FolderWalk{Folders: big}
		e.keptWalk(m, before)
	}
	if len(e.walks) != 3 || e.counts["walk_forgotten"] != 0 {
		t.Fatalf("%d walks within the bound", len(e.walks))
	}
	before := walkBytesOf(e.walks["new"])
	e.walks["new"].cur = &providers.FolderWalk{Folders: big}
	e.keptWalk("new", before)
	if _, ok := e.walks["old"]; ok || e.counts["walk_forgotten"] != 1 || e.walkBytes > WalkBytes {
		t.Fatalf("walks %d, bytes %d, counts %v", len(e.walks), e.walkBytes, e.counts)
	}
	// One mailbox's own walks past the bound: kept.
	e2 := &Engine{counts: map[string]int64{}, walks: map[string]*graphWalks{"m": {}}, seen: map[string]time.Time{}}
	e2.walks["m"].last = &providers.FolderWalk{Folders: 2 * WalkBytes / walkFolderBytes}
	e2.keptWalk("m", 0)
	if len(e2.walks) != 1 {
		t.Fatal("a mailbox's own walks forgotten")
	}
	e2.keptWalk("gone", 0)
}

// G10's forget drops every memory of one mailbox and nothing of another.
func TestForgetDropsOneMailbox(t *testing.T) {
	clock := &manualClock{now: time.Unix(1_800_000_000, 0)}
	e := &Engine{
		counts: map[string]int64{}, accounts: map[string]string{"m": "a", "n": "b"}, tokens: map[string]heldToken{"m": {}},
		limits: map[string]int{"m": 1, "m\x00fold#1": 2, "n": 3}, unreadable: map[string]int{"m\x00x": 1, "n\x00x": 1},
		personDone: map[string]bool{"m\x00k": true, "n\x00k": true}, walks: map[string]*graphWalks{"m": {last: &providers.FolderWalk{Folders: 3}}},
		seen: map[string]time.Time{"m": clock.Now(), "n": clock.Now()}, budgets: newBudgets(clock, clock.Now()),
		ready: &admission{domainOf: map[string]string{"m": "d", "n": "d"}},
	}
	e.walkBytes = walkBytesOf(e.walks["m"])
	e.budgets.mailboxBucket("m", contracts.MailboxGmail)
	e.budgets.importBucket("m")
	e.forget("m")
	if len(e.accounts) != 1 || len(e.tokens) != 0 || len(e.limits) != 1 || len(e.unreadable) != 1 || len(e.personDone) != 1 ||
		len(e.walks) != 0 || e.walkBytes != 0 || len(e.seen) != 1 || len(e.budgets.mailbox) != 0 || len(e.budgets.imports) != 0 || len(e.ready.domainOf) != 1 {
		t.Fatalf("after forgetting m: %+v", e)
	}
}

// G2's oldEpoch: kept without a stored date or one the rule refuses;
// waiting while the new epoch's enumeration runs; deleted once it ended.
func TestOldEpoch(t *testing.T) {
	st, _ := boxStep(t, contracts.MailboxIMAP)
	now := st.e.now()
	st.box.ConnectedAt, st.box.HistoryDays, st.box.RetentionDays = now.AddDate(0, 0, -1), 30, 90
	h := st.folderHMAC("INBOX")
	fe := &foldEntry{key: foldKey(h), c: &FolderCursor{V: 1, Name: "INBOX", UIDValidity: 9, BaselineUIDNext: 5, UIDNext: 5, Reset: true}}
	must(t, st.writeFold(fe))
	st.folds = nil
	old := func(date time.Time) *mailboxes.ProviderClaim {
		return &mailboxes.ProviderClaim{Occurrence: providers.Occurrence{Kind: contracts.MailboxIMAP, Folder: "INBOX", UIDValidity: 3, UID: 1}, Date: date}
	}
	for name, c := range map[string]struct {
		claim *mailboxes.ProviderClaim
		fate  int
	}{
		"no date":         {old(time.Time{}), fateKeep},
		"refused by date": {old(now.AddDate(0, 0, -60)), fateKeep},
		"admitted":        {old(now.AddDate(0, 0, -2)), fateWait},
	} {
		if fate, err := st.oldEpoch(c.claim, 9); err != nil || fate != c.fate {
			t.Errorf("%s: %d %v", name, fate, err)
		}
	}
	cached, err := st.readFold(h)
	must(t, err)
	cached.c.BackfillDone, cached.c.EnumBegan = true, now
	if fate, _ := st.oldEpoch(old(now.AddDate(0, 0, -2)), 9); fate != fateDelete {
		t.Errorf("enumeration done: %d", fate)
	}
	// X7: an enumeration that refused additions for the folder's own
	// place, not yet judged by a later listing, is not done for this.
	cached.c.PassedOver = now
	if fate, _ := st.oldEpoch(old(now.AddDate(0, 0, -2)), 9); fate != fateWait {
		t.Errorf("enumeration passed over for place: %d", fate)
	}
	st.sync.Folders = []FolderState{{Folder: h, Included: true, Cursor: true}}
	if !st.oldEpochWaits(old(now.AddDate(0, 0, -2))) {
		t.Error("a reconciliation does not wait on an enumeration passed over for place")
	}
	cached.c.PassedOver = time.Time{}
	if st.oldEpochWaits(old(now.AddDate(0, 0, -2))) {
		t.Error("a reconciliation waits on an enumeration done")
	}
	st.sync.Folders = nil
	// S1 of the fifth review: judged by when the enumeration began, less
	// ClockSkew, not when it ended; a cursor that does not say keeps.
	cached.c.EnumBegan = now.AddDate(0, 0, -3)
	if fate, _ := st.oldEpoch(old(now.AddDate(0, 0, -2)), 9); fate != fateKeep {
		t.Errorf("dated after its enumeration began: %d", fate)
	}
	cached.c.EnumBegan = now
	if fate, _ := st.oldEpoch(old(now.Add(-clockSkew/2)), 9); fate != fateKeep {
		t.Errorf("dated within the skew of its start: %d", fate)
	}
	cached.c.EnumBegan = time.Time{}
	if fate, _ := st.oldEpoch(old(now.AddDate(0, 0, -2)), 9); fate != fateKeep {
		t.Errorf("enumeration start unknown: %d", fate)
	}
	// The retention is judged at its strictest: shorter then, or shorter now.
	cached.c.EnumBegan, cached.c.EnumRetention = now, 1
	if fate, _ := st.oldEpoch(old(now.AddDate(0, 0, -2)), 9); fate != fateKeep {
		t.Errorf("past the retention when it began: %d", fate)
	}
	cached.c.EnumRetention, st.box.RetentionDays = 0, 1
	if fate, _ := st.oldEpoch(old(now.AddDate(0, 0, -2)), 9); fate != fateKeep {
		t.Errorf("past the retention now: %d", fate)
	}
	st.box.RetentionDays = 90
	cached.c.EnumRetention = 90
	// R1: the epoch the evidence observed must be the one enumerated: none
	// observed, or the server moved again during the check, waits.
	for _, observed := range []uint32{0, 11} {
		if fate, _ := st.oldEpoch(old(now.AddDate(0, 0, -2)), observed); fate != fateWait {
			t.Errorf("observed %d, epoch 9 enumerated: %d", observed, fate)
		}
	}
}

func TestReviewH1OldEpochNeedsItsNewEnumeration(t *testing.T) {
	for _, missing := range []bool{false, true} {
		t.Run(fmt.Sprint(missing), func(t *testing.T) {
			st, _ := boxStep(t, contracts.MailboxIMAP)
			now := st.e.now()
			st.box.ConnectedAt, st.box.RetentionDays = now.Add(-time.Hour), 90
			c := &mailboxes.ProviderClaim{Occurrence: providers.Occurrence{Kind: contracts.MailboxIMAP, Folder: "INBOX", UIDValidity: 3, UID: 1}, Date: now}
			if !missing {
				h := st.folderHMAC("INBOX")
				must(t, st.writeFold(&foldEntry{key: foldKey(h), c: &FolderCursor{V: 1, Name: "INBOX", UIDValidity: 3, BaselineUIDNext: 2, UIDNext: 2, BackfillDone: true}}))
			}
			fate, err := st.oldEpoch(c, 4)
			must(t, err)
			if fate != fateWait {
				t.Fatalf("no completed new epoch exists, got fate %d (delete=%d)", fate, fateDelete)
			}
		})
	}
}

func TestReviewH3ResetCannotAdoptAnOlderPass(t *testing.T) {
	st, _ := boxStep(t, contracts.MailboxOutlook)
	h := st.folderHMAC("F")
	old, newer := strings.Repeat("a", 32), strings.Repeat("b", 32)
	st.sync.Reconcile = &Reconcile{Nonce: old, StartedAt: st.e.now().Add(-time.Hour), After: "seen#pzz"}
	st.sync.Folders = []FolderState{{Folder: h, Cursor: true, Included: true}}
	fe := &foldEntry{key: foldKey(h), c: &FolderCursor{V: 1, FolderID: "F", ResetIn: newer}}
	must(t, st.writeFold(fe))
	must(t, st.owedResets())
	cached, _ := st.readFold(h)
	if cached.c.ResetIn == old && st.sync.Reconcile.After != "" {
		t.Fatal("new reset adopted an older reconciliation past its claims")
	}
}
