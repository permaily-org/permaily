package providersync

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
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
				c: &mailboxes.ProviderClaim{Occurrence: o, Key: fmt.Sprintf("seen#p00.%02d", i), Message: fmt.Sprintf("%032d", i), ExpiresAt: st.e.now().Add(time.Hour), State: mailboxes.ClaimImporting, Acquired: mailboxes.AcquiredStale, Origin: mailboxes.OriginLive}}
			errs[i] = st.finish(w)
		}(i)
	}
	wg.Wait()
	for _, err := range errs {
		must(t, err)
	}
}

// TestOneRuleAdmitsEveryImport (the eleventh review, R11.2): every place
// that makes an import's work builds its admission through
// importAdmission, and the rule keeps a claim told live live, whatever the
// path, its date from the change. The table holds each call site's base:
// Gmail's live stream (an addition, a label's change), its held import, its
// backfill and reset; Graph's excluded folder's unfinished claim, round and
// delta; IMAP's live slice, enumeration and reset; the claims walk's owed
// takeover.
func TestOneRuleAdmitsEveryImport(t *testing.T) {
	date := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	bases := map[string]admitInfo{
		"gmail live addition":        {live: true},
		"gmail label change":         {labelled: true},
		"gmail held import":          {},
		"gmail backfill":             {listed: true, gmailBackfill: true},
		"gmail reset":                {listed: true},
		"graph excluded folder":      {listed: true},
		"graph round":                {listed: true},
		"graph delta":                {graphLive: true},
		"imap live slice":            {live: true},
		"imap enumeration":           {listed: true},
		"imap reset's enumeration":   {listed: true, reset: true},
		"the claims walk's takeover": {listed: true},
	}
	claims := map[string]*mailboxes.ProviderClaim{
		"none":               nil,
		"excluded told live": {State: mailboxes.ClaimExcluded, Origin: mailboxes.OriginLive},
		"gone told live":     {State: mailboxes.ClaimGone, Origin: mailboxes.OriginLive},
		"importing history":  {State: mailboxes.ClaimImporting, Origin: mailboxes.OriginHistory},
		"excluded unknown":   {State: mailboxes.ClaimExcluded},
	}
	for bn, base := range bases {
		for cn, c := range claims {
			got := importAdmission(base, providers.Change{Date: date}, c)
			want := base.live || c != nil && c.Origin == mailboxes.OriginLive
			if got.live != want || got.listed != base.listed || got.labelled != base.labelled || got.reset != base.reset || !got.date.Equal(date) {
				t.Errorf("%s, claim %s: %+v", bn, cn, got)
			}
		}
	}
	// No place builds an import's admission but through the rule.
	files, err := filepath.Glob("*.go")
	must(t, err)
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, err := os.ReadFile(f)
		must(t, err)
		src := string(b)
		for i := strings.Index(src, "admitInfo{"); i >= 0; i = next(src, i) {
			before := src[max(0, i-len("importAdmission(")):i]
			if before != "importAdmission(" && !strings.HasSuffix(src[max(0, i-5):i], "type ") {
				t.Errorf("%s: an admission built outside importAdmission: %q", f, src[i:min(len(src), i+60)])
			}
		}
	}
}

func next(src string, i int) int {
	j := strings.Index(src[i+1:], "admitInfo{")
	if j < 0 {
		return -1
	}
	return i + 1 + j
}

// walkingSource is a walkerSource that walks its folders, as the real Graph
// source does (graphPlaced places only through one).
type walkingSource struct{ *walkerSource }

func (walkingSource) Walk(context.Context, *providers.FolderWalk, int) error { return nil }
func (walkingSource) Listing(context.Context, *providers.FolderWalk) (providers.FolderList, error) {
	return providers.FolderList{}, nil
}

