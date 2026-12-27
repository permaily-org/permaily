package providersync_test

import (
	"fmt"
	"os"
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

// TestSimGraphUndatedServedLiveOutsideIsToldLive (6j, Outlook 100168): an
// undated message moved into a folder that went under Deleted Items and back
// is served by that folder's live delta while it is out (the engine still
// reads the folder: its listing was older); the engine claims it from that
// read, told live, and admits it once the folder is back (R10.3: a claim
// told live whatever its date, and an undated Graph change is no old
// mail). The simulator marked an occurrence told live only while included,
// and the oracle asked that the copy not be made.
func TestSimGraphUndatedServedLiveOutsideIsToldLive(t *testing.T) {
	p := newSimProvider(contracts.MailboxOutlook, newSimSched())
	f := p.graphFolderAdd(gInbox)
	id := p.graphAdd(simNewMsg{n: 1}, f)
	p.refresh(1)
	p.mu.Lock()
	head, err := p.graphDelta(f, providers.Position{}, false)
	p.mu.Unlock()
	must(t, err)
	p.graphFolderMove(f, gDeleted)
	p.mu.Lock()
	p.graphEvent(f, id, false)
	p.mu.Unlock()
	p.refresh(2)
	p.mu.Lock()
	_, err = p.graphDelta(f, head.Head, true)
	oc := p.occ[simOccKey(providers.Occurrence{Kind: contracts.MailboxOutlook, ID: id})]
	p.mu.Unlock()
	must(t, err)
	if oc == nil || !oc.liveElsewhere {
		t.Errorf("an undated message served live while its folder was out: told live elsewhere %v", oc != nil && oc.liveElsewhere)
	}
}

// TestSimFindingIMAPHistoryUnitNeverResumesAt5s (6j, IMAP 100424, for the
// engine's author; run with PROVIDERSYNC_SIM_FINDINGS=1). At about 5 s a
// command (under IMAPSlowestCommand) a step holds the session's opening
// (20 s) and one call. A history unit needs two, the enumeration's slice
// (15 s) and then the body (10 s), so it must go on in the next step from
// its kept slice. The rewind that gives the next step to a cut folder is
// once in a row (imap.go, the rotation), the history and live turns
// alternate a visit (imapVisit, historyTurns), and kept slices and turns
// are each enclave's own while the two enclaves take the polls in turn:
// every history visit enumerates again and is cut before the body. From
// 05:11 every poll ends with nothing moved and a unit put off (X2), told as
// a timeout and backed off up to an hour, and no poll succeeds after the
// faults stop.
func TestSimFindingIMAPHistoryUnitNeverResumesAt5s(t *testing.T) {
	if os.Getenv("PROVIDERSYNC_SIM_FINDINGS") == "" {
		t.Skip("an open finding of the engine's: PROVIDERSYNC_SIM_FINDINGS=1 runs it")
	}
	res := runSim(t, generate(100424, contracts.MailboxIMAP, 30), false)
	for _, f := range res.findings {
		t.Errorf("%s", f)
	}
}
