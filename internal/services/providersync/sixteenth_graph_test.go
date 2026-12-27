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

func TestSixteenthGraphPendingFolders(t *testing.T) {
	for _, initial := range []bool{false, true} {
		t.Run(fmt.Sprintf("first-import-%v", initial), func(t *testing.T) {
			w := realWorld(t, contracts.MailboxOutlook)
			w.history = 0
			var folders []string
			for i := 0; i < 20; i++ {
				folders = append(folders, w.real.gr.CreateFolder("msgfolderroot", fmt.Sprintf("pending-%02d", i)))
			}
			a, b := w.enclave(), w.enclave()
			w.fill()
			id := w.connect(a)
			if !initial {
				w.settle(a, id, 12)
			}
			var want []providers.Occurrence
			for i, f := range folders {
				want = append(want, providers.Occurrence{Kind: contracts.MailboxOutlook, ID: w.real.gr.Deliver(f, w.clock.Now(), providerstest.Message(i+1))})
			}
			// One unrelated enclave has just acquired a claim. Its unit must wait without taking over young or holding all the other folders.
			if !initial {
				_, err := b.mb.Importer().ClaimAs(bg, w.box(b, id), want[0], mailboxes.OriginLive, w.clock.Now())
				must(t, err)
			}
			prev := w.st.Interrupt
			latency := func(ctx context.Context, s store.Step, p, k string) error {
				w.clock.Advance(100 * time.Millisecond)
				return prev(ctx, s, p, k)
			}
			w.st.Interrupt = latency
			defer func() { w.st.Interrupt = prev }()
			w.real.gr.OnRequest(func(graphtest.Request) { w.clock.Advance(20 * time.Second) })
			largest := 0
			for i := 0; i < 180; i++ {
				who := []*enclave{a, b}[i%2]
				began := w.clock.Now()
				out := w.poll(who, id)
				w.st.Interrupt = prev
				n := 0
				for _, o := range want {
					if w.stored(who, id, o) {
						n++
					}
				}
				pending := 0
				for _, f := range readFolds(w, who, id) {
					if f.Unit != nil || f.LiveUnit != nil {
						pending++
					}
				}
				largest = max(largest, pending)
				if i < 4 || i%10 == 9 || n == len(want) {
					t.Logf("poll=%d outcome=%s copied=%d/20 pending=%d max-pending=%d next=%d", i+1, out, n, pending, largest, readSync(w, who, id).NextFolder)
				}
				if n == len(want) {
					return
				}
				w.st.Interrupt = latency
				w.clock.Advance(max(0, began.Add(providersync.PollEvery).Sub(w.clock.Now())))
			}
			t.Fatal("pending folders did not finish")
		})
	}
}

// blockedSixteenthImporter supplies a permanently waiting unit at the importer boundary. This is a fairness probe, not a claim that a healthy real claim can remain young forever.
type blockedSixteenthImporter struct {
	mailboxes.Importer
	blocked *providers.Occurrence
}

func (b blockedSixteenthImporter) ClaimAs(ctx context.Context, box mailboxes.ProviderBox, o providers.Occurrence, origin string, date time.Time) (*mailboxes.ProviderClaim, error) {
	if o == *b.blocked {
		return nil, inbox.ErrClaimed
	}
	return b.Importer.ClaimAs(ctx, box, o, origin, date)
}