// TestAGraphPlaceReadInPartsSettlesWithinItsUnit (6g, Outlook 67628): a
// place its kept links judge excluded is read again with the links read
// since the unit began, as every other refusal is (S2), not only those of
// this step: a chain of three links that a step at 20 s a call reads two of
// settles at the next step, and is not read again from nothing at every
// step.
func TestAGraphPlaceReadInPartsSettlesWithinItsUnit(t *testing.T) {
	list := &providers.FolderList{Folders: []providers.Folder{
		{ID: "inbox", Parent: "root", Top: true, Class: providers.ClassIncluded},
		{ID: "junk", Parent: "root", Top: true, WellKnown: "junkemail", Class: providers.ClassExcluded},
	}}
	src := &walkerSource{parents: map[string]string{"f3": "f2", "f2": "f1", "f1": "junk"}}
	st := stepOf(t, &stubImporter{})
	st.src, st.list, st.places = walkingSource{src}, list, map[string]providers.Class{}
	began := st.e.now()
	// The unit's first step read the chain's links.
	if got, settled, err := st.readPlace(nil, "f3", began); err != nil || !settled || got != providers.ClassExcluded || src.asked != 3 {
		t.Fatalf("setup: %d %v %v, %d reads", got, settled, err, src.asked)
	}
	// Its next step, 30 s later.
	_ = st.e.clock.(*manualClock).Sleep(context.Background(), 30*time.Second)
	next := stepOf(t, &stubImporter{})
	next.e = st.e
	next.src, next.list, next.places = walkingSource{src}, list, map[string]providers.Class{}
	asked := src.asked
	w := &work{o: providers.Occurrence{Kind: contracts.MailboxOutlook, ID: "m"}, op: opImport, since: began, listedParent: "f3",
		prior: &mailboxes.ProviderClaim{State: mailboxes.ClaimExcluded}}
	ok, err := next.graphPlaced(w)
	must(t, err)
	if ok || !w.terminal || src.asked != asked {
		t.Fatalf("a place read since the unit began, read again: ok %v, terminal %v, %d reads", ok, w.terminal, src.asked-asked)
	}
}

// TestARepairWalkMakesThePassesThatFallDue (R12.1, the half R13.2's test
// leaves: no deep pass pending): a mailbox the repair's walk has already
// passed, due a minute later, is polled by the ordinary pass the walk makes
// once it falls due, not when the walk of 2,000 schedules at 500 ms a
// store read ends a quarter of an hour later.
func TestARepairWalkMakesThePassesThatFallDue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mem := &twelfthRepairStore{Memory: store.NewMemory()}
		ids := make([]string, 2000)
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
		began := time.Now()
		due := began.Add(time.Minute)
		for i, id := range ids {
			next := began.Add(24 * time.Hour)
			if i == 0 {
				// The first the walk reads, not due yet when it does.
				next = due
				must(t, e.putDue(context.Background(), id, next))
			}
			_, err := e.putSchedule(context.Background(), id, &Schedule{V: 1, Kind: contracts.MailboxGmail, NextDue: next}, 0)
			must(t, err)
		}
		mem.on = true
		e.Repair(context.Background())
		walked := time.Since(began)
		e.work.Wait()
		if walked < 10*time.Minute {
			t.Fatalf("setup: the walk took %v", walked)
		}
		if mem.firstPoll.IsZero() {
			t.Fatalf("the mailbox due a minute into a walk of %v was not polled during it", walked)
		}
		if late := mem.firstPoll.Sub(due); late > 2*passEvery {
			t.Fatalf("polled %v after it fell due, in a walk of %v; bound %v", late, walked, 2*passEvery)
		}
	})
}

// TestAHandoffWaitsForTheFoldersRound (L1, O1): a copy kept away whose
// message is back in an included folder hands its watcher to that folder
// only when the folder's fold#, read in the step, holds a completed round:
// one whose round is pending (no delta yet, or a backfill under way), or
// whose fold# names another folder, keeps the watcher, whatever the sync
// entry says of the folder's live.
func TestAHandoffWaitsForTheFoldersRound(t *testing.T) {
	delta := "https://graph.microsoft.com/v1.0/me/mailFolders/F/messages/delta?$deltatoken=1"
	round := "https://graph.microsoft.com/v1.0/me/mailFolders/F/messages/delta?$skiptoken=2"
	for _, tc := range []struct {
		name string
		c    FolderCursor
		want bool
	}{
		{"complete", FolderCursor{V: 1, FolderID: "F", Delta: delta}, true},
		{"no delta yet", FolderCursor{V: 1, FolderID: "F"}, false},
		{"backfill under way", FolderCursor{V: 1, FolderID: "F", Delta: delta, Backfill: round}, false},
		{"another folder", FolderCursor{V: 1, FolderID: "G", Delta: delta}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, _ := boxStep(t, contracts.MailboxOutlook)
			st.ps = &pollState{foldKeys: map[string]bool{}}
			st.list = &providers.FolderList{Complete: true, Folders: []providers.Folder{{ID: "F", Class: providers.ClassIncluded}}}
			h := st.folderHMAC("F")
			st.sync.Folders = []FolderState{{Folder: h, Included: true, Cursor: true, Live: true}}
			c := tc.c
			must(t, st.writeFold(&foldEntry{key: foldKey(h), c: &c}))
			got, err := st.liveFolder(&work{openedAt: st.e.now()}, "F")
			if err != nil || got != tc.want {
				t.Fatalf("handoff %v (%v), want %v", got, err, tc.want)
			}
		})
	}
}

