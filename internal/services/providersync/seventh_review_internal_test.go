package providersync

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/store"
)

type seventhHeldSchedules struct {
	*store.Memory
	hold  bool
	calls int
}

func TestSeventhReviewPageNoncesRespectBound(t *testing.T) {
	e := &Engine{clock: &manualClock{now: time.Unix(1800000000, 0)}, counts: map[string]int64{}}
	for i := range 4200 {
		e.keepPage(fmt.Sprint(i), keptPage{page: providers.Page{Units: []providers.Unit{{ID: "u", Changes: []providers.Change{{Occurrence: providers.Occurrence{Kind: contracts.MailboxOutlook, ID: "m"}}}}}}, at: e.now()})
	}
	for k := range e.keptPages {
		e.notePageUnit(k, strings.Repeat("a", 32))
	}
	if e.keptPageBytes > KeptPageBytes {
		t.Fatalf("kept pages retain %d bytes above the %d-byte bound after nonces are attached (%d pages)", e.keptPageBytes, KeptPageBytes, len(e.keptPages))
	}
}

func (s *seventhHeldSchedules) GetEntry(ctx context.Context, p, k string) (*store.Entry, error) {
	if s.hold && strings.HasPrefix(p, PartitionSchedule) {
		s.calls++
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return s.Memory.GetEntry(ctx, p, k)
}

func TestSeventhReviewScheduleRetriesTakeWholePass(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mem := &seventhHeldSchedules{Memory: store.NewMemory()}
		e, err := New(Config{Entries: mem, Keys: keysFunc{}, Importer: noImporter{}, Grants: noGrants{}})
		must(t, err)
		due := time.Now().Add(-2 * time.Hour)
		for i := range 24 {
			id := "mbx_" + strings.Repeat(string(rune('a'+i)), 26)
			_, err = e.putSchedule(context.Background(), id, &Schedule{V: 1, Kind: contracts.MailboxGmail, NextDue: due}, 0)
			must(t, err)
			must(t, e.putDue(context.Background(), id, due))
			ent, err := mem.GetEntry(context.Background(), DuePartition(due), id)
			must(t, err)
			keepIn(e, &e.scheduleRetry, id, *ent)
		}
		mem.hold = true
		for range 2 {
			began := time.Now()
			e.Pass(context.Background(), false)
			elapsed := time.Since(began)
			if elapsed >= PollEvery {
				t.Errorf("24 unread schedules held a short pass for %s before any healthy mailbox could dispatch; calls=%d", elapsed, mem.calls)
			}
		}
	})
}
