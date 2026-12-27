package providersync_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"slices"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/graph/graphtest"
	"github.com/permaily-org/permaily/internal/providers/imap/imaptest"
	"github.com/permaily-org/permaily/internal/providers/providerstest"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/services/providersync"
	"github.com/permaily-org/permaily/internal/store"
)

func TestEleventhGmailResetKeepsToldLive(t *testing.T) {
	w := newWorld(t, contracts.MailboxGmail)
	w.history = 0
	a := w.enclave()
	w.fill()
	id := w.connect(a)
	w.settle(a, id, 3)
	o := w.fake.Add(t, providerstest.Message(1), w.clock.Now().AddDate(0, 0, -3))
	flipped := false
	w.fake.Before = func(c providerstest.Call) error {
		if c.Method == "raw" && !flipped {
			flipped = true
			w.fake.Relabel(o, "SPAM")
		}
		return nil
	}
	w.settle(a, id, 3)
	w.fake.Before = nil
	c := w.claim(a, id, o)
	if c == nil || c.State != mailboxes.ClaimExcluded || c.Origin != mailboxes.OriginLive {
		t.Fatalf("setup claim %+v", c)
	}
	w.fake.Relabel(o, "INBOX")
	reset := false
	w.hooks.set(func(h *hooks) {
		h.live = func(src providers.Source, ctx context.Context, r providers.LiveRequest) (providers.Page, error) {
			if !reset {
				reset = true
				return providers.Page{}, providers.ErrReset
			}
			return src.Live(ctx, r)
		}
	})
	w.settle(a, id, 10)
	if !w.stored(a, id, o) {
		t.Fatalf("live admission lost when restored message reached reset enumeration: %+v", w.claim(a, id, o))
	}
}

func TestEleventhIMAPPrefixSurvivesLostPlaceMark(t *testing.T) {
	w := realWorld(t, contracts.MailboxIMAP)
	w.withIMAPBound(providers.CallTimeout)
	w.history = 0
	makeEnclave := func() *enclave {
		return w.enclaveWith(func(c *providersync.Config) { c.Adapters[w.kind] = hookedAdapter{Adapter: w.real.adapter, h: &w.hooks} })
	}
	a, b := makeEnclave(), makeEnclave()
	w.fill()
	id := w.connect(a)
	w.settle(a, id, 4)
	o := w.real.im.Add(t, providerstest.Message(1), w.clock.Now())
	for i := 2; i <= 12; i++ {
		w.real.im.Add(t, providerstest.Message(i), w.clock.Now())
	}
	refused := false
	w.hooks.set(func(h *hooks) {
		h.raw = func(src providers.Source, ctx context.Context, occ providers.Occurrence, buf []byte) (providers.Fetched, error) {
			got, err := src.Raw(ctx, occ, buf)
			if occ == o && !refused {
				refused = true
				got.Class = providers.ClassExcluded
			}
			return got, err
		}
	})
	ctx, cancel := context.WithCancel(bg)
	defer cancel()
	previous := w.st.Interrupt
	w.real.im.SetScript(func(imaptest.Command) *imaptest.Reply { w.clock.Advance(2 * time.Second); return nil })
	lost := false
	var interrupt func(context.Context, store.Step, string, string) error
	interrupt = func(ctx context.Context, s store.Step, p, k string) error {
		w.clock.Advance(500 * time.Millisecond)
		if s == store.StepEntry && strings.HasPrefix(k, mailboxes.KeyFold) {
			w.st.Interrupt = previous
			fs := readFolds(w, a, id)
			w.st.Interrupt = interrupt
			for _, f := range fs {
				if f.Unit != nil && f.Unit.Prefix > 0 && f.PassedOver.IsZero() {
					lost = true
					cancel()
					return fmt.Errorf("lost end write after prefix")
				}
			}
		}
		return previous(ctx, s, p, k)
	}
	w.st.Interrupt = interrupt
	a.PollNow(ctx, id)
	w.st.Interrupt = previous
	w.real.im.SetScript(nil)
	w.hooks.set(func(h *hooks) { h.raw = nil })
	// Since R11.1 a prefix stops before a refusal for place whose mark is
	// not durable, so the state that loses the end write (a prefix past the
	// refusal, no passed_over) is not met: lost stays false and the poll
	// ends as usual. Without R11.1 it is met, the end write is lost, and
	// the message is never copied. (A resumption whose mark was lost and
	// whose prefix stops short is X8's: TestAResumedUnitJudgesARefusalAgain.)
	if !refused {
		t.Fatalf("setup refused=%v lost=%v folds=%+v", refused, lost, readFolds(w, a, id))
	}
	for range 12 {
		w.clock.Advance(providersync.PollEvery)
		w.poll(b, id)
	}
	if !w.stored(b, id, o) {
		t.Fatalf("refusal was skipped by prefix after mark lost; claim=%+v folds=%+v held=%v", w.claim(b, id, o), readFolds(w, b, id), w.holds(id))
	}
}

