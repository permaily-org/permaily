package providersync

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/store"
)

func TestEighthReviewCurrentUnreadSchedulesDelayDispatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mem := &eighthHeldSchedules{Memory: store.NewMemory(), healthy: "mbx_" + strings.Repeat("z", 26)}
		e, err := New(Config{Entries: mem, Keys: keysFunc{}, Importer: noImporter{}, Grants: noGrants{}})
		must(t, err)
		due := time.Now()
		for i := range 24 {
			id := "mbx_" + strings.Repeat(string(rune('a'+i)), 26)
			_, err = e.putSchedule(context.Background(), id, &Schedule{V: 1, Kind: contracts.MailboxGmail, NextDue: due}, 0)
			must(t, err)
			must(t, e.putDue(context.Background(), id, due))
			ent, err := mem.GetEntry(context.Background(), DuePartition(due), id)
			must(t, err)
			keepIn(e, &e.scheduleRetry, id, *ent)
		}
		_, err = e.putSchedule(context.Background(), mem.healthy, &Schedule{V: 1, Kind: contracts.MailboxGmail, NextDue: due}, 0)
		must(t, err)
		if !e.ready.admit(queued{mailbox: mem.healthy, account: "healthy", kind: contracts.MailboxGmail}) {
			t.Fatal("setup: healthy queue")
		}
		beganDispatch := time.Now()
		mem.hold = true
		for range 2 {
			began := time.Now()
			e.Pass(context.Background(), false)
			elapsed := time.Since(began)
			if elapsed >= PollEvery {
				t.Errorf("24 unread schedules held a short pass for %s before any healthy mailbox could dispatch; calls=%d", elapsed, mem.calls)
			}
		}
		e.Wait()
		if mem.dispatched.IsZero() {
			t.Fatal("healthy poll never dispatched")
		}
		if delay := mem.dispatched.Sub(beganDispatch); delay >= PollEvery {
			t.Errorf("already-ready healthy poll started after %s", delay)
		}
	})
}

func TestEighthReviewGraphRoundContinuationFitsCodec(t *testing.T) {
	link := "https://graph.microsoft.com/v1.0/me/mailFolders/f/messages/delta?$skiptoken="
	link += strings.Repeat("a", providers.MaxLinkBytes-len(link))
	f := &FolderCursor{V: 1, FolderID: "f", Delta: link, Backfill: link, Round: true,
		Unit: &UnitStart{ID: strings.Repeat("a", 64), Digest: strings.Repeat("b", 64), Nonce: strings.Repeat("c", 32), StartedAt: time.Now(), After: link}}
	must(t, f.Check())
	if _, err := MarshalFold(f); err != nil {
		t.Fatalf("a round's three individually valid links cannot be checkpointed: %v", err)
	}
}

type eighthHeldSchedules struct {
	*store.Memory
	hold       bool
	calls      int
	healthy    string
	dispatched time.Time
}

func (s *eighthHeldSchedules) GetEntry(ctx context.Context, p, k string) (*store.Entry, error) {
	if s.hold && strings.HasPrefix(p, PartitionSchedule) {
		if k == s.healthy {
			if s.dispatched.IsZero() {
				s.dispatched = time.Now()
			}
		} else {
			s.calls++
			<-ctx.Done()
			return nil, ctx.Err()
		}
	}
	return s.Memory.GetEntry(ctx, p, k)
}

func TestEighthReviewSinglePageNonceRespectsBound(t *testing.T) {
	e := &Engine{clock: &manualClock{now: time.Unix(1800000000, 0)}, counts: map[string]int64{}}
	p := providers.Page{Done: true, Head: providers.Position{HistoryID: 10001}, Units: []providers.Unit{{ID: "10001"}}}
	for i := range 128 {
		ch := providers.Change{Kind: providers.ChangeAdded, Occurrence: providers.Occurrence{Kind: contracts.MailboxGmail, ID: fmt.Sprintf("a%015x", i)}, Class: providers.ClassIncluded, Size: providers.UnknownSize}
		for j := range 125 {
			prefix := fmt.Sprintf("Label_%03d", j)
			ch.Labels = append(ch.Labels, prefix+strings.Repeat("a", 256-len(prefix)))
		}
		p.Units[0].Changes = append(p.Units[0].Changes, ch)
	}
	key := "one"
	left := int(KeptPageBytes - pageBytes(p) - int64(len(key)))
	for i := 0; left > 0; i++ {
		n := min(left, 256)
		p.Units[0].Changes[i].Labels = append(p.Units[0].Changes[i].Labels, strings.Repeat("b", n))
		left -= n
	}
	// This is a valid-size Gmail history response: 128 messages, each with
	// 125 or 126 labels within their bounds; shared labels are interned by
	// Gmail's decoder, so its decoded cost is smaller than this estimate.
	msgs := make([]any, 0, 128)
	for _, ch := range p.Units[0].Changes {
		msgs = append(msgs, map[string]any{"message": map[string]any{"id": ch.Occurrence.ID, "labelIds": ch.Labels}})
	}
	wire, err := json.Marshal(map[string]any{"historyId": "10001", "history": []any{map[string]any{"id": "10001", "messagesAdded": msgs}}})
	must(t, err)
	if len(wire) > providers.MaxPageBytes {
		t.Fatalf("setup: wire=%d", len(wire))
	}
	e.keepPage(key, keptPage{page: p, at: e.now()})
	if len(e.keptPages) != 1 || e.keptPageBytes != KeptPageBytes {
		t.Fatalf("setup: bytes=%d", e.keptPageBytes)
	}
	e.notePageUnit(key, strings.Repeat("c", 32))
	if e.keptPageBytes > KeptPageBytes {
		t.Fatalf("one valid page with nonce: %d bytes, bound %d; wire bytes %d", e.keptPageBytes, KeptPageBytes, len(wire))
	}
}
