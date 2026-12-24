package providersync_test

import (
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/providerstest"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/services/providersync"
)

// T27: Gmail's history of added, SPAM, TRASH, archived, deleted and
// restored from trash: stored, deleted, deleted, kept, deleted, a new copy.
func TestT27GmailHistory(t *testing.T) {
	w := newWorld(t, contracts.MailboxGmail)
	w.history = 0
	a := w.enclave()
	w.fill()
	id := w.connect(a)
	w.poll(a, id, providers.OutcomeOK)

	spam := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	trash := w.fake.Add(t, providerstest.Message(2), w.clock.Now())
	archived := w.fake.Add(t, providerstest.Message(3), w.clock.Now())
	deleted := w.fake.Add(t, providerstest.Message(4), w.clock.Now())
	restored := w.fake.Add(t, providerstest.Message(5), w.clock.Now())
	w.settle(a, id, 2)
	for i, o := range []providers.Occurrence{spam, trash, archived, deleted, restored} {
		if !w.stored(a, id, o) {
			t.Fatalf("message %d not stored", i+1)
		}
	}
	first := w.claim(a, id, restored).Message

	w.fake.Relabel(spam, "SPAM")
	w.fake.Relabel(trash, "TRASH")
	w.fake.Relabel(archived) // no label: archived
	w.fake.Delete(t, deleted)
	w.fake.Relabel(restored, "TRASH")
	w.settle(a, id, 2)
	w.fake.Relabel(restored, "INBOX")
	w.settle(a, id, 2)

	for _, c := range []struct {
		name string
		o    providers.Occurrence
		kept bool
	}{{"spam", spam, false}, {"trash", trash, false}, {"archived", archived, true}, {"deleted", deleted, false}, {"restored", restored, true}} {
		if got := w.stored(a, id, c.o); got != c.kept {
			t.Errorf("%s: stored %v, want %v", c.name, got, c.kept)
		}
	}
	if c := w.claim(a, id, restored); c.Message == first {
		t.Error("the restored message kept its first copy's identifier: want a new copy")
	}
	if got := len(w.messages(id)); got != 2 {
		t.Errorf("%d copies, want 2", got)
	}
	_ = time.Second
	_ = mailboxes.ClaimStored
	_ = providersync.PollEvery
}

