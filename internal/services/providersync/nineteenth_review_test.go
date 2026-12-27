package providersync_test

import (
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/graph/graphtest"
	"github.com/permaily-org/permaily/internal/providers/providerstest"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/services/providersync"
)

func TestNineteenthOwedReinclusion(t *testing.T) {
	for _, state := range []mailboxes.ClaimState{mailboxes.ClaimChecking, mailboxes.ClaimImporting} {
		t.Run(string(state), func(t *testing.T) {
			w := realWorld(t, contracts.MailboxOutlook)
			w.history = 0
			g := w.real.gr
			top := g.CreateFolder("inbox", "top")
			leaf := g.CreateFolder(top, "leaf")
			a := w.enclave()
			w.fill()
			id := w.connect(a)
			w.settle(a, id, 6)
			o := providers.Occurrence{Kind: contracts.MailboxOutlook, ID: g.Deliver(leaf, w.clock.Now(), providerstest.Message(1))}
			var original string
			if state == mailboxes.ClaimChecking {
				w.settle(a, id, 4)
				c := w.claim(a, id, o)
				if c == nil || c.State != mailboxes.ClaimStored {
					t.Fatal("setup copy absent")
				}
				original = c.Message
			}
			must(t, g.MoveFolder(top, "junkemail"))
			w.settle(a, id, 4) // Publish the excluded listing before reinclusion.
			b := w.box(a, id)
			if state == mailboxes.ClaimChecking {
				c := w.claim(a, id, o)
				must(t, a.mb.Importer().Transit(bg, b, c, mailboxes.ClaimWrite{To: mailboxes.ClaimChecking, CheckedAt: c.CheckedAt}))
			} else {
				_, err := a.mb.Importer().ClaimAs(bg, b, o, mailboxes.OriginLive, w.clock.Now())
				must(t, err)
			}
			w.clock.Advance(mailboxes.ClaimStale + time.Minute)
			since := w.clock.Now().Add(-time.Minute)
			a.Review19Seed(id, o, since, map[string]string{leaf: top, top: g.WellKnownID("junkemail")})
			must(t, g.MoveFolder(top, "inbox"))
			refused := false
			g.OnRequest(func(q graphtest.Request) {
				c := w.claim(a, id, o)
				if c != nil && (c.State == mailboxes.ClaimGone || c.State == mailboxes.ClaimExcluded) {
					refused = true
				}
			})
			defer g.OnRequest(nil)
			for i := range 18 {
				w.poll(a, id)
				c := w.claim(a, id, o)
				if state == mailboxes.ClaimChecking && (len(w.messages(id)) != 1 || c.Message != original) {
					t.Fatalf("published copy changed on poll %d: %+v", i+1, c)
				}
				if w.stored(a, id, o) {
					if state == mailboxes.ClaimImporting && !refused {
						t.Fatal("probe did not observe the stale-links refusal")
					}
					t.Logf("%s settled after %d polls; stale-links refusal observed=%v", state, i+1, refused)
					return
				}
				w.clock.Advance(providersync.PollEvery)
			}
			t.Fatalf("did not recover: claim=%+v, counts=%v", w.claim(a, id, o), a.Counts())
		})
	}
}
