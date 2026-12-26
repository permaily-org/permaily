package providersync

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/store"
)

type sixthUnreadSchedule struct {
	*store.Memory
	bad string
}

func (s *sixthUnreadSchedule) GetEntry(ctx context.Context, p, k string) (*store.Entry, error) {
	if strings.HasPrefix(p, PartitionSchedule) && k == s.bad {
		return nil, context.DeadlineExceeded
	}
	return s.Memory.GetEntry(ctx, p, k)
}
func TestSixthReviewOneUnreadScheduleStarvesOthers(t *testing.T) {
	clock := &manualClock{now: time.Unix(1800000000, 0)}
	mem := &sixthUnreadSchedule{Memory: store.NewMemory(), bad: "mbx_aaaaaaaaaaaaaaaaaaaaaaaaaa"}
	e, err := New(Config{Entries: mem, Keys: keysFunc{}, Importer: noImporter{}, Grants: noGrants{}, Clock: clock})
	must(t, err)
	ids := []string{mem.bad, "mbx_bbbbbbbbbbbbbbbbbbbbbbbbbb"}
	due := clock.Now().Add(-2 * time.Hour)
	for _, id := range ids {
		_, err := e.putSchedule(context.Background(), id, &Schedule{V: 1, Kind: contracts.MailboxGmail, NextDue: due}, 0)
		must(t, err)
		must(t, e.putDue(context.Background(), id, due))
	}
	for range 3 {
		e.scanShort(context.Background(), &readBudget{left: ScheduleReadFor})
		e.scanDeep(context.Background(), &readBudget{left: ScheduleReadFor})
	}
	if ready, _ := e.Ready(); ready != 1 {
		t.Fatalf("healthy overdue mailbox behind unread schedule starved: ready=%d deep=%+v", ready, e.deep)
	}
}

func TestSixthReviewKeptPageRequestLinksUncounted(t *testing.T) {
	e := &Engine{clock: &manualClock{now: time.Unix(1800000000, 0)}, counts: map[string]int64{}}
	for i := range 2000 {
		link := fmt.Sprintf("https://graph.microsoft.com/v1.0/me/mailFolders/f/messages/delta?$skiptoken=%04d", i)
		link += strings.Repeat("x", providers.MaxLinkBytes-len(link))
		page := providers.Page{Units: []providers.Unit{{ID: "u", Changes: []providers.Change{{Occurrence: providers.Occurrence{Kind: contracts.MailboxOutlook, ID: "m"}}}}}}
		e.keepPage(fmt.Sprint(i), keptPage{link: link, page: page, at: e.now()})
	}
	// What the kept pages hold, counted apart from the engine's account:
	// each page and its map key, link and nonce.
	var actual int64
	for k, p := range e.keptPages {
		actual += pageBytes(p.page) + int64(len(k)+len(p.link)+len(p.unit))
	}
	if actual > KeptPageBytes {
		t.Fatalf("retained pages exceed 4 MiB: accounted=%d with wrapper strings=%d", e.keptPageBytes, actual)
	}
}

type sixthRotationSource struct {
	providers.Source
	calls int
}

func (s *sixthRotationSource) Live(context.Context, providers.LiveRequest) (providers.Page, error) {
	s.calls++
	return providers.Page{Done: true}, nil
}
func TestSixthReviewGraphRotationCountsRetiredFolder(t *testing.T) {
	st, _ := boxStep(t, contracts.MailboxOutlook)
	src := &sixthRotationSource{}
	st.src = src
	st.sync.Folders = []FolderState{{Folder: "retired", Cursor: true}, {Folder: "a", Cursor: true}, {Folder: "b", Cursor: true}}
	st.sync.NextFolder = 2
	st.ps.settled = map[string]bool{"retired": true, "a": true}
	st.folds = map[string]*foldEntry{"b": {c: &FolderCursor{V: 1, FolderID: "b", Delta: "https://graph.microsoft.com/v1.0/me/mailFolders/b/messages/delta?$deltatoken=1"}}}
	st.removeFolder("retired")
	_, _, err := st.graphRotation()
	must(t, err)
	if src.calls != 1 {
		t.Fatalf("unvisited current folder skipped: calls=%d folders=%v settled=%v", src.calls, st.sync.Folders, st.ps.settled)
	}
}
