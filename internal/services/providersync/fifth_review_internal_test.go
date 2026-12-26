package providersync

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/store"
)

type fifthReviewLiveSource struct {
	providers.Source
	calls int
}

func (s *fifthReviewLiveSource) Live(
	context.Context, providers.LiveRequest,
) (providers.Page, error) {
	s.calls++
	return providers.Page{Done: true}, nil
}

func TestFifthReviewFailedTallyReadStarvesProvider(t *testing.T) {
	st, _ := boxStep(t, contracts.MailboxGmail)
	clock := st.e.clock.(*manualClock)
	st.e.cfg.Importer = &stubImporter{
		list: func() ([]mailboxes.ProviderClaim, error) {
			return nil, clock.Sleep(st.ctx, time.Minute)
		},
	}
	src := &fifthReviewLiveSource{}
	st.src = src
	st.sync.GmailHistory = 1
	st.sync.Tally = &Tally{StartedAt: clock.Now()}
	must(t, st.writeSync())
	for i := 0; i < 2; i++ {
		ctx, cancel := withDeadline(
			context.Background(), clock, clock.Now().Add(time.Minute),
		)
		st.ctx = ctx
		_, err := st.run()
		cancel()
		if err != nil && !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
	}
	if src.calls == 0 {
		t.Fatalf("two steps spent their deadlines in tally; provider Live never called; swallowed errors=%d",
			st.e.Counts()["tally_failed"])
	}
}

func TestFifthReviewKeptPageLinksAreUncounted(t *testing.T) {
	clock := &manualClock{now: time.Unix(1800000000, 0)}
	e := &Engine{clock: clock, counts: map[string]int64{}}
	for i := 0; i < 5000; i++ {
		id := fmt.Sprintf("m%08d", i)
		link := "https://graph.microsoft.com/v1.0/me/mailFolders/F/messages/delta?$deltatoken=" + fmt.Sprintf("%08d", i) + strings.Repeat("x", 2800)
		p := providers.Page{Done: true, Head: providers.Position{Link: link}, Units: []providers.Unit{{Changes: []providers.Change{{Occurrence: providers.Occurrence{Kind: contracts.MailboxOutlook, ID: id}}}}}}
		e.keepPage(id, keptPage{page: p, at: clock.Now()})
	}
	links := 0
	for _, p := range e.keptPages {
		links += len(p.page.Head.Link) + len(p.page.Next.Link)
	}
	if int64(links) > KeptPageBytes {
		t.Fatalf("link strings alone retain %d bytes; cache accounts for %d under its %d-byte limit", links, e.keptPageBytes, KeptPageBytes)
	}
}

// TestPageBytesCountsEveryString fills every string a page can hold, found
// by reflection so a field added later is found too, and checks that
// pageBytes counts at least their lengths (the fifth review of #310, S5).
func TestPageBytesCountsEveryString(t *testing.T) {
	var p providers.Page
	fill := 0
	var walk func(v reflect.Value)
	walk = func(v reflect.Value) {
		switch v.Kind() {
		case reflect.String:
			if v.CanSet() {
				fill++
				v.SetString(strings.Repeat("s", 1000*fill))
			}
		case reflect.Struct:
			for i := 0; i < v.NumField(); i++ {
				if v.Type().Field(i).IsExported() {
					walk(v.Field(i))
				}
			}
		case reflect.Slice:
			if v.CanSet() && v.Len() == 0 {
				v.Set(reflect.MakeSlice(v.Type(), 1, 1))
			}
			for i := 0; i < v.Len(); i++ {
				walk(v.Index(i))
			}
		case reflect.Pointer:
			if v.CanSet() && v.IsNil() {
				v.Set(reflect.New(v.Type().Elem()))
			}
			if !v.IsNil() {
				walk(v.Elem())
			}
		}
	}
	walk(reflect.ValueOf(&p).Elem())
	total := 0
	var sum func(v reflect.Value)
	sum = func(v reflect.Value) {
		switch v.Kind() {
		case reflect.String:
			total += v.Len()
		case reflect.Struct:
			for i := 0; i < v.NumField(); i++ {
				if v.Type().Field(i).IsExported() {
					sum(v.Field(i))
				}
			}
		case reflect.Slice:
			for i := 0; i < v.Len(); i++ {
				sum(v.Index(i))
			}
		case reflect.Pointer:
			if !v.IsNil() {
				sum(v.Elem())
			}
		}
	}
	sum(reflect.ValueOf(p))
	if fill == 0 {
		t.Fatal("no string filled")
	}
	if got := pageBytes(p); got < int64(total) {
		t.Fatalf("pageBytes = %d for a page holding %d bytes of strings in %d fields", got, total, fill)
	}
}

