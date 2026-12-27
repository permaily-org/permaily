package providersync_test

import (
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/inbox"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/providerstest"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/services/notices"
	"github.com/permaily-org/permaily/internal/services/providersync"
	"github.com/permaily-org/permaily/internal/services/providersync/providersynctest"
	"github.com/permaily-org/permaily/internal/store"
)

// T47 and the pool's half of T146, T161 and T181: every class is reserved
// before anything of it is read; with the raw imports' two held, an import
// waits ReserveWait and the step ends busy, nothing half stored; a ninth
// poll's pages and a third import wait and are refused, a fifth connect
// request is refused at once; the classes together fit ProviderBytes.
func TestT47T146ThePool(t *testing.T) {
	if got := providersync.PoolBytes(); got > providersync.ProviderBytes || got != 289<<20 {
		t.Fatalf("the classes hold %d MiB at once", got>>20)
	}
	w, a, _, id := gmailWorld(t)
	w.clock.setAuto(false)
	var held []func()
	for range providersync.RawImports {
		r, err := a.pool.Reserve(bg, providersync.ClassRaw)
		must(t, err)
		held = append(held, r)
	}
	o := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	raws := w.calls("raw")
	done := pollIn(a, id)
	// The import waits for its reservation: ten seconds of the clock end it.
	for i := 0; i < 50 && len(done) == 0; i++ {
		time.Sleep(time.Millisecond) // lets the poll reach its wait; the clock decides
		w.clock.Advance(time.Second)
	}
	if got := <-done; got != providers.OutcomeBusy {
		t.Fatalf("outcome %q, want busy", got)
	}
	if w.calls("raw") != raws || len(w.messages(id)) != 0 {
		t.Fatal("an import ran without its reservation")
	}
	for _, r := range held {
		r()
	}
	w.clock.setAuto(true)
	w.clock.Advance(mailboxes.ClaimStale)
	w.settle(a, id, 2)
	if !w.stored(a, id, o) {
		t.Fatal("not stored once the pool had room")
	}
	// A fifth connect request waits as any reservation does, at most
	// ReserveWait, and takes one released meanwhile (pull request 9: the
	// pool is the connect routes' count, and a person connecting waits a
	// moment rather than being refused at once); a ninth poll's pages wait.
	p := providersync.NewPool(w.clock)
	var connects []func()
	for range providersync.ConnectRequests {
		r, err := p.Reserve(bg, providersync.ClassConnect)
		must(t, err)
		connects = append(connects, r)
	}
	w.clock.setAuto(false)
	fifth := make(chan error, 1)
	go func() { _, err := p.Reserve(bg, providersync.ClassConnect); fifth <- err }()
	for i := 0; i < 50 && len(fifth) == 0; i++ {
		time.Sleep(time.Millisecond)
		w.clock.Advance(time.Second)
	}
	if err := <-fifth; !errors.Is(err, providers.ErrBusy) {
		t.Fatalf("a fifth connect request past its wait: %v", err)
	}
	waited := make(chan error, 1)
	go func() { _, err := p.Reserve(bg, providersync.ClassConnect); waited <- err }()
	time.Sleep(5 * time.Millisecond)
	connects[0]()
	if err := <-waited; err != nil {
		t.Fatalf("a connect request that waited for one released: %v", err)
	}
	w.clock.setAuto(true)
	for range providersync.PageReservations {
		_, err := p.Reserve(bg, providersync.ClassPages)
		must(t, err)
	}
	w.clock.setAuto(false)
	ninth := make(chan error, 1)
	go func() { _, err := p.Reserve(bg, providersync.ClassPages); ninth <- err }()
	for i := 0; i < 50 && len(ninth) == 0; i++ {
		time.Sleep(time.Millisecond)
		w.clock.Advance(time.Second)
	}
	if err := <-ninth; !errors.Is(err, providers.ErrBusy) {
		t.Fatalf("a ninth poll's pages: %v", err)
	}
	if n, bytes := p.Held(providersync.ClassPages); n != providersync.PageReservations || bytes != int64(providersync.ConnectRequests)*providersync.ConnectBytes+int64(n)*providersync.PageBytes {
		t.Fatalf("%d held, %d bytes", n, bytes)
	}
}

// T48, T99, T149 and T166: buckets. A Gmail mailbox's spend through one
// enclave stays under 3,000 units in any minute and 2,400 a minute
// sustained, live first, imports also under their own bucket; an enclave
// started again starts empty; two enclaves together stay under 6,000; a
// Graph mailbox under 410 requests in any ten minutes through one enclave;
// Gmail's getProfile in the trip is charged to the project bucket; an
// IMAP trial login takes one of its failure domain's two sessions.
func TestT48T99T149T166Buckets(t *testing.T) {
	w := newWorld(t, contracts.MailboxGmail)
	a := w.enclave()
	w.clock.Advance(time.Hour) // idle for an hour
	type spend struct {
		at   time.Time
		cost int
	}
	var mu sync.Mutex
	var log []spend
	run := func(e *enclave, id string, kind contracts.MailboxKind, cost int, for_ time.Duration, importing bool) {
		b := e.MailboxBudget(id, kind, importing)
		until := w.clock.Now().Add(for_)
		for w.clock.Now().Before(until) {
			must(t, b.Charge(bg, cost))
			mu.Lock()
			log = append(log, spend{w.clock.Now(), cost})
			mu.Unlock()
		}
	}
	most := func(window time.Duration) int {
		best := 0
		for i := range log {
			sum := 0
			for j := i; j < len(log) && log[j].at.Sub(log[i].at) < window; j++ {
				sum += log[j].cost
			}
			best = max(best, sum)
		}
		return best
	}
	run(a, "mbx_gmailaaaaaaaaaaaaaaaaaaaaaa", contracts.MailboxGmail, providerstest.GmailUnitsRaw, 10*time.Minute, false)
	if m := most(time.Minute); m > 3000 {
		t.Fatalf("%d units in a minute through one enclave", m)
	}
	total := 0
	for _, s := range log {
		total += s.cost
	}
	if perMinute := total / 10; perMinute > 2400+300 {
		t.Fatalf("%d units a minute sustained", perMinute)
	}
	// Imports: also under their own bucket (1,800 a minute).
	log = nil
	run(a, "mbx_gmailbbbbbbbbbbbbbbbbbbbbbb", contracts.MailboxGmail, providerstest.GmailUnitsRaw, 10*time.Minute, true)
	if m := most(time.Minute); m > 1800+450 {
		t.Fatalf("%d import units in a minute", m)
	}
	// An enclave started again starts empty: its first spend waits.
	b := w.enclave()
	from := w.clock.Now()
	must(t, b.MailboxBudget("mbx_gmailcccccccccccccccccccccc", contracts.MailboxGmail, false).Charge(bg, 600))
	if waited := w.clock.Now().Sub(from); waited < 14*time.Second {
		t.Fatalf("a restarted enclave spent at once (waited %v)", waited)
	}
	// Two enclaves at once on one mailbox: under the provider's 6,000.
	log = nil
	var wg sync.WaitGroup
	for _, e := range []*enclave{a, b} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			run(e, "mbx_gmaildddddddddddddddddddddd", contracts.MailboxGmail, 20, 5*time.Minute, false)
		}()
	}
	wg.Wait()
	if m := most(time.Minute); m > 6000 {
		t.Fatalf("%d units in a minute through two enclaves", m)
	}
	// Graph: at most 410 requests in any ten minutes through one enclave.
	log = nil
	run(a, "mbx_graphaaaaaaaaaaaaaaaaaaaaaa", contracts.MailboxOutlook, 1, 30*time.Minute, false)
	if m := most(10 * time.Minute); m > 410 {
		t.Fatalf("%d Graph requests in ten minutes", m)
	}
	// Connecting's getProfile is charged to the project bucket.
	must(t, a.ProjectBudget().Charge(bg, 1))
	// IMAP trial logins: two of a failure domain at once.
	r1, err := a.IMAPTrial(bg, providerstest.FakeIMAPHost)
	must(t, err)
	r2, err := a.IMAPTrial(bg, providerstest.FakeIMAPHost)
	must(t, err)
	if _, err := a.IMAPTrial(bg, providerstest.FakeIMAPHost); !errors.Is(err, providers.ErrBusy) {
		t.Fatalf("a third trial login: %v", err)
	}
	r1()
	r2()
	if _, err := a.IMAPTrial(bg, "not-listed"); !errors.Is(err, providers.ErrInvalid) {
		t.Fatalf("a host off the list: %v", err)
	}
}

// T48 (daily limit): Gmail's dailyLimitExceeded holds this enclave's Gmail
// polls until the next hour.
func TestT48TheDailyLimit(t *testing.T) {
	w, a, _, id := gmailWorld(t)
	var limit atomic.Bool
	limit.Store(true)
	w.fake.Before = func(c providerstest.Call) error {
		if c.Method == "live" && limit.Load() {
			return providers.ErrDailyLimit
		}
		return nil
	}
	w.poll(a, id, providers.OutcomeDailyLimit)
	limit.Store(false)
	s, _ := a.ScheduleOf(bg, id)
	if want := w.clock.Now().Truncate(time.Hour).Add(time.Hour); !s.BackoffUntil.Equal(want) {
		t.Fatalf("held until %v, want the next hour %v", s.BackoffUntil, want)
	}
	calls := len(w.fake.Calls())
	w.poll(a, id, providers.OutcomeDailyLimit)
	if len(w.fake.Calls()) != calls {
		t.Fatal("a Gmail poll ran while the enclave is held")
	}
}

