package providersync_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/envelope"
	inboxpkg "github.com/permaily-org/permaily/internal/inbox"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/gmail"
	"github.com/permaily-org/permaily/internal/providers/gmail/gmailtest"
	"github.com/permaily-org/permaily/internal/providers/graph"
	"github.com/permaily-org/permaily/internal/providers/graph/graphtest"
	"github.com/permaily-org/permaily/internal/providers/imap/imaptest"
	"github.com/permaily-org/permaily/internal/providers/providerstest"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/services/providersync"
	"github.com/permaily-org/permaily/internal/services/providersync/providersynctest"
	"github.com/permaily-org/permaily/internal/store"
)

// TestEighthReviewLegacyUnitLosesReturn guards W2 and X8 together: a unit
// start without its reading's link is not resumed (W2), and a refusal for
// place whose mark was lost is judged again (X8); either alone keeps the
// message, and the test fails only with both removed.
func TestEighthReviewLegacyUnitLosesReturn(t *testing.T)            { eighthResumeUnit(t, true) }
func TestEighthReviewNewUnitSavedAfterSurvivesRestart(t *testing.T) { eighthResumeUnit(t, false) }

// eighthResumeUnit plays a unit resumed after its end write was lost. It
// does not check where the resumed unit moves the cursor (its saved link,
// graph.go's resumedFrom): TestAResumedUnitMovesWhereItsReadingSaid does.
func eighthResumeUnit(t *testing.T, legacy bool) {
	w := realWorld(t, contracts.MailboxOutlook)
	w.history = 0
	g := w.real.gr
	under := g.WellKnownID("junkemail")
	a, b := w.enclave(), w.enclave()
	w.fill()
	id := w.connect(a)
	w.settle(a, id, 4)
	inbox := g.WellKnownID("inbox")
	m := g.Deliver("inbox", w.clock.Now(), providerstest.Message(1))
	for i := range 3 {
		g.Deliver("inbox", w.clock.Now(), providerstest.Message(2+i))
	}
	pace := 8 * time.Second
	read, moved := false, false
	g.OnRequest(func(r graphtest.Request) {
		// A slow Graph: the step's time ends inside the unit.
		w.clock.Advance(pace)
		switch {
		case r.Op == graphtest.OpDelta && r.Folder == inbox && !read:
			read = true
		case read && !moved:
			moved = true
			g.Move(m, under)
		}
	})
	// The step's end write is lost once the claim is excluded: the poll
	// ends there, the unit begun, the inbox's cursor where it was. (Lost at
	// that state, not at the poll's first sync write: since well-known ids
	// are kept, the first step reads the inbox and its import waits for the
	// next step, so the first sync write comes before any claim.)
	occ := providers.Occurrence{Kind: contracts.MailboxOutlook, ID: m}
	pollCtx, cancel := context.WithCancel(bg)
	defer cancel()
	previous := w.st.Interrupt
	lost := false
	w.st.Interrupt = func(ctx context.Context, step store.Step, p, k string) error {
		if !lost && step == store.StepEntry && k == mailboxes.KeySync {
			if c := w.claim(a, id, occ); c != nil && c.State == mailboxes.ClaimExcluded {
				lost = true
				cancel()
				return providersynctest.ErrCut
			}
		}
		return previous(ctx, step, p, k)
	}
	a.PollNow(pollCtx, id)
	w.st.Interrupt = previous
	g.OnRequest(nil)
	if !lost {
		// A step whose sync state is unchanged writes no sync entry (ADR
		// 0042, "Quiet polls"): the poll ends at the same state, the unit
		// begun and the inbox's cursor where it was, with no end write to
		// lose.
		for _, f := range readFolds(w, a, id) {
			lost = lost || f.FolderID == inbox && f.Unit != nil && f.Delta != ""
		}
	}
	if !moved || !lost {
		t.Fatalf("setup: moved %v, end write lost or not made %v", moved, lost)
	}
	c := w.claim(a, id, occ)
	if c == nil || c.State != mailboxes.ClaimExcluded {
		t.Fatalf("setup: the claim is %+v", c)
	}
	if legacy {
		stripped := 0
		// Model a unit written by the preceding version, which has no after link.
		for k, f := range readFolds(w, a, id) {
			if f.FolderID != inbox || f.Unit == nil {
				continue
			}
			stripped++
			f.Unit.After, f.Unit.AfterDone = "", false
			box := w.box(a, id)
			ent, err := w.st.Memory.GetEntry(bg, inboxpkg.Partition(id), k)
			must(t, err)
			plain, err := providersync.MarshalFold(f)
			must(t, err)
			ent.Value, err = envelope.SealText(box.Box.Key, plain, envelope.AAD(providersync.PurposeFold, id, k))
			must(t, err)
			must(t, w.st.Memory.PutEntry(bg, ent))
		}
		if stripped == 0 {
			t.Fatal("setup: no pending unit to strip")
		}
	}
	g.Move(m, inbox)
	for range 8 {
		w.clock.Advance(providersync.PollEvery)
		w.poll(b, id)
	}
	if !slices.Contains(w.holds(id), 1) {
		t.Fatalf("a message back in the inbox after its unit was resumed was never copied: held=%v claim=%+v counts=%v", w.holds(id), w.claim(b, id, occ), b.Counts())
	}
}

