package providersync

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/providers"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
)

// R4: a walk whose pages are slow stops after its share of the step, its
// end write keeps the position it reached, and the step has its time left
// for provider work. (The review's reproduction asserted the failure; the
// ruling makes it this.)
func TestFourthReviewSlowTallyNeverCheckpoints(t *testing.T) {
	st, _ := boxStep(t, contracts.MailboxIMAP)
	clock := st.e.clock.(*manualClock)
	n := 0
	st.e.cfg.Importer = &stubImporter{
		list: func() ([]mailboxes.ProviderClaim, error) {
			if err := clock.Sleep(st.ctx, 6*time.Second); err != nil {
				return nil, err
			}
			page := make([]mailboxes.ProviderClaim, 100)
			for i := range page {
				page[i].Key = fmt.Sprintf("seen#p%08d", n*100+i)
			}
			n++
			return page, nil
		},
	}
	st.sync.Tally = &Tally{StartedAt: clock.Now()}
	must(t, st.writeSync())
	ctx, cancel := withDeadline(context.Background(), clock, clock.Now().Add(time.Minute))
	t.Cleanup(cancel)
	st.ctx = ctx
	found, err := st.readSync()
	must(t, err)
	if !found {
		t.Fatal("lost sync")
	}
	if err := st.walkTally(); err != nil {
		t.Fatalf("the walk failed its step: %v", err)
	}
	if left := st.ctx.left(); left < time.Minute-TallyShare-6*time.Second {
		t.Fatalf("the walk left %v of the step", left)
	}
	must(t, st.end())
	found, err = st.readSync()
	must(t, err)
	if !found || st.sync.Tally == nil || st.sync.Tally.After == "" {
		t.Fatalf("no position kept after %d pages: %+v", n, st.sync.Tally)
	}
}

// R5: a claim another enclave changed behind the walk's cursor makes the
// walk's total off by one (no total is exact across enclaves); the next
// walk within ResultFor of the import's end replaces the import's result,
// and after ResultFor it is frozen. (The review's reproduction asked for
// exactness from one walk; the ruling makes it this.)
func TestFourthReviewTallyFreezesConcurrentStaleContribution(t *testing.T) {
	n := 0
	page := make([]mailboxes.ProviderClaim, 100)
	for i := range page {
		page[i] = mailboxes.ProviderClaim{
			Key: fmt.Sprintf("seen#p%03d", i), State: mailboxes.ClaimExcluded,
			ExcludedWhy: mailboxes.ExcludedTooLarge,
		}
	}
	walk := func() ([]mailboxes.ProviderClaim, error) {
		n++
		if n%2 == 1 {
			return slices.Clone(page), nil
		}
		// Another enclave took this exclusion over behind the walk's
		// cursor and died before writing sync: it contributes nothing now.
		page[0].State, page[0].ExcludedWhy = mailboxes.ClaimImporting, ""
		return nil, nil
	}
	st := stepOf(t, &stubImporter{list: walk})
	st.sync = &SyncState{Phase: PhaseSyncing}
	must(t, st.walkTally())
	if r := st.sync.Import.Result; r == nil || r.TooLarge != 100 {
		t.Fatalf("the first walk's result: %+v", r)
	}
	st.sync.Tally = &Tally{StartedAt: st.e.now()}
	must(t, st.walkTally())
	if r := st.sync.Import.Result; r.TooLarge != 99 || st.sync.TooLarge != 99 {
		t.Fatalf("a walk within ResultFor did not replace the result: %+v", r)
	}
	// After ResultFor, frozen.
	clock := st.e.clock.(*manualClock)
	clock.now = clock.now.Add(ResultFor)
	ctx, cancel := withDeadline(context.Background(), clock, clock.Now().Add(time.Minute))
	t.Cleanup(cancel)
	st.ctx = ctx
	page[0].State, page[0].ExcludedWhy = mailboxes.ClaimExcluded, mailboxes.ExcludedTooLarge
	st.sync.Tally = &Tally{StartedAt: st.e.now()}
	must(t, st.walkTally())
	if r := st.sync.Import.Result; r.TooLarge != 99 || st.sync.TooLarge != 100 {
		t.Fatalf("after ResultFor: result %+v, estimate %d", r, st.sync.TooLarge)
	}
}

