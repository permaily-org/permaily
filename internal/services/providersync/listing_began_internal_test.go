package providersync

import (
	"context"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
)

// listedSource answers one listing of an included folder, and no mail.
type listedSource struct {
	providers.Source
	listed int
}

func (s *listedSource) Folders(context.Context) (providers.FolderList, error) {
	s.listed++
	return providers.FolderList{Complete: true, Folders: []providers.Folder{{ID: "F", Class: providers.ClassIncluded}}}, nil
}

func (s *listedSource) Live(_ context.Context, r providers.LiveRequest) (providers.Page, error) {
	return providers.Page{Done: true, Head: r.From, Next: r.From}, nil
}

func (s *listedSource) Enumerate(_ context.Context, r providers.EnumerateRequest) (providers.Page, error) {
	return providers.Page{Done: true, Head: r.From, Next: r.From}, nil
}

// TestALaterStepKnowsWhenItsListingBegan (found by the simulation, IMAP
// 112418): a poll lists an IMAP mailbox's folders once, in its first step;
// a folder visited in a later one is judged by that listing with its time,
// so the mail it passed over for its place before the listing is
// enumerated. Without the time a folder whose turn always came in a later
// step kept its mark, and its mail stayed uncopied, for ever.
func TestALaterStepKnowsWhenItsListingBegan(t *testing.T) {
	st, _ := boxStep(t, contracts.MailboxIMAP)
	src := &listedSource{}
	st.src, st.ps = src, &pollState{foldKeys: map[string]bool{}}
	h := st.folderHMAC("F")
	marked := st.e.now().Add(-time.Minute)
	must(t, st.writeFold(&foldEntry{key: foldKey(h), c: &FolderCursor{V: 1, Name: "F", UIDValidity: 3, BaselineUIDNext: 5, UIDNext: 5, Backlog: 5, BackfillDone: true, PassedOver: marked, PresenceCheckedAt: st.e.now()}}))
	f := FolderState{Folder: h, Included: true, Cursor: true, Live: true}
	st.sync.Folders = []FolderState{f}
	must(t, st.discover(false))
	began := st.listBegan

	_ = st.e.clock.(*manualClock).Sleep(context.Background(), 40*time.Second)
	next := stepOf(t, &stubImporter{})
	ctx, cancel := withDeadline(context.Background(), st.e.clock, st.e.now().Add(time.Minute))
	defer cancel()
	next.e, next.ctx, next.kind, next.box, next.sync, next.syncOK, next.src, next.ps = st.e, ctx, st.kind, st.box, st.sync, true, src, st.ps
	next.budget = &stepBudget{e: next.e, kind: next.kind, id: next.id()}
	must(t, next.discover(false))
	if src.listed != 1 || began.IsZero() || !next.listBegan.Equal(began) {
		t.Fatalf("%d listings; the later step's began %v, want %v", src.listed, next.listBegan, began)
	}
	_, _, err := next.imapVisit(f)
	must(t, err)
	fe, err := next.readFold(h)
	must(t, err)
	if !fe.c.PassedOver.IsZero() {
		t.Fatal("the folder's mark stayed: its passed over mail is not enumerated")
	}
}