// T56 and T147: the repair. Within the hour it remakes a deleted schedule
// entry and due minute from the index; the person's list remakes a missing
// index entry and schedule entry, after which the repair finds the
// mailbox; it drops one whose mailbox ended; it queues a broken grant's
// notice not yet queued. A mailbox disconnected during a long backoff has
// its schedule deleted by the sweep of its partition.
func TestT56T147TheRepair(t *testing.T) {
	w, a, b, id := gmailWorld(t)
	must(t, a.Unschedule(bg, id))
	a.Repair(bg)
	if _, err := a.ScheduleOf(bg, id); err != nil {
		t.Fatalf("the repair did not remake the schedule: %v", err)
	}
	// The index entry and the schedule both missing: the person's list
	// remakes them, then the repair finds the mailbox.
	must(t, w.st.Memory.DeleteEntry(bg, "mailboxes", id))
	must(t, a.Unschedule(bg, id))
	a.Repair(bg)
	if _, err := a.ScheduleOf(bg, id); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("the repair found a mailbox with no index entry")
	}
	_, err := a.mb.List(bg, caller())
	must(t, err)
	if _, err := a.ScheduleOf(bg, id); err != nil {
		t.Fatalf("the person's list did not remake the schedule: %v", err)
	}
	must(t, a.Unschedule(bg, id))
	a.Repair(bg)
	if _, err := a.ScheduleOf(bg, id); err != nil {
		t.Fatalf("the repair did not find the re-indexed mailbox: %v", err)
	}
	// A broken grant not yet noticed: queued by the repair.
	w.queue.fail = errors.New("down")
	w.tokens.err = providers.ErrInvalidGrant
	b.DropTokens()
	w.poll(b, id)
	w.queue.fail = nil
	a.Repair(bg)
	if len(w.queue.all()) != 1 {
		t.Fatalf("%d notices queued by the repair", len(w.queue.all()))
	}
	// A mailbox that ended leaves the index at its terminal commit: the
	// poller drops its schedule when it reads the record (the repair drops
	// one still indexed, T145).
	must(t, a.mb.Disconnect(bg, caller(), id))
	w.poll(a, id, providers.OutcomeEnded)
	if _, err := a.ScheduleOf(bg, id); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("an ended mailbox's schedule was kept")
	}
	// A schedule left in a seven-day backoff: the sweep of the partition
	// deletes it.
	must(t, a.Schedule(bg, id, contracts.MailboxGmail))
	s, _ := a.ScheduleOf(bg, id)
	s.BackoffUntil, s.NextDue = w.clock.Now().Add(7*24*time.Hour), w.clock.Now().Add(7*24*time.Hour)
	must(t, a.PutScheduleAt(bg, id, s))
	w.sweptFully(a)
	if _, err := a.ScheduleOf(bg, id); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("the schedule outlived the sweep: %v", err)
	}
}

// T74: an IMAP session open across a disconnect is closed by its step's
// deadline.
func TestT74AnIMAPSessionAcrossADisconnect(t *testing.T) {
	w, a, b, id := imapWorld(t)
	w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	paused, resume := make(chan struct{}), make(chan struct{})
	var first atomic.Bool
	w.fake.Before = func(c providerstest.Call) error {
		if c.Method == "live" && first.CompareAndSwap(false, true) {
			close(paused)
			<-resume
		}
		return nil
	}
	done := pollIn(a, id)
	<-paused
	must(t, b.mb.Disconnect(bg, caller(), id))
	w.clock.Advance(mailboxes.IngestDeadline + time.Second)
	close(resume)
	<-done
	// The session closed: another opens, as one session a mailbox allows.
	src, err := w.fake.Adapter().Open(bg, w.fake.Credential(), &providerstest.Budget{})
	if err != nil {
		t.Fatalf("the step's session was left open: %v", err)
	}
	_ = src.Close()
}

// T93: a resync cut by a step's end resumes from its saved page; checks of
// copies not listed start only once its enumeration completes, each
// deletion with its own evidence; a reset during a resync starts from a
// new baseline and a new reconciliation.
func TestT93AResyncResumes(t *testing.T) {
	w, a, _, id := gmailWorld(t)
	var os []providers.Occurrence
	for i := range 250 {
		os = append(os, w.fake.Add(t, providerstest.Message(i), w.clock.Now()))
	}
	w.settle(a, id, 6)
	w.fake.Delete(t, os[0])
	w.fake.LosePosition(t)
	var order []string
	w.fake.Before = func(c providerstest.Call) error {
		switch c.Method {
		case "enumerate":
			order = append(order, "enumerate:"+c.From.PageToken)
			if len(order) == 2 {
				// The step's end: its deadline passes, and the poll's
				// budget with it (a step out of time lets the poll go on).
				w.clock.Advance(providersync.PollBudget)
			}
		case "evidence":
			order = append(order, "evidence")
		}
		return nil
	}
	w.poll(a, id)
	nonce := readSync(w, a, id).Reconcile.Nonce
	w.settle(a, id, 6)
	sawEvidence := false
	tokens := map[string]int{}
	for _, o := range order {
		if o == "evidence" {
			sawEvidence = true
			continue
		}
		if sawEvidence {
			t.Fatalf("a check ran before the enumeration completed: %v", order)
		}
		tokens[o]++
	}
	for tok, n := range tokens {
		if n > 2 {
			t.Fatalf("page %q read %d times", tok, n)
		}
	}
	if w.stored(a, id, os[0]) || !w.stored(a, id, os[1]) {
		t.Fatal("the resync's checks did not decide on their own evidence")
	}
	// A reset during a resync: a new baseline and a new reconciliation.
	w.fake.LosePosition(t)
	w.fake.Before = nil
	w.poll(a, id)
	if s := readSync(w, a, id); s.Reconcile != nil && s.Reconcile.Nonce == nonce {
		t.Fatal("a reset during a resync kept the old reconciliation")
	}
}

// T137: a Gmail resync's reconciliation checks every claim of the mailbox,
// listed by the enumeration or not; sync deleted during it starts a new
// full recheck; "Catching up" until reconcile is cleared.
func TestT137AGmailReconciliation(t *testing.T) {
	w, a, _, id := gmailWorld(t)
	var os []providers.Occurrence
	for i := range 6 {
		os = append(os, w.fake.Add(t, providerstest.Message(i), w.clock.Now()))
	}
	w.settle(a, id, 3)
	// Two are out of the enumeration's window: never listed, still checked.
	w.fake.Relabel(os[0], "SPAM")
	w.fake.Delete(t, os[1])
	w.fake.LosePosition(t)
	var checks atomic.Int32
	w.fake.Before = func(c providerstest.Call) error {
		if c.Method == "evidence" {
			checks.Add(int32(len(c.Occurrences)))
		}
		return nil
	}
	w.poll(a, id)
	m, err := a.mb.Get(bg, caller(), id)
	must(t, err)
	if s := readSync(w, a, id); s.Reconcile != nil && m.State != contracts.MailboxResyncing {
		t.Fatalf("shown %q while reconciling", m.State)
	}
	// The sync entry lost during the reconciliation: a new full recheck.
	must(t, w.st.Memory.DeleteEntry(bg, inbox.Partition(id), mailboxes.KeySync))
	checks.Store(0)
	w.settle(a, id, 6)
	if s := readSync(w, a, id); s.Reconcile != nil || s.Phase != providersync.PhaseSyncing {
		t.Fatalf("the reconciliation did not end: %+v", s)
	}
	if got := checks.Load(); got < 4 {
		t.Fatalf("%d claims checked by the full recheck", got)
	}
	if w.stored(a, id, os[0]) || w.stored(a, id, os[1]) {
		t.Fatal("a copy the provider no longer holds in an included place was kept")
	}
	for _, o := range os[2:] {
		if !w.stored(a, id, o) {
			t.Fatal("a held copy was deleted without evidence")
		}
	}
}

// T155 and T174: the review's takeover. A publishes a Gmail item and stops
// before Mark; the message moves to trash; B takes the claim over, reads
// TRASH, commits deleting (not excluded), and the deletion's finish
// removes A's item and parts; A resumed: its Mark meets another version and
// fails; a restore is then imported under a new identifier.
func TestT155T174TheReviewsTakeover(t *testing.T) {
	w, a, b, id := gmailWorld(t)
	o := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	mark := w.st.Cut(providersynctest.Match{Step: store.StepEntry, KeyPrefix: inbox.KeySeenProvider, Nth: 2})
	done := pollIn(a, id)
	mark.Wait(t)
	first := w.claim(b, id, o).Message
	if len(w.messages(id)) != 1 {
		t.Fatal("A did not publish its item")
	}
	w.fake.Relabel(o, "TRASH")
	w.clock.Advance(mailboxes.ClaimStale + time.Second)
	w.settle(b, id, 2)
	if len(w.messages(id)) != 0 {
		t.Fatal("B's takeover left A's published item")
	}
	if c := w.claim(b, id, o); c.State != mailboxes.ClaimGone {
		t.Fatalf("claim %+v", c)
	}
	mark.Release()
	<-done
	if c := w.claim(b, id, o); c.State != mailboxes.ClaimGone {
		t.Fatalf("A's stale mark landed: %+v", c)
	}
	w.fake.Relabel(o, "INBOX")
	w.settle(b, id, 2)
	c := w.claim(b, id, o)
	if !w.stored(b, id, o) || c.Message == first {
		t.Fatalf("the restore is not a new copy: %+v", c)
	}
	// The sweep's pass over the deletion's mark leaves the new copy whole.
	w.sweptFully(b)
	if !w.stored(b, id, o) {
		t.Fatal("the sweep's pass over the old mark took the new copy")
	}
}

