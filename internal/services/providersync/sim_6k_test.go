package providersync_test

import (
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
)

// TestSimSettleWaitsForAWalkAfterTheLastFolderStep (6k, Outlook 102430): a
// Graph life's folders count as settled only once some enclave completed a
// walk of them that began after the life's last folder step, and the quiet
// hour counts from that walk's end: at 21 s a call a walk took two hours,
// and the absence of a folder purged at 02:21 was found at 07:01, inside a
// quiet hour that had begun at 06:37.
func TestSimSettleWaitsForAWalkAfterTheLastFolderStep(t *testing.T) {
	changed := time.Now()
	r := &simRun{script: &simScript{Kind: contracts.MailboxOutlook}, prov: newSimProvider(contracts.MailboxOutlook, newSimSched())}
	r.oracle = newSimOracle(r)
	r.oracle.folderStep = changed
	r.prov.walksDone = []simWalkDone{{began: changed.Add(-10 * time.Minute), done: changed.Add(2 * time.Hour)}}
	if walked, _ := r.walkedSinceFolders(); walked {
		t.Fatal("a walk that began before the folder step settles its folders")
	}
	end := changed.Add(4 * time.Hour)
	r.prov.walksDone = append(r.prov.walksDone, simWalkDone{began: changed.Add(2 * time.Hour), done: end})
	if walked, at := r.walkedSinceFolders(); !walked || !at.Equal(end) {
		t.Fatalf("a walk that began after the folder step: walked %v, ended %v, want %v", walked, at, end)
	}
	r.script.Kind = contracts.MailboxIMAP
	if walked, _ := r.walkedSinceFolders(); !walked {
		t.Fatal("an IMAP life waits for a walk")
	}
}
