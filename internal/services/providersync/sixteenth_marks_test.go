package providersync_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers/graph/graphtest"
	"github.com/permaily-org/permaily/internal/providers/providerstest"
	"github.com/permaily-org/permaily/internal/store"
)

// R16.1's sibling: a tree of folders deleted for good, at a slow store. The
// marks and the drops are a write a folder, and the reconciliation that
// retires them ends, however many steps they take.
func TestManyGoneFoldersAtASlowStoreAreRetired(t *testing.T) {
	t.Parallel()
	w := realWorld(t, contracts.MailboxOutlook)
	w.history = 0
	var ids []string
	for i := 0; i < 180; i++ {
		ids = append(ids, w.real.gr.CreateFolder("msgfolderroot", fmt.Sprintf("gone-%03d", i)))
	}
	a := w.enclave()
	w.fill()
	id := w.connect(a)
	w.settle(a, id, 20)
	for i, f := range ids {
		w.real.gr.Deliver(f, w.clock.Now(), providerstest.Message(i+1))
	}
	w.settle(a, id, 100)
	if n := len(w.messages(id)); n != len(ids) {
		t.Fatalf("setup: copies=%d", n)
	}
	prev := w.st.Interrupt
	latency := func(ctx context.Context, s store.Step, p, k string) error {
		w.clock.Advance(500 * time.Millisecond)
		return prev(ctx, s, p, k)
	}
	defer func() { w.st.Interrupt = prev }()
	w.st.Interrupt = latency
	w.real.gr.OnRequest(func(graphtest.Request) { w.clock.Advance(200 * time.Millisecond) })
	for _, f := range ids {
		must(t, w.real.gr.DeleteFolder(f))
	}
	w.real.gr.EmptyDeletedItems()
	for i := 0; i < 120; i++ {
		out := w.poll(a, id)
		w.st.Interrupt = prev
		s := readSync(w, a, id)
		folds, copies := len(readFolds(w, a, id)), len(w.messages(id))
		w.st.Interrupt = latency
		if i%10 == 9 {
			t.Logf("poll %d: %s, folds %d, copies %d, reconciliation %+v", i+1, out, folds, copies, s.Reconcile)
		}
		if copies == 0 && s.Reconcile == nil && folds < 20 {
			t.Logf("retired after %d polls", i+1)
			return
		}
		w.clock.Advance(5 * time.Minute)
	}
	t.Fatal("the folders gone were never retired")
}