// T170: unfinished work is never skipped: a unit cut after a claim's
// checking write and before its evidence is read again with the same
// identity and digest: the claim holds no nonce, so it is not skipped; the
// unit waits while it is young and takes it over once stale; the cursor
// stays before the unit until it is decided. A page whose first items are
// too large, found by bytes, cut again and again: no retry fetches their
// bodies again.
func TestT170UnfinishedWorkIsNeverSkipped(t *testing.T) {
	w, a, b, id := gmailWorld(t)
	o := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	w.settle(a, id, 2)
	w.fake.Relabel(o, "TRASH")
	before := readSync(w, a, id).GmailHistory
	ev := 0
	w.fake.Before = func(c providerstest.Call) error {
		if c.Method == "evidence" {
			if ev++; ev == 1 {
				return providers.ErrUnavailable // cut after checking, before evidence
			}
		}
		return nil
	}
	w.poll(a, id)
	if c := w.claim(a, id, o); c.State != mailboxes.ClaimChecking || c.CheckedIn != "" {
		t.Fatalf("claim %+v", c)
	}
	w.poll(b, id)
	if readSync(w, a, id).GmailHistory != before || !w.stored(a, id, o) && w.claim(a, id, o).State != mailboxes.ClaimChecking {
		t.Fatal("the young checking claim was skipped")
	}
	w.clock.Advance(mailboxes.ClaimStale + time.Second)
	w.settle(b, id, 2)
	if w.stored(a, id, o) || readSync(w, a, id).GmailHistory == before {
		t.Fatal("the stale check was not taken over and decided")
	}
	// Too large by bytes, cut again and again: no body read twice.
	big := make([]byte, providers.MaxMessageBytes+1)
	copy(big, providerstest.Message(2))
	var bigs []providers.Occurrence
	for range 3 {
		bigs = append(bigs, w.fake.AddLabelled(big, w.clock.Now(), "INBOX"))
	}
	tail := w.fake.AddLabelled(providerstest.Message(3), w.clock.Now(), "INBOX")
	oneRecord(w)
	// Each step is cut right after a body read whole: the step has its
	// time to write the claim excluded with the unit's nonce, and starts
	// nothing more.
	read := map[providers.Occurrence]int{}
	var rmu sync.Mutex
	w.fake.Before = nil
	w.hooks.set(func(h *hooks) {
		h.raw = func(src providers.Source, ctx ctxT, x providers.Occurrence, buf []byte) (providers.Fetched, error) {
			f, err := src.Raw(ctx, x, buf)
			if err == nil || errors.Is(err, providers.ErrTooLarge) {
				rmu.Lock()
				read[x]++
				rmu.Unlock()
				w.clock.Advance(mailboxes.IngestDeadline - providersync.StepCutoff + time.Second)
			}
			return f, err
		}
	})
	for i := 0; i < 20 && !w.stored(a, id, tail); i++ {
		w.poll(a, id)
		if testing.Verbose() {
			s := readSync(w, a, id)
			t.Logf("poll %d: unit %+v", i, s.Unit)
			for _, o := range bigs {
				c := w.claim(a, id, o)
				if c != nil {
					t.Logf("  %s %s %s", c.State, c.ExcludedWhy, c.CheckedIn)
				}
			}
		}
		w.clock.Advance(mailboxes.ClaimStale)
	}
	if !w.stored(a, id, tail) {
		t.Fatal("the tail was never stored")
	}
	for _, o := range bigs {
		if read[o] > 1 {
			t.Fatalf("a too-large body read whole was fetched again (%d)", read[o])
		}
	}
}

// T19 and T18: every fold# entry deleted, or the sync entry, the grant and
// the schedule put back: at most work done again or a resync; nothing
// stored twice; no copy deleted without fresh evidence; a claim put back
// for a message deleted at the provider and restored: not copied again
// while it lives.
func TestT18T19ReplaysAndLostCursors(t *testing.T) {
	w, a, _, id := graphWorld(t)
	kept := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	gone := w.fake.Add(t, providerstest.Message(2), w.clock.Now())
	w.settle(a, id, 2)
	oldSync, err := w.st.Memory.GetEntry(bg, inbox.Partition(id), mailboxes.KeySync)
	must(t, err)
	oldSched, err := a.ScheduleOf(bg, id)
	must(t, err)
	oldClaim, err := w.st.Memory.GetEntry(bg, inbox.Partition(id), w.claim(a, id, kept).Key)
	must(t, err)
	w.fake.Delete(t, gone)
	for _, e := range entries(w, id, mailboxes.KeyFold) {
		must(t, w.st.Memory.DeleteEntry(bg, inbox.Partition(id), e.Key))
	}
	w.settle(a, id, 6)
	if w.stored(a, id, gone) || !w.stored(a, id, kept) || len(w.messages(id)) != 1 {
		t.Fatal("lost cursors stored twice or deleted without evidence")
	}
	// Put back: an earlier sync and schedule.
	cur, _ := w.st.Memory.GetEntry(bg, inbox.Partition(id), mailboxes.KeySync)
	put := *oldSync
	put.Version = cur.Version
	w.st.SetEntry(put)
	must(t, a.PutScheduleAt(bg, id, oldSched))
	w.settle(a, id, 6)
	if !w.stored(a, id, kept) || len(w.messages(id)) != 1 {
		t.Fatal("a replayed sync stored twice or deleted a copy")
	}
	// A person deletes the kept copy; the claim is put back as it was
	// (stored), the copy gone: never copied again while it lives.
	box, err := a.mb.Open(bg, caller(), id, mailboxes.AccessDeleteMessages)
	must(t, err)
	_, err = inbox.NewReaderAt(w.st, w.clock.Now).Delete(bg, box, []string{w.claim(a, id, kept).Message})
	must(t, err)
	cc, _ := w.st.Memory.GetEntry(bg, inbox.Partition(id), oldClaim.Key)
	back := *oldClaim
	back.Version = cc.Version
	w.st.SetEntry(back)
	w.fake.LosePosition(t)
	w.settle(a, id, 6)
	if n := len(w.messages(id)); n != 0 {
		t.Fatalf("a message whose claim lives was copied again: %d", n)
	}
}

// T105: logs at source: an app password typed where the username goes, a
// failure that carries a token: neither, nor any identifier, address or
// subject, reaches a log line.
func TestT105NothingSecretIsLogged(t *testing.T) {
	w, a, _, id := imapWorld(t)
	box := w.box(a, id)
	g := w.grantOf(a, id)
	g.IMAP.AppPassword = providers.NewSecret("pass word typed")
	w.st.Forbid()
	must(t, a.mb.PutGrant(bg, box, g))
	w.poll(a, id)
	w.poll(a, id)
	a.LogCounts()
	a.Repair(bg)
	logs := w.logs.String()
	for _, secret := range []string{"pass word typed", providerstest.FakeAppPassword, providerstest.FakeIMAPUser, id, account, strings.ToLower(providerstest.FakeIMAPUser)} {
		if strings.Contains(logs, secret) {
			t.Fatalf("a log line holds %q", secret)
		}
	}
	if !strings.Contains(logs, "providersync") {
		t.Fatal("no counts were logged")
	}
}

// T203 and T115 (the engine's half): a refresh's granted scopes, canonical
// and inside the allowlist, are stored in the grant at the version read.
func TestT203T115ScopesStored(t *testing.T) {
	w, a, _, id := connected(t, contracts.MailboxOutlook)
	r := refreshed("")
	r.Refreshed.Scopes = []string{"mail.read", "user.read"}
	w.tokens.answer(r)
	w.poll(a, id, providers.OutcomeOK)
	if g := w.grantOf(a, id); len(g.Scopes) != 2 || g.Scopes[1] != "user.read" {
		t.Fatalf("scopes %v", g.Scopes)
	}
}

// T135 (Graph): a claim left by a dead worker in a delta page keeps the
// folder's cursor before the page until it is taken over.
func TestT135GraphAClaimLeftByADeadWorker(t *testing.T) {
	w, a, b, id := graphWorld(t)
	o := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	cut := w.st.Cut(providersynctest.Match{Step: store.StepRaw})
	done := pollIn(a, id)
	cut.Wait(t)
	cut.Fail(providersynctest.ErrCut)
	<-done
	inbox := func() string {
		for _, c := range readFolds(w, a, id) {
			if c.FolderID == providerstest.GraphInbox {
				return c.Delta
			}
		}
		return ""
	}
	before := inbox()
	w.poll(b, id)
	if inbox() != before {
		t.Fatal("the cursor passed a page whose claim is young")
	}
	w.clock.Advance(mailboxes.ClaimStale + time.Second)
	w.settle(b, id, 2)
	if !w.stored(b, id, o) {
		t.Fatal("the stale claim was not taken over")
	}
}