// The eighth review's W1 table, past the ninth review's ruled limits
// (storage at 100 ms with the provider at its limit, 500 ms with it within
// 5 s a call, 2 s a command; TestTheJointLimit holds those): every row has
// slower storage, or Graph at 24 s, so each is played as past the limit:
// nothing lost, a poll that leaves its work undone never OK, and the copy
// made once the condition ends. (The polls stay as the rows' horizons.)
var eighthJointLimits = []struct {
	kind  contracts.MailboxKind
	pace  time.Duration // a call (Gmail, Graph) or a command (IMAP)
	store time.Duration
	polls int
}{
	{contracts.MailboxGmail, 24 * time.Second, 2 * time.Second, 144},
	{contracts.MailboxGmail, 14 * time.Second, 3 * time.Second, 30},
	{contracts.MailboxGmail, time.Second, 4 * time.Second, 30},
	{contracts.MailboxOutlook, 24 * time.Second, 100 * time.Millisecond, 144},
	{contracts.MailboxOutlook, 14 * time.Second, 2 * time.Second, 30},
	{contracts.MailboxOutlook, time.Second, 3 * time.Second, 30},
	{contracts.MailboxIMAP, providersync.IMAPSlowestCommand, 2 * time.Second, 144},
	{contracts.MailboxIMAP, 3 * time.Second, 2 * time.Second, 30},
	{contracts.MailboxIMAP, time.Second, 3 * time.Second, 30},
}

func TestEighthReviewSustainedStoreLimit(t *testing.T) {
	for _, r := range eighthJointLimits {
		t.Run(fmt.Sprintf("%s-%s-%s", r.kind, r.pace, r.store), func(t *testing.T) {
			eighthJoint(t, r.kind, r.pace, r.store, r.polls, false, false)
		})
	}
}

func TestEighthReviewFirstImportStoreLimit(t *testing.T) {
	for _, r := range eighthJointLimits {
		t.Run(fmt.Sprintf("%s-%s-%s", r.kind, r.pace, r.store), func(t *testing.T) {
			eighthJoint(t, r.kind, r.pace, r.store, r.polls, true, false)
		})
	}
}

// Past the table (5 s a store call, the provider fast): nothing is lost,
// every poll that leaves its work undone is told as a failure, never OK,
// and the copy is made once the store recovers (W1, b).
func TestEighthReviewStoreFiveSecondsProviderFast(t *testing.T) {
	for _, kind := range []contracts.MailboxKind{contracts.MailboxGmail, contracts.MailboxOutlook, contracts.MailboxIMAP} {
		t.Run(string(kind), func(t *testing.T) { eighthJoint(t, kind, time.Second, 5*time.Second, 30, false, false) })
	}
}

