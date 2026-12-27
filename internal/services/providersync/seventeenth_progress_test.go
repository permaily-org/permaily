package providersync_test

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/gmail/gmailtest"
	"github.com/permaily-org/permaily/internal/providers/graph/graphtest"
	"github.com/permaily-org/permaily/internal/providers/imap/imaptest"
	"github.com/permaily-org/permaily/internal/providers/providerstest"
	"github.com/permaily-org/permaily/internal/services/providersync"
	"github.com/permaily-org/permaily/internal/store"
)

// A focused reset/retirement check at each supported Graph latency row.
// It uses two engines, finite resets, an ordinary folder that returns,
// and a fresh arrival while the remaining gone folders are retired.
func TestSeventeenthGraphMaintenanceEnds(t *testing.T) {
	for _, row := range []struct{ storage, provider time.Duration }{
		{100 * time.Millisecond, 20 * time.Second},
		{500 * time.Millisecond, 5 * time.Second},
	} {
		t.Run(fmt.Sprintf("%s-%s", row.storage, row.provider), func(t *testing.T) {
			w := realWorld(t, contracts.MailboxOutlook)
			w.history = 0
			var folders []string
			for i := 0; i < 8; i++ {
				folders = append(folders, w.real.gr.CreateFolder("msgfolderroot", fmt.Sprintf("maintenance-%d", i)))
			}
			a, b := w.enclave(), w.enclave()
			w.fill()
			id := w.connect(a)
			w.settle(a, id, 8)
			for i, f := range folders {
				w.real.gr.Deliver(f, w.clock.Now(), providerstest.Message(i+1))
			}
			w.settle(a, id, 12)
			if len(w.messages(id)) != len(folders) {
				t.Fatal("setup copies missing")
			}
			w.real.gr.ResetSync()
			w.poll(a, id)
			for _, f := range folders[:4] {
				must(t, w.real.gr.DeleteFolder(f))
			}
			// One deleted folder returns before the remaining three are purged.
			must(t, w.real.gr.MoveFolder(folders[0], "msgfolderroot"))
			w.real.gr.EmptyDeletedItems()
			fresh := w.real.gr.Add(t, providerstest.Message(100), w.clock.Now())
			previous := w.st.Interrupt
			latency := func(ctx context.Context, op store.Step, p, k string) error {
				w.clock.Advance(row.storage)
				return previous(ctx, op, p, k)
			}
			w.st.Interrupt = latency
			defer func() { w.st.Interrupt = previous }()
			w.real.gr.OnRequest(func(graphtest.Request) { w.clock.Advance(row.provider) })
			for i := 0; i < 100; i++ {
				who := []*enclave{a, b}[i%2]
				out := w.poll(who, id)
				w.st.Interrupt = previous
				s := readSync(w, who, id)
				debt, gone := 0, 0
				for _, f := range readFolds(w, who, id) {
					if f.ResetIn != "" {
						debt++
					}
					if f.GoneIn != "" {
						gone++
					}
				}
				copied := w.stored(who, id, fresh)
				if s.Reconcile == nil && s.Resync == nil && debt == 0 && gone == 0 && copied && len(w.messages(id)) == 6 {
					t.Logf("ended in %d polls: outcome=%s, copies=6, debt=0, gone=0", i+1, out)
					return
				}
				w.st.Interrupt = latency
				w.clock.Advance(providersync.PollEvery)
			}
			t.Fatal("finite reset and gone-folder maintenance did not settle")
		})
	}
}

// A small calendar-aging regression, not a long simulation: twelve
// weekly cycles, four messages per cycle, with resets, deletion, expiry,
// and enclave replacement. All three use their production adapter.
func TestSeventeenthCalendarAging(t *testing.T) {
	t.Parallel()
	for _, kind := range contracts.MailboxProviderKinds {
		t.Run(string(kind), func(t *testing.T) {
			w := realWorld(t, kind)
			w.history = 0
			previous := w.st.Interrupt
			w.st.Interrupt = func(ctx context.Context, op store.Step, p, k string) error {
				w.clock.Advance(5 * time.Millisecond)
				return previous(ctx, op, p, k)
			}
			defer func() { w.st.Interrupt = previous }()
			switch kind {
			case contracts.MailboxGmail:
				w.real.gm.Configure(func(o *gmailtest.Options) {
					o.Hook = func(*http.Request) *gmailtest.Answer { w.clock.Advance(200 * time.Millisecond); return nil }
				})
			case contracts.MailboxOutlook:
				w.real.gr.OnRequest(func(graphtest.Request) { w.clock.Advance(200 * time.Millisecond) })
			case contracts.MailboxIMAP:
				w.real.im.SetScript(func(c imaptest.Command) *imaptest.Reply {
					d := 200 * time.Millisecond
					if c.Name == "EXAMINE" || strings.HasPrefix(c.Name, "UID ") {
						d = 100 * time.Millisecond
					}
					w.clock.Advance(d)
					return nil
				})
			}
			a := w.enclave()
			w.fill()
			id := w.connect(a)
			seven := 7
			_, err := a.mb.Update(bg, caller(), id, contracts.MailboxUpdate{RetentionDays: &seven})
			must(t, err)
			w.settle(a, id, 4)
			for week := 0; week < 12; week++ {
				if week%3 == 1 {
					w.real.box.LosePosition(t)
					w.settle(a, id, 10)
				}
				var os []providers.Occurrence
				for i := 0; i < 4; i++ {
					os = append(os, w.real.box.Add(t, providerstest.Message(week*10+i), w.clock.Now()))
				}
				w.settle(a, id, 8)
				for _, o := range os {
					if !w.stored(a, id, o) {
						t.Fatalf("week %d: admitted message missing", week)
					}
				}
				for _, o := range os[:2] {
					w.real.box.Delete(t, o)
				}
				w.clock.Advance(2 * time.Hour)
				w.settle(a, id, 12)
				if n := len(w.messages(id)); n != 2 {
					t.Fatalf("week %d: copies after deletions=%d, want 2", week, n)
				}
				for _, o := range os[2:] {
					if !w.stored(a, id, o) {
						t.Fatalf("week %d: surviving message lost", week)
					}
				}
				for _, o := range os[:2] {
					if w.stored(a, id, o) {
						t.Fatalf("week %d: deleted message remains", week)
					}
				}
				w.clock.Advance(9 * 24 * time.Hour)
				a = w.enclave()
				w.fill()
				w.settle(a, id, 8)
				if len(claims(w, a, id)) != 0 || len(w.messages(id)) != 0 {
					t.Fatalf("week %d: expired copies or claims retained", week)
				}
				s := readSync(w, a, id)
				if s.Reconcile != nil || s.Resync != nil || s.Phase != providersync.PhaseSyncing {
					t.Fatalf("week %d: did not settle", week)
				}
			}
			t.Log("twelve cycles passed, 48 copies admitted, mirrored deletions and TTLs verified")
		})
	}
}
