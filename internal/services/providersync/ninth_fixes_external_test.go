package providersync_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/emersion/go-imap/v2"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers/imap/imaptest"
	"github.com/permaily-org/permaily/internal/providers/providerstest"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/services/providersync"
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
