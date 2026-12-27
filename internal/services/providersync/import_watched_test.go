package providersync_test

import (
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/graph/graphtest"
	"github.com/permaily-org/permaily/internal/providers/providerstest"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
)

// TestACopyFromAFolderNotYetReadIsWatched (found by the simulation, Outlook
// 2169): a stopped worker's import is finished by the inbox's removal, the
// message now in a folder made since the poll's listing. It is stored, and
// purged before that folder's first round: no delta names it again, so its
// away# entry must.
func TestACopyFromAFolderNotYetReadIsWatched(t *testing.T) {
	w := realWorld(t, contracts.MailboxOutlook)
	w.history = 0
	a := w.enclave()
	w.fill()
	id := w.connect(a)
	w.settle(a, id, 8)
	o := providers.Occurrence{Kind: contracts.MailboxOutlook, ID: w.real.gr.Deliver("inbox", w.clock.Now(), providerstest.Message(1))}
	_, err := a.mb.Importer().ClaimAs(bg, w.box(a, id), o, mailboxes.OriginLive, w.clock.Now())
	must(t, err)
	w.poll(a, id) // the inbox's delta names it; the claim is young, and waits
	w.clock.Advance(5 * time.Minute)
	made, purged := false, false
	w.real.gr.OnRequest(func(r graphtest.Request) {
		switch {
		case r.Op == graphtest.OpDelta && !made:
			made = true
			w.real.gr.Move(o.ID, w.real.gr.CreateFolder("msgfolderroot", "new"))
		case made && !purged && len(w.messages(id)) == 1:
			purged = true
			w.real.gr.Purge(o.ID)
		}
	})
	w.poll(a, id)
	if n := len(w.messages(id)); !made || n != 1 && !purged {
		t.Fatalf("setup: made %v, purged %v, copies %d", made, purged, n)
	}
	if !purged {
		w.real.gr.Purge(o.ID)
	}
	w.real.gr.OnRequest(nil)
	for range 30 {
		w.clock.Advance(5 * time.Minute)
		w.poll(a, id)
		if len(w.messages(id)) == 0 {
			return
		}
	}
	t.Fatal("the purged message's copy stayed, nothing naming it")
}
