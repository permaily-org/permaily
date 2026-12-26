package providersync_test

import (
	"context"
	"errors"
	"fmt"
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
	"net/http"
	"slices"
	"testing"
	"time"
)

func TestEighthReviewLegacyUnitLosesReturn(t *testing.T)            { eighthResumeUnit(t, true) }
func TestEighthReviewNewUnitSavedAfterSurvivesRestart(t *testing.T) { eighthResumeUnit(t, false) }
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
	// The step's end write is lost: the poll ends there, the unit begun,
	// the inbox's cursor where it was.
	cut := w.st.Cut(providersynctest.Match{Step: store.StepEntry, KeyPrefix: mailboxes.KeySync})
	pollCtx, cancel := context.WithCancel(bg)
	done := make(chan providers.Outcome, 1)
	go func() { done <- a.PollNow(pollCtx, id) }()
	cut.Wait(t)
	cancel()
	cut.Fail(providersynctest.ErrCut)
	<-done
	g.OnRequest(nil)
	if !moved {
		t.Fatal("setup: the move was not made")
	}
	occ := providers.Occurrence{Kind: contracts.MailboxOutlook, ID: m}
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

func TestEighthReviewSustainedStoreLimit(t *testing.T) { eighthStoreLimit(t, 24*time.Second, false) }
func TestEighthReviewStoreFiveSecondsProviderFast(t *testing.T) {
	eighthStoreLimit(t, time.Second, false)
}
func TestEighthReviewFirstImportStoreLimit(t *testing.T) { eighthStoreLimit(t, time.Second, true) }
func eighthStoreLimit(t *testing.T, pace time.Duration, initial bool) {
	for _, kind := range []contracts.MailboxKind{contracts.MailboxGmail, contracts.MailboxOutlook, contracts.MailboxIMAP} {
		t.Run(string(kind), func(t *testing.T) {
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
			switch kind {
			case contracts.MailboxGmail:
				w.real.gm.Configure(func(o *gmailtest.Options) {
					o.Hook = func(*http.Request) *gmailtest.Answer { w.clock.Advance(pace); return nil }
				})
			case contracts.MailboxOutlook:
				w.real.gr.OnRequest(func(graphtest.Request) { w.clock.Advance(pace) })
			case contracts.MailboxIMAP:
				w.real.im.SetScript(func(imaptest.Command) *imaptest.Reply { w.clock.Advance(min(pace, 6*time.Second)); return nil })
			}
			previous := w.st.Memory.Interrupt
			w.st.Memory.Interrupt = func(ctx context.Context, step store.Step, p, k string) error {
				w.clock.Advance(5 * time.Second)
				return previous(ctx, step, p, k)
			}
			for range 30 {
				w.poll(a, id)
				sc, err := a.ScheduleOf(bg, id)
				must(t, err)
				if sc.NextDue.After(w.clock.Now()) {
					w.clock.Advance(sc.NextDue.Sub(w.clock.Now()))
				}
			}
			// Inspect without changing the workload's clock.
			w.st.Memory.Interrupt = previous
			if !w.stored(a, id, arrived) {
				sc, err := a.ScheduleOf(bg, id)
				must(t, err)
				c := w.claim(a, id, arrived)
				state, version := "absent", uint64(0)
				if c != nil {
					state, version = string(c.State), c.Version
				}
				t.Errorf("within the stated limits: no copy after 30 polls; outcome=%s claim=%s version=%d counts=%v", sc.LastOutcome, state, version, a.Counts())
				// The operation must recover when the sustained delay ends.
				switch kind {
				case contracts.MailboxGmail:
					w.real.gm.Configure(func(o *gmailtest.Options) { o.Hook = nil })
				case contracts.MailboxOutlook:
					w.real.gr.OnRequest(nil)
				case contracts.MailboxIMAP:
					w.real.im.SetScript(nil)
				}
				for range 8 {
					w.clock.Advance(providersync.PollEvery)
					w.poll(a, id)
				}
				if !w.stored(a, id, arrived) {
					t.Fatal("still no copy after latency recovered")
				}
				t.Log("copy recovered after latency ended")
			}
		})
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
				want := error(context.DeadlineExceeded)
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
