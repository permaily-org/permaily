package providersync_test

import (
	"strings"
	"sync"
	"testing"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/inbox"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/providerstest"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/services/providersync"
	"github.com/permaily-org/permaily/internal/services/providersync/providersynctest"
	"github.com/permaily-org/permaily/internal/store"
)

// Choice 11, with the floor's durable record of the person's delete: a
// copy the person deleted here is not checked at the provider, imported
// again or ended, whatever the provider then does (deletes it, restores
// it, moves it), across a resync and a backfill, until its claim expires.

// personDeletes deletes o's copy as the person does, through the delete
// route's reader.
func (w *world) personDeletes(e *enclave, id string, o providers.Occurrence) {
	w.t.Helper()
	box, err := e.mb.Open(bg, caller(), id, mailboxes.AccessDeleteMessages)
	must(w.t, err)
	c := w.claim(e, id, o)
	if _, err := inbox.NewReaderAt(w.st, w.clock.Now).Delete(bg, box, []string{c.Message}); err != nil {
		w.t.Fatal(err)
	}
	if c := w.claim(e, id, o); c == nil || !c.Deleted {
		w.t.Fatalf("the claim does not record the person's delete: %+v", c)
	}
}

// askedAbout counts the provider calls that named o.
func (w *world) askedAbout(o providers.Occurrence) int {
	n := 0
	for _, c := range w.fake.Calls() {
		for _, x := range c.Occurrences {
			if x == o {
				n++
			}
		}
	}
	return n
}

func TestThePersonsDeleteHolds(t *testing.T) {
	t.Run("gmail: trashed, restored, deleted, a resync and a backfill", func(t *testing.T) {
		w := newWorld(t, contracts.MailboxGmail)
		w.history = 30
		a := w.enclave()
		w.fill()
		old := w.fake.Add(t, providerstest.Message(1), w.clock.Now().AddDate(0, 0, -1))
		id := w.connect(a)
		live := w.fake.Add(t, providerstest.Message(2), w.clock.Now())
		w.settle(a, id, 4)
		for _, o := range []providers.Occurrence{old, live} {
			w.personDeletes(a, id, o)
		}
		asked := w.askedAbout(old) + w.askedAbout(live)
		w.fake.Relabel(live, "TRASH")
		w.fake.Relabel(live, "INBOX")
		w.fake.Relabel(old, "STARRED")
		w.settle(a, id, 2)
		w.fake.LosePosition(t) // a resync: its enumeration lists both again
		w.settle(a, id, 6)
		w.fake.Delete(t, old)
		w.settle(a, id, 2)
		if n := len(w.messages(id)); n != 0 {
			t.Fatalf("%d copies: a message the person deleted was copied again", n)
		}
		if got := w.askedAbout(old) + w.askedAbout(live); got != asked {
			t.Fatalf("the provider was asked %d more times about messages the person deleted", got-asked)
		}
		for _, o := range []providers.Occurrence{old, live} {
			if c := w.claim(a, id, o); c == nil || !c.Deleted {
				t.Fatalf("the person's delete was ended: %+v", c)
			}
		}
		if s := readSync(w, a, id); s.Phase != providersync.PhaseSyncing || s.Reconcile != nil {
			t.Fatalf("the resync did not end past the person's deletes: %+v", s)
		}
	})
	t.Run("graph: moved, moved to junk and back, kept away, deleted", func(t *testing.T) {
		w, a, _, id := graphWorld(t)
		o := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
		p := w.fake.Add(t, providerstest.Message(2), w.clock.Now())
		w.settle(a, id, 2)
		sub := w.fake.AddFolder(providerstest.GraphJunk, "")
		w.fake.Move(p, sub) // kept away, with its away# entry
		w.settle(a, id, 2)
		w.personDeletes(a, id, o)
		w.personDeletes(a, id, p)
		w.fake.Move(o, providerstest.GraphArchive)
		w.fake.Move(o, providerstest.GraphJunk)
		w.fake.Move(o, providerstest.GraphInbox)
		w.fake.Move(p, providerstest.GraphInbox)
		w.passHour(a, id)
		w.fake.LosePosition(t)
		w.settle(a, id, 6)
		w.fake.Delete(t, o)
		w.passHour(a, id)
		if n := len(w.messages(id)); n != 0 {
			t.Fatalf("%d copies: copied again", n)
		}
		if n := len(w.away(id)); n != 0 {
			t.Fatalf("%d away# entries left for copies the person deleted", n)
		}
	})
	t.Run("imap: expunged, a new epoch", func(t *testing.T) {
		w, a, _, id := imapWorld(t)
		o := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
		w.settle(a, id, 2)
		w.personDeletes(a, id, o)
		asked := w.askedAbout(o)
		w.fake.Delete(t, o)
		w.presence(a, id)
		if w.askedAbout(o) != asked {
			t.Fatal("a presence pass asked about a copy the person deleted")
		}
		if c := w.claim(a, id, o); c == nil || !c.Deleted {
			t.Fatalf("the person's delete was ended: %+v", c)
		}
		// A move in IMAP is a new occurrence (choice 20): a message the
		// person deleted here and then moved there is a new message, copied
		// as one. Nothing compares content to carry an identity.
	})
}

