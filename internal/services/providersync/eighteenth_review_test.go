package providersync_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/graph/graphtest"
	"github.com/permaily-org/permaily/internal/providers/imap/imaptest"
	"github.com/permaily-org/permaily/internal/providers/providerstest"
	"github.com/permaily-org/permaily/internal/services/providersync"
	"github.com/permaily-org/permaily/internal/store"
)

// A fixed mix of reset debts and gone marks must end without either
// replacing the other's reconciliation forever. All inputs are provider
// operations, and both engines use the production adapter and egress.
func TestEighteenthFixedGraphObligations(t *testing.T) {
	for _, row := range []struct{ storage, provider time.Duration }{
		{100 * time.Millisecond, 20 * time.Second},
		{500 * time.Millisecond, 5 * time.Second},
	} {
		t.Run(fmt.Sprintf("%s-%s", row.storage, row.provider), func(t *testing.T) {
			w := realWorld(t, contracts.MailboxOutlook)
			w.history = 0
			var folders []string
			for i := 0; i < 24; i++ {
				folders = append(folders, w.real.gr.CreateFolder("msgfolderroot", fmt.Sprintf("mixed-%02d", i)))
			}
			a, b := w.enclave(), w.enclave()
			w.fill()
			id := w.connect(a)
			w.settle(a, id, 12)
			var original []providers.Occurrence
			for i, f := range folders {
				original = append(original, providers.Occurrence{Kind: contracts.MailboxOutlook, ID: w.real.gr.Deliver(f, w.clock.Now(), providerstest.Message(i+1))})
			}
			w.settle(a, id, 20)
			if len(w.messages(id)) != len(original) {
				t.Fatal("setup copies missing")
			}
			// Invalidating two issued token generations creates reset work
			// before the first reconciliation has completed.
			w.real.gr.ResetSync()
			w.poll(a, id)
			initialDebts := 0
			for _, c := range readFolds(w, a, id) {
				if c.ResetIn != "" {
					initialDebts++
				}
			}
			if initialDebts == 0 {
				t.Fatal("setup has no reset debt before folder purges")
			}
			t.Logf("setup has %d reset debts before twelve folder purges", initialDebts)
			w.real.gr.ResetSync()
			w.poll(a, id)
			for _, f := range folders[:12] {
				must(t, w.real.gr.DeleteFolder(f))
			}
			w.real.gr.EmptyDeletedItems()
			fresh := w.real.gr.Add(t, providerstest.Message(100), w.clock.Now())
			previous := w.st.Interrupt
			latency := func(ctx context.Context, op store.Step, p, k string) error {
				w.clock.Advance(row.storage)
				return previous(ctx, op, p, k)
			}
			defer func() { w.st.Interrupt = previous }()
			w.st.Interrupt = latency
			w.real.gr.OnRequest(func(graphtest.Request) { w.clock.Advance(row.provider) })
			for i := 0; i < 100; i++ {
				who := []*enclave{a, b}[i%2]
				w.poll(who, id)
				w.st.Interrupt = previous
				s := readSync(w, who, id)
				debts, gone, unretired := 0, 0, 0
				for _, c := range readFolds(w, who, id) {
					if c.ResetIn != "" {
						debts++
					}
					if c.GoneIn != "" {
						gone++
					}
					for _, f := range folders[:12] {
						if c.FolderID == f {
							unretired++
						}
					}
				}
				if s.Reconcile == nil && s.Resync == nil && s.Phase == providersync.PhaseSyncing && debts == 0 && gone == 0 && unretired == 0 && w.stored(who, id, fresh) {
					for j, o := range original {
						if w.stored(who, id, o) != (j >= 12) {
							t.Fatalf("wrong occurrence %d after settlement", j)
						}
					}
					if len(w.messages(id)) != 13 {
						t.Fatal("unexpected copy count")
					}
					t.Logf("fixed mix settled in %d polls; 12 survivors and fresh mail, no debts or gone marks", i+1)
					return
				}
				w.st.Interrupt = latency
				w.clock.Advance(providersync.PollEvery)
			}
			t.Fatal("fixed mixed obligations did not settle")
		})
	}
}

// Multiple folders have history left while new live mail and hourly
// presence compete with it. Repeated time cuts must not pin the rotation
// or prevent either stream from being copied at either supported row.
func TestEighteenthIMAPPartsAndRotation(t *testing.T) {
	for _, row := range []struct{ storage, command time.Duration }{
		{100 * time.Millisecond, 6 * time.Second},
		{500 * time.Millisecond, 2 * time.Second},
	} {
		t.Run(fmt.Sprintf("%s-%s", row.storage, row.command), func(t *testing.T) {
			w := realWorld(t, contracts.MailboxIMAP)
			w.withIMAPBound(providers.CallTimeout)
			var folders []string
			var history []providers.Occurrence
			for i := 0; i < 6; i++ {
				f := fmt.Sprintf("turn-%02d", i)
				w.real.im.AddFolder(f, "")
				folders = append(folders, f)
				for j := 0; j < 4; j++ {
					history = append(history, w.real.im.AddTo(f, providerstest.Message(i*10+j), w.clock.Now().Add(-time.Hour)))
				}
			}
			a, b := w.enclave(), w.enclave()
			w.fill()
			id := w.connect(a)
			previous := w.st.Interrupt
			latency := func(ctx context.Context, op store.Step, p, k string) error {
				w.clock.Advance(row.storage)
				return previous(ctx, op, p, k)
			}
			defer func() { w.st.Interrupt = previous }()
			w.st.Interrupt = latency
			w.real.im.SetScript(func(c imaptest.Command) *imaptest.Reply {
				w.clock.Advance(row.command)
				return nil
			})
			w.poll(a, id)
			w.st.Interrupt = previous
			pending := 0
			for _, c := range readFolds(w, a, id) {
				if strings.HasPrefix(c.Name, "turn-") && !c.BackfillDone {
					pending++
				}
			}
			if pending == 0 {
				t.Fatal("setup had no history left after first poll")
			}
			var live []providers.Occurrence
			for i, f := range folders {
				live = append(live, w.real.im.AddTo(f, providerstest.Message(100+i), w.clock.Now()))
			}
			w.st.Interrupt = latency
			for i := 0; i < 60; i++ {
				w.clock.Advance(providersync.PollEvery)
				who := []*enclave{a, b}[i%2]
				w.poll(who, id)
				w.st.Interrupt = previous
				all := true
				for _, o := range append(append([]providers.Occurrence{}, history...), live...) {
					all = all && w.stored(who, id, o)
				}
				if all {
					if len(w.messages(id)) != 30 {
						t.Fatal("duplicate or extra copies")
					}
					t.Logf("all 24 history and six live copies in %d follow-up polls, %d pending history folders initially", i+1, pending)
					return
				}
				w.st.Interrupt = latency
			}
			t.Fatal("a folder's history or live mail did not progress")
		})
	}
}
