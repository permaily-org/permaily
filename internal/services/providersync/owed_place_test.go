package providersync_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/graph/graphtest"
	"github.com/permaily-org/permaily/internal/providers/providerstest"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/services/providersync"
)

// TestAnOwedImportUnderDeepFoldersEnds (found by the simulation, Outlook
// 441): an import its worker left, its message now under a chain of
// excluded folders that no unit reads, is the claims' walk's to end. At 20
// s a call a try reads two or three links; each try judged the place by its
// own links only, so the chain was read again from its foot at every try,
// and the claim taken over for ever.
func TestAnOwedImportUnderDeepFoldersEnds(t *testing.T) {
	w := realWorld(t, contracts.MailboxOutlook)
	w.history = 0
	a := w.enclave()
	w.fill()
	id := w.connect(a)
	w.settle(a, id, 8)
	at := "msgfolderroot"
	for i := range providers.MaxFolderDepth + 1 {
		at = w.real.gr.CreateFolder(at, fmt.Sprintf("deep-%d", i))
	}
	o := providers.Occurrence{Kind: contracts.MailboxOutlook, ID: w.real.gr.Deliver(at, w.clock.Now(), providerstest.Message(1))}
	_, err := a.mb.Importer().ClaimAs(bg, w.box(a, id), o, mailboxes.OriginLive, w.clock.Now())
	must(t, err)
	w.clock.Advance(providersync.TallyEvery + time.Minute)
	w.real.gr.OnRequest(func(graphtest.Request) { w.clock.Advance(20 * time.Second) })
	defer w.real.gr.OnRequest(nil)
	bound := int(2*providersync.TallyEvery/providersync.PollEvery) + providersync.OwedTriesMax
	for i := range bound {
		w.poll(a, id)
		c, err := a.mb.Importer().Read(bg, w.box(a, id), o)
		must(t, err)
		if c.State != mailboxes.ClaimImporting {
			t.Logf("ended %s after %d polls", c.State, i+1)
			return
		}
		w.clock.Advance(providersync.PollEvery)
	}
	t.Fatalf("still importing after %d polls", bound)
}