// T192 and T194 (the safety they assert): a Graph sync lost while a step
// is open, made again by the other enclave: no copy is deleted without its
// own evidence, new mail is imported exactly once, a copy the person
// deleted is not imported again, and a copy kept away whose message is
// deleted for good later goes on its own ErrorItemNotFound.
func TestT192T194ARecreatedGraphSync(t *testing.T) {
	w, a, b, id := graphWorld(t)
	x := w.fake.AddFolder(providerstest.GraphJunk, "")
	kept := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	watched := w.fake.Add(t, providerstest.Message(2), w.clock.Now())
	personal := w.fake.Add(t, providerstest.Message(3), w.clock.Now())
	w.settle(a, id, 2)
	w.fake.Move(watched, x)
	w.settle(a, id, 2)
	box, err := a.mb.Open(bg, caller(), id, mailboxes.AccessDeleteMessages)
	must(t, err)
	_, err = inbox.NewReaderAt(w.st, w.clock.Now).Delete(bg, box, []string{w.claim(a, id, personal).Message})
	must(t, err)
	// A's step stopped after its sync read; sync lost and made again by B.
	paused, resume := make(chan struct{}), make(chan struct{})
	var first atomic.Bool
	w.fake.Before = func(c providerstest.Call) error {
		if c.Method == "live" && first.CompareAndSwap(false, true) {
			close(paused)
			<-resume
		}
		return nil
	}
	done := pollIn(a, id)
	<-paused
	must(t, w.st.Memory.DeleteEntry(bg, inbox.Partition(id), mailboxes.KeySync))
	w.settle(b, id, 2)
	w.fake.Move(watched, providerstest.GraphArchive)
	fresh := w.fake.Add(t, providerstest.Message(4), w.clock.Now())
	close(resume)
	<-done
	w.settle(a, id, 3)
	w.settle(b, id, 3)
	if !w.stored(a, id, kept) || !w.stored(a, id, watched) || !w.stored(a, id, fresh) {
		t.Fatal("a copy was deleted without its own evidence, or new mail lost")
	}
	if w.copiesOf(id, nil) != 3 {
		t.Fatalf("%d copies: something imported twice or the person's delete undone", w.copiesOf(id, nil))
	}
	w.fake.Delete(t, watched)
	w.passHour(a, id)
	w.passHour(a, id)
	if w.stored(a, id, watched) {
		t.Fatal("the watched copy was not mirrored on its own evidence")
	}
}

// T179 (the slots): a unit's check of a held copy writes its nonce in
// checked_in; a reconciliation's check of the same claim then carries it
// through its checking write and its return to stored, and adds its own in
// reconciled_in; neither pass erases the other's proof.
func TestT179TheProofSlots(t *testing.T) {
	w, a, _, id := gmailWorld(t)
	o := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	w.settle(a, id, 2)
	// An entry whose labels are unknown: the held copy is checked.
	w.hooks.set(func(h *hooks) {
		h.live = func(src providers.Source, ctx ctxT, r providers.LiveRequest) (providers.Page, error) {
			p, err := src.Live(ctx, r)
			for i := range p.Units {
				for j := range p.Units[i].Changes {
					p.Units[i].Changes[j].Class = providers.ClassUnknown
					p.Units[i].Changes[j].Labels = nil
				}
			}
			return p, err
		}
	})
	w.fake.Relabel(o, "INBOX", "STARRED")
	w.settle(a, id, 2)
	unit := w.claim(a, id, o)
	if unit.State != mailboxes.ClaimStored || unit.CheckedIn == "" {
		t.Fatalf("the unit's check left no proof: %+v", unit)
	}
	w.hooks.set(func(h *hooks) { h.live = nil })
	w.fake.LosePosition(t)
	w.settle(a, id, 4)
	rec := w.claim(a, id, o)
	if rec.CheckedIn != unit.CheckedIn || rec.ReconciledIn == "" || rec.Message != unit.Message {
		t.Fatalf("the reconciliation erased the unit's proof: %+v → %+v", unit, rec)
	}
	// And a later unit's check carries the reconciliation's proof.
	w.hooks.set(func(h *hooks) {
		h.live = func(src providers.Source, ctx ctxT, r providers.LiveRequest) (providers.Page, error) {
			p, err := src.Live(ctx, r)
			for i := range p.Units {
				for j := range p.Units[i].Changes {
					p.Units[i].Changes[j].Class, p.Units[i].Changes[j].Labels = providers.ClassUnknown, nil
				}
			}
			return p, err
		}
	})
	w.fake.Relabel(o, "INBOX")
	w.settle(a, id, 2)
	again := w.claim(a, id, o)
	if again.ReconciledIn != rec.ReconciledIn || again.CheckedIn == rec.CheckedIn {
		t.Fatalf("a unit's check erased the reconciliation's proof: %+v → %+v", rec, again)
	}
}

// T194 (the store): a PutEntry at version V succeeds against an entry
// deleted and made again that has reached V; only DeleteEntryAt compares
// the value, which is why choice 54 is a limit.
func TestT194TheStoreComparesOnlyTheVersion(t *testing.T) {
	m := store.NewMemory()
	e := &store.Entry{Partition: "p", Key: "sync", Value: []byte("a")}
	must(t, m.PutEntry(bg, e))
	must(t, m.PutEntry(bg, e))
	stale := *e // read at version 2
	must(t, m.DeleteEntry(bg, "p", "sync"))
	n := &store.Entry{Partition: "p", Key: "sync", Value: []byte("b")}
	must(t, m.PutEntry(bg, n))
	must(t, m.PutEntry(bg, n)) // the new incarnation reaches version 2
	write := stale
	write.Value = []byte("stale")
	if err := m.PutEntry(bg, &write); err != nil {
		t.Fatalf("a stale write at a reused version: %v (choice 54 says it lands)", err)
	}
	if err := m.DeleteEntryAt(bg, &stale); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("DeleteEntryAt compared only the version: %v", err)
	}
}

// Entries that do not open (written by anyone without the mailbox's key,
// or moved): a sync is read as lost and made again with a reset, a fold#
// as a lost cursor, an away# as nothing to decide; a schedule that does
// not open is no schedule; no copy is deleted for any of it.
func TestEntriesThatDoNotOpen(t *testing.T) {
	for _, kind := range []contracts.MailboxKind{contracts.MailboxGmail, contracts.MailboxOutlook, contracts.MailboxIMAP} {
		t.Run(string(kind), func(t *testing.T) {
			w := newWorld(t, kind)
			w.history = 0
			a := w.enclave()
			w.fill()
			id := w.connect(a)
			w.settle(a, id, 2)
			o := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
			w.settle(a, id, 2)
			if kind == contracts.MailboxOutlook {
				sub := w.fake.AddFolder(providerstest.GraphJunk, "")
				w.fake.Move(o, sub)
				w.settle(a, id, 2)
			}
			for _, prefix := range []string{mailboxes.KeySync, mailboxes.KeyFold, mailboxes.KeyAway} {
				for _, e := range entries(w, id, prefix) {
					e.Value = []byte(`{"sealed":"AAAA"}`)
					w.st.SetEntry(e)
				}
			}
			w.clock.Advance(providersync.AwayEvery)
			w.settle(a, id, 6)
			if !w.stored(a, id, o) {
				t.Fatal("an entry that does not open led to a deletion")
			}
			if s := readSync(w, a, id); s == nil || s.Reconcile != nil {
				t.Fatalf("the sync was not made again and reconciled: %+v", s)
			}
			// A schedule that does not open.
			ent, err := w.st.Memory.GetEntry(bg, providersync.SchedulePartition(id), id)
			must(t, err)
			ent.Value = []byte(`{"sealed":"AAAA"}`)
			w.st.SetEntry(*ent)
			if _, err := a.ScheduleOf(bg, id); !errors.Is(err, providersync.ErrCodec) {
				t.Fatalf("a schedule that does not open: %v", err)
			}
			a.Repair(bg)
			_, _, err = a.SyncView(bg, w.box(a, id).Box, kind)
			must(t, err)
		})
	}
}

