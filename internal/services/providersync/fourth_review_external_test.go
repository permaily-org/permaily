package providersync_test

import (
	"context"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/inbox"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/graph/graphtest"
	"github.com/permaily-org/permaily/internal/providers/providerstest"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/services/providersync"
	"github.com/permaily-org/permaily/internal/services/providersync/providersynctest"
	"github.com/permaily-org/permaily/internal/store"
)

func TestFourthReviewSecondEpochResetDuringReconciliation(t *testing.T) {
	w, a, _, id := imapWorld(t)
	old := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	w.settle(a, id, 2)
	w.fake.Revalidate("INBOX")

	first := true
	w.hooks.set(func(h *hooks) {
		h.evidence = func(src providers.Source, ctx context.Context,
			sc providers.Scope, os []providers.Occurrence,
		) ([]providers.Evidence, error) {
			ev, err := src.Evidence(ctx, sc, os)
			if err == nil && first {
				for i, o := range os {
					if o == old {
						ev[i] = providers.Evidence{Occurrence: o}
						first = false
					}
				}
			}
			return ev, err
		}
	})
	w.settle(a, id, 1)
	if !w.stored(a, id, old) || first {
		t.Fatal("old copy not held after no evidence")
	}

	box, err := a.mb.Open(bg, caller(), id, mailboxes.AccessDeleteMessages)
	must(t, err)
	r := inbox.NewReaderAt(w.st, w.clock.Now)
	for _, c := range claims(w, a, id) {
		if c.Occurrence != old {
			_, err = r.Delete(bg, box, []string{c.Message})
			must(t, err)
		}
	}

	reset := false
	w.hooks.set(func(h *hooks) {
		h.evidence = func(src providers.Source, ctx context.Context,
			sc providers.Scope, os []providers.Occurrence,
		) ([]providers.Evidence, error) {
			for _, o := range os {
				if o == old && !reset {
					reset = true
					w.fake.Revalidate("INBOX")
				}
			}
			return src.Evidence(ctx, sc, os)
		}
		h.enumerate = func(src providers.Source, ctx context.Context,
			q providers.EnumerateRequest,
		) (providers.Page, error) {
			if reset {
				return providers.Page{}, providers.ErrUnavailable
			}
			return src.Enumerate(ctx, q)
		}
	})
	s := readSync(w, a, id)
	s.Reconcile = &providersync.Reconcile{
		Nonce: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", StartedAt: w.clock.Now(),
	}
	writeSync(w, a, id, s)
	w.poll(a, id)
	if !reset {
		t.Fatal("second reset not reached")
	}
	if !w.stored(a, id, old) {
		t.Fatal("only copy removed using enumeration of the wrong epoch")
	}
}

func TestFourthReviewCachedExcludedParentLosesReincludedMail(t *testing.T) {
	w := realWorld(t, contracts.MailboxOutlook)
	g := w.real.gr
	f := g.CreateFolder("junkemail", "Temporary")
	a := w.enclave()
	w.fill()
	id := w.connect(a)
	w.settle(a, id, 3)

	msg := g.Deliver("inbox", w.clock.Now(), providerstest.Message(1))
	moved := false
	g.OnRequest(func(q graphtest.Request) {
		if q.Op == "message" && !moved {
			moved = true
			g.Move(msg, f)
		}
	})
	w.settle(a, id, 2)
	g.OnRequest(nil)
	if !moved {
		t.Fatal("parent read not reached")
	}
	if len(w.holds(id)) != 0 {
		t.Fatal("expected excluded mail before folder move")
	}

	must(t, g.MoveFolder(f, "msgfolderroot"))
	w.settle(a, id, 6)
	w.clock.Advance(providersync.KeepFor + time.Minute)
	w.settle(a, id, 6)
	if len(w.holds(id)) != 1 {
		t.Fatal("reincluded mail remains uncopied after cache expiration")
	}
}

