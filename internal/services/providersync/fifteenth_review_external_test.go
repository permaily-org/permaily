package providersync_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/graph/graphtest"
	"github.com/permaily-org/permaily/internal/providers/imap/imaptest"
	"github.com/permaily-org/permaily/internal/providers/providerstest"
	"github.com/permaily-org/permaily/internal/store"
)

func TestFifteenthWide(t *testing.T) {
	t.Parallel()
	for _, kind := range []contracts.MailboxKind{contracts.MailboxOutlook, contracts.MailboxIMAP} {
		for _, what := range []string{"reinclude", "rename", "reset", "initial-mail", "ordinary", "slow-provider", "uneven-store", "fast-limit"} {
			if what == "slow-provider" && kind != contracts.MailboxOutlook {
				continue
			}
			t.Run(string(kind)+"/"+what, func(t *testing.T) {
				t.Parallel()
				w := realWorld(t, kind)
				w.history = 0
				graph := kind == contracts.MailboxOutlook
				var all []string
				for i := range 190 {
					name := fmt.Sprintf("wide-%03d", i)
					if graph {
						all = append(all, w.real.gr.CreateFolder("msgfolderroot", name))
					} else {
						w.real.im.AddFolder(name, "")
						all = append(all, name)
					}
				}
				deliver := func(f string, n int) providers.Occurrence {
					if graph {
						return providers.Occurrence{Kind: kind, ID: w.real.gr.Deliver(f, w.clock.Now(), providerstest.Message(n))}
					}
					return w.real.im.AddTo(f, providerstest.Message(n), w.clock.Now())
				}
				a := w.enclave()
				w.fill()
				id := w.connect(a)
				if what != "initial-mail" {
					w.settle(a, id, 40)
				}
				if what == "reset" || what == "reinclude" {
					for i, f := range all {
						deliver(f, 1000+i)
					}
					w.settle(a, id, 40)
				}
				var want []providers.Occurrence
				switch what {
				case "reinclude":
					for _, f := range all {
						if graph {
							must(t, w.real.gr.MoveFolder(f, "junkemail"))
						} else {
							w.real.im.SetRoles(f, imap.MailboxAttrJunk)
						}
					}
					w.settle(a, id, 40)
					for i, f := range all {
						want = append(want, deliver(f, i+1))
					}
					w.settle(a, id, 40)
					for _, f := range all {
						if graph {
							must(t, w.real.gr.MoveFolder(f, "msgfolderroot"))
						} else {
							w.real.im.SetRoles(f)
						}
					}
				case "rename":
					for i, f := range all {
						name := fmt.Sprintf("renamed-%03d", i)
						if graph {
							w.real.gr.RenameFolder(f, name)
						} else {
							w.real.im.DeleteFolder(f)
							w.real.im.AddFolder(name, "")
							all[i] = name
						}
					}
				case "reset":
					if graph {
						w.real.gr.ResetSync()
					} else {
						for _, f := range all {
							w.real.im.Recreate(f)
						}
					}
				}
				if what == "initial-mail" {
					for i, f := range all {
						want = append(want, deliver(f, i+1))
					}
				}
				if len(want) == 0 {
					for _, f := range []string{all[0], all[95], all[189]} {
						want = append(want, deliver(f, len(want)+1))
					}
				}
				delay, pace := 500*time.Millisecond, 200*time.Millisecond
				if what == "ordinary" {
					delay = 5 * time.Millisecond
				}
				if what == "fast-limit" {
					pace = 5 * time.Second
				}
				if what == "slow-provider" {
					delay, pace = 100*time.Millisecond, 20*time.Second
				}
				previous := w.st.Interrupt
				w.st.Interrupt = func(ctx context.Context, s store.Step, p, k string) error {
					if what == "uneven-store" && s != store.StepEntry {
						w.clock.Advance(5 * time.Millisecond)
					} else {
						w.clock.Advance(delay)
					}
					return previous(ctx, s, p, k)
				}
				defer func() { w.st.Interrupt = previous }()
				if graph {
					w.real.gr.OnRequest(func(graphtest.Request) { w.clock.Advance(pace) })
				} else {
					w.real.im.SetScript(func(imaptest.Command) *imaptest.Reply {
						cmdPace := 200 * time.Millisecond
						if what == "fast-limit" {
							cmdPace = 2 * time.Second
						}
						w.clock.Advance(cmdPace)
						return nil
					})
				}
				b := w.enclave()
				w.fill()
				limit := 50
				if what == "ordinary" {
					limit = 8
				}
				if what == "slow-provider" {
					limit = 600
				}
				for i := range limit {
					who := []*enclave{a, b}[i%2]
					began := w.clock.Now()
					out := w.poll(who, id)
					spent := w.clock.Now().Sub(began)
					// Inspection does not consume the poll's played time.
					w.st.Interrupt = previous
					n := 0
					for _, o := range want {
						if w.stored(who, id, o) {
							n++
						}
					}
					s := readSync(w, who, id)
					if i < 8 || i%10 == 9 || n == len(want) {
						t.Logf("poll %d: %s spent=%v copied=%d/%d phase=%s folders=%d next=%d reconcile=%v", i+1, out, spent, n, len(want), s.Phase, len(s.Folders), s.NextFolder, s.Reconcile != nil)
					}
					w.st.Interrupt = func(ctx context.Context, s store.Step, p, k string) error {
						if what == "uneven-store" && s != store.StepEntry {
							w.clock.Advance(5 * time.Millisecond)
						} else {
							w.clock.Advance(delay)
						}
						return previous(ctx, s, p, k)
					}
					if n == len(want) && (what != "reset" || s.Phase == "syncing" && s.Reconcile == nil) && (what != "rename" || len(s.Folders) <= 200) {
						return
					}
					if what == "slow-provider" && i%20 == 19 {
						for j, o := range want {
							c := w.claim(who, id, o)
							if c == nil {
								t.Logf("message %d: no claim", j)
							} else {
								t.Logf("message %d: state=%s version=%d claimed=%v", j, c.State, c.Version, c.ClaimedAt)
							}
						}
					}
					if what == "slow-provider" {
						w.clock.Advance(max(0, began.Add(5*time.Minute).Sub(w.clock.Now())))
					} else {
						w.clock.Advance(5 * time.Minute)
					}
				}
				t.Fatalf("mail not copied within %d polls", limit)
			})
		}
	}
}
