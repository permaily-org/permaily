package providersync_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/inbox"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/imap/imaptest"
	"github.com/permaily-org/permaily/internal/providers/providerstest"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/services/providersync"
	"github.com/permaily-org/permaily/internal/store"
)

func TestSixteenthIMAPClaimsAtBothRows(t *testing.T) {
	t.Parallel()
	for _, row := range []struct{ storage, command time.Duration }{{100 * time.Millisecond, 6 * time.Second}, {500 * time.Millisecond, 2 * time.Second}} {
		for _, mode := range []string{"stored", "stale-imports", "presence"} {
			t.Run(fmt.Sprintf("%s-%s/%s", row.storage, row.command, mode), func(t *testing.T) {
				w := realWorld(t, contracts.MailboxIMAP)
				w.withIMAPBound(providers.CallTimeout)
				w.history = 0
				a, b := w.enclave(), w.enclave()
				w.fill()
				id := w.connect(a)
				w.settle(a, id, 6)
				var old []providers.Occurrence
				for n := 0; n < 100; n++ {
					old = append(old, w.real.im.Add(t, providerstest.Message(n+1), w.clock.Now()))
				}
				if mode == "stale-imports" {
					box := w.box(a, id)
					for _, o := range old {
						_, err := a.mb.Importer().ClaimAs(bg, box, o, mailboxes.OriginLive, w.clock.Now())
						must(t, err)
					}
					w.clock.Advance(mailboxes.ClaimStale + time.Second)
				} else {
					w.settle(a, id, 20)
					for _, o := range old {
						if !w.stored(a, id, o) {
							t.Fatal("setup old copy missing")
						}
					}
				}
				if mode == "presence" {
					for _, o := range old {
						w.real.im.Delete(t, o)
					}
					w.clock.Advance(2 * time.Hour)
				} else {
					must(t, w.st.Memory.DeleteEntry(bg, inbox.Partition(id), mailboxes.KeySync))
				}
				fresh := w.real.im.Add(t, providerstest.Message(1001), w.clock.Now())
				prev := w.st.Interrupt
				delay := func(ctx context.Context, s store.Step, p, k string) error {
					w.clock.Advance(row.storage)
					return prev(ctx, s, p, k)
				}
				w.st.Interrupt = delay
				defer func() { w.st.Interrupt = prev }()
				w.real.im.SetScript(func(imaptest.Command) *imaptest.Reply { w.clock.Advance(row.command); return nil })
				for i := 0; i < 100; i++ {
					who := []*enclave{a, b}[i%2]
					out := w.poll(who, id)
					w.st.Interrupt = prev
					s := readSync(w, who, id)
					terminal := 0
					for _, o := range old {
						c := w.claim(who, id, o)
						if c != nil && ((mode == "presence" && c.State == mailboxes.ClaimGone) || (mode != "presence" && c.State == mailboxes.ClaimStored && s.Reconcile == nil)) {
							terminal++
						}
					}
					if i < 4 || i%10 == 9 || terminal == 100 {
						t.Logf("poll=%d out=%s terminal=%d fresh=%v reconcile=%+v", i, out, terminal, w.stored(who, id, fresh), s.Reconcile)
					}
					if terminal == 100 && w.stored(who, id, fresh) && s.Phase == providersync.PhaseSyncing {
						return
					}
					w.st.Interrupt = delay
					w.clock.Advance(5 * time.Minute)
				}
				t.Fatal("supported IMAP workload did not finish")
			})
		}
	}
}
