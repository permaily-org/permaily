package providersync

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/store"
)

type ninthSlowDueQueries struct {
	*store.Memory
	slow    bool
	healthy string
	reads   int
}

func (s *ninthSlowDueQueries) ListEntries(ctx context.Context, p, prefix, after string, n int) ([]store.Entry, error) {
	if s.slow && strings.HasPrefix(p, PartitionDue) {
		timer := time.NewTimer(100 * time.Millisecond)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return s.Memory.ListEntries(ctx, p, prefix, after, n)
}
func (s *ninthSlowDueQueries) GetEntry(ctx context.Context, p, k string) (*store.Entry, error) {
	if s.slow && strings.HasPrefix(p, PartitionSchedule) && k == s.healthy {
		s.reads++
	}
	return s.Memory.GetEntry(ctx, p, k)
}
func TestNinthDeepPassBudgetDelaysOverdueMailbox(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mem := &ninthSlowDueQueries{Memory: store.NewMemory(), healthy: "mbx_abcdefghijklmnopqrstuvwxyz"}
		e, err := New(Config{Entries: mem, Keys: keysFunc{}, Importer: noImporter{}, Grants: noGrants{}})
		must(t, err)
		due := time.Now().Add(-2 * time.Hour)
		_, err = e.putSchedule(context.Background(), mem.healthy, &Schedule{V: 1, Kind: contracts.MailboxGmail, NextDue: due}, 0)
		must(t, err)
		must(t, e.putDue(context.Background(), mem.healthy, due))
		mem.slow = true
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { e.Run(ctx); close(done) }()
		time.Sleep(3 * time.Hour)
		cancel()
		<-done
		if mem.reads == 0 {
			t.Fatalf("healthy schedule two hours overdue was never read in three hours at 100ms a due query; deep=%+v counts=%v", e.deep, e.Counts())
		}
	})
}

func TestNinthMaxFoldFieldsAndTextCap(t *testing.T) {
	link := "https://graph.microsoft.com/v1.0/me/" + strings.Repeat("\"", providers.MaxLinkBytes-len("https://graph.microsoft.com/v1.0/me/"))
	at := time.Date(9999, 12, 31, 23, 59, 59, 999999999, time.UTC)
	c := &FolderCursor{V: 1, FolderID: strings.Repeat("\"", providers.MaxIDBytes), Role: roleGone, Delta: link, Backfill: link, Round: true, Unit: &UnitStart{ID: strings.Repeat("a", 64), Digest: strings.Repeat("b", 64), Nonce: strings.Repeat("c", 32), StartedAt: at, After: link, AfterDone: true}, GoneIn: strings.Repeat("d", 32), RoundOwed: true, PassedOver: at, ResetIn: strings.Repeat("e", 32), OwedAt: at}
	plain, err := MarshalFold(c)
	must(t, err)
	t.Logf("max graph fold %d bytes, codec bound %d, 200 texts %d", len(plain), MaxFoldBytes, 200*len(plain))
	ps := &pollState{}
	for i := range providers.MaxFolders {
		ps.keepFold(fmt.Sprint(i), foldText{plain: make([]byte, MaxFoldBytes), version: 1})
	}
	if ps.foldBytes > FoldTextBytes {
		t.Fatal("fold cap exceeded")
	}
	ps.forgetFold("0")
	if ps.foldBytes < 0 {
		t.Fatal("negative fold bytes")
	}
	if _, err := UnmarshalFold(make([]byte, MaxFoldBytes+1)); err == nil {
		t.Fatal("oversized future/old fold accepted")
	}
}

type ninthConcurrentImportSource struct{ providers.Source }

func (ninthConcurrentImportSource) Raw(_ context.Context, _ providers.Occurrence, b []byte) (providers.Fetched, error) {
	return providers.Fetched{Body: append(b[:0], []byte("Subject: a\r\n\r\na\r\n")...), Class: providers.ClassIncluded}, nil
}
func (ninthConcurrentImportSource) Evidence(_ context.Context, _ providers.Scope, os []providers.Occurrence) ([]providers.Evidence, error) {
	return []providers.Evidence{{Occurrence: os[0], Fact: providers.FactPresent, Parent: "inbox"}}, nil
}

type ninthConcurrentImporter struct{ mailboxes.Importer }

func (ninthConcurrentImporter) Import(_ context.Context, _ mailboxes.ProviderBox, c *mailboxes.ProviderClaim, m mailboxes.ImportMessage) error {
	c.State = mailboxes.ClaimStored
	c.Size = int64(len(m.Raw))
	return nil
}
func TestNinthConcurrentGraphImportsRaceOnLast401(t *testing.T) {
	st, _ := boxStep(t, contracts.MailboxOutlook)
	st.e.cfg.Importer = ninthConcurrentImporter{}
	st.e.pool = NewPool(st.e.clock)
	st.e.budgets = newBudgets(st.e.clock, st.e.now())
	st.budget = &stepBudget{e: st.e, kind: st.kind, id: st.id()}
	st.list = &providers.FolderList{Complete: true, Folders: []providers.Folder{{ID: "inbox", Class: providers.ClassIncluded}}}
	turns := newTurns(true, true)
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for side := range 2 {
		wg.Add(1)
		go func(side int) {
			defer wg.Done()
			defer turns.leave(side)
			o := providers.Occurrence{Kind: st.kind, ID: fmt.Sprint(side)}
			w := &work{o: o, op: opImport, opened: true, adm: admitInfo{listed: side == sidePass, live: side == sideLive}, src: &turnSource{Source: ninthConcurrentImportSource{}, t: turns, side: side}, c: &mailboxes.ProviderClaim{Occurrence: o, Key: "seen#p00." + fmt.Sprint(side), Message: strings.Repeat(fmt.Sprint(side), 32), ExpiresAt: st.e.now().Add(time.Hour), State: mailboxes.ClaimImporting, Acquired: mailboxes.AcquiredStale, Origin: mailboxes.OriginLive}}
			errs[side] = st.finish(w)
		}(side)
	}
	wg.Wait()
	for _, err := range errs {
		must(t, err)
	}
}
