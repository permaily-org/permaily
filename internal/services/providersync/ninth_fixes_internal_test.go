package providersync

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/store"
)

// TestAResumedUnitJudgesARefusalAgain (the ninth review, X8; Outlook
// 57384): under a unit's nonce a stored copy, a gone message and a refusal
// for a bound (the message's own) are proved to its resumption; a refusal
// for place is proved only while the scope's mark of it is there (the
// fold#'s passed_over, which gives the folder its round once included
// again). One whose mark was lost with the end write of the step that
// refused it is judged again: its place may be back.
func TestAResumedUnitJudgesARefusalAgain(t *testing.T) {
	for _, c := range []struct {
		state  mailboxes.ClaimState
		why    string
		marked bool
		judged bool
	}{
		{mailboxes.ClaimExcluded, mailboxes.ExcludedPlace, false, true},
		{mailboxes.ClaimExcluded, mailboxes.ExcludedPlace, true, false},
		{mailboxes.ClaimExcluded, mailboxes.ExcludedTooLarge, false, false},
		{mailboxes.ClaimStored, "", false, false},
		{mailboxes.ClaimGone, "", false, false},
		{mailboxes.ClaimImporting, "", true, true},
	} {
		st, _ := boxStep(t, contracts.MailboxOutlook)
		o := providers.Occurrence{Kind: contracts.MailboxOutlook, ID: "m1"}
		claim := &mailboxes.ProviderClaim{Occurrence: o, State: c.state, ExcludedWhy: c.why, CheckedIn: "nonce"}
		st.e.cfg.Importer = &stubImporter{read: func() (*mailboxes.ProviderClaim, error) { return claim, nil }}
		u := providers.Unit{Changes: []providers.Change{{Occurrence: o}}}
		scope := "test\x00scope"
		start := &UnitStart{ID: st.unitID(scope, u), Digest: st.unitDigest(u), Nonce: "nonce"}
		judged := false
		_, err := st.runUnit(unitRun{scope: scope, u: u, start: start, placeMarked: c.marked,
			write: func(*UnitStart) error { return nil },
			items: func(providers.Change, *mailboxes.ProviderClaim, bool) *work {
				judged = true
				return nil
			},
		})
		must(t, err)
		if judged != c.judged {
			t.Errorf("%s %q, marked %v, under its unit's nonce: judged again %v", c.state, c.why, c.marked, judged)
		}
	}
}

// TestAStepsWorkBeforeItsFirstEffectDoesNotGrowWithTheUnit (the ninth
// review, X1 b): a unit's claims are read as its scan reaches them, a batch
// only as far as the step's calls fit, and what a step of the poll found
// proved under the unit's nonce is not read again by its later steps. A
// page of 100 had every claim read at every step before any work, and at
// 100 ms a store call and 24 s a Graph call no claim was ever written.
func TestAStepsWorkBeforeItsFirstEffectDoesNotGrowWithTheUnit(t *testing.T) {
	st, _ := boxStep(t, contracts.MailboxOutlook)
	reads := 0
	var claim *mailboxes.ProviderClaim
	st.e.cfg.Importer = &stubImporter{read: func() (*mailboxes.ProviderClaim, error) {
		reads++
		if claim == nil {
			return nil, store.ErrNotFound
		}
		return claim, nil
	}}
	st.e.keptParents = map[string]keptPlace{}
	st.budget = &stepBudget{e: st.e, kind: st.kind, id: st.id()}
	// The pace an earlier step measured: one import's two calls fit, not
	// two imports'.
	st.e.keptParents[st.id()+"\x00pace"] = keptPlace{class: providers.Class(20 * time.Second), at: st.e.now()}
	var u providers.Unit
	for i := range 100 {
		u.Changes = append(u.Changes, providers.Change{Occurrence: providers.Occurrence{Kind: contracts.MailboxOutlook, ID: fmt.Sprint("m", i)}})
	}
	scope := "test\x00scope"
	batched := 0
	run := func(start *UnitStart) unitResult {
		res, err := st.runUnit(unitRun{scope: scope, u: u, start: start,
			write: func(*UnitStart) error { return nil },
			items: func(ch providers.Change, _ *mailboxes.ProviderClaim, _ bool) *work {
				return &work{o: ch.Occurrence, op: opImport}
			},
			batch: func(ws []*work) error { batched = len(ws); return nil },
		})
		must(t, err)
		return res
	}
	if res := run(nil); reads != 1 || batched != 1 || res.done {
		t.Fatalf("a batch whose step fits one import read %d claims and batched %d (done %v)", reads, batched, res.done)
	}
	// Resumed, every claim stored under its nonce: the poll's first step
	// reads each once, its later steps none.
	claim = &mailboxes.ProviderClaim{State: mailboxes.ClaimStored, CheckedIn: "nonce"}
	start := &UnitStart{ID: st.unitID(scope, u), Digest: st.unitDigest(u), Nonce: "nonce"}
	reads = 0
	if res := run(start); reads != 100 || !res.done {
		t.Fatalf("first step: %d reads, done %v", reads, res.done)
	}
	reads = 0
	if res := run(start); reads != 0 || !res.done {
		t.Fatalf("a later step of the poll read %d claims found proved already", reads)
	}
}

// TestBothTurnsFinishImportsAtOnce (the ninth review, X5): the two sides
// of a Graph step's turns finish imports at the same time, with no turn
// between their writes; under -race, what both write of the step and its
// poll (last401 and the rest: locked, atomic or one side's own) races not.
func TestBothTurnsFinishImportsAtOnce(t *testing.T) {
	st, _ := boxStep(t, contracts.MailboxOutlook)
	st.e.cfg.Importer = ninthConcurrentImporter{}
	st.e.pool = NewPool(st.e.clock)
	st.e.budgets = newBudgets(st.e.clock, st.e.now())
	st.budget = &stepBudget{e: st.e, kind: st.kind, id: st.id()}
	st.list = &providers.FolderList{Complete: true, Folders: []providers.Folder{{ID: "inbox", Class: providers.ClassIncluded}}}
	var wg sync.WaitGroup
	errs := make([]error, 2*8)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			o := providers.Occurrence{Kind: st.kind, ID: fmt.Sprint(i)}
			w := &work{o: o, op: opImport, opened: true, adm: admitInfo{listed: i%2 == 0, live: i%2 == 1}, src: ninthConcurrentImportSource{},
				c: &mailboxes.ProviderClaim{Occurrence: o, Key: fmt.Sprint(i), State: mailboxes.ClaimImporting, Acquired: mailboxes.AcquiredStale, Origin: mailboxes.OriginLive}}
			errs[i] = st.finish(w)
		}(i)
	}
	wg.Wait()
	for _, err := range errs {
		must(t, err)
	}
}