// TestDebtsUnpaidForWantOfTimeKeepTheReconciliation (R16.1): the debts a
// reconciliation pays are cleared one write each before the write that ends
// it; a step with no time left for one more answers unpaid, keeps the debt
// and is cut, so the reconciliation ends only once none is left, not with a
// debt still named that restarts it at the next poll.
func TestDebtsUnpaidForWantOfTimeKeepTheReconciliation(t *testing.T) {
	st, _ := boxStep(t, contracts.MailboxOutlook)
	st.ps = &pollState{foldKeys: map[string]bool{}}
	st.list = &providers.FolderList{Complete: true, Folders: []providers.Folder{{ID: "F", Class: providers.ClassIncluded}}}
	h := st.folderHMAC("F")
	st.sync.Folders = []FolderState{{Folder: h, Included: true, Cursor: true, Live: true}}
	nonce, began := strings.Repeat("e", 32), st.e.now()
	must(t, st.writeFold(&foldEntry{key: foldKey(h), c: &FolderCursor{V: 1, FolderID: "F", ResetIn: nonce, OwedAt: began.Add(-time.Hour)}}))
	ctx, cancel := withDeadline(context.Background(), st.e.clock, st.e.now().Add(StepCutoff-time.Second))
	defer cancel()
	st.ctx = ctx
	paid, err := st.payDebts(nonce, began)
	if err != nil || paid {
		t.Fatalf("paid %v (%v) with no time left for its write", paid, err)
	}
	fe, err := st.readFold(h)
	must(t, err)
	if fe.c.ResetIn != nonce || !st.cut.Load() {
		t.Fatalf("debt %q, cut %v", fe.c.ResetIn, st.cut.Load())
	}
	// With its time, the same step clears it and answers paid.
	ctx2, cancel2 := withDeadline(context.Background(), st.e.clock, st.e.now().Add(time.Minute))
	defer cancel2()
	st.ctx = ctx2
	if paid, err := st.payDebts(nonce, began); err != nil || !paid {
		t.Fatalf("with its time: paid %v (%v)", paid, err)
	}
	if fe, _ := st.readFold(h); fe.c.ResetIn != "" {
		t.Fatal("the debt was not cleared")
	}
}

// TestADeletedCopyDropsOnlyItsOwnAwayEntry (F7, K1): a copy deleted drops
// the away# entry of its claim only when the entry names that copy; one
// naming another copy (the message's, taken over and stored again since)
// stays.
func TestADeletedCopyDropsOnlyItsOwnAwayEntry(t *testing.T) {
	st, mem := boxStep(t, contracts.MailboxOutlook)
	st.ps = &pollState{foldKeys: map[string]bool{}}
	expires := st.e.now().Add(30 * 24 * time.Hour)
	ours := &mailboxes.ProviderClaim{Key: "seen#p00.11", Message: strings.Repeat("a", 32), ExpiresAt: expires}
	other := &mailboxes.ProviderClaim{Key: ours.Key, Message: strings.Repeat("b", 32), ExpiresAt: expires}
	_, err := st.writeAway(other, nil)
	must(t, err)
	must(t, st.dropAway(&work{c: ours}))
	if _, err := mem.GetEntry(context.Background(), st.partition(), awayKey(ours.Key)); err != nil {
		t.Fatalf("an away# entry naming another copy was dropped: %v", err)
	}
	must(t, st.dropAway(&work{c: other}))
	if _, err := mem.GetEntry(context.Background(), st.partition(), awayKey(ours.Key)); err == nil {
		t.Fatal("the copy's own away# entry stayed")
	}
}
