package providersync

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
)

type fifthReviewLiveSource struct {
	providers.Source
	calls int
}

func (s *fifthReviewLiveSource) Live(
	context.Context, providers.LiveRequest,
) (providers.Page, error) {
	s.calls++
	return providers.Page{Done: true}, nil
}

func TestFifthReviewFailedTallyReadStarvesProvider(t *testing.T) {
	st, _ := boxStep(t, contracts.MailboxGmail)
	clock := st.e.clock.(*manualClock)
	st.e.cfg.Importer = &stubImporter{
		list: func() ([]mailboxes.ProviderClaim, error) {
			return nil, clock.Sleep(st.ctx, time.Minute)
		},
	}
	src := &fifthReviewLiveSource{}
	st.src = src
	st.sync.GmailHistory = 1
	st.sync.Tally = &Tally{StartedAt: clock.Now()}
	must(t, st.writeSync())
	for i := 0; i < 2; i++ {
		ctx, cancel := withDeadline(
			context.Background(), clock, clock.Now().Add(time.Minute),
		)
		st.ctx = ctx
		_, err := st.run()
		cancel()
		if err != nil && !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
	}
	if src.calls == 0 {
		t.Fatalf("two steps spent their deadlines in tally; provider Live never called; swallowed errors=%d",
			st.e.Counts()["tally_failed"])
	}
}

func TestFifthReviewKeptPageLinksAreUncounted(t *testing.T) {
	clock := &manualClock{now: time.Unix(1800000000, 0)}
	e := &Engine{clock: clock, counts: map[string]int64{}}
	for i := 0; i < 5000; i++ {
		id := fmt.Sprintf("m%08d", i)
		link := "https://graph.microsoft.com/v1.0/me/mailFolders/F/messages/delta?$deltatoken=" + fmt.Sprintf("%08d", i) + strings.Repeat("x", 2800)
		p := providers.Page{Done: true, Head: providers.Position{Link: link}, Units: []providers.Unit{{Changes: []providers.Change{{Occurrence: providers.Occurrence{Kind: contracts.MailboxOutlook, ID: id}}}}}}
		e.keepPage(id, keptPage{page: p, at: clock.Now()})
	}
	links := 0
	for _, p := range e.keptPages {
		links += len(p.page.Head.Link) + len(p.page.Next.Link)
	}
	if int64(links) > KeptPageBytes {
		t.Fatalf("link strings alone retain %d bytes; cache accounts for %d under its %d-byte limit", links, e.keptPageBytes, KeptPageBytes)
	}
}