// Provider answers that break the seam's shape (an Evidence of another
// occurrence, too few answers, a record id that is not one) end the step:
// nothing is decided on them.
func TestMalformedAnswersDecideNothing(t *testing.T) {
	w, a, _, id := gmailWorld(t)
	o := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	w.settle(a, id, 2)
	w.fake.Relabel(o, "TRASH")
	w.hooks.set(func(h *hooks) {
		h.evidence = func(src providers.Source, ctx ctxT, s providers.Scope, os []providers.Occurrence) ([]providers.Evidence, error) {
			return []providers.Evidence{{Occurrence: providers.Occurrence{Kind: contracts.MailboxGmail, ID: "other"}, Fact: providers.FactNotFound, Proof: providers.ProofNotFound}}, nil
		}
	})
	w.settle(a, id, 2)
	if w.copiesOf(id, nil) != 1 {
		t.Fatal("an answer about another occurrence deleted a copy")
	}
	w.hooks.set(func(h *hooks) {
		h.evidence = nil
		h.live = func(src providers.Source, ctx ctxT, r providers.LiveRequest) (providers.Page, error) {
			return providers.Page{Units: []providers.Unit{{ID: "not-a-number"}}, Done: true}, nil
		}
	})
	if got := w.poll(a, id); got != providers.OutcomeUnavailable {
		t.Fatalf("a record id that is not one: %q", got)
	}
	w.hooks.set(func(h *hooks) { h.live = nil })
	w.clock.Advance(time.Hour)
	w.settle(a, id, 2)
	if w.stored(a, id, o) {
		t.Fatal("the trashed message was not deleted once the answers were sound")
	}
}

// T41 and T94 (Gmail's backfill), F4 of the review of #310: a listed
// message whose historyId is not given is decided by its date under the
// admission rule, as every listed message is: one from before connecting
// is history, never left to a live stream that will not bring it; one with
// no date either is not admitted, and not counted as copied.
func TestABackfillDecidesAnUnknownHistoryIDByDate(t *testing.T) {
	w := newWorld(t, contracts.MailboxGmail)
	w.history = 30
	a := w.enclave()
	w.fill()
	o := w.fake.Add(t, providerstest.Message(1), w.clock.Now().AddDate(0, 0, -1))
	undated := w.fake.Add(t, providerstest.Message(2), w.clock.Now().AddDate(0, 0, -2))
	id := w.connect(a)
	w.hooks.set(func(h *hooks) {
		h.raw = func(src providers.Source, ctx ctxT, x providers.Occurrence, buf []byte) (providers.Fetched, error) {
			f, err := src.Raw(ctx, x, buf)
			f.HistoryID = 0
			if x.ID == undated.ID {
				f.Date = time.Time{}
			}
			return f, err
		}
	})
	w.settle(a, id, 3)
	if !w.stored(a, id, o) {
		t.Fatalf("a message from before connecting with no historyId was lost: %+v", w.claim(a, id, o))
	}
	if w.stored(a, id, undated) {
		t.Fatal("a message with neither a historyId nor a date was admitted")
	}
	if s := readSync(w, a, id); s.Import.Stored != 1 {
		t.Fatalf("counts %+v", s.Import)
	}
}

// An import the provider answers does not exist is gone, terminal; with
// Graph's notFoundIsEvidence false a stale import's 404 deletes nothing a
// stopped writer may have published.
func TestAnImportThatIsNotFound(t *testing.T) {
	w, a, _, id := gmailWorld(t)
	o := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	w.hooks.set(func(h *hooks) {
		h.raw = func(providers.Source, ctxT, providers.Occurrence, []byte) (providers.Fetched, error) {
			return providers.Fetched{}, providers.ErrNotFound
		}
	})
	w.settle(a, id, 2)
	if c := w.claim(a, id, o); c == nil || c.State != mailboxes.ClaimGone {
		t.Fatalf("claim %+v", c)
	}
	// Graph, a live addition whose parent is not placed: not terminal.
	g, ga, _, gid := graphWorld(t)
	go1 := g.fake.Add(t, providerstest.Message(2), g.clock.Now())
	g.hooks.set(func(h *hooks) {
		h.evidence = func(src providers.Source, ctx ctxT, s providers.Scope, os []providers.Occurrence) ([]providers.Evidence, error) {
			out := make([]providers.Evidence, len(os))
			for i, x := range os {
				out[i] = providers.Evidence{Occurrence: x, Fact: providers.FactPresent, Parent: "a folder nobody listed"}
			}
			return out, nil
		}
	})
	g.settle(ga, gid, 2)
	if c := g.claim(ga, gid, go1); c == nil || c.State != mailboxes.ClaimImporting {
		t.Fatalf("an addition its listing does not place: %+v", c)
	}
	// Then its parent answers 404 ErrorItemNotFound: gone.
	g.hooks.set(func(h *hooks) {
		h.evidence = func(src providers.Source, ctx ctxT, s providers.Scope, os []providers.Occurrence) ([]providers.Evidence, error) {
			out := make([]providers.Evidence, len(os))
			for i, x := range os {
				out[i] = providers.Evidence{Occurrence: x, Fact: providers.FactNotFound, Proof: providers.ProofNotFound}
			}
			return out, nil
		}
	})
	g.clock.Advance(mailboxes.ClaimStale + time.Second)
	g.settle(ga, gid, 2)
	if c := g.claim(ga, gid, go1); c == nil || c.State != mailboxes.ClaimGone && c.State != mailboxes.ClaimDeleting {
		t.Fatalf("an addition answered 404: %+v", c)
	}
}

// NoticeCurrent says false for a mailbox that ended, of another account,
// without a grant, mended or broken again; true only for the same break.
func TestNoticeCurrent(t *testing.T) {
	w, a, b, id := connected(t, contracts.MailboxGmail)
	if _, err := a.NoticeCurrent(bg, notices.Notice{Kind: notices.KindReceiptsIncident}); !errors.Is(err, notices.ErrInvalid) {
		t.Fatal("another kind")
	}
	w.tokens.err = providers.ErrInvalidGrant
	w.poll(a, id)
	g := w.grantOf(a, id)
	n := providersync.ReauthNotice(account, id, w.kind, g.BreakID, g.BrokenWhy, w.clock.Now())
	if ok, err := b.NoticeCurrent(bg, n); !ok || err != nil {
		t.Fatalf("the same break: %v %v", ok, err)
	}
	other := n
	other.Account = "acc_other"
	if ok, _ := b.NoticeCurrent(bg, other); ok {
		t.Fatal("another account's mailbox")
	}
	again := providersync.ReauthNotice(account, id, w.kind, "ffffffffffffffffffffffffffffffff", g.BrokenWhy, w.clock.Now())
	if ok, _ := b.NoticeCurrent(bg, again); ok {
		t.Fatal("another break")
	}
	must(t, w.st.Memory.DeleteEntry(bg, inbox.Partition(id), mailboxes.KeyGrant))
	if ok, err := b.NoticeCurrent(bg, n); ok || err != nil {
		t.Fatalf("no grant: %v %v", ok, err)
	}
	must(t, a.mb.Disconnect(bg, caller(), id))
	if ok, err := b.NoticeCurrent(bg, n); ok || err != nil {
		t.Fatalf("ended: %v %v", ok, err)
	}
}

// What the person sees: backoff while the schedule's backoff runs.
func TestTheViewShowsBackoff(t *testing.T) {
	w, a, _, id := gmailWorld(t)
	w.fake.Before = func(c providerstest.Call) error {
		if c.Method == "live" {
			return providers.Throttled(time.Hour)
		}
		return nil
	}
	w.poll(a, id)
	m, err := a.mb.Get(bg, caller(), id)
	must(t, err)
	if m.State != contracts.MailboxBackoff || m.Sync.BackoffUntil.IsZero() {
		t.Fatalf("shown %q", m.State)
	}
}

// Three 403s in a row break the grant; a refresh answering no access token
// is unavailable; an engine without Tokens reads no Gmail; an IMAP host
// that left the closed list is off.
func TestMoreStepOutcomes(t *testing.T) {
	w, a, _, id := connected(t, contracts.MailboxOutlook)
	w.fake.Before = func(c providerstest.Call) error { return providers.ErrForbidden }
	for range 3 {
		w.poll(a, id)
	}
	if g := w.grantOf(a, id); g.State != mailboxes.GrantBroken || g.BrokenWhy != providers.WhyForbidden {
		t.Fatalf("grant %+v", g)
	}
	w2, a2, _, id2 := connected(t, contracts.MailboxGmail)
	w2.tokens.answer(providerstest.TokenAnswer{Refreshed: providers.Refreshed{ExpiresAt: start.AddDate(1, 0, 0)}})
	if got := w2.poll(a2, id2); got != providers.OutcomeUnavailable {
		t.Fatalf("no access token: %q", got)
	}
	noTokens := w2.enclaveWith(func(c *providersync.Config) { c.Tokens = nil })
	if got := w2.poll(noTokens, id2); got != providers.OutcomeOff {
		t.Fatalf("no Tokens: %q", got)
	}
	w3 := newWorld(t, contracts.MailboxIMAP)
	a3 := w3.enclave()
	w3.fill()
	id3 := w3.connect(a3)
	off := w3.enclaveWith(func(c *providersync.Config) { c.IMAPHosts = nil })
	if got := w3.poll(off, id3); got != providers.OutcomeOff {
		t.Fatalf("a host off the list: %q", got)
	}
}

