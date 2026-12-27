package providersync_test

import (
	"context"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/inbox"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/providerstest"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/services/providersync"
	"github.com/permaily-org/permaily/internal/store"
)

// A reconciliation of 150 messages at 500 ms a store call ends, and new
// mail does not wait for it to: a step opens no more claims than it can
// read the evidence of and end (the fifteenth review, R15.2, which found
// IMAP's; the three providers).
func TestAReconciliationAtTheSlowRowEnds(t *testing.T) {
	for _, kind := range contracts.MailboxProviderKinds {
		t.Run(string(kind), func(t *testing.T) {
			w := newWorld(t, kind)
			w.history = 0
			a := w.enclave()
			w.fill()
			id := w.connect(a)
			w.settle(a, id, 4)
			var old []providers.Occurrence
			for i := range 150 {
				old = append(old, w.fake.Add(t, providerstest.Message(i+1), w.clock.Now()))
			}
			w.settle(a, id, 30)
			for _, o := range old {
				if !w.stored(a, id, o) {
					t.Fatal("setup: old mail missing")
				}
			}
			must(t, w.st.Memory.DeleteEntry(bg, inbox.Partition(id), mailboxes.KeySync))
			previous := w.st.Interrupt
			w.st.Interrupt = func(ctx context.Context, step store.Step, partition, key string) error {
				w.clock.Advance(500 * time.Millisecond)
				return previous(ctx, step, partition, key)
			}
			w.fake.Before = func(providerstest.Call) error { w.clock.Advance(200 * time.Millisecond); return nil }
			fresh := w.fake.Add(t, providerstest.Message(500), w.clock.Now())
			copied, ended := 0, 0
			for i := range 60 {
				if i%7 == 6 {
					a = w.enclave()
					w.fill()
				}
				w.poll(a, id)
				w.clock.Advance(5 * time.Minute)
				if copied == 0 && w.stored(a, id, fresh) {
					copied = i + 1
				}
				if s := readSync(w, a, id); s.Reconcile == nil && s.Phase == providersync.PhaseSyncing {
					ended = i + 1
					break
				}
			}
			for _, o := range old {
				if !w.stored(a, id, o) {
					t.Fatalf("an old copy is lost: %+v", w.claim(a, id, o))
				}
			}
			if copied == 0 || ended == 0 {
				t.Fatalf("new mail copied at poll %d, the reconciliation ended at %d: %+v", copied, ended, readSync(w, a, id).Reconcile)
			}
			t.Logf("new mail copied at poll %d, the reconciliation ended at %d", copied, ended)
		})
	}
}
