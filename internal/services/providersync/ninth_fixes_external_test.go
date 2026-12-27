package providersync_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/envelope"
	inboxpkg "github.com/permaily-org/permaily/internal/inbox"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/graph/graphtest"
	"github.com/permaily-org/permaily/internal/providers/imap/imaptest"
	"github.com/permaily-org/permaily/internal/providers/providerstest"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/services/providersync"
	"github.com/permaily-org/permaily/internal/store"
)

// TestAnIMAPFolderJunkAtItsBodyReadOwesAnEnumeration is U2's IMAP twin (the
// ninth review, X7; IMAP 59859): a folder takes \Junk between its page read
// and the body read, and loses it before any listing sees it. The addition
// refused for the folder's own place marks its fold#, and the first listing
// begun after that places the folder included gives it its add-only
// enumeration, so the message is copied.
func TestAnIMAPFolderJunkAtItsBodyReadOwesAnEnumeration(t *testing.T) {
	imapJunkAtBody(t, func(now time.Time) time.Time { return now })
}

// TestAnIMAPClaimToldLiveKeepsItOnItsEnumeration (the tenth review,
// R10.3, a): a live addition dated three days back, refused for its
// folder's place and so excluded, told live; the folder's add-only
// enumeration takes the claim over again as a listed message, and the
// claim's live origin still admits it whatever its date.
func TestAnIMAPClaimToldLiveKeepsItOnItsEnumeration(t *testing.T) {
	imapJunkAtBody(t, func(now time.Time) time.Time { return now.AddDate(0, 0, -3) })
}

func imapJunkAtBody(t *testing.T, date func(now time.Time) time.Time) {
	w := realWorld(t, contracts.MailboxIMAP)
	w.history = 0
	im := w.real.im
	im.AddFolder("Moving", "")
	a := w.enclave()
	w.fill()
	id := w.connect(a)
	w.settle(a, id, 4)
	o := im.AddTo("Moving", providerstest.Message(1), date(w.clock.Now()))
	// One message in the inbox too: the poll's first step copies one,
	// and the folder takes \Junk as that step's session ends. The next
	// step reuses the poll's listing, and its new session reads the
	// folder's class for the body from its own LIST: junk. The listing
	// after that finds the folder back.
	im.AddTo("INBOX", providerstest.Message(2), w.clock.Now())
	bodies, flipped, listed := 0, false, 0
	im.SetScript(func(c imaptest.Command) *imaptest.Reply {
		switch {
		case c.Name == "UID FETCH" && strings.Contains(c.Args, "BODY.PEEK[]"):
			bodies++
		case !flipped && bodies == 1 && c.Name == "LOGOUT":
			flipped = true
			im.SetRoles("Moving", imap.MailboxAttrJunk)
		case flipped && c.Name == "LIST":
			if listed++; listed == 2 {
				im.SetRoles("Moving")
			}
		}
		return nil
	})
	w.poll(a, id)
	if !flipped || listed == 0 {
		t.Fatalf("setup: flipped %v, listed %d, held %v", flipped, listed, w.holds(id))
	}
	if c := w.claim(a, id, o); c == nil || c.State != mailboxes.ClaimExcluded {
		t.Fatalf("setup: the body was not refused for its place: %+v", c)
	}
	for range 12 {
		w.clock.Advance(providersync.PollEvery)
		w.poll(a, id)
	}
	im.SetScript(nil)
	if !slices.Contains(w.holds(id), 1) {
		t.Fatalf("message never copied after its folder was junk at its body read: held=%v counts=%v", w.holds(id), a.Counts())
	}
}