func TestFourthReviewNoPeriodicTallyBeforeFirstCompletedWalk(t *testing.T) {
	reads := 0
	st := stepOf(t, &stubImporter{list: func() ([]mailboxes.ProviderClaim, error) {
		reads++
		return nil, nil
	}})
	st.sync = &SyncState{Phase: PhaseImporting, Import: ImportCounts{StartedAt: st.e.now().Add(-8 * time.Hour)}}
	if err := st.walkTally(); err != nil {
		t.Fatal(err)
	}
	if reads == 0 {
		t.Fatal("eight-hour import still has no first walk; lost counts cannot be repaired within four hours")
	}
}

// R9: kept pages stay within KeptPageBytes, counted in MemoryBytes; one
// expired or used up is dropped and its bytes given back.
func TestKeptPagesAreBoundedAndDropped(t *testing.T) {
	if MemoryBytes() != PoolBytes()+WalkBytes+KeptPageBytes || MemoryBytes() > ProviderBytes {
		t.Fatalf("MemoryBytes %d", MemoryBytes())
	}
	clock := &manualClock{now: time.Unix(1_800_000_000, 0)}
	e := &Engine{clock: clock, counts: map[string]int64{}}
	page := func(n int) providers.Page {
		u := providers.Unit{ID: "u"}
		for i := range n {
			u.Changes = append(u.Changes, providers.Change{Occurrence: providers.Occurrence{Kind: contracts.MailboxOutlook, ID: fmt.Sprintf("AAMk%0120d", i)}})
		}
		return providers.Page{Units: []providers.Unit{u}}
	}
	for i := range 200 {
		clock.now = clock.now.Add(time.Second)
		e.keepPage(fmt.Sprintf("m\x00f%d", i), keptPage{page: page(keptPageChanges), at: clock.Now()})
		if e.keptPageBytes > KeptPageBytes {
			t.Fatalf("after %d pages: %d bytes kept", i+1, e.keptPageBytes)
		}
	}
	if e.counts["page_forgotten"] == 0 {
		t.Fatal("nothing forgotten past the bound")
	}
	sum := int64(0)
	for _, p := range e.keptPages {
		sum += p.bytes
	}
	if sum != e.keptPageBytes {
		t.Fatalf("accounted %d, held %d", e.keptPageBytes, sum)
	}
	if _, ok := e.keptPageOf("m\x00f199"); !ok {
		t.Fatal("the newest page was not kept")
	}
	e.dropPage("m\x00f199")
	if _, ok := e.keptPageOf("m\x00f199"); ok || e.keptPageBytes != sum-pageBytes(page(keptPageChanges))-int64(len("m\x00f199")) {
		t.Fatal("a used page was kept")
	}
	clock.now = clock.now.Add(KeepFor)
	for k := range maps.Clone(e.keptPages) {
		e.keptPageOf(k)
	}
	if len(e.keptPages) != 0 || e.keptPageBytes != 0 {
		t.Fatalf("expired pages kept: %d, %d bytes", len(e.keptPages), e.keptPageBytes)
	}
}

// R3: a provider call is bounded at providers.CallTimeout on the step's
// clock, and two of them, the most an effect makes, fill exactly the time
// a step gives effects.
func TestACallFitsTheStepTwice(t *testing.T) {
	if 2*providers.CallTimeout+StepCutoff != mailboxes.IngestDeadline {
		t.Fatalf("two calls of %v and the cutoff %v against a step of %v", providers.CallTimeout, StepCutoff, mailboxes.IngestDeadline)
	}
	clock := &manualClock{now: time.Unix(1_800_000_000, 0)}
	ctx, cancel := withDeadline(context.Background(), clock, clock.Now().Add(time.Minute))
	defer cancel()
	call, stop := providers.CallContext(ctx, providers.CallTimeout)
	defer stop()
	clock.now = clock.now.Add(providers.CallTimeout - time.Second)
	if call.Err() != nil {
		t.Fatal("ended before its timeout")
	}
	clock.now = clock.now.Add(time.Second)
	if !errors.Is(call.Err(), context.DeadlineExceeded) || ctx.Err() != nil {
		t.Fatalf("call %v, step %v", call.Err(), ctx.Err())
	}
}
