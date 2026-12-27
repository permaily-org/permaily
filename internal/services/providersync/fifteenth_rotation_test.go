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
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/store"
)

func TestFifteenthOrdinaryRotation(t *testing.T) {
	t.Parallel()
	for _, kind := range []contracts.MailboxKind{contracts.MailboxOutlook, contracts.MailboxIMAP} {
		t.Run(string(kind), func(t *testing.T) {
			w := realWorld(t, kind)
			w.history = 0
			graph := kind == contracts.MailboxOutlook
			n := 184
			if graph {
				n = 180
			}
			for i := range n {
				name := fmt.Sprintf("wide-%03d", i)
				if graph {
					w.real.gr.CreateFolder("msgfolderroot", name)
				} else {
					w.real.im.AddFolder(name, "")
				}
			}
			a := w.enclave()
			w.fill()
			id := w.connect(a)
			w.settle(a, id, 40)
			s := readSync(w, a, id)
			if len(s.Folders) != 190 {
				t.Fatalf("setup: %d folders", len(s.Folders))
			}
			folds := readFolds(w, a, id)
			target := ""
			for off := 1; off <= len(s.Folders); off++ {
				f := s.Folders[(s.NextFolder-off+len(s.Folders))%len(s.Folders)]
				if f.Cursor && f.Included {
					c := folds[mailboxes.KeyFold+f.Folder]
					target = c.Name
					if graph {
						target = c.FolderID
					}
					break
				}
			}
			var occ providers.Occurrence
			if graph {
				occ = providers.Occurrence{Kind: kind, ID: w.real.gr.Deliver(target, w.clock.Now(), providerstest.Message(1))}
			} else {
				occ = w.real.im.AddTo(target, providerstest.Message(1), w.clock.Now())
			}
			var published time.Time
			prev := w.st.Interrupt
			w.st.Interrupt = func(ctx context.Context, s store.Step, p, k string) error {
				w.clock.Advance(5 * time.Millisecond)
				if s == store.StepItem {
					published = w.clock.Now()
				}
				return prev(ctx, s, p, k)
			}
			defer func() { w.st.Interrupt = prev }()
			if graph {
				w.real.gr.OnRequest(func(graphtest.Request) { w.clock.Advance(200 * time.Millisecond) })
			} else {
				// Session/listing commands are 200 ms. EXAMINE+FETCH (Live/Raw)
				// are two 100 ms commands, hence a 200 ms provider read.
				w.real.im.SetScript(func(c imaptest.Command) *imaptest.Reply {
					d := 200 * time.Millisecond
					if c.Name == "EXAMINE" || strings.HasPrefix(c.Name, "UID ") {
						d = 100 * time.Millisecond
					}
					w.clock.Advance(d)
					return nil
				})
			}
			started := w.clock.Now()
			for i := range 6 {
				began := w.clock.Now()
				out := w.poll(a, id)
				w.st.Interrupt = prev
				copied := w.stored(a, id, occ)
				t.Logf("poll %d: outcome=%s copied=%v elapsed=%v next=%d target=%s", i+1, out, copied, w.clock.Now().Sub(started), readSync(w, a, id).NextFolder, target)
				if copied {
					t.Logf("published after %v", published.Sub(started))
					return
				}
				w.st.Interrupt = func(ctx context.Context, s store.Step, p, k string) error {
					w.clock.Advance(5 * time.Millisecond)
					if s == store.StepItem {
						published = w.clock.Now()
					}
					return prev(ctx, s, p, k)
				}
				w.clock.Advance(max(0, began.Add(5*time.Minute).Sub(w.clock.Now())))
			}
			t.Fatal("arrival was not copied in six polls")
		})
	}
}

func TestFifteenthReserveMeasuresWrites(t *testing.T) {
	t.Parallel()
	for _, kind := range []contracts.MailboxKind{contracts.MailboxOutlook, contracts.MailboxIMAP} {
		t.Run(string(kind), func(t *testing.T) {
			w := realWorld(t, kind)
			w.history = 0
			graph := kind == contracts.MailboxOutlook
			n := 184
			if graph {
				n = 180
			}
			for i := range n {
				name := fmt.Sprintf("wide-%03d", i)
				if graph {
					w.real.gr.CreateFolder("msgfolderroot", name)
				} else {
					w.real.im.AddFolder(name, "")
				}
			}
			a := w.enclave()
			w.fill()
			id := w.connect(a)
			w.settle(a, id, 40)
			s := readSync(w, a, id)
			if len(s.Folders) != 190 {
				t.Fatalf("setup: %d folders", len(s.Folders))
			}
			folds := readFolds(w, a, id)
			target := ""
			for off := 1; off <= len(s.Folders); off++ {
				f := s.Folders[(s.NextFolder-off+len(s.Folders))%len(s.Folders)]
				if f.Cursor && f.Included {
					c := folds[mailboxes.KeyFold+f.Folder]
					target = c.Name
					if graph {
						target = c.FolderID
					}
					break
				}
			}
			var occ providers.Occurrence
			if graph {
				occ = providers.Occurrence{Kind: kind, ID: w.real.gr.Deliver(target, w.clock.Now(), providerstest.Message(1))}
			} else {
				occ = w.real.im.AddTo(target, providerstest.Message(1), w.clock.Now())
			}
			prev := w.st.Interrupt
			w.st.Interrupt = func(ctx context.Context, s store.Step, p, k string) error {
				if s == store.StepEntry {
					w.clock.Advance(500 * time.Millisecond)
				} else {
					w.clock.Advance(5 * time.Millisecond)
				}
				return prev(ctx, s, p, k)
			}
			defer func() { w.st.Interrupt = prev }()
			if graph {
				w.real.gr.OnRequest(func(graphtest.Request) { w.clock.Advance(200 * time.Millisecond) })
			} else {
				// Session/listing commands are 200 ms. EXAMINE+FETCH (Live/Raw)
				// are two 100 ms commands, hence a 200 ms provider read.
				w.real.im.SetScript(func(c imaptest.Command) *imaptest.Reply {
					d := 200 * time.Millisecond
					if c.Name == "EXAMINE" || strings.HasPrefix(c.Name, "UID ") {
						d = 100 * time.Millisecond
					}
					w.clock.Advance(d)
					return nil
				})
			}
			started := w.clock.Now()
			for i := range 16 {
				if i == 8 {
					a = w.enclave()
					w.fill()
				}
				out := w.poll(a, id)
				w.st.Interrupt = prev
				copied := w.stored(a, id, occ)
				t.Logf("poll %d: outcome=%s copied=%v elapsed=%v next=%d target=%s", i+1, out, copied, w.clock.Now().Sub(started), readSync(w, a, id).NextFolder, target)
				t.Logf("lost end writes=%d deadline cuts=%d", a.Counts()["end_write_lost"], a.Counts()["step_out_of_time"])
				if copied {
					return
				}
				w.st.Interrupt = func(ctx context.Context, s store.Step, p, k string) error {
					if s == store.StepEntry {
						w.clock.Advance(500 * time.Millisecond)
					} else {
						w.clock.Advance(5 * time.Millisecond)
					}
					return prev(ctx, s, p, k)
				}
				w.clock.Advance(5 * time.Minute)
			}
			t.Fatal("arrival was not copied in sixteen polls and replacement")
		})
	}
}