// TestAPollThatPutsOffItsWorkIsNotOK (the ninth review, X2): a unit begun is
// no progress by itself, and two steps in a row that could start no call
// end the poll. A poll whose
// read completed but whose due work did not fit its steps, before any claim
// was written, and an unfinished unit an earlier poll left that this one
// could not advance, are no OK poll: Graph at 24.9 s a call and storage at
// 100 ms, its delta read and a
// new message's two calls never fitting a step.
func TestAPollThatPutsOffItsWorkIsNotOK(t *testing.T) {
	w := realWorld(t, contracts.MailboxOutlook)
	w.history = 0
	a := w.enclave()
	w.fill()
	id := w.connect(a)
	w.settle(a, id, 4)
	previous := w.st.Interrupt
	calls := 0
	slow := func() {
		w.real.gr.OnRequest(func(graphtest.Request) { w.clock.Advance(24900 * time.Millisecond) })
		w.st.Interrupt = func(ctx context.Context, step store.Step, p, k string) error {
			calls++
			w.clock.Advance(100 * time.Millisecond)
			return previous(ctx, step, p, k)
		}
	}
	fast := func() {
		w.real.gr.OnRequest(nil)
		w.st.Interrupt = previous
	}
	defer fast()
	// A quiet poll at that pace: the step's pace is known before the
	// message comes.
	slow()
	w.clock.Advance(providersync.PollEvery)
	w.poll(a, id)
	fast()
	o := w.real.gr.Add(t, providerstest.Message(1), w.clock.Now())
	for i := range 4 {
		slow()
		calls = 0
		w.clock.Advance(providersync.PollEvery)
		w.poll(a, id)
		fast()
		if i > 0 && calls > 100 {
			// Steps that can start no call end the poll: they played
			// 400 steps a poll, about 2,400 store calls.
			t.Errorf("poll %d made %d store calls with nothing it could start", i, calls)
		}
		sc, err := a.ScheduleOf(bg, id)
		must(t, err)
		if w.stored(a, id, o) {
			t.Fatal("setup: the import fitted")
		}
		if i > 0 && sc.LastOutcome == providers.OutcomeOK {
			// The first poll learns the parent's link (X9's place before
			// the claim): progress (W1). After it, nothing moves.
			t.Errorf("poll %d left its import undone and ended OK: counts=%v", i, a.Counts())
		}
	}
}

// ninthRound is a mailbox whose inbox owes an add-only round over its live
// position kept, long at 14 s a call (4,000 old messages its admission
// refuses), with a message copied before the round began.
func ninthRound(t *testing.T) (w *world, a *enclave, id, inbox, kept string) {
	w = realWorld(t, contracts.MailboxOutlook)
	w.history = 0
	g := w.real.gr
	for i := range 4000 {
		g.Deliver("inbox", w.clock.Now().Add(-30*24*time.Hour), providerstest.Message(1000+i))
	}
	a = w.enclave()
	w.fill()
	id = w.connect(a)
	w.settle(a, id, 12)
	kept = g.Deliver("inbox", w.clock.Now(), providerstest.Message(2))
	w.settle(a, id, 2)
	if !slices.Contains(w.holds(id), 2) {
		t.Fatal("setup: the message before the round was not copied")
	}
	inbox = g.WellKnownID("inbox")
	for key, f := range readFolds(w, a, id) {
		if f.FolderID == inbox {
			f.Round, f.Backfill = true, ""
			box := w.box(a, id)
			ent, err := w.st.Memory.GetEntry(bg, inboxpkg.Partition(id), key)
			must(t, err)
			plain, err := providersync.MarshalFold(f)
			must(t, err)
			ent.Value, err = envelope.SealText(box.Box.Key, plain, envelope.AAD(providersync.PurposeFold, id, key))
			must(t, err)
			must(t, w.st.Memory.PutEntry(bg, ent))
		}
	}
	return w, a, id, inbox, kept
}