// TestAWalkWaitsForAStepWithItsShare: a step left less than its cutoff and
// the walk's share does not walk, so the walk never takes what the end
// writes need (the fifth review of #310, S3).
func TestAWalkWaitsForAStepWithItsShare(t *testing.T) {
	st, _ := boxStep(t, contracts.MailboxGmail)
	clock := st.e.clock.(*manualClock)
	lists := 0
	st.e.cfg.Importer = &stubImporter{list: func() ([]mailboxes.ProviderClaim, error) { lists++; return nil, nil }}
	st.sync.Tally = &Tally{StartedAt: clock.Now()}
	ctx, cancel := withDeadline(context.Background(), clock, clock.Now().Add(StepCutoff+TallyShare-time.Second))
	defer cancel()
	st.ctx = ctx
	must(t, st.walkTally())
	if lists != 0 {
		t.Fatalf("a step without the walk's share listed %d pages", lists)
	}
	ctx2, cancel2 := withDeadline(context.Background(), clock, clock.Now().Add(StepCutoff+TallyShare))
	defer cancel2()
	st.ctx = ctx2
	must(t, st.walkTally())
	if lists == 0 {
		t.Fatal("a step with the walk's share did not walk")
	}
}

type enumOnlySource struct{ providers.Source }

func (enumOnlySource) Enumerate(context.Context, providers.EnumerateRequest) (providers.Page, error) {
	return providers.Page{Done: true}, nil
}

// TestAnEnumerationKeepsItsShortestRetention: a page read while the
// retention is shorter than when the enumeration began lowers what the
// cursor keeps, and a longer one later does not raise it, so oldEpoch
// judges the retention at its strictest over every page (the fifth review
// of #310, S1).
func TestAnEnumerationKeepsItsShortestRetention(t *testing.T) {
	st, _ := boxStep(t, contracts.MailboxIMAP)
	st.src = enumOnlySource{}
	st.budget = &stepBudget{e: st.e, kind: st.kind, id: st.id()}
	fe := &foldEntry{key: "f", c: &FolderCursor{V: 1, Name: "INBOX", UIDValidity: 9, BaselineUIDNext: 5, UIDNext: 5, Reset: true, EnumBegan: st.e.now(), EnumRetention: 30}}
	st.box.RetentionDays = 7
	if _, _, err := st.imapBackfill(fe); err != nil {
		t.Fatal(err)
	}
	if fe.c.EnumRetention != 7 || !fe.dirty {
		t.Fatalf("a page under a 7-day retention left %d", fe.c.EnumRetention)
	}
	st.box.RetentionDays = 30
	if _, _, err := st.imapBackfill(fe); err != nil {
		t.Fatal(err)
	}
	if fe.c.EnumRetention != 7 {
		t.Fatalf("a longer retention raised it to %d", fe.c.EnumRetention)
	}
}

// TestGmailsHistoryReadFitsTheStep: Gmail's history is read only when a
// call fits the step at its mailbox's pace; a read begun with less outruns
// the step's deadline and loses its work (D17, the fifth review of #310).
func TestGmailsHistoryReadFitsTheStep(t *testing.T) {
	st, _ := boxStep(t, contracts.MailboxGmail)
	clock := st.e.clock.(*manualClock)
	src := &fifthReviewLiveSource{}
	st.src = src
	st.sync.GmailHistory = 1
	st.budget = &stepBudget{e: st.e, kind: st.kind, id: st.id()}
	keepIn(st.e, &st.e.keptParents, st.id()+"\x00pace", keptPlace{class: providers.Class(20 * time.Second), at: clock.Now()})
	ctx, cancel := withDeadline(context.Background(), clock, clock.Now().Add(StepCutoff+15*time.Second))
	defer cancel()
	st.ctx = ctx
	if _, _, err := st.gmailLive(); err != nil {
		t.Fatal(err)
	}
	if src.calls != 0 {
		t.Fatalf("a history read of 20 seconds began with 15 left before the cutoff")
	}
}

