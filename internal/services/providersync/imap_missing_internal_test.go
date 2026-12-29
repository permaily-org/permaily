package providersync

import (
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
)

// A partial walk of a missing folder proves nothing about a later
// disappearance. In between, new claims may sort before its old cursor.
func TestIMAPReturningFolderDropsItsMissingPosition(t *testing.T) {
	st, _ := boxStep(t, contracts.MailboxIMAP)
	h := st.folderHMAC("Projects")
	now := st.e.now()
	fe := &foldEntry{c: &FolderCursor{
		Name: "Projects", UIDValidity: 1, PresenceCheckedAt: now,
		MissingSince: now.Add(-MissingFor), MissingAfter: "seen#p123", MissingHeld: true,
	}}
	st.folds = map[string]*foldEntry{h: fe}
	st.list = &providers.FolderList{Complete: true, Folders: []providers.Folder{{ID: fe.c.Name}}}
	_, _, err := st.imapVisit(FolderState{Folder: h, Cursor: true})
	must(t, err)
	if !fe.dirty || !fe.c.MissingSince.IsZero() || fe.c.MissingAfter != "" || fe.c.MissingHeld {
		t.Fatal("a folder listed again kept the position of its previous disappearance")
	}
}

// The list exhausted this step's time for provider calls. The next step
// must start with the still undecided page, even if it was the last one.
func TestIMAPMissingFolderWaitsForTimeToCheck(t *testing.T) {
	st, _ := boxStep(t, contracts.MailboxIMAP)
	fe := &foldEntry{c: &FolderCursor{
		Name: "Projects", UIDValidity: 1, MissingSince: st.e.now().Add(-MissingFor), MissingAfter: "seen#p123",
	}}
	st.list = &providers.FolderList{Complete: true}
	st.e.cfg.Importer = &stubImporter{list: func() ([]mailboxes.ProviderClaim, error) {
		err := st.e.clock.Sleep(st.ctx, st.ctx.left()-time.Second)
		return []mailboxes.ProviderClaim{{State: mailboxes.ClaimStored}}, err
	}}
	done, _, err := st.imapMissing(fe, FolderState{})
	must(t, err)
	if done || !st.cut.Load() || fe.c.MissingAfter != "seen#p123" || fe.dirty {
		t.Fatal("a page the step had no time to check was treated as finished")
	}
}