// T97 (the engine's half): what webhooks select. Mail from the live stream,
// delayed mail and mail dated after connecting found by a resync are
// stored with origin live; history is history; each store hints the
// webhooks' queue.
func TestT97OriginsForWebhooks(t *testing.T) {
	w := newWorld(t, contracts.MailboxGmail)
	w.history = 30
	a := w.enclave()
	w.fill()
	old := w.fake.Add(t, providerstest.Message(1), w.clock.Now().AddDate(0, 0, -3))
	id := w.connect(a)
	live := w.fake.Add(t, providerstest.Message(2), w.clock.Now().AddDate(0, 0, -5)) // delayed, from the live stream
	w.settle(a, id, 4)
	w.fake.LosePosition(t)
	afterConnect := w.fake.AddLabelled(providerstest.Message(3), w.clock.Now(), "INBOX")
	// Found by the reset's enumeration, not the live stream: dated after
	// connecting, so live.
	w.hooks.set(func(h *hooks) {
		h.live = func(src providers.Source, ctx ctxT, r providers.LiveRequest) (providers.Page, error) {
			p, err := src.Live(ctx, r)
			for i := range p.Units {
				var keep []providers.Change
				for _, c := range p.Units[i].Changes {
					if c.Occurrence != afterConnect {
						keep = append(keep, c)
					}
				}
				p.Units[i].Changes = keep
			}
			return p, err
		}
	})
	w.settle(a, id, 6)
	box, err := a.mb.Open(bg, caller(), id, mailboxes.AccessReadMessage)
	must(t, err)
	reader := inbox.NewReaderAt(w.st, w.clock.Now)
	for o, history := range map[providers.Occurrence]bool{old: true, live: false, afterConnect: false} {
		c := w.claim(a, id, o)
		if c == nil || c.State != mailboxes.ClaimStored {
			t.Fatalf("%v not stored: %+v", o, c)
		}
		got, err := reader.History(bg, box, c.Message)
		must(t, err)
		if got != history {
			t.Errorf("%v: history %v, want %v", o, got, history)
		}
	}
}

// T161 and T181 (the engine's half): a raw import holds its class's
// reservation from before its body is read until Store returns; a message
// whose header block passes its bound is too complex, refused before DKIM
// and the parser, its claim excluded and counted, no item written.
func TestT161T181TheRawStage(t *testing.T) {
	w, a, _, id := gmailWorld(t)
	held := -1
	w.hooks.set(func(h *hooks) {
		h.raw = func(src providers.Source, ctx ctxT, o providers.Occurrence, buf []byte) (providers.Fetched, error) {
			held, _ = a.pool.Held(providersync.ClassRaw)
			return src.Raw(ctx, o, buf)
		}
	})
	var b strings.Builder
	b.WriteString("From: a@example.org\r\nTo: b@example.org\r\nSubject: wide\r\n")
	field := "X-Pad: " + strings.Repeat("a", 15000) + "\r\n"
	for b.Len() < inbox.MaxHeaderBytes+len(field) {
		b.WriteString(field)
	}
	b.WriteString("\r\nbody\r\n")
	o := w.fake.Add(t, []byte(b.String()), w.clock.Now())
	w.settle(a, id, 2)
	if held != 1 {
		t.Fatalf("%d raw reservations held while the body was read, want 1", held)
	}
	c := w.claim(a, id, o)
	if c == nil || c.State != mailboxes.ClaimExcluded || c.ExcludedWhy != mailboxes.ExcludedTooComplex || len(w.messages(id)) != 0 {
		t.Fatalf("claim %+v, %d copies", c, len(w.messages(id)))
	}
	if s := readSync(w, a, id); s.TooComplex != 1 {
		t.Fatalf("too_complex %d", s.TooComplex)
	}
	if n, _ := a.pool.Held(providersync.ClassRaw); n != 0 {
		t.Fatal("the reservation outlived the import")
	}
}

// A step whose deadline passes after a page was read moves its cursor in
// memory but writes nothing: no store call is made after the deadline.
func TestNoWriteAfterTheDeadline(t *testing.T) {
	w, a, _, id := gmailWorld(t)
	for i := range 3 {
		w.fake.AddExcluded(t, providerstest.Message(i), w.clock.Now())
	}
	// The deadline passes while the last record's claim is read: the
	// cursor moves in memory, and the end write is past the deadline.
	reads := 0
	saved := w.st.Interrupt
	w.st.Interrupt = func(ctx ctxT, step store.Step, partition, key string) error {
		if step == store.StepRead && strings.HasPrefix(key, inbox.KeySeenProvider) {
			if reads++; reads == 3 {
				// Past the step's deadline and the poll's budget, so no
				// later step of this poll writes it either.
				w.clock.Advance(providersync.PollBudget)
			}
		}
		return saved(ctx, step, partition, key)
	}
	before := readSync(w, a, id).GmailHistory
	w.poll(a, id)
	w.st.Interrupt = saved
	if reads < 3 {
		t.Fatalf("%d claim reads", reads)
	}
	if n := w.st.Late(); n != 0 {
		t.Fatalf("%d store calls after the deadline", n)
	}
	if readSync(w, a, id).GmailHistory != before {
		t.Fatal("a cursor was written after the deadline")
	}
}

// L1: a step whose end sync write fails keeps the away# entry it would
// have handed off.
func TestAFailedEndWriteKeepsTheEntry(t *testing.T) {
	w, a, _, id := graphWorld(t)
	o := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	w.settle(a, id, 2)
	w.fake.Move(o, providerstest.GraphArchive) // a live, included folder
	// The removal's step: its claim back stored, then its end sync write
	// fails.
	cut := w.st.Cut(providersynctest.Match{Step: store.StepEntry, KeyPrefix: mailboxes.KeySync})
	done := pollIn(a, id)
	cut.Wait(t)
	cut.Fail(store.ErrConflict)
	<-done
	if len(w.away(id)) != 1 {
		t.Fatalf("%d away# entries after a failed end write, want the one kept", len(w.away(id)))
	}
	if !w.stored(a, id, o) {
		t.Fatal("not kept")
	}
}

// A poll finds the schedule's lease held by another holder and does
// nothing, whatever admission saw.
func TestAPollKeepsAHeldLease(t *testing.T) {
	w, a, _, id := gmailWorld(t)
	w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	s, _ := a.ScheduleOf(bg, id)
	s.NextDue = w.clock.Now()
	s.Lease = &providersync.Lease{Holder: "another", Until: w.clock.Now().Add(providersync.LeaseFor)}
	must(t, a.PutScheduleAt(bg, id, s))
	calls := len(w.fake.Calls())
	a.PollQueued(bg, id)
	if len(w.fake.Calls()) != calls || len(w.messages(id)) != 0 {
		t.Fatal("a poll ran under another holder's lease")
	}
}

// T207: with notFoundIsEvidence false, a stale import's 404 never deletes
// what its stopped writer published.
func TestAStaleImportsNotEvidence404(t *testing.T) {
	w, a, b, id := graphWorld(t)
	w.fake.SetCapabilities(providers.Capabilities{WellKnownIsEvidence: true})
	o := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	mark := w.st.Cut(providersynctest.Match{Step: store.StepEntry, KeyPrefix: inbox.KeySeenProvider, Nth: 2})
	done := pollIn(a, id)
	mark.Wait(t)
	mark.Fail(providersynctest.ErrCut) // A published its item and died
	<-done
	if len(w.messages(id)) != 1 {
		t.Fatal("A did not publish")
	}
	w.hooks.set(func(h *hooks) {
		h.raw = func(providers.Source, ctxT, providers.Occurrence, []byte) (providers.Fetched, error) {
			return providers.Fetched{}, providers.ErrNotFound
		}
		h.evidence = func(src providers.Source, ctx ctxT, s providers.Scope, os []providers.Occurrence) ([]providers.Evidence, error) {
			out := make([]providers.Evidence, len(os))
			for i, x := range os {
				out[i] = providers.Evidence{Occurrence: x, Fact: providers.FactNotFound, Proof: providers.ProofNotFound}
			}
			return out, nil
		}
	})
	w.clock.Advance(mailboxes.ClaimStale + time.Second)
	w.settle(b, id, 2)
	_ = o
	if len(w.messages(id)) != 1 {
		t.Fatal("a 404 that is not evidence deleted what a stopped writer published")
	}
}

// T43 (IMAP): a known size over 25 MiB is not fetched; its claim, written
// excluded too large, counts it once (the counts' ruling), and a slice
// read again decides it the same way.
func TestT43IMAPKnownSize(t *testing.T) {
	w, a, _, id := imapWorld(t)
	big := make([]byte, providers.MaxMessageBytes+1)
	copy(big, providerstest.Message(1))
	o := w.fake.Add(t, big, w.clock.Now())
	next := w.fake.Add(t, providerstest.Message(2), w.clock.Now())
	raws := 0
	w.fake.Before = func(c providerstest.Call) error {
		if c.Method == "raw" {
			raws++
		}
		return nil
	}
	w.settle(a, id, 3)
	c := w.claim(a, id, o)
	if raws != 1 || c == nil || c.State != mailboxes.ClaimExcluded || c.ExcludedWhy != mailboxes.ExcludedTooLarge || !w.stored(a, id, next) {
		t.Fatalf("%d bodies read; claim %+v", raws, w.claim(a, id, o))
	}
	if c := mailboxCounts(w, a, id); c.TooLarge != 1 {
		t.Fatalf("too_large %d", c.TooLarge)
	}
}