func eighthJoint(t *testing.T, kind contracts.MailboxKind, pace, storeDelay time.Duration, polls int, initial, within bool) {
	w := realWorld(t, kind)
	if initial {
		w.history = 30
	} else {
		w.history = 0
	}
	if kind == contracts.MailboxIMAP {
		w.withIMAPBound(providers.CallTimeout)
	}
	a := w.enclave()
	w.fill()
	var arrived providers.Occurrence
	if initial {
		arrived = w.real.box.Add(t, providerstest.Message(19), w.clock.Now().Add(-24*time.Hour))
	}
	id := w.connect(a)
	if !initial {
		w.settle(a, id, 4)
		arrived = w.real.box.Add(t, providerstest.Message(19), w.clock.Now())
	}
	slow := func(on bool) {
		switch kind {
		case contracts.MailboxGmail:
			w.real.gm.Configure(func(o *gmailtest.Options) {
				o.Hook = nil
				if on {
					o.Hook = func(*http.Request) *gmailtest.Answer { w.clock.Advance(pace); return nil }
				}
			})
		case contracts.MailboxOutlook:
			if on {
				w.real.gr.OnRequest(func(graphtest.Request) { w.clock.Advance(pace) })
			} else {
				w.real.gr.OnRequest(nil)
			}
		case contracts.MailboxIMAP:
			if on {
				w.real.im.SetScript(func(imaptest.Command) *imaptest.Reply { w.clock.Advance(pace); return nil })
			} else {
				w.real.im.SetScript(nil)
			}
		}
	}
	slow(true)
	previous := w.st.Interrupt
	delayed := func(ctx context.Context, step store.Step, p, k string) error {
		w.clock.Advance(storeDelay)
		return previous(ctx, step, p, k)
	}
	w.st.Interrupt = delayed
	copied := false
	for i := range polls {
		w.poll(a, id)
		sc, err := a.ScheduleOf(bg, id)
		must(t, err)
		if sc.NextDue.After(w.clock.Now()) {
			w.clock.Advance(sc.NextDue.Sub(w.clock.Now()))
		}
		// Inspect without changing the workload's clock.
		w.st.Interrupt = previous
		copied = w.stored(a, id, arrived)
		// The first polls may move the unit (durable progress); after
		// them, an import taken over at every poll is none.
		if !copied && !within && i >= 2 && sc.LastOutcome == providers.OutcomeOK {
			c := w.claim(a, id, arrived)
			if c != nil && c.State == mailboxes.ClaimImporting {
				t.Fatalf("a poll that left its import undone ended OK: counts=%v", a.Counts())
			}
		}
		w.st.Interrupt = delayed
		if copied {
			break
		}
	}
	w.st.Interrupt = previous
	if within && !copied {
		sc, err := a.ScheduleOf(bg, id)
		must(t, err)
		t.Fatalf("within the stated joint limit: no copy after %d polls; outcome=%s counts=%v", polls, sc.LastOutcome, a.Counts())
	}
	if !copied {
		// The operation recovers when the sustained delay ends.
		slow(false)
		for range 8 {
			w.clock.Advance(providersync.PollEvery)
			w.poll(a, id)
		}
		if !w.stored(a, id, arrived) {
			t.Fatal("still no copy after the delays ended")
		}
	}
}

type eighthDeadlineContext struct {
	context.Context
	at time.Time
}

func (c eighthDeadlineContext) Deadline() (time.Time, bool) { return c.at, true }

type eighthRoundTrip func(*http.Request) (*http.Response, error)

func (f eighthRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type eighthBudget struct{}

func (eighthBudget) Charge(context.Context, int) error { return nil }

func TestEighthReviewHTTPDeadlineClassification(t *testing.T) {
	for _, kind := range []contracts.MailboxKind{contracts.MailboxGmail, contracts.MailboxOutlook} {
		for _, own := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/own=%v", kind, own), func(t *testing.T) {
				parentAt := time.Now().Add(time.Hour)
				if !own {
					parentAt = time.Now().Add(-time.Second)
				}
				parent := eighthDeadlineContext{Context: bg, at: parentAt}
				ctx := providers.WithCallClock(parent, func(p context.Context, _ time.Duration) (context.Context, context.CancelFunc) {
					at := time.Now().Add(-time.Second)
					if !own {
						at = parentAt
					}
					return eighthDeadlineContext{Context: p, at: at}, func() {}
				})
				rt := eighthRoundTrip(func(r *http.Request) (*http.Response, error) {
					if got := providers.OwnBound(ctx, r.Context()); got != own {
						t.Fatalf("setup OwnBound=%v", got)
					}
					return nil, context.DeadlineExceeded
				})
				var adapter providers.Adapter
				if kind == contracts.MailboxGmail {
					var err error
					adapter, err = gmail.New(func(string) http.RoundTripper { return rt })
					must(t, err)
				} else {
					adapter = graph.New(func(string) http.RoundTripper { return rt })
				}
				src, err := adapter.Open(ctx, providers.Credential{Kind: kind, AccessToken: providers.NewSecret("token")}, eighthBudget{})
				must(t, err)
				defer src.Close()
				scope := providers.Scope{Kind: kind}
				if kind == contracts.MailboxOutlook {
					scope.Folder = "folder"
				}
				_, err = src.Evidence(ctx, scope, []providers.Occurrence{{Kind: kind, ID: "abc123"}})
				want := context.DeadlineExceeded
				if own {
					want = providers.ErrTimeout
				}
				if !errors.Is(err, want) {
					t.Fatalf("timer not yet run: got %v, want %v", err, want)
				}
			})
		}
	}
}