// A person's delete whose claim write landed and whose answer was an error
// leaves the claim Deleted, the copy there and no mark (the floor's note,
// "Changed while building pull request 1"): the next step that meets the
// claim finishes the delete through inbox's Delete, one store read and no
// provider call; with the person retrying at the same moment, through two
// enclaves, the copy goes once; an ordinary Deleted claim costs nothing
// after the first look.
func TestAPersonsDeleteLeftHalfDoneIsFinished(t *testing.T) {
	w, a, b, id := gmailWorld(t)
	o := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	w.settle(a, id, 2)
	box, err := a.mb.Open(bg, caller(), id, mailboxes.AccessDeleteMessages)
	must(t, err)
	reader := inbox.NewReaderAt(w.st, w.clock.Now)
	msg := w.claim(a, id, o).Message
	cut := w.st.Cut(providersynctest.Match{Step: store.StepEntry, KeyPrefix: inbox.KeySeenProvider})
	go func() { cut.Wait(t); cut.Ambiguous(providersynctest.ErrCut) }()
	if _, err := reader.Delete(bg, box, []string{msg}); err == nil {
		t.Fatal("the delete's lost answer was not an error")
	}
	if c := w.claim(a, id, o); c == nil || !c.Deleted || len(w.messages(id)) != 1 {
		t.Fatalf("not half done: %+v, %d copies", c, len(w.messages(id)))
	}
	// The person retries while two enclaves meet the claim.
	w.fake.Relabel(o, "STARRED", "INBOX")
	asked := w.askedAbout(o)
	var wg sync.WaitGroup
	for _, f := range []func(){
		func() { a.PollNow(bg, id) },
		func() { b.PollNow(bg, id) },
		func() { _, _ = reader.Delete(bg, box, []string{msg}) },
	} {
		wg.Add(1)
		go func() { defer wg.Done(); f() }()
	}
	wg.Wait()
	w.settle(a, id, 2)
	if n := len(w.messages(id)); n != 0 {
		t.Fatalf("%d copies: the person's delete was not finished", n)
	}
	if w.askedAbout(o) != asked {
		t.Fatal("finishing the person's delete asked the provider")
	}
	// After each enclave's first look, an ordinary Deleted claim costs no
	// read.
	w.fake.Relabel(o, "INBOX")
	w.poll(a, id)
	w.poll(b, id)
	w.fake.Relabel(o, "STARRED")
	before := 0
	for _, op := range w.st.Ops() {
		if op.Step == store.StepRead && strings.HasPrefix(op.Key, "msg#") {
			before++
		}
	}
	w.poll(a, id)
	after := 0
	for _, op := range w.st.Ops() {
		if op.Step == store.StepRead && strings.HasPrefix(op.Key, "msg#") {
			after++
		}
	}
	if after != before {
		t.Fatalf("%d item reads for a Deleted claim already looked at", after-before)
	}
}
