package providersync

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/inbox"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/store"
)

// twelfthRepairStore charges GetEntry and ListEntries, not OpenProvider or Grant.
// This understates the cost of the composed repair.
type twelfthRepairStore struct {
	*store.Memory
	mu        sync.Mutex
	on        bool
	firstPoll time.Time
}

func TestTwelfthOwedPreReadKeepsEveryUnfinishedState(t *testing.T) {
	for _, state := range []mailboxes.ClaimState{mailboxes.ClaimStored, mailboxes.ClaimGone, mailboxes.ClaimExcluded, mailboxes.ClaimImporting, mailboxes.ClaimChecking, mailboxes.ClaimDeleting} {
		t.Run(string(state), func(t *testing.T) {
			st, _ := boxStep(t, contracts.MailboxGmail)
			o := providers.Occurrence{Kind: contracts.MailboxGmail, ID: "owed"}
			claim := &mailboxes.ProviderClaim{Occurrence: o, State: state, Origin: mailboxes.OriginLive}
			st.e.cfg.Importer = &stubImporter{
				read:  func() (*mailboxes.ProviderClaim, error) { return claim, nil },
				claim: []func() (*mailboxes.ProviderClaim, error){func() (*mailboxes.ProviderClaim, error) { return nil, inbox.ErrClaimed }},
			}
			st.e.oweFinish(st.id(), o)
			must(t, st.finishOwed())
			done := state == mailboxes.ClaimStored || state == mailboxes.ClaimGone || state == mailboxes.ClaimExcluded
			if got := len(st.e.owedFinishes(st.id())); (got == 0) != done {
				t.Fatalf("state %s: debts %d, terminal=%v", state, got, done)
			}
			if !done && st.e.owedFinish[st.id()][o].tries != 1 {
				t.Fatal("waiting attempt not counted")
			}
		})
	}
	t.Run("failed read", func(t *testing.T) {
		st, _ := boxStep(t, contracts.MailboxGmail)
		o := providers.Occurrence{Kind: contracts.MailboxGmail, ID: "owed"}
		failed := errors.New("claim read failed")
		st.e.cfg.Importer = &stubImporter{read: func() (*mailboxes.ProviderClaim, error) { return nil, failed }}
		st.e.oweFinish(st.id(), o)
		if err := st.finishOwed(); !errors.Is(err, failed) {
			t.Fatalf("failed read: %v", err)
		}
		if len(st.e.owedFinishes(st.id())) != 1 {
			t.Fatal("failed pre-read dropped an unowned debt")
		}
		if st.e.owedFinish[st.id()][o].tries != 0 {
			t.Fatal("pre-read failure unexpectedly used the waiting-attempt budget")
		}
	})
}

func (s *twelfthRepairStore) GetEntry(ctx context.Context, p, k string) (*store.Entry, error) {
	if s.on {
		timer := time.NewTimer(500 * time.Millisecond)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return s.Memory.GetEntry(ctx, p, k)
}

func (s *twelfthRepairStore) ListEntries(ctx context.Context, p, prefix, after string, n int) ([]store.Entry, error) {
	if s.on {
		timer := time.NewTimer(500 * time.Millisecond)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return s.Memory.ListEntries(ctx, p, prefix, after, n)
}

func (s *twelfthRepairStore) PutEntry(ctx context.Context, ent *store.Entry) error {
	s.mu.Lock()
	if s.on && strings.HasPrefix(ent.Partition, PartitionSchedule) && s.firstPoll.IsZero() {
		s.firstPoll = time.Now()
	}
	s.mu.Unlock()
	return s.Memory.PutEntry(ctx, ent)
}

func TestTwelfthStartupRepairDispatchesBeforeItsWholeWalkEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mem := &twelfthRepairStore{Memory: store.NewMemory()}
		ids := make([]string, 2000)
		for i := range ids {
			// Valid, unique, lexical IDs for the index's pagination.
			ids[i] = fmt.Sprintf("mbx_%s%c%c%c", strings.Repeat("a", 23), 'a'+rune(i/676), 'a'+rune(i/26%26), 'a'+rune(i%26))
		}
		// The production index pages in key order.
		index := func(_ context.Context, after string, limit int) ([]string, error) {
			var out []string
			for _, id := range ids {
				if id > after {
					out = append(out, id)
				}
				if len(out) == limit {
					break
				}
			}
			return out, nil
		}
		e, err := New(Config{Entries: mem, Keys: keysFunc{}, Importer: activeImporter{}, Grants: errGrants{}, Index: index})
		must(t, err)
		began := time.Now()
		for _, id := range ids {
			_, err := e.putSchedule(context.Background(), id, &Schedule{V: 1, Kind: contracts.MailboxGmail, NextDue: began.Add(-2 * time.Hour)}, 0)
			must(t, err)
			must(t, e.putDue(context.Background(), id, began.Add(-2*time.Hour)))
		}
		mem.on = true
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { e.Run(ctx); close(done) }()
		time.Sleep(40 * time.Minute)
		cancel()
		<-done
		if mem.firstPoll.IsZero() {
			t.Fatal("no poll began within forty minutes")
		}
		wait := mem.firstPoll.Sub(began)
		t.Logf("first poll lease written after %v for %d mailboxes", wait, len(ids))
		// Repair found a due mailbox in its first second; no provider call
		// is needed to dispatch it. Give it a full ordinary poll interval.
		if wait > PollEvery+PollJitter {
			t.Fatalf("ready overdue mailbox waited %v for the serial repair; bound %v", wait, PollEvery+PollJitter)
		}
	})
}
