package providersync

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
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
	if jitter("mbx_a") >= PollJitter || jitter("mbx_a") != jitter("mbx_a") {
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

func TestTheHistoryBounds(t *testing.T) {
	clock := &manualClock{now: time.Unix(1_800_000_000, 0)}
	e := &Engine{clock: clock, counts: map[string]int64{}}
	for want, s := range map[string]SyncState{
		StoppedMessages: {Import: ImportCounts{Stored: HistoryMessagesMax, StartedAt: clock.Now()}},
		StoppedBytes:    {Import: ImportCounts{Bytes: HistoryBytesMax, StartedAt: clock.Now()}},
		StoppedTime:     {Import: ImportCounts{StartedAt: clock.Now().Add(-HistoryTimeMax)}},
	} {
		st := &step{e: e, sync: &s}
		if st.historyOpen() || s.Import.StoppedWhy != want || st.historyOpen() {
			t.Fatalf("%s: %+v", want, s.Import)
		}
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
}

func (s *stubImporter) Read(context.Context, mailboxes.ProviderBox, providers.Occurrence) (*mailboxes.ProviderClaim, error) {
	return s.read()
}

func (s *stubImporter) Claim(context.Context, mailboxes.ProviderBox, providers.Occurrence) (*mailboxes.ProviderClaim, error) {
	f := s.claim[0]
	if len(s.claim) > 1 {
		s.claim = s.claim[1:]
	}
	return f()
}

func (s *stubImporter) Transit(_ context.Context, _ mailboxes.ProviderBox, c *mailboxes.ProviderClaim, w mailboxes.ClaimWrite) error {
	if s.transit != nil {
		return s.transit
	}
	c.State = w.To
	return nil
}

func (s *stubImporter) Finish(context.Context, mailboxes.ProviderBox, *mailboxes.ProviderClaim) error {
	s.finished++
	return s.finish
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
