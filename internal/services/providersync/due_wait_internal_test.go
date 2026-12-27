package providersync

import (
	"context"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/store"
)

// dueWaitStore answers each due index query after its latency and notes
// when the one schedule is first read.
type dueWaitStore struct {
	*store.Memory
	latency time.Duration
	mailbox string
	read    time.Time
}

func (s *dueWaitStore) ListEntries(ctx context.Context, p, prefix, after string, n int) ([]store.Entry, error) {
	if strings.HasPrefix(p, PartitionDue) {
		t := time.NewTimer(s.latency)
		defer t.Stop()
		select {
		case <-t.C:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return s.Memory.ListEntries(ctx, p, prefix, after, n)
}

func (s *dueWaitStore) GetEntry(ctx context.Context, p, k string) (*store.Entry, error) {
	if strings.HasPrefix(p, PartitionSchedule) && k == s.mailbox && s.read.IsZero() {
		s.read = time.Now()
	}
	return s.Memory.GetEntry(ctx, p, k)
}

// TestOverdueMailboxWaitAfterRestart states how long a mailbox overdue when
// an enclave starts waits for its schedule to be read, with the due index
// at 10 ms and at 100 ms a query, one hour and 72 hours overdue (the ninth
// review, X3). The deep pass reads the index oldest first, DeepScanFor a
// pass, and goes on at the next pass: at 100 ms a pass reads 150 minutes,
// so a mailbox an hour overdue waits for 28 passes, about 14 minutes. 72
// hours is as far back as the index keeps a due minute (DueLife); one
// overdue longer has none, and the repair, run at the first pass, writes
// it a due minute of now (repairOne).
func TestOverdueMailboxWaitAfterRestart(t *testing.T) {
	for _, c := range []struct {
		latency, overdue, within time.Duration
	}{
		{10 * time.Millisecond, time.Hour, 2 * time.Minute},
		{10 * time.Millisecond, DueLife - time.Minute, time.Minute},
		{100 * time.Millisecond, time.Hour, 15 * time.Minute},
		{100 * time.Millisecond, DueLife - time.Minute, time.Minute},
	} {
		synctest.Test(t, func(t *testing.T) {
			mem := &dueWaitStore{Memory: store.NewMemory(), latency: c.latency, mailbox: "mbx_abcdefghijklmnopqrstuvwxyz"}
			e, err := New(Config{Entries: mem, Keys: keysFunc{}, Importer: noImporter{}, Grants: noGrants{}})
			must(t, err)
			start := time.Now()
			due := start.Add(-c.overdue)
			_, err = e.putSchedule(context.Background(), mem.mailbox, &Schedule{V: 1, Kind: contracts.MailboxGmail, NextDue: due}, 0)
			must(t, err)
			must(t, e.putDue(context.Background(), mem.mailbox, due))
			mem.read = time.Time{}
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() { e.Run(ctx); close(done) }()
			time.Sleep(time.Hour)
			cancel()
			<-done
			if mem.read.IsZero() {
				t.Fatalf("%v a query, %v overdue: never read in an hour", c.latency, c.overdue)
			}
			wait := mem.read.Sub(start)
			t.Logf("%v a query, %v overdue: read after %v", c.latency, c.overdue, wait)
			if wait > c.within {
				t.Fatalf("%v a query, %v overdue: read after %v, stated %v", c.latency, c.overdue, wait, c.within)
			}
		})
	}
}
