package providersync_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"

	"github.com/permaily-org/permaily/internal/contracts"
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
	w := realWorld(t, contracts.MailboxIMAP)
	w.history = 0
	im := w.real.im
	im.AddFolder("Moving", "")
	a := w.enclave()
	w.fill()
	id := w.connect(a)
	w.settle(a, id, 4)
	o := im.AddTo("Moving", providerstest.Message(1), w.clock.Now())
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
		if sc.LastOutcome == providers.OutcomeOK {
			t.Errorf("poll %d left its import undone and ended OK: counts=%v", i, a.Counts())
		}
	}
}