// R3: at 26 seconds a Graph call is past providers.CallTimeout, on the
// step's clock: a timeout, the poll backs off and the mailbox's state says
// so; under it (24) the import's calls fit and the message is copied.
// (The review's reproduction asked 26 seconds to copy; the ruling makes it
// a failure.)
func TestFourthReviewGraphAt26Seconds(t *testing.T) {
	for _, c := range []struct {
		latency time.Duration
		copied  bool
	}{{26 * time.Second, false}, {24 * time.Second, true}} {
		t.Run(c.latency.String(), func(t *testing.T) {
			w := realWorld(t, contracts.MailboxOutlook)
			w.history = 0
			a := w.enclave()
			w.fill()
			id := w.connect(a)
			w.real.gr.Deliver("inbox", w.clock.Now(), providerstest.Message(1))
			w.real.gr.OnRequest(func(graphtest.Request) {
				w.clock.Advance(c.latency)
			})
			timeouts := 0
			for range 24 {
				if w.poll(a, id) == providers.OutcomeTimeout {
					timeouts++
				}
				if sc, err := a.ScheduleOf(bg, id); err == nil && sc.NextDue.After(w.clock.Now()) {
					w.clock.Advance(sc.NextDue.Sub(w.clock.Now()))
				}
			}
			copied := len(w.holds(id)) == 1
			if copied != c.copied || !c.copied && timeouts == 0 {
				t.Fatalf("at %v: copied %v, %d timeouts, counts %v", c.latency, copied, timeouts, a.Counts())
			}
			if !c.copied {
				sc, err := a.ScheduleOf(bg, id)
				must(t, err)
				if sc.Failures == 0 || sc.LastOutcome != providers.OutcomeTimeout {
					t.Fatalf("no backoff shown: %+v", sc)
				}
			}
		})
	}
}

func TestFourthReviewTakeoverCrashLosesRefusalReason(t *testing.T) {
	w, a, _, id := graphWorld(t)
	o := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	w.hooks.set(func(h *hooks) {
		h.raw = func(providers.Source, context.Context, providers.Occurrence, []byte) (providers.Fetched, error) {
			return providers.Fetched{}, providers.ErrTooLarge
		}
	})
	w.settle(a, id, 2)
	if c := w.claim(a, id, o); c.ExcludedWhy != mailboxes.ExcludedTooLarge {
		t.Fatalf("initial exclusion %+v", c)
	}
	w.fake.Move(o, providerstest.GraphArchive)
	cut := w.st.Cut(providersynctest.Match{Step: store.StepEntry, KeyPrefix: inbox.KeySeenProvider})
	done := pollIn(a, id)
	cut.Wait(t)
	cut.Ambiguous(providersynctest.ErrCut)
	<-done
	if c := w.claim(a, id, o); c.State != mailboxes.ClaimImporting {
		t.Fatalf("expected fresh takeover %+v", c)
	}
	w.hooks.set(func(h *hooks) { h.raw = nil })
	f := w.fake.AddFolder(providerstest.GraphJunk, "")
	w.fake.Move(o, f)
	w.clock.Advance(providersync.PollEvery)
	w.settle(a, id, 5)
	if c := w.claim(a, id, o); c.Counts().TooLarge != 1 {
		t.Fatalf("durable too_large reason lost after takeover: state=%s reason=%s refused=%s", c.State, c.ExcludedWhy, c.Refused)
	}
}

func TestFourthReviewSameFirstPageHidesRoundRestart(t *testing.T) {
	w := realWorld(t, contracts.MailboxOutlook)
	a, b := w.enclave(), w.enclave()
	w.fill()
	last := ""
	for i := range 101 {
		last = w.real.gr.Deliver("inbox", w.clock.Now().Add(-24*time.Hour-time.Duration(i)*time.Second), providerstest.Message(i+1))
	}
	id := w.connect(a)
	cutAt(t, w, a, id, mailboxes.KeyFold, func() bool { return len(w.messages(id)) >= 100 })
	var key string
	var saved []byte
	for k, f := range readFolds(w, a, id) {
		if f.FolderID == w.real.gr.WellKnownID("inbox") {
			key = k
			ent, err := w.st.Memory.GetEntry(bg, inbox.Partition(id), k)
			must(t, err)
			saved = append([]byte(nil), ent.Value...)
		}
	}
	if saved == nil {
		t.Fatal("no first-page checkpoint")
	}
	w.settle(b, id, 10)
	if len(w.messages(id)) != 101 {
		t.Fatal("not all copied")
	}
	w.real.gr.Purge(last)
	// Replay the authentic earlier sealed checkpoint with its unfinished
	// first-page unit. The first 100 items are unchanged; the tail is new.
	ent, err := w.st.Memory.GetEntry(bg, inbox.Partition(id), key)
	must(t, err)
	ent.Value = saved
	must(t, w.st.Memory.PutEntry(bg, ent))
	c := w.enclave()
	w.clock.Advance(providersync.PollEvery)
	w.settle(c, id, 8)
	if len(w.messages(id)) != 100 {
		t.Fatalf("new snapshot with same first page skipped the deleted tail message: %d copies", len(w.messages(id)))
	}
}