// blockingEntries holds a GetEntry until released, after saying it began.
type blockingEntries struct {
	store.Entries
	began, release chan struct{}
}

func (b *blockingEntries) GetEntry(ctx context.Context, partition, key string) (*store.Entry, error) {
	close(b.began)
	<-b.release
	return b.Entries.GetEntry(ctx, partition, key)
}

// TestAFoldReadHoldsNoLock: a fold# read waiting on the store holds no
// lock of the step, so the other side of a Graph step's turns reads its own
// meanwhile. Held, a slow read serialized the sides, and in the simulation,
// where a goroutine waiting on a mutex is not durably blocked, the
// controller waited for ever (found by the 12,000 lives' hang, the fifth
// review of #310).
func TestAFoldReadHoldsNoLock(t *testing.T) {
	st, mem := boxStep(t, contracts.MailboxOutlook)
	st.ps = &pollState{}
	b := &blockingEntries{Entries: mem, began: make(chan struct{}), release: make(chan struct{})}
	st.e.cfg.Entries = b
	done := make(chan error, 1)
	go func() {
		_, err := st.readFold("00112233445566778899aabbccddeeff")
		done <- err
	}()
	<-b.began
	locked := st.foldMu.TryLock()
	if locked {
		st.foldMu.Unlock()
	}
	close(b.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !locked {
		t.Fatal("a fold# read held the step's lock while it waited on the store")
	}
}

// TestARewindOnceInARow: a folder whose visit is cut begins the next step
// once, not twice in a row, so a folder cut every time holds no one; a
// visit not cut forgets it (the fifth review of #310).
func TestARewindOnceInARow(t *testing.T) {
	e := &Engine{}
	if !e.rewind("m", "a") || e.rewind("m", "a") || !e.rewind("m", "a") {
		t.Fatal("a folder cut every time began the rotation twice in a row")
	}
	if !e.rewind("m", "b") {
		t.Fatal("another folder cut did not begin it")
	}
	e.rewind("m", "")
	if !e.rewind("m", "b") {
		t.Fatal("a visit not cut did not forget the last folder")
	}
}

// TestTheWalkFinishesAStoppedDeletion: D35, durable (the orchestrator's
// case): a deletion stopped after its commit, its copy perhaps still
// there, that no later event names. The walk of the claims, which every
// enclave runs at least every TallyEvery, finds its claim deleting past
// ClaimStale, and the step finishes it, with no provider call. Kept only
// in an enclave's memory, it was lost when that enclave stopped.
func TestTheWalkFinishesAStoppedDeletion(t *testing.T) {
	o := providers.Occurrence{Kind: contracts.MailboxGmail, ID: "m1"}
	imp := &stubImporter{}
	st := stepOf(t, imp)
	now := st.e.now()
	stale := mailboxes.ProviderClaim{Occurrence: o, State: mailboxes.ClaimDeleting, ClaimedAt: now.Add(-mailboxes.ClaimStale - time.Second)}
	young := mailboxes.ProviderClaim{Occurrence: providers.Occurrence{Kind: contracts.MailboxGmail, ID: "m2"}, State: mailboxes.ClaimDeleting, ClaimedAt: now}
	imp.list = func() ([]mailboxes.ProviderClaim, error) { return []mailboxes.ProviderClaim{young, stale}, nil }
	imp.read = func() (*mailboxes.ProviderClaim, error) { c := stale; return &c, nil }
	imp.claim = []func() (*mailboxes.ProviderClaim, error){func() (*mailboxes.ProviderClaim, error) {
		c := stale
		c.Acquired = mailboxes.HeldDeleting
		return &c, nil
	}}
	st.sync = &SyncState{Tally: &Tally{StartedAt: now}}
	must(t, st.walkPages(st.ctx))
	if got := st.e.owedFinishes(st.id()); len(got) != 1 || got[0] != o {
		t.Fatalf("the walk owes %v", got)
	}
	must(t, st.finishOwed())
	if imp.finished != 1 || len(st.e.owedFinishes(st.id())) != 0 {
		t.Fatalf("finished %d, still owed %v", imp.finished, st.e.owedFinishes(st.id()))
	}
}

// heldSchedule is a store whose first schedule reads fail, as one held to
// its deadline does.
type heldSchedule struct {
	*store.Memory
	fail  int
	ok    int
	mu    sync.Mutex
	lists map[string]int
}

func (s *heldSchedule) ListEntries(ctx context.Context, partition, prefix, after string, limit int) ([]store.Entry, error) {
	s.mu.Lock()
	if s.lists == nil {
		s.lists = map[string]int{}
	}
	s.lists[partition]++
	s.mu.Unlock()
	return s.Memory.ListEntries(ctx, partition, prefix, after, limit)
}

func (s *heldSchedule) GetEntry(ctx context.Context, partition, key string) (*store.Entry, error) {
	s.mu.Lock()
	failing := strings.HasPrefix(partition, PartitionSchedule) && s.fail > 0
	if failing {
		s.fail--
	}
	s.mu.Unlock()
	if failing {
		return nil, context.DeadlineExceeded
	}
	if strings.HasPrefix(partition, PartitionSchedule) {
		s.mu.Lock()
		s.ok++
		s.mu.Unlock()
	}
	return s.Memory.GetEntry(ctx, partition, key)
}

// TestAFailedDeepPassIsTriedAgain: the first deep pass after a start meets
// a schedule read that fails, on a mailbox overdue by two hours (its due
// minute past ScanBack, so only the deep pass reaches it). The pass goes
// on past it and remembers its entry, and the next pass, short or deep,
// reads it again and takes the mailbox; Run's next deep pass came a
// DeepEvery later (found by the simulation on fresh seeds, Gmail 10746:
// an hour unpolled; the pass no longer stops before it, the sixth review's
// U4).
func TestAFailedDeepPassIsTriedAgain(t *testing.T) {
	clock := &manualClock{now: time.Unix(1_800_000_000, 0)}
	mem := &heldSchedule{Memory: store.NewMemory()}
	e, err := New(Config{Entries: mem, Keys: keysFunc{}, Importer: noImporter{}, Grants: noGrants{}, Clock: clock})
	if err != nil {
		t.Fatal(err)
	}
	const id = "mbx_abcdefghijklmnopqrstuvwxyz"
	due := clock.Now().Add(-2 * time.Hour)
	if _, err := e.putSchedule(context.Background(), id, &Schedule{V: 1, Kind: contracts.MailboxGmail, NextDue: due}, 0); err != nil {
		t.Fatal(err)
	}
	must(t, e.putDue(context.Background(), id, due))
	mem.fail = 1
	e.scanDeep(context.Background(), &readBudget{left: ScheduleReadFor})
	if ready, _ := e.Ready(); ready != 0 {
		t.Fatal("admitted on a schedule it could not read")
	}
	e.retrySchedules(context.Background(), &readBudget{left: ScheduleReadFor})
	if ready, _ := e.Ready(); ready != 1 {
		t.Fatalf("an overdue mailbox not taken by the next pass: %d ready", ready)
	}
}

// TestRunTriesAFailedDeepPassAgain: under Run, a mailbox overdue past
// ScanBack whose schedule reads fail for a while is taken by the first
// pass after they heal, not a DeepEvery later (Gmail 10746).
func TestRunTriesAFailedDeepPassAgain(t *testing.T) {
	clock := &manualClock{now: time.Unix(1_800_000_000, 0)}
	mem := &heldSchedule{Memory: store.NewMemory()}
	e, err := New(Config{Entries: mem, Keys: keysFunc{}, Importer: noImporter{}, Grants: noGrants{}, Clock: clock})
	if err != nil {
		t.Fatal(err)
	}
	const id = "mbx_abcdefghijklmnopqrstuvwxyz"
	due := clock.Now().Add(-2 * time.Hour)
	if _, err := e.putSchedule(context.Background(), id, &Schedule{V: 1, Kind: contracts.MailboxGmail, NextDue: due}, 0); err != nil {
		t.Fatal(err)
	}
	must(t, e.putDue(context.Background(), id, due))
	mem.fail = 3
	start := clock.Now()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { e.Run(ctx); close(done) }()
	for clock.Now().Before(start.Add(2 * time.Minute)) {
		time.Sleep(time.Millisecond)
	}
	cancel()
	<-done
	mem.mu.Lock()
	ok := mem.ok
	mem.mu.Unlock()
	if ok == 0 {
		t.Fatal("the overdue mailbox's schedule was not read again in two minutes after its reads healed")
	}
}
