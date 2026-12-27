package providersync

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
)

func TestTwentiethListingRespectsMarkTimeAndExclusion(t *testing.T) {
	for _, tc := range []struct {
		name              string
		offset            time.Duration
		included, cleared bool
	}{
		{"older", -time.Minute, true, true},
		{"same-instant", 0, true, false},
		{"during-poll", time.Second, true, false},
		{"excluded", -time.Minute, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, _ := boxStep(t, contracts.MailboxIMAP)
			src := &listedSource{}
			st.src, st.ps = src, &pollState{foldKeys: map[string]bool{}}
			must(t, st.discover(false))
			h := st.folderHMAC("F")
			mark := st.listBegan.Add(tc.offset)
			must(t, st.writeFold(&foldEntry{key: foldKey(h), c: &FolderCursor{V: 1, Name: "F", UIDValidity: 3, BaselineUIDNext: 5, UIDNext: 5, Backlog: 5, BackfillDone: true, PassedOver: mark, PresenceCheckedAt: st.e.now()}}))
			f := FolderState{Folder: h, Included: tc.included, Cursor: true, Live: true}
			st.sync.Folders = []FolderState{f}
			_ = st.e.clock.(*manualClock).Sleep(context.Background(), 40*time.Second)
			next := stepOf(t, &stubImporter{})
			ctx, cancel := withDeadline(context.Background(), st.e.clock, st.e.now().Add(time.Minute))
			defer cancel()
			next.e, next.ctx, next.kind, next.box, next.sync, next.syncOK, next.src, next.ps = st.e, ctx, st.kind, st.box, st.sync, true, src, st.ps
			next.budget = &stepBudget{e: next.e, kind: next.kind, id: next.id()}
			must(t, next.discover(false))
			_, _, err := next.imapVisit(f)
			must(t, err)
			fe, err := next.readFold(h)
			must(t, err)
			if fe.c.PassedOver.IsZero() != tc.cleared {
				t.Fatalf("mark cleared=%v, want %v", fe.c.PassedOver.IsZero(), tc.cleared)
			}
		})
	}
}

// Like the existing sixteen-import race probe, with actual copy IDs and
// both reportsRemovals outcomes. The importer is the existing boundary
// stub; real-adapter tests separately cover durable effects.
func TestTwentiethConcurrentWatchImports(t *testing.T) {
	for _, live := range []bool{false, true} {
		t.Run(fmt.Sprint(live), func(t *testing.T) {
			st, mem := boxStep(t, contracts.MailboxOutlook)
			st.e.cfg.Importer = ninthConcurrentImporter{}
			st.e.pool = NewPool(st.e.clock)
			st.e.budgets = newBudgets(st.e.clock, st.e.now())
			st.budget = &stepBudget{e: st.e, kind: st.kind, id: st.id()}
			st.list = &providers.FolderList{Complete: true, Folders: []providers.Folder{{ID: "inbox", Class: providers.ClassIncluded}}}
			if live {
				h := st.folderHMAC("inbox")
				st.sync.Folders = []FolderState{{Folder: h, Included: true, Cursor: true, Live: true}}
				must(t, st.writeFold(&foldEntry{key: foldKey(h), c: &FolderCursor{V: 1, FolderID: "inbox", Delta: "https://graph.microsoft.com/v1.0/me/mailFolders/inbox/messages/delta?$deltatoken=1"}}))
			}
			var wg sync.WaitGroup
			errs := make([]error, 16)
			for i := range errs {
				wg.Add(1)
				go func(i int) {
					defer wg.Done()
					o := providers.Occurrence{Kind: st.kind, ID: fmt.Sprint(i)}
					w := &work{o: o, op: opImport, opened: true, adm: admitInfo{listed: i%2 == 0, live: i%2 == 1}, src: ninthConcurrentImportSource{}, c: &mailboxes.ProviderClaim{Occurrence: o, Key: fmt.Sprint("seen#p00.", i), Message: fmt.Sprintf("%032x", i+1), ExpiresAt: st.e.now().Add(time.Hour), State: mailboxes.ClaimImporting, Acquired: mailboxes.AcquiredStale, Origin: mailboxes.OriginLive}}
					errs[i] = st.finish(w)
				}(i)
			}
			wg.Wait()
			for _, err := range errs {
				must(t, err)
			}
			entries, err := mem.ListEntries(context.Background(), st.partition(), mailboxes.KeyAway, "", 100)
			must(t, err)
			want := 16
			if live {
				want = 0
			}
			if len(entries) != want {
				t.Fatalf("watchers=%d,want %d", len(entries), want)
			}
		})
	}
}
