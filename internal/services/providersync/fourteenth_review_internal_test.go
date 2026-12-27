package providersync

import (
	"fmt"
	"testing"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
)

// Read-only inspection helpers for the ordinary-interface long-life tests.
func (e *Engine) FourteenthMemory() map[string]int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return map[string]int{
		"limits": len(e.limits), "domains": len(e.ready.domainOf),
		"accounts": len(e.accounts), "seen": len(e.seen),
		"owed": len(e.owedFinish), "history_turns": len(e.historyTurns),
	}
}

func TestFourteenthFolderRepairEdges(t *testing.T) {
	for _, kind := range []contracts.MailboxKind{contracts.MailboxIMAP, contracts.MailboxOutlook} {
		t.Run(string(kind), func(t *testing.T) {
			st, _ := boxStep(t, kind)
			st.ps = &pollState{foldKeys: map[string]bool{}}
			h := st.folderHMAC("returning")
			st.sync.Folders = []FolderState{{Folder: h}}
			st.sync.NextFolder = 1
			st.list = &providers.FolderList{Complete: true}
			_, lost, err := st.reconcileFolders()
			must(t, err)
			if lost || len(st.sync.Folders) != 0 || st.sync.NextFolder != 0 || !st.dirty {
				t.Fatal("bare row not retired")
			}
			st.dirty = false
			_, _, err = st.reconcileFolders()
			must(t, err)
			if st.dirty {
				t.Fatal("unchanged quiet discovery dirtied sync again")
			}
			st.list.Folders = []providers.Folder{{ID: "returning", Class: providers.ClassIncluded}}
			bs, lost, err := st.reconcileFolders()
			must(t, err)
			if lost || len(bs) != 1 {
				t.Fatal("returned bare row not baselined as new")
			}
			st.ps.foldKeys[h] = true
			bs, lost, err = st.reconcileFolders()
			must(t, err)
			if lost || len(bs) != 0 || !st.sync.Folders[0].Cursor {
				t.Fatal("unpublished cursor's existing fold not adopted")
			}
			// With no listing, a fold without its cursor is an orphan,
			// never fresh evidence about a message.
			st.sync.Folders[0].Cursor = false
			st.list.Folders = nil
			_, _, err = st.reconcileFolders()
			must(t, err)
			if len(st.sync.Folders) != 0 || len(st.orphans) != 1 {
				t.Fatal("orphan fold not queued after bare row retirement")
			}
			// Incomplete discovery drops bare rows only at capacity. A fold
			// survives and is adopted if the omitted row comes back.
			st.orphans = nil
			st.list.Complete = false
			for i := range providers.MaxFolders {
				st.sync.Folders = append(st.sync.Folders, FolderState{Folder: st.folderHMAC(fmt.Sprint(i))})
			}
			st.list.Folders = []providers.Folder{{ID: "different", Class: providers.ClassExcluded}}
			_, _, err = st.reconcileFolders()
			must(t, err)
			if len(st.sync.Folders) != 1 || len(st.orphans) != 0 {
				t.Fatal("full incomplete discovery did not release bare rows safely")
			}
			st.list.Folders = []providers.Folder{{ID: "returning", Class: providers.ClassIncluded}}
			bs, _, err = st.reconcileFolders()
			must(t, err)
			if len(bs) != 0 || len(st.sync.Folders) != 2 || !st.sync.Folders[1].Cursor {
				t.Fatal("incompletely omitted fold was not adopted on return")
			}
		})
	}
}