// TestALiveReadDuringARoundKeepsU11sOrder (the ninth review, X4): while an
// add-only round runs, each poll reads the live delta first, and U11's
// order holds: a message removed after the round's snapshot began loses its
// copy, a message new during the round is copied once (it is in the live
// delta and may be in the round's later pages), and a reset in the middle
// ends with both still so.
func TestALiveReadDuringARoundKeepsU11sOrder(t *testing.T) {
	for _, reset := range []bool{false, true} {
		t.Run(fmt.Sprint("reset-", reset), func(t *testing.T) {
			w, a, id, inbox, kept := ninthRound(t)
			g := w.real.gr
			roundPages := 0
			arrived := ""
			g.OnRequest(func(r graphtest.Request) {
				w.clock.Advance(14 * time.Second)
				if r.Op == graphtest.OpDelta && r.Folder == inbox && !strings.Contains(r.RawQuery, "deltatoken") {
					if roundPages++; roundPages == 2 {
						arrived = g.Deliver("inbox", w.clock.Now(), providerstest.Message(1))
						g.Purge(kept)
					}
				}
			})
			for i := range 4 {
				if reset && i == 2 {
					g.ExpireDeltaTokens()
				}
				w.poll(a, id)
				w.clock.Advance(providersync.PollEvery)
			}
			g.OnRequest(nil)
			if arrived == "" {
				t.Fatal("setup: nothing arrived during the round")
			}
			held := w.holds(id)
			if n := len(slices.DeleteFunc(slices.Clone(held), func(n int) bool { return n != 1 })); n != 1 {
				t.Errorf("the message new during the round is held %d times, not once: %v", n, held)
			}
			for range 30 {
				w.poll(a, id)
				w.clock.Advance(providersync.PollEvery)
			}
			held = w.holds(id)
			if slices.Contains(held, 2) {
				t.Errorf("the message removed during the round kept its copy: %v", held)
			}
			if n := len(slices.DeleteFunc(slices.Clone(held), func(n int) bool { return n != 1 })); n != 1 {
				t.Errorf("after the round, the new message is held %d times: %v", n, held)
			}
		})
	}
}

// TestAnImportPastTheDepthBoundEndsOnce (the ninth review, X9; Outlook
// 53661): a message in a folder past MaxFolderDepth, two enclaves polling
// in turn at 1.5 s a Graph call. No claim is written before the place is
// settled, a chain read in parts goes on where the last poll stopped, and
// a claim refused is not taken over again: the message is never copied and
// its claim ends and stays ended.
func TestAnImportPastTheDepthBoundEndsOnce(t *testing.T) {
	w := realWorld(t, contracts.MailboxOutlook)
	w.history = 0
	g := w.real.gr
	// A chain at the depth bound, then moved one level deeper once both
	// enclaves listed it: their listings place it included a while.
	parent, top := "inbox", ""
	for _, name := range []string{"f1", "a", "b", "c", "d", "e", "f"} {
		parent = g.CreateFolder(parent, name)
		if top == "" {
			top = parent
		}
	}
	holder := g.CreateFolder("inbox", "h")
	// Forty more folders, whose deltas take each step's first minute, so
	// the chain is read late in a step, as in the life.
	for i := range 40 {
		g.CreateFolder("inbox", fmt.Sprint("x", i))
	}
	a, b := w.enclave(), w.enclave()
	w.fill()
	id := w.connect(a)
	w.settle(a, id, 4)
	w.settle(b, id, 4)
	must(t, g.MoveFolder(top, holder))
	g.OnRequest(func(graphtest.Request) { w.clock.Advance(1500 * time.Millisecond) })
	defer g.OnRequest(nil)
	o := providers.Occurrence{Kind: contracts.MailboxOutlook, ID: g.Deliver(parent, w.clock.Now(), providerstest.Message(1))}
	writes := 0
	last := uint64(0)
	for i := range 40 {
		e := a
		if i%2 == 1 {
			e = b
		}
		w.poll(e, id)
		w.clock.Advance(providersync.PollEvery / 2)
		if c := w.claim(a, id, o); c != nil && c.Version != last {
			last = c.Version
			writes++
		}
	}
	if slices.Contains(w.holds(id), 1) {
		t.Fatal("a message past the depth bound was copied")
	}
	c := w.claim(a, id, o)
	if c != nil && !c.Terminal() {
		t.Fatalf("its claim did not end: %+v", c)
	}
	t.Logf("claim written %d times, ends %+v", writes, c)
	if writes > 6 {
		t.Errorf("its claim was written %d times over 40 polls: refused and claimed again", writes)
	}
}