func TestSixteenthGraphWaitingOldestDoesNotStarveOthers(t *testing.T) {
	for _, row := range []struct{ storage, provider time.Duration }{{100 * time.Millisecond, 20 * time.Second}, {500 * time.Millisecond, 200 * time.Millisecond}} {
		t.Run(fmt.Sprintf("%s-%s", row.storage, row.provider), func(t *testing.T) {
			w := realWorld(t, contracts.MailboxOutlook)
			w.history = 0
			var folders []string
			for i := 0; i < 20; i++ {
				folders = append(folders, w.real.gr.CreateFolder("msgfolderroot", fmt.Sprintf("waiting-%02d", i)))
			}
			var blocked providers.Occurrence
			makeEnclave := func() *enclave {
				return w.enclaveWith(func(c *providersync.Config) {
					c.Importer = blockedSixteenthImporter{Importer: c.Importer, blocked: &blocked}
				})
			}
			a, b := makeEnclave(), makeEnclave()
			w.fill()
			id := w.connect(a)
			w.settle(a, id, 10)
			blocked = providers.Occurrence{Kind: contracts.MailboxOutlook, ID: w.real.gr.Deliver(folders[0], w.clock.Now(), providerstest.Message(1))}
			w.poll(a, id)
			w.clock.Advance(time.Minute)
			pending := false
			for _, f := range readFolds(w, a, id) {
				if f.Unit != nil {
					pending = true
				}
			}
			if !pending {
				t.Fatal("setup: permanently waiting unit was not started")
			}
			var want []providers.Occurrence
			for i, f := range folders[1:] {
				want = append(want, providers.Occurrence{Kind: contracts.MailboxOutlook, ID: w.real.gr.Deliver(f, w.clock.Now(), providerstest.Message(i+2))})
			}
			prev := w.st.Interrupt
			latency := func(ctx context.Context, s store.Step, p, k string) error {
				w.clock.Advance(row.storage)
				return prev(ctx, s, p, k)
			}
			w.st.Interrupt = latency
			defer func() { w.st.Interrupt = prev }()
			w.real.gr.OnRequest(func(graphtest.Request) { w.clock.Advance(row.provider) })
			for i := 0; i < 100; i++ {
				began := w.clock.Now()
				who := []*enclave{a, b}[i%2]
				w.poll(who, id)
				w.st.Interrupt = prev
				n := 0
				for _, o := range want {
					if w.stored(who, id, o) {
						n++
					}
				}
				w.st.Interrupt = latency
				if n == len(want) {
					t.Logf("all 19 other folders copied in %d polls while oldest still waits", i+1)
					return
				}
				w.clock.Advance(max(0, began.Add(providersync.PollEvery).Sub(w.clock.Now())))
			}
			t.Fatal("the permanently waiting oldest unit starved the other folders")
		})
	}
}

func TestSixteenthGraphAwayAtBothRows(t *testing.T) {
	for _, row := range []struct{ storage, provider time.Duration }{{100 * time.Millisecond, 20 * time.Second}, {500 * time.Millisecond, 200 * time.Millisecond}} {
		t.Run(fmt.Sprintf("%s-%s", row.storage, row.provider), func(t *testing.T) {
			w := realWorld(t, contracts.MailboxOutlook)
			w.history = 0
			a, b := w.enclave(), w.enclave()
			w.fill()
			id := w.connect(a)
			w.settle(a, id, 8)
			awayFolder := w.real.gr.CreateFolder("junkemail", "kept-away")
			var old []providers.Occurrence
			for n := 0; n < 50; n++ {
				old = append(old, w.real.gr.Add(t, providerstest.Message(n+1), w.clock.Now()))
			}
			w.settle(a, id, 18)
			for _, o := range old {
				if !w.stored(a, id, o) {
					t.Fatal("setup: original copy missing")
				}
				w.real.gr.Move(o.ID, awayFolder)
			}
			w.settle(a, id, 18)
			if n := len(w.away(id)); n != 50 {
				t.Fatalf("setup: away observers=%d", n)
			}
			for _, o := range old {
				if !w.stored(a, id, o) {
					t.Fatal("setup: descendant of junk lost its held copy")
				}
				w.real.gr.Purge(o.ID)
			}
			fresh := w.real.gr.Add(t, providerstest.Message(1001), w.clock.Now())
			w.clock.Advance(2 * time.Hour)
			prev := w.st.Interrupt
			latency := func(ctx context.Context, s store.Step, p, k string) error {
				w.clock.Advance(row.storage)
				return prev(ctx, s, p, k)
			}
			w.st.Interrupt = latency
			defer func() { w.st.Interrupt = prev }()
			w.real.gr.OnRequest(func(graphtest.Request) { w.clock.Advance(row.provider) })
			for i := 0; i < 100; i++ {
				began := w.clock.Now()
				who := []*enclave{a, b}[i%2]
				out := w.poll(who, id)
				w.st.Interrupt = prev
				n := 0
				for _, o := range old {
					c := w.claim(who, id, o)
					if c != nil && c.State == mailboxes.ClaimGone {
						n++
					}
				}
				copied := w.stored(who, id, fresh)
				observers := len(w.away(id))
				w.st.Interrupt = latency
				if i < 3 || i%10 == 9 || n == 50 {
					t.Logf("poll=%d outcome=%s gone=%d observers=%d fresh=%v", i+1, out, n, observers, copied)
				}
				if n == 50 && copied && observers == 0 {
					return
				}
				w.clock.Advance(max(0, began.Add(providersync.PollEvery).Sub(w.clock.Now())))
			}
			t.Fatal("away checks did not finish alongside live mail")
		})
	}
}
