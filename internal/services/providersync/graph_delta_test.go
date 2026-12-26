package providersync_test

import (
	"slices"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/providerstest"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/services/providersync"
)

// A Graph delta item after the first round is added or only changed, and
// Graph does not say which: one no claim holds is judged by its date with
// the admission rule's lower bounds, its origin live only when dated at or
// after connecting (the eighth round's 49293, the orchestrator's ruling).

// TestAnOldMessageMarkedReadIsNotCopied: no history; a three-year-old
// message in the inbox is marked read: no claim, no copy.
func TestAnOldMessageMarkedReadIsNotCopied(t *testing.T) {
	w := realWorld(t, contracts.MailboxOutlook)
	w.history = 0
	g := w.real.gr
	old := g.Deliver("inbox", w.clock.Now().AddDate(-3, 0, 0), providerstest.Message(1))
	a := w.enclave()
	w.fill()
	id := w.connect(a)
	w.settle(a, id, 4)
	g.MarkRead(old)
	w.settle(a, id, 4)
	if c := w.claim(a, id, providers.Occurrence{Kind: contracts.MailboxOutlook, ID: old}); c != nil {
		t.Fatalf("an old message marked read was claimed: %s", c.State)
	}
	if slices.Contains(w.holds(id), 1) {
		t.Fatal("an old message marked read was copied")
	}
}

// TestAMessageInTheWindowTouchedIsHistory: a message dated in the history
// window, there before connecting and not yet copied by the round, marked
// read after it: copied, its origin history, never live.
func TestAMessageInTheWindowTouchedIsHistory(t *testing.T) {
	w := realWorld(t, contracts.MailboxOutlook)
	w.history = 30
	g := w.real.gr
	f := g.CreateFolder("inbox", "later")
	a := w.enclave()
	w.fill()
	id := w.connect(a)
	w.settle(a, id, 4)
	// Dated in the window, delivered after the folder's round: only its
	// delta names it, as a change.
	m := g.Deliver(f, w.clock.Now().AddDate(0, 0, -10), providerstest.Message(2))
	g.MarkRead(m)
	w.settle(a, id, 4)
	c := w.claim(a, id, providers.Occurrence{Kind: contracts.MailboxOutlook, ID: m})
	if c == nil || c.State != mailboxes.ClaimStored {
		t.Fatalf("a message in the window touched was not copied: %+v", c)
	}
	if c.Origin == mailboxes.OriginLive {
		t.Fatal("a message dated before connecting was copied as live")
	}
}

// TestNewGraphMailIsLive: new mail is copied, its origin live.
func TestNewGraphMailIsLive(t *testing.T) {
	w := realWorld(t, contracts.MailboxOutlook)
	w.history = 0
	a := w.enclave()
	w.fill()
	id := w.connect(a)
	w.settle(a, id, 4)
	m := w.real.gr.Deliver("inbox", w.clock.Now(), providerstest.Message(3))
	w.settle(a, id, 2)
	c := w.claim(a, id, providers.Occurrence{Kind: contracts.MailboxOutlook, ID: m})
	if c == nil || c.State != mailboxes.ClaimStored || c.Origin != mailboxes.OriginLive {
		t.Fatalf("new mail: %+v", c)
	}
}

// TestACopyEndedByRetentionTouchedStaysEnded: a copy that ended with its
// retention does not come back when its message is touched.
func TestACopyEndedByRetentionTouchedStaysEnded(t *testing.T) {
	w := realWorld(t, contracts.MailboxOutlook)
	w.history = 0
	a := w.enclave()
	w.fill()
	id := w.connect(a)
	w.settle(a, id, 4)
	m := w.real.gr.Deliver("inbox", w.clock.Now(), providerstest.Message(4))
	w.settle(a, id, 2)
	if !slices.Contains(w.holds(id), 4) {
		t.Fatal("setup: not copied")
	}
	// Past its retention and its claim's life.
	w.clock.Advance(time.Duration(contracts.MailboxRetentionDefault+40) * 24 * time.Hour)
	w.settle(a, id, 2)
	w.real.gr.MarkRead(m)
	w.settle(a, id, 4)
	if slices.Contains(w.holds(id), 4) {
		t.Fatal("a copy ended by retention came back when its message was touched")
	}
	_ = providersync.PollEvery
}

// TestAnOldGmailMessageLabelledIsNotCopied: no history; a three-year-old
// archived message given the inbox's label after connecting (labelAdded,
// a change, not new mail): judged by its date, not copied.
func TestAnOldGmailMessageLabelledIsNotCopied(t *testing.T) {
	w := newWorld(t, contracts.MailboxGmail)
	w.history = 0
	old := w.fake.AddLabelled(providerstest.Message(5), w.clock.Now().AddDate(-3, 0, 0), "Label_9")
	a := w.enclave()
	w.fill()
	id := w.connect(a)
	w.settle(a, id, 4)
	w.fake.Relabel(old, "INBOX")
	w.settle(a, id, 4)
	if slices.Contains(w.holds(id), 5) {
		t.Fatal("an old message given the inbox's label was copied")
	}
}
