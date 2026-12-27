package providersync_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers/graph/graphtest"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/services/providersync"
	"github.com/permaily-org/permaily/internal/store"
)

func TestFifteenthPollBudget(t *testing.T) {
	t.Parallel()
	w := realWorld(t, contracts.MailboxOutlook)
	w.history = 0
	for i := range 180 {
		w.real.gr.CreateFolder("msgfolderroot", fmt.Sprintf("wide-%03d", i))
	}
	a := w.enclave()
	w.fill()
	id := w.connect(a)
	w.settle(a, id, 40)
	prev := w.st.Interrupt
	w.st.Interrupt = func(ctx context.Context, s store.Step, p, k string) error {
		w.clock.Advance(5 * time.Millisecond)
		return prev(ctx, s, p, k)
	}
	defer func() { w.st.Interrupt = prev }()
	w.real.gr.OnRequest(func(graphtest.Request) { w.clock.Advance(200 * time.Millisecond) })
	began := w.clock.Now()
	out := w.poll(a, id)
	spent := w.clock.Now().Sub(began)
	t.Logf("quiet poll: %s, elapsed=%v, declared budget=%v", out, spent, providersync.PollBudget)
	// No step begins past PollBudget; the last one ends within its own
	// time, and the lease (six minutes) holds both. A second is much more
	// than the poll's own few calls.
	if spent > providersync.PollBudget+mailboxes.IngestDeadline+time.Second {
		t.Fatalf("poll exceeded its budget and a step by %v", spent-providersync.PollBudget-mailboxes.IngestDeadline)
	}
}
