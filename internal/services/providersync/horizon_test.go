package providersync_test

import (
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/inbox"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/providerstest"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/services/providersync"
)

// keptAway makes n copies kept away in a Graph mailbox: n messages imported
// from the inbox, then moved to X, a folder under junk that never had a
// cursor. It answers X and the occurrences, in their away# entries' order.
func keptAway(t *testing.T, w *world, a *enclave, id string, n int) (string, []providers.Occurrence) {
	t.Helper()
	x := w.fake.AddFolder(providerstest.GraphJunk, "")
	var os []providers.Occurrence
	for i := range n {
		os = append(os, w.fake.Add(t, []byte(fmt.Sprintf("Subject: kept %d\r\n\r\nkept %d\r\n", i, i)), w.clock.Now()))
	}
	for polls := 0; len(w.messages(id)) < n; polls++ {
		if polls > 10*n {
			t.Fatalf("%d of %d imported", len(w.messages(id)), n)
		}
		w.poll(a, id)
		w.clock.Advance(providersync.PollEvery)
	}
	for _, o := range os {
		w.fake.Move(o, x)
	}
	for polls := 0; len(w.away(id)) < n; polls++ {
		if polls > 10*n {
			t.Fatalf("%d of %d kept away", len(w.away(id)), n)
		}
		w.poll(a, id)
		w.clock.Advance(providersync.PollEvery)
	}
	byKey := map[string]providers.Occurrence{}
	for _, c := range claims(w, a, id) {
		byKey[c.Key] = c.Occurrence
	}
	var keys []string
	for _, e := range w.away(id) {
		keys = append(keys, e.Key)
	}
	slices.Sort(keys)
	out := make([]providers.Occurrence, 0, len(keys))
	for _, k := range keys {
		out = append(out, byKey[inbox.KeySeen+strings.TrimPrefix(k, mailboxes.KeyAway)])
	}
	return x, out
}

// slowOpen is an adapter whose every step spends local before its first
// Graph request (its strict reads, its claim work, its waits).
type slowOpen struct {
	providers.Adapter
	clock *playClock
	local time.Duration
}

func (a slowOpen) Open(ctx ctxT, c providers.Credential, b providers.Budget) (providers.Source, error) {
	a.clock.Advance(a.local)
	return a.Adapter.Open(ctx, c, b)
}

// T187: the pass over copies kept away, under live load and quiet, with
// Graph answering each request in 1 second and in 2, under the real step
// cutoff: the last entry's message, deleted for good, is mirrored within
// the horizon "Graph's folder changes" gives (about four and a half hours
// and nine under load at 1 and 2 seconds, three and five quiet, for 2,400
// copies); live work keeps progressing on its half meanwhile. The figures
// are estimates; the test holds the engine to them with a fifth more.
func TestT187TheHorizon(t *testing.T) {
	if testing.Short() || raceOn {
		t.Skip("hours of played time over 2,400 copies; run without -short and -race")
	}
	for _, c := range []struct {
		latency time.Duration
		// uneven: latencies alternate a second either side of latency;
		// local: each step's own work before its first Graph request (M3).
		uneven bool
		local  time.Duration
		load   bool
		// horizon is the record's estimate for these conditions.
		horizon time.Duration
	}{
		{time.Second, false, 0, true, 270 * time.Minute},
		{time.Second, false, 0, false, 180 * time.Minute},
		{2 * time.Second, false, 0, true, 540 * time.Minute},
		{2 * time.Second, false, 0, false, 300 * time.Minute},
		{2 * time.Second, true, 12 * time.Second, true, 810 * time.Minute},
		{2 * time.Second, true, 12 * time.Second, false, 435 * time.Minute},
	} {
		t.Run(fmt.Sprintf("%v uneven %v local %v load %v", c.latency, c.uneven, c.local, c.load), func(t *testing.T) {
			t.Parallel()
			const entries = 2400
			w := newWorld(t, contracts.MailboxOutlook)
			w.history = 0
			a := w.enclaveWith(func(cfg *providersync.Config) {
				cfg.Adapters[contracts.MailboxOutlook] = slowOpen{Adapter: cfg.Adapters[contracts.MailboxOutlook], clock: w.clock, local: c.local}
			})
			w.fill()
			id := w.connect(a)
			w.settle(a, id, 3)
			_, os := keptAway(t, w, a, id, entries)
			last := os[len(os)-1]
			// The pass that ran meanwhile ends; the next starts at the first
			// entry.
			for polls := 0; ; polls++ {
				if s := readSync(w, a, id); s.Away != nil && s.Away.After == "~" {
					break
				}
				if polls > 500 {
					t.Fatal("the pass never ended")
				}
				w.poll(a, id)
				w.clock.Advance(providersync.PollEvery)
			}
			w.clock.Advance(providersync.AwayEvery)
			// Graph answers each request in latency, on the played clock.
			var requests atomic.Int64
			w.fake.Before = func(providerstest.Call) error {
				n := requests.Add(1)
				d := c.latency
				if c.uneven {
					d += time.Duration(1-2*(n%2)) * time.Second
				}
				w.clock.Advance(d)
				return nil
			}
			w.fake.Delete(t, last)
			began := w.clock.Now()
			copied := 0
			var live []providers.Occurrence
			polls := 0
			for ; w.stored(a, id, last); polls++ {
				if w.clock.Now().Sub(began) > 2*c.horizon {
					t.Fatalf("not mirrored after %v (%d polls, %d requests)", w.clock.Now().Sub(began), polls, requests.Load())
				}
				if c.load {
					// More live mail than a poll's requests can take.
					for range 60 {
						live = append(live, w.fake.Add(t, providerstest.Message(len(live)+1000), w.clock.Now()))
					}
				}
				w.poll(a, id)
				// The next poll when the schedule says, as the passes do:
				// five minutes after this one began, or its backoff.
				if sc, err := a.ScheduleOf(bg, id); err == nil && sc.NextDue.After(w.clock.Now()) {
					w.clock.Advance(sc.NextDue.Sub(w.clock.Now()))
				}
			}
			took := w.clock.Now().Sub(began)
			for _, o := range live {
				if w.stored(a, id, o) {
					copied++
				}
			}
			t.Logf("mirrored after %v, %d polls, %d requests; %d of %d live messages copied meanwhile", took, polls, requests.Load(), copied, len(live))
			if took > c.horizon*6/5 {
				t.Fatalf("mirrored after %v, past the horizon of %v", took, c.horizon)
			}
			if c.load && copied < polls {
				t.Fatalf("live work starved: %d copied in %d polls", copied, polls)
			}
		})
	}
}