// TestTheGraphBandWaitsAndRecovers (the ninth review, X1): Graph between 20
// and 25 s a call (24 s here, storage at 100 ms), 100 new messages. An
// Outlook import needs its two calls in one step, so mail may wait; nothing
// is lost, a poll that copied nothing is not OK (X2), and once Graph is back
// at 5 s a call the import goes on by itself: a copy within two polls (a
// stalled poll measures the pace again, never waiting KeepFor on the one
// kept) and every message within 22.
func TestTheGraphBandWaitsAndRecovers(t *testing.T) {
	if testing.Short() || raceOn {
		t.Skip("hours of played time; run without -short and -race")
	}
	// Each world draws its mailbox's id, and so its jitter and its claims'
	// order, afresh: three worlds play three keys.
	for k := range 3 {
		t.Run(fmt.Sprint("key-", k), graphBand)
	}
}

func graphBand(t *testing.T) {
	w := realWorld(t, contracts.MailboxOutlook)
	w.history = 0
	a := w.enclave()
	w.fill()
	id := w.connect(a)
	w.settle(a, id, 4)
	var arrivals []providers.Occurrence
	for j := range 100 {
		arrivals = append(arrivals, w.real.box.Add(t, providerstest.Message(19+j), w.clock.Now()))
	}
	previous := w.st.Interrupt
	pace := 24 * time.Second
	w.real.gr.OnRequest(func(graphtest.Request) { w.clock.Advance(pace) })
	defer w.real.gr.OnRequest(nil)
	slowStore := func(ctx context.Context, step store.Step, p, k string) error {
		w.clock.Advance(100 * time.Millisecond)
		return previous(ctx, step, p, k)
	}
	stored := func() int {
		n := 0
		for _, o := range arrivals {
			if w.stored(a, id, o) {
				n++
			}
		}
		return n
	}
	// prefix sums the kept prefixes of the mailbox's units: a poll that
	// copies nothing may still move one, durable progress (R10.2: the
	// copies a batch made are proved under its nonce at the next poll).
	prefix := func() int {
		n := 0
		for _, f := range readFolds(w, a, id) {
			if f.Unit != nil {
				n += f.Unit.Prefix
			}
			if f.LiveUnit != nil {
				n += f.LiveUnit.Prefix
			}
		}
		return n
	}
	grew := false
	poll := func() (int, providers.Outcome) {
		before, kept := stored(), prefix()
		w.st.Interrupt = slowStore
		w.poll(a, id)
		w.st.Interrupt = previous
		sc, err := a.ScheduleOf(bg, id)
		must(t, err)
		if sc.NextDue.After(w.clock.Now()) {
			w.clock.Advance(sc.NextDue.Sub(w.clock.Now()))
		}
		grew = prefix() > kept
		return stored() - before, sc.LastOutcome
	}
	for i := range 24 {
		copied, outcome := poll()
		if i > 0 && copied == 0 && !grew && outcome == providers.OutcomeOK {
			// The first learns the parents' links: progress (W1).
			t.Errorf("band poll %d copied nothing, kept no longer prefix, and ended OK", i)
		}
	}
	for _, o := range arrivals {
		if c := w.claim(a, id, o); c != nil && (c.State == mailboxes.ClaimGone || c.State == mailboxes.ClaimExcluded) {
			t.Fatalf("a message lost in the band: %+v", c)
		}
	}
	inBand := stored()
	pace = 5 * time.Second
	first := -1
	for i := range 22 {
		if copied, _ := poll(); copied > 0 && first < 0 {
			first = i
		}
		if stored() == len(arrivals) {
			break
		}
	}
	t.Logf("in the band %d of 100 copied; back at 5 s, the first copy at poll %d, %d copied", inBand, first, stored())
	if inBand < len(arrivals) && (first < 0 || first > 1) {
		t.Errorf("back at 5 s a call, the first copy came at poll %d", first)
	}
	if stored() != len(arrivals) {
		t.Errorf("back at 5 s a call, %d of 100 copied in 22 polls", stored())
	}
	held := w.holds(id)
	if len(slices.Compact(slices.Clone(held))) != len(held) {
		t.Errorf("a message copied twice: %v", held)
	}
}

