package providersync_test

import (
	"bytes"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/inbox"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/providerstest"
	"github.com/permaily-org/permaily/internal/services/providersync"
)

// heldOld connects an IMAP mailbox with 30 days of history holding one
// message from two days before connecting, and plays a day and more of
// polls after its import ended.
func heldOld(t *testing.T) (*world, *enclave, string, []byte) {
	t.Helper()
	w := newWorld(t, contracts.MailboxIMAP)
	raw := providerstest.Message(1)
	w.fake.Add(t, raw, w.clock.Now().Add(-48*time.Hour))
	a := w.enclave()
	w.fill()
	id := w.connect(a)
	w.settle(a, id, 4)
	if n := len(w.messages(id)); n != 1 {
		t.Fatalf("%d copies after the import", n)
	}
	for range 26 {
		w.settle(a, id, 1)
		w.clock.Advance(time.Hour)
	}
	if s := readSync(w, a, id); s.Import.StoppedWhy != "" {
		t.Fatalf("an import that ended in a minute reads stopped by %q a day later", s.Import.StoppedWhy)
	}
	return w, a, id, raw
}

// holdsOnly says the mailbox holds one copy, of raw.
func (w *world) holdsOnly(a *enclave, id string, raw []byte) bool {
	w.t.Helper()
	ms := w.messages(id)
	if len(ms) != 1 {
		return false
	}
	got, err := inbox.NewReaderAt(w.st, w.clock.Now).Raw(bg, w.box(a, id).Box, ms[0].ID)
	return err == nil && bytes.HasSuffix(got, raw)
}

// A UIDVALIDITY change a day after the history import ended deletes the
// old epoch's copies and copies the folder's messages again under the
// admission rule, which is the date alone (ADR 0042, "The admission rule",
// T36): the history bounds end the import, never the copies a reset takes
// away. The person keeps a copy of the mail still in their INBOX.
func TestAResetAfterTheImportCopiesHistoryAgain(t *testing.T) {
	w, a, id, raw := heldOld(t)
	w.fake.LosePosition(t)
	w.settle(a, id, 8)
	w.presence(a, id)
	if !w.holdsOnly(a, id, raw) {
		t.Fatalf("%d copies after the reset, want the message copied again", len(w.messages(id)))
	}
}

// The same when the import was stopped by a bound: the reset's enumeration
// copies again what its reconciliation deletes.
func TestAResetAfterAStoppedImportCopiesHistoryAgain(t *testing.T) {
	w, a, id, raw := heldOld(t)
	stopImport(w, a, id, providersync.StoppedMessages)
	w.fake.LosePosition(t)
	w.settle(a, id, 8)
	w.presence(a, id)
	if !w.holdsOnly(a, id, raw) {
		t.Fatalf("%d copies after the reset, want the message copied again", len(w.messages(id)))
	}
}

// A held message from before connecting moved, a day after the import
// ended, into a folder made for it: its old copy goes on the presence
// check, and the folder discovered later admits it by its date.
func TestAnOldMessageMovedIntoANewFolderIsKept(t *testing.T) {
	w, a, id, raw := heldOld(t)
	var o providers.Occurrence
	for _, c := range claims(w, a, id) {
		o = c.Occurrence
	}
	w.fake.AddFolder("Filed", "")
	w.fake.Move(o, "Filed")
	w.settle(a, id, 4)
	w.presence(a, id)
	w.presence(a, id)
	if !w.holdsOnly(a, id, raw) {
		t.Fatalf("%d copies after the move, want the message copied in its new folder", len(w.messages(id)))
	}
}
