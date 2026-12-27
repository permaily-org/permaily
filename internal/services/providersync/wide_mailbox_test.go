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
	"github.com/permaily-org/permaily/internal/store"
)

// A mailbox of nearly MaxFolders at the slower storage row (500 ms a store
// call, the provider fast) does in parts whatever costs a store call a
// folder, each poll going on where the last stopped (the fourteenth
// review, R14.2, and its neighbours): its first import, the state lost, a
// folder's cursor lost, 150 folders deleted at once. New mail is then
// copied, and the old copy stays. Through the real adapters.
func TestAWideMailboxAtTheSlowRow(t *testing.T) {
	t.Parallel()
	const folders, polls, slowest = 190, 40, 500 * time.Millisecond
	for _, kind := range []contracts.MailboxKind{contracts.MailboxOutlook, contracts.MailboxIMAP} {
		for _, what := range []string{"first import", "state lost", "cursor lost", "150 deleted"} {
			t.Run(fmt.Sprintf("%s %s", kind, what), func(t *testing.T) {
				w := realWorld(t, kind)
				w.history = 0
				outlook := kind == contracts.MailboxOutlook
				var all []string
				for i := range folders {
					name := fmt.Sprintf("wide-%03d", i)
					if outlook {
						all = append(all, w.real.gr.CreateFolder("msgfolderroot", name))
					} else {
						w.real.im.AddFolder(name, "")
						all = append(all, name)
					}
				}
				deliver := func(folder string, n int) providers.Occurrence {
					if outlook {
						return providers.Occurrence{Kind: kind, ID: w.real.gr.Deliver(folder, w.clock.Now(), providerstest.Message(n))}
					}
					return w.real.im.AddTo(folder, providerstest.Message(n), w.clock.Now())
				}
				inboxOf := map[bool]string{true: "inbox", false: "INBOX"}[outlook]
				a := w.enclave()
				w.fill()
				id := w.connect(a)
				var old providers.Occurrence
				if what != "first import" {
					w.settle(a, id, 40)
					old = deliver(inboxOf, 1)
					w.settle(a, id, 8)
					if n := len(readFolds(w, a, id)); n < folders || !w.stored(a, id, old) {
						t.Fatalf("setup: %d folders, stored %v", n, w.stored(a, id, old))
					}
					w.clock.Advance(24 * time.Hour)
					w.settle(a, id, 8)
				}
				switch what {
				case "state lost":
					must(t, w.st.Memory.DeleteEntry(bg, inbox.Partition(id), mailboxes.KeySync))
				case "cursor lost":
					for k := range readFolds(w, a, id) {
						must(t, w.st.Memory.DeleteEntry(bg, inbox.Partition(id), k))
						break
					}
				case "150 deleted":
					for _, f := range all[:150] {
						if outlook {
							must(t, w.real.gr.DeleteFolder(f))
						} else {
							w.real.im.DeleteFolder(f)
						}
					}
				}
				previous := w.st.Interrupt
				w.st.Interrupt = func(ctx context.Context, step store.Step, partition, key string) error {
					w.clock.Advance(slowest)
					return previous(ctx, step, partition, key)
				}
				defer func() { w.st.Interrupt = previous }()
				if outlook {
					w.real.gr.OnRequest(func(graphtest.Request) { w.clock.Advance(200 * time.Millisecond) })
				}
				o, last := deliver(inboxOf, 2), deliver(all[folders-1], 3)
				done := 0
				for i := range polls {
					if i%7 == 6 {
						a = w.enclave()
						w.fill()
					}
					w.poll(a, id)
					w.clock.Advance(5 * time.Minute)
					if done = i + 1; w.stored(a, id, o) && w.stored(a, id, last) {
						break
					}
				}
				s := readSync(w, a, id)
				if !w.stored(a, id, o) || !w.stored(a, id, last) {
					t.Fatalf("after %d polls: inbox's copied %v, the last folder's %v; phase %s, rebuild %v, %d folders", done, w.stored(a, id, o), w.stored(a, id, last), s.Phase, s.Rebuild, len(s.Folders))
				}
				if what != "first import" && !w.stored(a, id, old) {
					t.Fatal("the old copy is lost")
				}
				t.Logf("both copied after %d polls", done)
			})
		}
	}
}

// The turn of a wide mailbox's folders at the slower row never stops, new
// mail or none, two enclaves in turn (found with the fifteenth review's
// tests: in a step already full, the hourly pass's one read more left the
// sync entry's write half a second past the step's end; the pass's own
// start was in that write, so it was due at every step after, and every
// poll began at the same folder, told OK).
func TestAWideMailboxKeepsTurning(t *testing.T) {
	t.Parallel()
	const folders, polls, slowest = 190, 90, 500 * time.Millisecond
	for _, kind := range []contracts.MailboxKind{contracts.MailboxOutlook, contracts.MailboxIMAP} {
		t.Run(string(kind), func(t *testing.T) {
			w := realWorld(t, kind)
			w.history = 0
			outlook := kind == contracts.MailboxOutlook
			var all []string
			for i := range folders {
				name := fmt.Sprintf("wide-%03d", i)
				if outlook {
					all = append(all, w.real.gr.CreateFolder("msgfolderroot", name))
				} else {
					w.real.im.AddFolder(name, "")
					all = append(all, name)
				}
			}
			deliver := func(folder string, n int) providers.Occurrence {
				if outlook {
					return providers.Occurrence{Kind: kind, ID: w.real.gr.Deliver(folder, w.clock.Now(), providerstest.Message(n))}
				}
				return w.real.im.AddTo(folder, providerstest.Message(n), w.clock.Now())
			}
			a, b := w.enclave(), w.enclave()
			w.fill()
			id := w.connect(a)
			w.settle(a, id, 40)
			previous := w.st.Interrupt
			w.st.Interrupt = func(ctx context.Context, step store.Step, partition, key string) error {
				w.clock.Advance(slowest)
				return previous(ctx, step, partition, key)
			}
			defer func() { w.st.Interrupt = previous }()
			if outlook {
				w.real.gr.OnRequest(func(graphtest.Request) { w.clock.Advance(200 * time.Millisecond) })
			}
			os := []providers.Occurrence{deliver(all[0], 1), deliver(all[95], 2), deliver(all[189], 3)}
			at, still := -1, 0
			for i := range polls {
				w.poll([]*enclave{a, b}[i%2], id)
				w.clock.Advance(5 * time.Minute)
				if n := readSync(w, a, id).NextFolder; n != at {
					at, still = n, 0
				} else if still++; still == 6 {
					t.Fatalf("poll %d: six polls in a row ended at folder %d", i+1, at)
				}
				if i == polls/2 {
					os = append(os, deliver(all[30], 4), deliver(all[150], 5))
				}
			}
			w.st.Interrupt = previous
			for i, o := range os {
				if !w.stored(a, id, o) {
					t.Errorf("message %d is not copied", i+1)
				}
			}
		})
	}
}