// TestAStalledPollMeasuresThePaceAgain (the ninth review, X1): Graph at
// 24.9 s a call with storage at 100 ms, so an import's two calls never fit
// and the polls send no request at all; then Graph is back at 5 s a call.
// Two steps that started nothing forget the pace kept, so the next poll
// measures it again and copies the message within two polls, not after
// KeepFor (twelve polls).
func TestAStalledPollMeasuresThePaceAgain(t *testing.T) {
	w := realWorld(t, contracts.MailboxOutlook)
	w.history = 0
	a := w.enclave()
	w.fill()
	id := w.connect(a)
	w.settle(a, id, 4)
	previous := w.st.Interrupt
	pace := 24900 * time.Millisecond
	requests := 0
	w.real.gr.OnRequest(func(graphtest.Request) { requests++; w.clock.Advance(pace) })
	defer w.real.gr.OnRequest(nil)
	poll := func() {
		w.st.Interrupt = func(ctx context.Context, step store.Step, p, k string) error {
			w.clock.Advance(100 * time.Millisecond)
			return previous(ctx, step, p, k)
		}
		w.clock.Advance(providersync.PollEvery)
		w.poll(a, id)
		w.st.Interrupt = previous
	}
	poll() // the pace measured before the message comes
	o := w.real.gr.Add(t, providerstest.Message(1), w.clock.Now())
	for range 4 {
		poll()
	}
	if w.stored(a, id, o) {
		t.Fatal("setup: the import fitted at 24.9 s a call")
	}
	// Without the pace forgotten these polls send no request at all, and
	// the next ones at 5 s a call neither, until KeepFor.
	requests = 0
	pace = 5 * time.Second
	for i := range 2 {
		poll()
		if w.stored(a, id, o) {
			return
		}
		t.Logf("poll %d back at 5 s: %d requests", i, requests)
	}
	t.Fatal("back at 5 s a call, the message waited on the pace kept from the stall")
}

// TestABusyGraphMailboxKeepsLearningItsFolders (6e+ 0): inside the ruled
// limits (Graph at 20 s a call, storage at 100 ms), a mailbox of forty
// folders with new mail in every poll: the refresh walk at a step's end
// waits for a step with no work left, so discovery rests on its share at
// each poll's start. A folder made while the mailbox is busy is found, and
// its mail copied, within a stated number of polls, and no walk is
// forgotten (walk_stale stays where it was).
func TestABusyGraphMailboxKeepsLearningItsFolders(t *testing.T) {
	if testing.Short() || raceOn {
		t.Skip("hours of played time; run without -short and -race")
	}
	w := realWorld(t, contracts.MailboxOutlook)
	w.history = 0
	g := w.real.gr
	for i := range 30 {
		g.CreateFolder("inbox", fmt.Sprint("x", i))
	}
	a := w.enclave()
	w.fill()
	id := w.connect(a)
	w.settle(a, id, 6)
	stale := a.Counts()["walk_stale"]
	previous := w.st.Interrupt
	g.OnRequest(func(graphtest.Request) { w.clock.Advance(20 * time.Second) })
	defer g.OnRequest(nil)
	var fresh string
	n := 0
	const within = 12
	for i := range 40 {
		g.Deliver("inbox", w.clock.Now(), providerstest.Message(100+i))
		if i == 3 {
			f := g.CreateFolder("inbox", "made-while-busy")
			fresh = g.Deliver(f, w.clock.Now(), providerstest.Message(1))
		}
		w.st.Interrupt = func(ctx context.Context, step store.Step, p, k string) error {
			w.clock.Advance(100 * time.Millisecond)
			return previous(ctx, step, p, k)
		}
		w.poll(a, id)
		w.st.Interrupt = previous
		sc, err := a.ScheduleOf(bg, id)
		must(t, err)
		if sc.NextDue.After(w.clock.Now()) {
			w.clock.Advance(sc.NextDue.Sub(w.clock.Now()))
		}
		if i >= 3 && w.stored(a, id, providers.Occurrence{Kind: contracts.MailboxOutlook, ID: fresh}) {
			n = i - 3 + 1
			break
		}
	}
	t.Logf("the folder made while busy: its mail copied after %d polls; walk_stale %d then %d", n, stale, a.Counts()["walk_stale"])
	if n == 0 || n > within {
		t.Fatalf("a folder made while the mailbox was busy: its mail not copied within %d polls (%d)", within, n)
	}
	if a.Counts()["walk_stale"] != stale {
		t.Fatalf("a walk was forgotten while the mailbox was busy: walk_stale %d then %d", stale, a.Counts()["walk_stale"])
	}
}