// An IMAP backfill: a UIDVALIDITY changed under it resets the folder; an
// answer past its bound halves the next slice; a folder gone ends it; a
// bound of the history import stops admitting history.
func TestIMAPBackfills(t *testing.T) {
	w := newWorld(t, contracts.MailboxIMAP)
	w.history = 30
	a := w.enclave()
	w.fill()
	for i := range 60 {
		w.fake.Add(t, providerstest.Message(i), w.clock.Now().AddDate(0, 0, -1))
	}
	id := w.connect(a)
	var mode atomic.Int32
	w.hooks.set(func(h *hooks) {
		h.enumerate = func(src providers.Source, ctx ctxT, r providers.EnumerateRequest) (providers.Page, error) {
			switch mode.Swap(0) {
			case 1:
				return providers.Page{}, providers.ErrPageTooLarge
			case 2:
				return providers.Page{}, providers.ErrNotFound
			case 3:
				return providers.Page{}, providers.ErrReset
			}
			r.Limit = min(r.Limit, 5)
			return src.Enumerate(ctx, r)
		}
	})
	w.poll(a, id) // the baseline
	for _, m := range []int32{1, 2, 3} {
		mode.Store(m)
		w.poll(a, id)
		w.clock.Advance(providersync.PollEvery)
	}
	w.settle(a, id, 30)
	if n := len(w.messages(id)); n != 60 {
		t.Fatalf("%d copies after the backfill's failures", n)
	}
	// A bound reached: history no longer admitted.
	w2 := newWorld(t, contracts.MailboxIMAP)
	w2.history = 30
	a2 := w2.enclave()
	w2.fill()
	o2 := w2.fake.Add(t, providerstest.Message(1), w2.clock.Now().AddDate(0, 0, -1))
	id2 := w2.connect(a2)
	var first atomic.Bool
	w2.hooks.set(func(h *hooks) {
		h.enumerate = func(src providers.Source, ctx ctxT, r providers.EnumerateRequest) (providers.Page, error) {
			if first.CompareAndSwap(false, true) {
				return providers.Page{}, providers.ErrUnavailable // the import began, then stalled
			}
			return src.Enumerate(ctx, r)
		}
	})
	w2.poll(a2, id2)
	w2.clock.Advance(providersync.HistoryTimeMax)
	w2.settle(a2, id2, 3)
	if w2.stored(a2, id2, o2) {
		t.Fatal("history admitted past a bound")
	}
}

// Gmail: a page token that no longer works restarts the listing; more than
// CursorEveryRecords records with nothing to do are passed with the cursor
// written on the way; an unknown class in a fetched message stores nothing
// and its unit waits.
func TestGmailListings(t *testing.T) {
	w, a, _, id := gmailWorld(t)
	for i := range providersync.CursorEveryRecords + 20 {
		w.fake.AddExcluded(t, providerstest.Message(i), w.clock.Now())
	}
	var refused atomic.Int32
	w.hooks.set(func(h *hooks) {
		h.live = func(src providers.Source, ctx ctxT, r providers.LiveRequest) (providers.Page, error) {
			if r.From.PageToken != "" && refused.CompareAndSwap(0, 1) {
				return providers.Page{}, providers.ErrInvalid
			}
			r.Limit = min(r.Limit, 60)
			return src.Live(ctx, r)
		}
	})
	w.settle(a, id, 2)
	if refused.Load() != 1 {
		t.Fatal("no page token was refused")
	}
	head := readSync(w, a, id).GmailHistory
	src, _ := w.fake.Adapter().Open(bg, w.fake.Credential(), &providerstest.Budget{})
	p, _ := src.Baseline(bg, providers.Scope{Kind: contracts.MailboxGmail})
	if head != p.HistoryID {
		t.Fatalf("cursor %d, head %d", head, p.HistoryID)
	}
	// An unknown class in a fetched message.
	o := w.fake.Add(t, providerstest.Message(999), w.clock.Now())
	w.hooks.set(func(h *hooks) {
		h.raw = func(src providers.Source, ctx ctxT, x providers.Occurrence, buf []byte) (providers.Fetched, error) {
			f, err := src.Raw(ctx, x, buf)
			f.Class = providers.ClassUnknown
			return f, err
		}
	})
	w.poll(a, id)
	if c := w.claim(a, id, o); c == nil || c.State != mailboxes.ClaimImporting {
		t.Fatalf("an unknown class was decided: %+v", c)
	}
	// The backfill's token refused.
	w2 := newWorld(t, contracts.MailboxGmail)
	w2.history = 30
	a2 := w2.enclave()
	w2.fill()
	for i := range 5 {
		w2.fake.Add(t, providerstest.Message(i), w2.clock.Now().AddDate(0, 0, -1))
	}
	id2 := w2.connect(a2)
	var listRefused atomic.Int32
	w2.hooks.set(func(h *hooks) {
		h.enumerate = func(src providers.Source, ctx ctxT, r providers.EnumerateRequest) (providers.Page, error) {
			if r.From.PageToken != "" && listRefused.CompareAndSwap(0, 1) {
				return providers.Page{}, providers.ErrInvalid
			}
			r.Limit = 2
			return src.Enumerate(ctx, r)
		}
	})
	w2.settle(a2, id2, 6)
	if listRefused.Load() != 1 || len(w2.messages(id2)) != 5 {
		t.Fatalf("refused %d, %d copies", listRefused.Load(), len(w2.messages(id2)))
	}
}

// Graph: a live delta of more than a page, and a folder that answers not
// found.
func TestGraphPagesAndAFolderGone(t *testing.T) {
	w, a, _, id := graphWorld(t)
	for i := range providers.GraphPageSize + 30 {
		w.fake.Add(t, providerstest.Message(i), w.clock.Now())
	}
	w.settle(a, id, 20)
	if n := len(w.messages(id)); n != providers.GraphPageSize+30 {
		t.Fatalf("%d copies", n)
	}
	w.hooks.set(func(h *hooks) {
		h.live = func(providers.Source, ctxT, providers.LiveRequest) (providers.Page, error) {
			return providers.Page{}, providers.ErrNotFound
		}
	})
	w.poll(a, id)
	if n := len(w.messages(id)); n != providers.GraphPageSize+30 {
		t.Fatal("a folder answering not found deleted a copy")
	}
}

// Failing reads of the due index skip a pass's scan, decide nothing.
func TestTheDueIndexFailing(t *testing.T) {
	w, a, _, id := gmailWorld(t)
	saved := w.st.Interrupt
	w.st.Interrupt = func(ctx ctxT, step store.Step, partition, key string) error {
		if strings.HasPrefix(partition, providersync.PartitionDue) {
			return errors.New("the index is down")
		}
		return saved(ctx, step, partition, key)
	}
	w.clock.Advance(providersync.PollEvery + providersync.PollJitter)
	passes(true, a)
	if a.Counts()["scan_failed"] == 0 {
		t.Fatal("a failed scan was not counted")
	}
	w.st.Interrupt = saved
	passes(false, a)
	if s, _ := a.ScheduleOf(bg, id); s.LastOK.Before(w.clock.Now().Add(-time.Minute)) {
		t.Fatal("not polled once the index answered")
	}
	// A due entry that does not open is deleted; one whose schedule is
	// gone too.
	ent := store.Entry{Partition: providersync.DuePartition(w.clock.Now()), Key: fakeID(7), Value: []byte("{}")}
	w.st.SetEntry(ent)
	must(t, a.Schedule(bg, fakeID(8), contracts.MailboxGmail))
	must(t, a.Unschedule(bg, fakeID(8)))
	passes(false, a)
	if _, err := w.st.Memory.GetEntry(bg, ent.Partition, ent.Key); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("a due entry that does not open was kept")
	}
	if _, err := w.st.Memory.GetEntry(bg, ent.Partition, fakeID(8)); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("a due entry without a schedule was kept")
	}
}

// More of the engine's refusals, each on its own: a poll whose pages
// cannot be reserved ends busy; an IMAP failure domain at its two sessions
// ends a poll busy; an engine without a queue breaks a grant and queues
// nothing; the repair skips an identifier off its shape and drops the
// schedule of a mailbox still indexed whose list closed.
func TestMoreRefusals(t *testing.T) {
	w, a, _, id := gmailWorld(t)
	w.clock.setAuto(false)
	var held []func()
	for range providersync.PageReservations {
		r, err := a.pool.Reserve(bg, providersync.ClassPages)
		must(t, err)
		held = append(held, r)
	}
	done := pollIn(a, id)
	for i := 0; i < 50 && len(done) == 0; i++ {
		time.Sleep(time.Millisecond)
		w.clock.Advance(time.Second)
	}
	if got := <-done; got != providers.OutcomeBusy {
		t.Fatalf("pages not reserved: %q", got)
	}
	for _, r := range held {
		r()
	}
	w.clock.setAuto(true)

	wi, ai, _, idi := imapWorld(t)
	r1, err := ai.IMAPTrial(bg, providerstest.FakeIMAPHost)
	must(t, err)
	r2, err := ai.IMAPTrial(bg, providerstest.FakeIMAPHost)
	must(t, err)
	if got := wi.poll(ai, idi); got != providers.OutcomeBusy {
		t.Fatalf("a failure domain at its sessions: %q", got)
	}
	r1()
	r2()

	wn := newWorld(t, contracts.MailboxGmail)
	an := wn.enclaveWith(func(c *providersync.Config) { c.Notices = nil })
	wn.fill()
	idn := wn.connect(an)
	wn.tokens.err = providers.ErrInvalidGrant
	wn.poll(an, idn)
	if g := wn.grantOf(an, idn); g.State != mailboxes.GrantBroken || g.Noticed {
		t.Fatalf("grant %+v", g)
	}

	wr, ar, _, idr := gmailWorld(t)
	ar2 := wr.enclaveWith(func(c *providersync.Config) {
		c.Index = func(ctx ctxT, after string, limit int) ([]string, error) {
			if after == "" {
				return []string{"not-an-id", idr}, nil
			}
			return nil, nil
		}
	})
	// The list closes and the removal stops before ending the mailbox.
	cut := wr.st.Cut(providersynctest.Match{Step: store.StepRecord, KeyPrefix: "record#mailbox-"})
	go func() { _ = ar.mb.RemoveAccount(bg, account) }()
	cut.Wait(t)
	cut.Fail(errors.New("stopped"))
	ar2.Repair(bg)
	if _, err := ar2.ScheduleOf(bg, idr); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("the repair kept the schedule of a mailbox whose list closed")
	}
}

