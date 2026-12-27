package providersync_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/inbox"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/graph/graphtest"
	"github.com/permaily-org/permaily/internal/providers/providerstest"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/services/providersync"
	"github.com/permaily-org/permaily/internal/store"
)

func TestSixteenthResetDebts(t *testing.T) {
	t.Parallel()
	w := realWorld(t, contracts.MailboxOutlook)
	w.history = 0
	for i := 0; i < 180; i++ {
		w.real.gr.CreateFolder("msgfolderroot", fmt.Sprintf("debts-%03d", i))
	}
	a := w.enclave()
	w.fill()
	id := w.connect(a)
	w.settle(a, id, 20)
	var original []providers.Occurrence
	for i := 0; i < 600; i++ {
		original = append(original, providers.Occurrence{Kind: contracts.MailboxOutlook, ID: w.real.gr.Deliver("inbox", w.clock.Now(), providerstest.Message(i+1))})
	}
	w.settle(a, id, 100)
	if n := len(w.messages(id)); n != 600 {
		t.Fatalf("setup: copies=%d", n)
	}
	delay := 5 * time.Millisecond
	prev := w.st.Interrupt
	latency := func(ctx context.Context, s store.Step, p, k string) error {
		w.clock.Advance(delay)
		return prev(ctx, s, p, k)
	}
	w.st.Interrupt = latency
	defer func() { w.st.Interrupt = prev }()
	w.real.gr.OnRequest(func(graphtest.Request) { w.clock.Advance(200 * time.Millisecond) })
	inspect := func() (*providersync.SyncState, int, int) {
		w.st.Interrupt = prev
		defer func() { w.st.Interrupt = latency }()
		s := readSync(w, a, id)
		debts, other := 0, 0
		for _, f := range readFolds(w, a, id) {
			if f.ResetIn != "" {
				debts++
				if s.Reconcile == nil || f.ResetIn != s.Reconcile.Nonce {
					other++
				}
			}
		}
		return s, debts, other
	}
	// Public server operations only: no forged cursor, fold, claim or failed checkpoint.
	for round := 0; round < 2; round++ {
		w.real.gr.ResetSync()
		limit := 4
		if round == 1 {
			limit = 2
		}
		for i := 0; i < limit; i++ {
			out := w.poll(a, id)
			s, n, other := inspect()
			t.Logf("round=%d poll=%d outcome=%s debts=%d other=%d reconciliation=%+v", round, i, out, n, other, s.Reconcile)
			w.clock.Advance(5 * time.Minute)
		}
	}
	_, n, other := inspect()
	if n <= 120 || other <= 120 {
		t.Fatalf("setup did not produce the incompatible debt cohort: debts=%d other=%d", n, other)
	}
	fresh := providers.Occurrence{Kind: contracts.MailboxOutlook, ID: w.real.gr.Deliver("inbox", w.clock.Now(), providerstest.Message(999))}
	delay = 500 * time.Millisecond
	copiedAt, oldEnded := 0, 0
	trailingWrites := 0
	for i := 0; i < 130; i++ {
		if i == 8 {
			a = w.enclave()
			w.fill()
		}
		before := w.st.Count(store.StepEntry, inbox.Partition(id), mailboxes.KeyFold)
		out := w.poll(a, id)
		writes := w.st.Count(store.StepEntry, inbox.Partition(id), mailboxes.KeyFold) - before
		s, debts, _ := inspect()
		w.st.Interrupt = prev
		copied := w.stored(a, id, fresh)
		w.st.Interrupt = latency
		if copied && copiedAt == 0 {
			copiedAt = i + 1
		}
		if s.Reconcile == nil && oldEnded == 0 {
			oldEnded = i + 1
		}
		if i >= 120 {
			trailingWrites += writes
		}
		if i < 4 || i%10 == 9 || s.Reconcile == nil && oldEnded == i+1 {
			t.Logf("slow poll=%d outcome=%s debts=%d fold writes=%d copied=%v reconciliation=%+v", i+1, out, debts, writes, copied, s.Reconcile)
		}
		if copied && s.Reconcile == nil && debts == 0 {
			return
		}
		w.clock.Advance(5 * time.Minute)
	}
	s, remaining, _ := inspect()
	t.Logf("after 130 slow polls: copied at %d, old reconciliation ended at %d, remaining debts=%d last ten polls' fold writes=%d phase=%s", copiedAt, oldEnded, remaining, trailingWrites, s.Phase)
	w.st.Interrupt = prev
	for _, o := range original {
		if !w.stored(a, id, o) {
			t.Fatal("an original published copy was lost")
		}
	}
	if n := len(w.messages(id)); n != 601 {
		t.Fatalf("copies after slow run=%d, want 601", n)
	}
	w.st.Interrupt = latency
	// Diagnostic recovery control: only the store pace changes. A whole cohort now fits, and the owed reconciliation can start and finish.
	delay = 5 * time.Millisecond
	recovered := false
	for i := 0; i < 50; i++ {
		w.poll(a, id)
		s, debts, _ := inspect()
		if s.Reconcile == nil && debts == 0 && s.Phase == providersync.PhaseSyncing {
			t.Logf("fast-store recovery in %d polls", i+1)
			recovered = true
			break
		}
		w.clock.Advance(5 * time.Minute)
	}
	if !recovered {
		t.Fatal("diagnostic control did not settle")
	}
	t.Fatalf("supported 500 ms storage did not settle: remaining debts=%d after 130 polls, repeated tail writes=%d; new mail copied=%v", remaining, trailingWrites, copiedAt > 0)
}
