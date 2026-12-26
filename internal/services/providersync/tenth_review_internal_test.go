package providersync

import (
	"context"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/permaily-org/permaily/internal/store"
)

type tenthHeldIndex struct{ *store.Memory }

func (s *tenthHeldIndex) ListEntries(ctx context.Context, p, prefix, after string, n int) ([]store.Entry, error) {
	if strings.HasPrefix(p, PartitionDue) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return s.Memory.ListEntries(ctx, p, prefix, after, n)
}

func TestTenthDeepIndexReadHasItsOwnDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mem := &tenthHeldIndex{store.NewMemory()}
		e, err := New(Config{Entries: mem, Keys: keysFunc{}, Importer: noImporter{}, Grants: noGrants{}})
		must(t, err)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { e.scanDeep(ctx, &readBudget{left: ScheduleReadFor}); close(done) }()
		time.Sleep(2 * DeepScanFor)
		bounded := false
		select {
		case <-done:
			bounded = true
		default:
		}
		cancel()
		<-done
		if !bounded {
			t.Fatal("a held due-index query outlived twice DeepScanFor; only shutdown cancelled it")
		}
	})
}