// T194's ErrExists: two enclaves find sync missing at once; the second's
// recreation answers ErrExists, and it reads the other's and goes on.
func TestTwoEnclavesRemakeSync(t *testing.T) {
	w, a, b, id := gmailWorld(t)
	w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	w.settle(a, id, 2)
	must(t, w.st.Memory.DeleteEntry(bg, inbox.Partition(id), mailboxes.KeySync))
	// A's recreation waits until B has made it.
	cut := w.st.Cut(providersynctest.Match{Step: store.StepEntry, KeyPrefix: mailboxes.KeySync})
	done := pollIn(a, id)
	cut.Wait(t)
	w.poll(b, id)
	cut.Release()
	<-done
	w.settle(a, id, 4)
	if s := readSync(w, a, id); s == nil || s.Reconcile != nil {
		t.Fatalf("sync %+v", s)
	}
	if n := len(w.messages(id)); n != 1 {
		t.Fatalf("%d copies", n)
	}
}

// T154: a claim read less than IngestDeadline plus ClockSkew before its
// expiry gets no transition: its copy expired a day before.
func TestT154NoTransitionNearExpiry(t *testing.T) {
	w, a, _, id := gmailWorld(t)
	o := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	w.settle(a, id, 2)
	c := w.claim(a, id, o)
	w.clock.Advance(c.ExpiresAt.Add(providersync.ClaimLifeAfterCopy).Sub(w.clock.Now()) - mailboxes.IngestDeadline)
	w.fake.Relabel(o, "TRASH")
	before := w.claim(a, id, o)
	w.poll(a, id)
	if after := w.claim(a, id, o); after == nil || after.Version != before.Version {
		t.Fatalf("a transition near the claim's expiry: %+v → %+v", before, after)
	}
}

// Graph: a folder marked gone that is listed again loses its mark; one of
// two fold# lost resets the other's round too, and its own folder is
// baselined again.
func TestGraphFoldersBackAndHalfLost(t *testing.T) {
	w, a, _, id := graphWorld(t)
	c := w.fake.AddFolder("", "")
	w.settle(a, id, 2)
	o := w.fake.AddTo(c, providerstest.Message(1), w.clock.Now())
	w.settle(a, id, 2)
	var hide atomic.Bool
	w.hooks.set(func(h *hooks) {
		h.folders = func(src providers.Source, ctx ctxT) (providers.FolderList, error) {
			l, err := src.Folders(ctx)
			if hide.Load() {
				var keep []providers.Folder
				for _, f := range l.Folders {
					if f.ID != c {
						keep = append(keep, f)
					}
				}
				l.Folders = keep
			}
			return l, err
		}
	})
	hide.Store(true)
	w.poll(a, id)
	hide.Store(false)
	w.settle(a, id, 4)
	if !w.stored(a, id, o) {
		t.Fatal("a folder hidden for a poll lost its copy")
	}
	for _, f := range readFolds(w, a, id) {
		if f.FolderID == c && f.Role == "gone" {
			t.Fatal("the mark outlived the folder's return")
		}
	}
	// One fold# lost: a reset, every Graph folder's round started again.
	for k, f := range readFolds(w, a, id) {
		if f.FolderID == providerstest.GraphInbox {
			must(t, w.st.Memory.DeleteEntry(bg, inbox.Partition(id), k))
		}
	}
	w.settle(a, id, 6)
	if !w.stored(a, id, o) {
		t.Fatal("a lost fold# led to a deletion")
	}
	if s := readSync(w, a, id); s.Reconcile != nil || s.Phase != providersync.PhaseSyncing {
		t.Fatalf("sync %+v", s)
	}
}

// IMAP: a folder that answers not found between its LIST and its EXAMINE
// is passed for this poll; nothing deleted.
func TestIMAPAFolderThatAnswersNotFound(t *testing.T) {
	w, a, _, id := imapWorld(t)
	o := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	w.settle(a, id, 2)
	w.hooks.set(func(h *hooks) {
		h.live = func(providers.Source, ctxT, providers.LiveRequest) (providers.Page, error) {
			return providers.Page{}, providers.ErrNotFound
		}
	})
	w.settle(a, id, 2)
	if !w.stored(a, id, o) {
		t.Fatal("a folder answering not found deleted a copy")
	}
}

// A due minute of an earlier poll whose next one is written goes; the
// next stays.
func TestAStaleDueMinute(t *testing.T) {
	w, a, _, id := gmailWorld(t)
	s, _ := a.ScheduleOf(bg, id)
	stale := store.Entry{Partition: providersync.DuePartition(w.clock.Now()), Key: id}
	_ = stale
	// A due minute of now while the schedule says later, the later one there.
	must(t, a.Unschedule(bg, id))
	must(t, a.Schedule(bg, id, contracts.MailboxGmail)) // a due minute of now
	s2, _ := a.ScheduleOf(bg, id)
	s2.NextDue = w.clock.Now().Add(time.Hour)
	must(t, a.PutScheduleAt(bg, id, s2))
	putDue(t, w, a, id, s2.NextDue)
	s3, _ := a.ScheduleOf(bg, id)
	s3.NextDue = s2.NextDue
	must(t, a.PutScheduleAt(bg, id, s3))
	_ = s
	passes(false, a)
	if _, err := w.st.Memory.GetEntry(bg, providersync.DuePartition(w.clock.Now()), id); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("a stale due minute was kept")
	}
	if _, err := w.st.Memory.GetEntry(bg, providersync.DuePartition(s2.NextDue), id); err != nil {
		t.Fatal("the next due minute went")
	}
}

// A message whose read keeps coming back outside its shape (ErrInvalid, or
// an empty IMAP body where the listing gave a size) is never stored; its
// unit waits, and after RawTriesMax reads in a row it is counted as a
// message that could not be copied, so it never holds its mailbox's stream
// for ever; a later message is stored.
func TestAMessageThatCannotBeRead(t *testing.T) {
	for _, kind := range []contracts.MailboxKind{contracts.MailboxGmail, contracts.MailboxIMAP} {
		t.Run(string(kind), func(t *testing.T) {
			w := newWorld(t, kind)
			w.history = 0
			a := w.enclave()
			w.fill()
			id := w.connect(a)
			w.settle(a, id, 2)
			bad := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
			w.hooks.set(func(h *hooks) {
				h.raw = func(src providers.Source, ctx ctxT, o providers.Occurrence, buf []byte) (providers.Fetched, error) {
					if o == bad {
						if kind == contracts.MailboxIMAP {
							f, err := src.Raw(ctx, o, buf)
							f.Body = f.Body[:0]
							return f, err
						}
						return providers.Fetched{}, providers.ErrInvalid
					}
					return src.Raw(ctx, o, buf)
				}
			})
			w.poll(a, id)
			if n := len(w.messages(id)); n != 0 {
				t.Fatal("an unreadable message was stored")
			}
			for range providersync.RawTriesMax {
				w.clock.Advance(mailboxes.ClaimStale + time.Second)
				w.poll(a, id)
			}
			next := w.fake.Add(t, providerstest.Message(2), w.clock.Now())
			w.settle(a, id, 3)
			if !w.stored(a, id, next) {
				t.Fatal("an unreadable message held the stream")
			}
			// Ended by its claim's own rejection: excluded too_complex for a
			// claim made or taken fresh, deleting then gone for a stale
			// takeover; either holds nothing.
			c := w.claim(a, id, bad)
			excluded := c != nil && c.State == mailboxes.ClaimExcluded && c.ExcludedWhy == mailboxes.ExcludedTooComplex
			if c == nil || !excluded && c.State != mailboxes.ClaimGone {
				t.Fatalf("claim %+v", c)
			}
			m, err := a.mb.Get(bg, caller(), id)
			must(t, err)
			if m.Sync.TooComplex != 1 {
				t.Fatalf("the person is not shown the message not copied: %+v", m.Sync)
			}
		})
	}
}