func TestEleventhGraphBandDiagnostic(t *testing.T) {
	if testing.Short() || raceOn {
		t.Skip("hours of played time; run without -short and -race")
	}
	w := realWorld(t, contracts.MailboxOutlook)
	w.history = 0
	a := w.enclave()
	w.fill()
	id := w.connect(a)
	w.settle(a, id, 4)
	var arrivals []providers.Occurrence
	for j := range 100 {
		arrivals = append(arrivals, w.real.box.Add(t, providerstest.Message(19+j), w.clock.Now()))
	}
	previous := w.st.Interrupt
	pace := 24 * time.Second
	w.real.gr.OnRequest(func(graphtest.Request) { w.clock.Advance(pace) })
	defer w.real.gr.OnRequest(nil)
	slowStore := func(ctx context.Context, step store.Step, p, k string) error {
		w.clock.Advance(100 * time.Millisecond)
		return previous(ctx, step, p, k)
	}
	stored := func() int {
		n := 0
		for _, o := range arrivals {
			if w.stored(a, id, o) {
				n++
			}
		}
		return n
	}
	poll := func() (int, providers.Outcome) {
		before := stored()
		beforeSync := readSync(w, a, id)
		beforeFolds := readFolds(w, a, id)
		w.st.Interrupt = slowStore
		w.poll(a, id)
		w.st.Interrupt = previous
		sc, err := a.ScheduleOf(bg, id)
		must(t, err)
		if sc.NextDue.After(w.clock.Now()) {
			w.clock.Advance(sc.NextDue.Sub(w.clock.Now()))
		}
		n := stored() - before
		if n == 0 && sc.LastOutcome == providers.OutcomeOK {
			t.Logf("zero-copy OK: before sync=%+v after sync=%+v", beforeSync, readSync(w, a, id))
			afterFolds := readFolds(w, a, id)
			for k, f := range afterFolds {
				t.Logf("%s unit before=%+v after=%+v", k, beforeFolds[k].Unit, f.Unit)
			}
		}
		return n, sc.LastOutcome
	}
	for i := range 24 {
		copied, outcome := poll()
		if i > 0 && copied == 0 && outcome == providers.OutcomeOK {
			// The first learns the parents' links: progress (W1).
			t.Logf("band poll %d copied nothing and ended OK", i)
		}
	}
	for _, o := range arrivals {
		if c := w.claim(a, id, o); c != nil && (c.State == mailboxes.ClaimGone || c.State == mailboxes.ClaimExcluded) {
			t.Fatalf("a message lost in the band: %+v", c)
		}
	}
	inBand := stored()
	pace = 5 * time.Second
	first := -1
	for i := range 22 {
		if copied, _ := poll(); copied > 0 && first < 0 {
			first = i
		}
		if stored() == len(arrivals) {
			break
		}
	}
	t.Logf("in the band %d of 100 copied; back at 5 s, the first copy at poll %d, %d copied", inBand, first, stored())
	if inBand < len(arrivals) && (first < 0 || first > 1) {
		t.Errorf("back at 5 s a call, the first copy came at poll %d", first)
	}
	if stored() != len(arrivals) {
		t.Errorf("back at 5 s a call, %d of 100 copied in 22 polls", stored())
	}
	held := w.holds(id)
	if len(slices.Compact(slices.Clone(held))) != len(held) {
		t.Errorf("a message copied twice: %v", held)
	}
}

// TestAStalledPollMeasuresThePaceAgain (the ninth review, X1): Graph at
// 24.9 s a call with storage at 100 ms, so an import's two calls never fit
// and the polls send no request at all; then Graph is back at 5 s a call.
// Two steps that started nothing forget the pace kept, so the next poll
// measures it again and copies the message within two polls, not after
// KeepFor (twelve polls).