// TestAGmailNoopRecordOfTwoThousandEnds (the tenth review, R10.2): a
// history record of 2,000 messages that need nothing (a label on mail
// already copied), storage at 500 ms a call: a step reads about 90 claims
// (its 50 s), a poll about 360, so the record ends, and the new mail behind
// it is copied, within ⌈2,000 / 360⌉ + 3 = 9 polls: the prefix that needed
// nothing is kept in the unit's start and not read again.
func TestAGmailNoopRecordOfTwoThousandEnds(t *testing.T) {
	if testing.Short() || raceOn {
		t.Skip("a record of 2,000; run without -short and -race")
	}
	w := newWorld(t, contracts.MailboxGmail)
	w.history = 0
	a := w.enclave()
	w.fill()
	id := w.connect(a)
	w.settle(a, id, 3)
	var os []providers.Occurrence
	for i := range 2000 {
		os = append(os, w.fake.Add(t, providerstest.Message(10+i), w.clock.Now()))
	}
	w.settle(a, id, 60)
	for _, o := range os {
		if !w.stored(a, id, o) {
			t.Fatal("setup: a message not stored")
		}
	}
	for _, o := range os {
		w.fake.Relabel(o, "INBOX", "Label_1")
	}
	arrived := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	w.hooks.set(func(h *hooks) {
		h.live = func(src providers.Source, ctx ctxT, r providers.LiveRequest) (providers.Page, error) {
			pg, err := src.Live(ctx, r)
			if err != nil || len(pg.Units) < 2 {
				return pg, err
			}
			last := pg.Units[len(pg.Units)-1]
			bulk := providers.Unit{ID: pg.Units[len(pg.Units)-2].ID}
			for _, u := range pg.Units[:len(pg.Units)-1] {
				bulk.Changes = append(bulk.Changes, u.Changes...)
			}
			pg.Units = []providers.Unit{bulk, last}
			return pg, nil
		}
	})
	previous := w.st.Interrupt
	const within = 9
	for i := range within {
		w.st.Interrupt = func(ctx context.Context, s store.Step, p, k string) error {
			w.clock.Advance(500 * time.Millisecond)
			return previous(ctx, s, p, k)
		}
		w.poll(a, id)
		w.st.Interrupt = previous
		sc, err := a.ScheduleOf(bg, id)
		must(t, err)
		if sc.NextDue.After(w.clock.Now()) {
			w.clock.Advance(sc.NextDue.Sub(w.clock.Now()))
		}
		if w.stored(a, id, arrived) {
			t.Logf("copied at poll %d", i+1)
			return
		}
	}
	t.Fatalf("new mail behind a no-op record of 2,000 not copied within %d polls", within)
}

