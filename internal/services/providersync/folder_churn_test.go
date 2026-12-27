package providersync_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/providerstest"
)

// A long-lived mailbox whose folders come and go keeps room for new ones
// (the thirteenth review, R13.1, and its neighbours): the deleted folders
// were included, with mail copied from them; or were excluded in a mailbox
// whose discovery is always incomplete, one folder lying past
// MaxFolderDepth. More than MaxFolders come and go, 20 at a time; then a
// new included folder's mail is copied.
func TestFoldersThatComeAndGoLeaveRoom(t *testing.T) {
	t.Parallel()
	for _, kind := range []contracts.MailboxKind{contracts.MailboxOutlook, contracts.MailboxIMAP} {
		for _, c := range []struct {
			name              string
			included, partial bool
		}{{"included", true, false}, {"excluded, always partial", false, true}} {
			t.Run(string(kind)+" "+c.name, func(t *testing.T) {
				w := realWorld(t, kind)
				w.history = 0
				a := w.enclave()
				w.fill()
				id := w.connect(a)
				w.settle(a, id, 4)
				parent, prefix := "junkemail", "Junk/"
				if c.included {
					parent, prefix = "msgfolderroot", ""
				}
				if c.partial {
					if kind == contracts.MailboxOutlook {
						at := "msgfolderroot"
						for i := range providers.MaxFolderDepth + 1 {
							at = w.real.gr.CreateFolder(at, fmt.Sprintf("d%d", i))
						}
					} else {
						name := "d"
						for range providers.MaxFolderDepth + 1 {
							name += "/d"
						}
						w.real.im.AddFolder(name, "")
					}
				}
				for batch := range providers.MaxFolders/20 + 1 {
					var gone []string
					for i := range 20 {
						name := fmt.Sprintf("%stemp-%02d-%02d", prefix, batch, i)
						if kind == contracts.MailboxOutlook {
							gone = append(gone, w.real.gr.CreateFolder(parent, name))
						} else {
							w.real.im.AddFolder(name, "")
							gone = append(gone, name)
						}
					}
					w.settle(a, id, 6)
					if s := readSync(w, a, id); s.PartialFolders != c.partial {
						t.Fatalf("setup: partial %v", s.PartialFolders)
					}
					for _, f := range gone {
						if kind == contracts.MailboxOutlook {
							must(t, w.real.gr.DeleteFolder(f))
						} else {
							w.real.im.DeleteFolder(f)
						}
					}
					if kind == contracts.MailboxOutlook {
						w.real.gr.EmptyDeletedItems()
					}
					w.settle(a, id, 6)
					w.clock.Advance(25 * time.Hour)
					w.settle(a, id, 6)
				}
				n := len(readSync(w, a, id).Folders)
				var occ providers.Occurrence
				if kind == contracts.MailboxOutlook {
					f := w.real.gr.CreateFolder("msgfolderroot", "Fresh")
					occ = providers.Occurrence{Kind: kind, ID: w.real.gr.Deliver(f, w.clock.Now(), providerstest.Message(1))}
				} else {
					w.real.im.AddFolder("Fresh", "")
					occ = w.real.im.AddTo("Fresh", providerstest.Message(1), w.clock.Now())
				}
				w.settle(a, id, 12)
				if !w.stored(a, id, occ) {
					s := readSync(w, a, id)
					t.Fatalf("the new folder's mail is not copied: %d folders kept before it, %d now, phase %s, claim %+v", n, len(s.Folders), s.Phase, w.claim(a, id, occ))
				}
				t.Logf("%d folders kept after %d came and went", n, (providers.MaxFolders/20+1)*20)
			})
		}
	}
}
