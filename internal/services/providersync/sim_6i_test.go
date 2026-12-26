package providersync_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/graph/graphtest"
	"github.com/permaily-org/permaily/internal/providers/providerstest"
)

// cutImportPolls answers how many polls, two enclaves taking turns, a wide
// Outlook mailbox at pace a request takes to copy three new messages of one
// folder, at most limit.
func cutImportPolls(t *testing.T, folders int, pace time.Duration, limit int) int {
	w := realWorld(t, contracts.MailboxOutlook)
	w.history = 0
	g := w.real.gr
	var all []string
	for i := range folders {
		all = append(all, g.CreateFolder("msgfolderroot", fmt.Sprintf("wide-%03d", i)))
	}
	a, b := w.enclave(), w.enclave()
	w.fill()
	id := w.connect(a)
	w.settle(a, id, 40)
	g.OnRequest(func(graphtest.Request) { w.clock.Advance(pace) })
	var want []providers.Occurrence
	for n := range 3 {
		want = append(want, providers.Occurrence{Kind: contracts.MailboxOutlook, ID: g.Deliver(all[len(all)/2], w.clock.Now(), providerstest.Message(n+1))})
	}
	held := func() bool {
		for _, o := range want {
			if !w.stored(a, id, o) {
				return false
			}
		}
		return true
	}
	polls := 0
	for ; polls < limit && !held(); polls++ {
		e := a
		if polls%2 == 1 {
			e = b
		}
		w.poll(e, id)
		if sc, err := a.ScheduleOf(bg, id); err == nil && sc.NextDue.After(w.clock.Now()) {
			w.clock.Advance(sc.NextDue.Sub(w.clock.Now()))
		}
	}
	return polls
}

// TestACutImportInAWideMailboxIsTakenFirst (6i, Outlook 92082 and 94117;
// R15.3): in a wide Outlook mailbox at 22 s a request, three new messages
// of one folder, two enclaves polling in turn so the one whose turn it is
// holds no kept page of the folder's pending unit. keptFirst takes first
// the folder whose pending unit is the oldest, kept page or not; asking for
// a kept page again, that folder waited its turn in a rotation of 120
// folders and nothing was copied in 200 polls. The bound is the stated cost
// of a cut import (copied at the first poll after ClaimStale), for each of
// the three behind the first read, and each take-over may fall to the other
// enclave: 2 × (1 + 3 × 2) = 14 polls of each, 28 in all (16 measured).
func TestACutImportInAWideMailboxIsTakenFirst(t *testing.T) {
	const bound = 28
	if polls := cutImportPolls(t, 120, 22*time.Second, 200); polls > bound {
		t.Fatalf("three new messages of one folder in a mailbox of 120 at 22 s a request were copied after %d polls, past %d", polls, bound)
	}
}