// markFolds writes passed_over at at on the fold# of folder (a test's
// state, as a mark an earlier refusal left).
func markFolds(t *testing.T, w *world, a *enclave, id, folder string, at time.Time) {
	t.Helper()
	marked := 0
	for k, f := range readFolds(w, a, id) {
		if f.FolderID != folder {
			continue
		}
		marked++
		f.PassedOver = at
		box := w.box(a, id)
		ent, err := w.st.Memory.GetEntry(bg, inboxpkg.Partition(id), k)
		must(t, err)
		plain, err := providersync.MarshalFold(f)
		must(t, err)
		ent.Value, err = envelope.SealText(box.Box.Key, plain, envelope.AAD(providersync.PurposeFold, id, k))
		must(t, err)
		must(t, w.st.Memory.PutEntry(bg, ent))
	}
	if marked == 0 {
		t.Fatal("setup: no fold# to mark")
	}
}

// TestAReconnectionBeginsTheStreakAgain (U5): a streak of failures counts
// against one authorisation. An AUTHENTICATIONFAILED, then a reconnection
// whose password is wrong too: its first AUTHENTICATIONFAILED is one, not
// the second of the old streak, and breaks nothing; its second does.
func TestAReconnectionBeginsTheStreakAgain(t *testing.T) {
	w := newWorld(t, contracts.MailboxIMAP)
	w.history = 0
	a := w.enclave()
	w.fill()
	id := w.connect(a)
	box := w.box(a, id)
	g := w.grantOf(a, id)
	g.IMAP.AppPassword = providers.NewSecret("a wrong one")
	w.st.Forbid() // the wrong passwords may be written
	must(t, a.mb.PutGrant(bg, box, g))
	w.poll(a, id, providers.OutcomeAuthenticationFailed)
	// Connected again, as the person's reconnection writes it: a new
	// authorisation, with a password as wrong.
	g = w.grantOf(a, id)
	g.AuthID, g.GrantedAt = mailboxes.NewAuthID(), w.clock.Now()
	g.IMAP.AppPassword = providers.NewSecret("another wrong one")
	must(t, a.mb.PutGrant(bg, box, g))
	w.poll(a, id, providers.OutcomeAuthenticationFailed)
	if g := w.grantOf(a, id); g.State != mailboxes.GrantOK {
		t.Fatalf("the new authorisation's first AUTHENTICATIONFAILED broke it: %s", g.BrokenWhy)
	}
	w.poll(a, id, providers.OutcomeAuthenticationFailed, providers.OutcomeBroken)
	if g := w.grantOf(a, id); g.State != mailboxes.GrantBroken || g.BrokenWhy != providers.WhyLoginFailed {
		t.Fatalf("its second did not: %+v", g.State)
	}
}

// TestAStoredClaimLosesItsRefusal (the fifth review, S4): every write of a
// claim passes through SealSeen, and a claim stored loses a refusal's
// reason there, whichever path stored it; one not stored keeps it.
func TestAStoredClaimLosesItsRefusal(t *testing.T) {
	b := inboxpkg.Box{MailboxID: "mbx_abcdefghijklmnopqrstuvwxyz", Key: make([]byte, 32)}
	key := "seen#p00.11"
	for state, keeps := range map[string]bool{inboxpkg.SeenStored: false, "importing": true, "deleting": true} {
		s := &inboxpkg.SeenEntry{Message: inboxpkg.NewMessageID(time.Unix(1e9, 0)), State: state, Provider: &inboxpkg.SeenProvider{Kind: "imap", Folder: "INBOX", UIDValidity: 1, UID: 1, Refused: "too_large"}}
		sealed, err := inboxpkg.SealSeen(b, key, s)
		must(t, err)
		got, err := inboxpkg.OpenSeen(b, &store.Entry{Key: key, Value: sealed})
		must(t, err)
		if (got.Provider.Refused != "") != keeps {
			t.Fatalf("a claim %s sealed with its reason %q", state, got.Provider.Refused)
		}
	}
}
