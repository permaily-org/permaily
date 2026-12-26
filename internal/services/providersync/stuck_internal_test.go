package providersync

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/store"
)

// TestADeepPassThatEndedBeginsAgainAtTheOldest (6f, family S; the
// simulation's Gmail 63644 and the lives whose first bad commit is X3's
// f7b238c): a deep pass that reached the newest minute left its position
// there, and the next deep pass, an hour later, went on from it, since
// that minute was no longer after now: every due minute older than the
// first pass's end was never read again. A mailbox whose only due entry
// was such a minute, passed over while another enclave's lease held it
// (a poll that enclave never ended: it crashed), was never polled again.
func TestADeepPassThatEndedBeginsAgainAtTheOldest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mem := store.NewMemory()
		e, err := New(Config{Entries: mem, Keys: keysFunc{}, Importer: noImporter{}, Grants: noGrants{}})
		must(t, err)
		ctx := context.Background()
		const id = "mbx_abcdefghijklmnopqrstuvwxyz"
		due := time.Now().Add(-30 * time.Minute)
		// The other enclave's poll began and its enclave stopped: its
		// lease runs a few minutes more.
		_, err = e.putSchedule(ctx, id, &Schedule{V: 1, Kind: contracts.MailboxGmail, NextDue: due, Lease: &Lease{Holder: "other", Until: time.Now().Add(5 * time.Minute)}}, 0)
		must(t, err)
		must(t, e.putDue(ctx, id, due))
		if done, read := e.scanDeep(ctx, &readBudget{left: ScheduleReadFor}); !done || !read {
			t.Fatalf("setup: the first deep pass did not end: done %v read %v", done, read)
		}
		if e.ready.held[id] {
			t.Fatal("setup: admitted under another's lease")
		}
		time.Sleep(DeepEvery)
		e.scanDeep(ctx, &readBudget{left: ScheduleReadFor})
		if !e.ready.held[id] {
			t.Fatalf("a mailbox due %v ago, its lease run out, is not taken by the next deep pass: its position %v is past its due minute %v", time.Since(due).Round(time.Minute), e.deep.minute.UTC().Format("15:04"), due.UTC().Truncate(time.Minute).Format("15:04"))
		}
	})
}
