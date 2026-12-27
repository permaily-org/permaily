package providersync

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/store"
)

// This store supplies healthy 10ms calls and records deep-index reads.
type thirteenthStore struct {
	*store.Memory
	latency   time.Duration
	deepReads int
}

func (s *thirteenthStore) wait(ctx context.Context) error {
	select {
	case <-time.After(s.latency):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (s *thirteenthStore) GetEntry(ctx context.Context, p, k string) (*store.Entry, error) {
	if err := s.wait(ctx); err != nil {
		return nil, err
	}
	return s.Memory.GetEntry(ctx, p, k)
}
func (s *thirteenthStore) ListEntries(ctx context.Context, p, prefix, after string, n int) ([]store.Entry, error) {
	if err := s.wait(ctx); err != nil {
		return nil, err
	}
	if strings.HasPrefix(p, PartitionDue) && p < DuePartition(time.Now().Add(-ScanBack-time.Minute)) {
		s.deepReads++
	}
	return s.Memory.ListEntries(ctx, p, prefix, after, n)
}
func TestThirteenthRepairContinuesPendingDeepScan(t *testing.T) {
	for _, latency := range []time.Duration{10 * time.Millisecond, 100 * time.Millisecond, 500 * time.Millisecond} {
		t.Run(latency.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				mem := &thirteenthStore{Memory: store.NewMemory(), latency: latency}
				ids := make([]string, 4000)
				for i := range ids {
					ids[i] = fmt.Sprintf("mbx_%s%c%c%c", strings.Repeat("a", 23), 'a'+rune(i/676), 'a'+rune(i/26%26), 'a'+rune(i%26))
				}
				e, err := New(Config{Entries: mem, Keys: keysFunc{}, Importer: activeImporter{}, Grants: errGrants{}, Index: func(_ context.Context, after string, n int) ([]string, error) {
					var out []string
					for _, id := range ids {
						if id > after {
							out = append(out, id)
						}
						if len(out) == n {
							break
						}
					}
					return out, nil
				}})
				must(t, err)
				for _, id := range ids {
					_, err := e.putSchedule(context.Background(), id, &Schedule{V: 1, Kind: contracts.MailboxGmail, NextDue: time.Now().Add(24 * time.Hour)}, 0)
					must(t, err)
				}
				e.Pass(context.Background(), true)
				if !e.deep.started {
					t.Fatal("setup: deep scan already finished")
				}
				before, reads := e.deep, mem.deepReads
				began := time.Now()
				e.Repair(context.Background())
				elapsed := time.Since(began)
				t.Logf("repair elapsed %v; deep reads %d -> %d; deep cursor %v -> %v", elapsed, reads, mem.deepReads, before.minute, e.deep.minute)
				if elapsed < passEvery {
					t.Fatal("setup: repair shorter than a pass")
				}
				if e.deep == before {
					t.Fatal("pending deep scan made no progress during repair despite ordinary passes")
				}
			})
		})
	}
}