func TestEighthReviewDepthBoundMoveBackKeepsAndImports(t *testing.T) {
	w := realWorld(t, contracts.MailboxOutlook)
	w.history = 0
	g := w.real.gr
	f := g.CreateFolder("inbox", "moving")
	deep := "inbox"
	for i := 2; i <= providers.MaxFolderDepth; i++ {
		deep = g.CreateFolder(deep, fmt.Sprint("d", i))
	}
	a := w.enclave()
	w.fill()
	id := w.connect(a)
	w.settle(a, id, 4)
	g.Deliver(f, w.clock.Now(), providerstest.Message(1))
	w.settle(a, id, 3)
	if !slices.Contains(w.holds(id), 1) {
		t.Fatal("setup: initial copy absent")
	}
	must(t, g.MoveFolder(f, deep))
	g.Deliver(f, w.clock.Now(), providerstest.Message(2))
	for range 8 {
		w.clock.Advance(providersync.PollEvery)
		w.poll(a, id)
	}
	if !slices.Contains(w.holds(id), 1) {
		t.Fatal("published copy removed for a depth refusal")
	}
	must(t, g.MoveFolder(f, "inbox"))
	for range 12 {
		w.clock.Advance(providersync.PollEvery)
		w.poll(a, id)
	}
	if held := w.holds(id); !slices.Contains(held, 1) || !slices.Contains(held, 2) {
		t.Fatalf("folder returned: held=%v counts=%v", held, a.Counts())
	}
}

func TestEighthReviewOracleAcceptsFreshNonEvidence(t *testing.T) {
	w, a, _, id := connected(t, contracts.MailboxGmail)
	occ := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	w.settle(a, id, 3)
	c := w.claim(a, id, occ)
	if c == nil || c.State != mailboxes.ClaimStored {
		t.Fatal("setup: not stored")
	}
	box := w.box(a, id)
	must(t, a.mb.Importer().Transit(bg, box, c, mailboxes.ClaimWrite{To: mailboxes.ClaimChecking}))
	sched := newSimSched()
	p := newSimProvider(contracts.MailboxGmail, sched)
	key := simOccKey(occ)
	// The provider's actual message is gone. The fresh response below says
	// FactNone, so the engine has received no accepted evidence of that.
	p.occ[key] = &simOcc{key: key, o: occ, n: 1, status: stGone, statusLog: []simStatusAt{{seq: 10, st: stGone}}}
	p.seqNow.Store(11)
	src := &simSource{p: p, ctx: bg, budget: eighthBudget{}, token: p.accessToken()}
	type answer struct {
		ev  []providers.Evidence
		err error
	}
	answered := make(chan answer, 1)
	go func() {
		ev, err := src.Evidence(withActor(bg, "oracle-test"), providers.Scope{Kind: contracts.MailboxGmail}, []providers.Occurrence{occ})
		answered <- answer{ev, err}
	}()
	<-sched.wake
	sched.mu.Lock()
	waiter := sched.waiting[0]
	sched.mu.Unlock()
	sched.release(waiter, simFate{none: true})
	ans := <-answered
	must(t, ans.err)
	if len(ans.ev) != 1 || ans.ev[0].Fact != providers.FactNone {
		t.Fatalf("setup: answer=%v", ans.ev)
	}
	r := &simRun{script: &simScript{Kind: contracts.MailboxGmail}, sched: sched, st: &simStore{Memory: w.st.Memory}, mailbox: id, prov: p}
	oracle := newSimOracle(r)
	oracle.mb = a.mb
	oracle.box = &box
	oracle.ctx = bg
	oracle.seq = 13
	v := &simClaimView{key: c.Key, occ: key, state: mailboxes.ClaimChecking, version: c.Version, lastSeq: 10, message: c.Message}
	oracle.claims[c.Key], oracle.byOcc[key] = v, v
	oracle.items[c.Message] = &simItemView{msg: c.Message, occ: key, visible: true}
	// Model an incorrect engine committing on an old proof after that
	// non-evidence response. Only the oracle is under test here.
	must(t, a.mb.Importer().Transit(bg, box, c, mailboxes.ClaimWrite{To: mailboxes.ClaimDeleting}))
	oracle.claimWritten(simOp{actor: "oracle-test", step: store.StepEntry, partition: inboxpkg.Partition(id), key: c.Key})
	if len(oracle.findings) == 0 {
		t.Fatalf("deleting justified=%v after a fresh FactNone and no accepted evidence", v.justified)
	}
}
