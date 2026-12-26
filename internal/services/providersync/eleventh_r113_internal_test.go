package providersync

import (
	"context"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/store"
)

func TestEleventhDeep500msRecoveryWithinHour(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mem := &dueWaitStore{Memory: store.NewMemory(), latency: 500 * time.Millisecond, mailbox: "mbx_abcdefghijklmnopqrstuvwxyz"}
		// Composed as the image is: the repair walks ADR 0026's index of
		// mailboxes (R11.3: it weighs every overdue schedule at start).
		index := func(_ context.Context, after string, _ int) ([]string, error) {
			if after != "" {
				return nil, nil
			}
			return []string{mem.mailbox}, nil
		}
		e, err := New(Config{Entries: mem, Keys: keysFunc{}, Importer: activeImporter{}, Grants: errGrants{}, Index: index})
		must(t, err)
		began := time.Now()
		due := began.Add(-2 * time.Hour)
		_, err = e.putSchedule(context.Background(), mem.mailbox, &Schedule{V: 1, Kind: contracts.MailboxGmail, NextDue: due, Lease: &Lease{Holder: "dead", Until: began.Add(5 * time.Minute)}}, 0)
		must(t, err)
		must(t, e.putDue(context.Background(), mem.mailbox, due))
		mem.read = time.Time{}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { e.Run(ctx); close(done) }()
		time.Sleep(100 * time.Minute)
		cancel()
		<-done
		if mem.read.IsZero() {
			t.Fatal("still unread after 100 minutes at 500ms a due query")
		}
		t.Logf("first read after %v", mem.read.Sub(began))
		if mem.read.Sub(began) > time.Hour {
			t.Fatalf("mailbox was unpolled for %v after the other enclave died, with index calls inside the 500ms row", mem.read.Sub(began))
		}
	})
}

// activeImporter opens every mailbox as an active Gmail one (the repair
// weighs only those); errGrants has no grant to give.
type activeImporter struct{ noImporter }

func (activeImporter) OpenProvider(context.Context, string) (mailboxes.ProviderBox, error) {
	return mailboxes.ProviderBox{Kind: contracts.MailboxGmail}, nil
}

type errGrants struct{ noGrants }

func (errGrants) Grant(context.Context, mailboxes.ProviderBox) (*mailboxes.Grant, error) {
	return nil, mailboxes.ErrNoGrant
}

// hiddenDue answers no due entry to any scan of the index (an entry there
// that no pass reads), at latency a read.
type hiddenDue struct {
	*dueWaitStore
	hide bool
}

func (s *hiddenDue) ListEntries(ctx context.Context, p, prefix, after string, n int) ([]store.Entry, error) {
	ents, err := s.dueWaitStore.ListEntries(ctx, p, prefix, after, n)
	if s.hide && strings.HasPrefix(p, PartitionDue) {
		return nil, err
	}
	return ents, err
}

// r113Polled starts an enclave over a mailbox two hours overdue whose
// lease a dead enclave holds five more minutes, and answers when its first
// poll began (the "overdue" count, before the lease is taken).
func r113Polled(t *testing.T, latency time.Duration, due, hide bool) time.Duration {
	var polled time.Duration
	synctest.Test(t, func(t *testing.T) {
		const id = "mbx_abcdefghijklmnopqrstuvwxyz"
		mem := &hiddenDue{dueWaitStore: &dueWaitStore{Memory: store.NewMemory(), latency: latency, mailbox: id}, hide: hide}
		index := func(_ context.Context, after string, _ int) ([]string, error) {
			if after != "" {
				return nil, nil
			}
			return []string{id}, nil
		}
		e, err := New(Config{Entries: mem, Keys: keysFunc{}, Importer: activeImporter{}, Grants: errGrants{}, Index: index})
		must(t, err)
		began := time.Now()
		at := began.Add(-2 * time.Hour)
		_, err = e.putSchedule(context.Background(), id, &Schedule{V: 1, Kind: contracts.MailboxGmail, NextDue: at, Lease: &Lease{Holder: "dead", Until: began.Add(5 * time.Minute)}}, 0)
		must(t, err)
		if due {
			must(t, e.putDue(context.Background(), id, at))
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { e.Run(ctx); close(done) }()
		for time.Since(began) < 2*time.Hour && e.Counts()["overdue"] == 0 {
			time.Sleep(time.Second)
		}
		polled = time.Since(began)
		cancel()
		<-done
	})
	return polled
}

// TestR113ADeadEnclavesMailboxWaitsItsLeaseAndAPass (the eleventh review,
// R11.3): the repair, at start, weighs each overdue schedule; one whose
// lease a dead enclave holds is taken by the first pass after that lease
// (and ClockSkew) ends. Its bound: the lease left, ClockSkew, a pass's
// interval, and a pass's own index reads (the minute of now and ScanBack's
// minutes, the deep pass's DeepScanFor), whatever the index's latency; a due
// entry missing, or there and never returned by a scan, the same.
func TestR113ADeadEnclavesMailboxWaitsItsLeaseAndAPass(t *testing.T) {
	for _, c := range []struct {
		name      string
		latency   time.Duration
		due, hide bool
	}{
		{"10ms", 10 * time.Millisecond, true, false},
		{"100ms", 100 * time.Millisecond, true, false},
		{"500ms", 500 * time.Millisecond, true, false},
		{"500ms-due-missing", 500 * time.Millisecond, false, false},
		{"500ms-due-never-scanned", 500 * time.Millisecond, true, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			// The test looks once a second.
			bound := 5*time.Minute + clockSkew + passEvery + time.Duration(ScanBack/time.Minute+2)*c.latency + DeepScanFor + time.Second
			got := r113Polled(t, c.latency, c.due, c.hide)
			t.Logf("polled after %v (bound %v)", got, bound)
			if got > bound {
				t.Errorf("a dead enclave's mailbox at %v an index read was first polled after %v, past %v", c.latency, got, bound)
			}
		})
	}
}
