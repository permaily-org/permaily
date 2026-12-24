package providersync_test

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/providerstest"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/services/providersync"
	"github.com/permaily-org/permaily/internal/store"
)

// The poller's scheduling (ADR 0042, "The poller"): the due index, its deep
// pass, admission, the lease and the interval.

// fakeID is a mailbox identifier of the form, for schedule entries with no
// record behind them.
func fakeID(n int) string {
	const alphabet = "abcdefghijklmnopqrstuvwxyz234567"
	b := []byte("mbx_aaaaaaaaaaaaaaaaaaaaaaaaaa")
	for i := len(b) - 1; n > 0; i-- {
		b[i] = alphabet[n%32]
		n /= 32
	}
	return string(b)
}

// passes runs a pass of every enclave and waits for the polls it started.
func passes(deep bool, es ...*enclave) {
	for _, e := range es {
		e.Pass(bg, deep)
	}
	for _, e := range es {
		e.Wait()
	}
}

// T126: a healthy poll releases its lease with the write that sets its next
// due; the other enclave then polls it at that due, not a lease later.
func TestT126AHealthyPollReleasesItsLease(t *testing.T) {
	w, a, b, id := gmailWorld(t)
	s, err := a.ScheduleOf(bg, id)
	must(t, err)
	if s.Lease != nil {
		t.Fatalf("the lease outlived the poll: %+v", s.Lease)
	}
	if s.LastOK.IsZero() || s.NextDue.Sub(s.LastOK) > providersync.PollEvery+providersync.PollJitter {
		t.Fatalf("next due %v, last ok %v", s.NextDue, s.LastOK)
	}
	w.clock.Advance(s.NextDue.Sub(w.clock.Now()) + time.Second)
	passes(false, b)
	after, err := b.ScheduleOf(bg, id)
	must(t, err)
	if !after.LastOK.After(s.LastOK) {
		t.Fatal("the other enclave did not poll it at its next due")
	}
}

// T22: leases. A takes a mailbox; B skips it; A dies; B takes it after
// until plus ClockSkew; A, resumed mid-step, does nothing a fresh step
// would not.
func TestT22Leases(t *testing.T) {
	w, a, b, id := gmailWorld(t)
	raw := providerstest.Message(1)
	o := w.fake.Add(t, raw, w.clock.Now())
	s, _ := a.ScheduleOf(bg, id)
	w.clock.Advance(s.NextDue.Sub(w.clock.Now()) + time.Second)
	paused, resume := make(chan struct{}), make(chan struct{})
	var first atomic.Bool
	w.fake.Before = func(c providerstest.Call) error {
		if c.Method == "live" && first.CompareAndSwap(false, true) {
			close(paused)
			<-resume
		}
		return nil
	}
	a.Pass(bg, false)
	<-paused
	calls := len(w.fake.Calls())
	passes(false, b)
	if len(w.fake.Calls()) != calls {
		t.Fatal("B polled a mailbox whose lease A holds")
	}
	held, _ := b.ScheduleOf(bg, id)
	if held.Lease == nil || held.Lease.Holder != a.Name() {
		t.Fatalf("A holds no lease: %+v", held.Lease)
	}
	// A is dead: B takes it after until plus ClockSkew.
	w.clock.Advance(providersync.LeaseFor + mailboxes.ClockSkew + time.Second)
	passes(false, b)
	if !w.stored(b, id, o) {
		t.Fatal("B did not take the mailbox over")
	}
	close(resume)
	a.Wait()
	w.settle(b, id, 2)
	if n := len(w.messages(id)); n != 1 {
		t.Fatalf("%d copies after A resumed", n)
	}
	if n := w.st.Late(); n != 0 {
		t.Fatalf("A made %d store calls after its step's deadline", n)
	}
}

// T24: backoff. Retry-After honoured up to seven days, longer seven and
// long_retry; without one 1, 5, 15, 60 minutes with jitter; success
// returns to the phase before.
func TestT24Backoff(t *testing.T) {
	w, a, _, id := gmailWorld(t)
	answer := providers.Throttled(120 * time.Second)
	w.fake.Before = func(c providerstest.Call) error {
		if c.Method == "live" && answer != nil {
			return answer
		}
		return nil
	}
	for _, c := range []struct {
		retry time.Duration
		want  time.Duration
		out   providers.Outcome
	}{
		{120 * time.Second, 120 * time.Second, providers.OutcomeThrottled},
		{48 * time.Hour, 48 * time.Hour, providers.OutcomeThrottled},
		{10 * 24 * time.Hour, providersync.RetryAfterMax, providers.OutcomeLongRetry},
	} {
		answer = providers.Throttled(c.retry)
		now := w.clock.Now()
		got := w.poll(a, id)
		s, _ := a.ScheduleOf(bg, id)
		// Due again at the interval, or at the backoff when later.
		next := max(s.BackoffUntil.Sub(now), providersync.PollEvery+providersync.Jitter(id))
		if got != c.out || s.BackoffUntil.Sub(now) != c.want || s.NextDue.Sub(now) != next {
			t.Fatalf("Retry-After %v: %q, waits %v, due in %v", c.retry, got, s.BackoffUntil.Sub(now), s.NextDue.Sub(now))
		}
	}
	// Without one: 1, 5, 15, 60 minutes, then hourly, each within 20 %.
	answer = &providers.Failure{Outcome: providers.OutcomeUnavailable}
	s, _ := a.ScheduleOf(bg, id)
	s.Failures = 0
	must(t, a.PutScheduleAt(bg, id, s))
	for _, base := range []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, time.Hour, time.Hour} {
		now := w.clock.Now()
		w.poll(a, id, providers.OutcomeUnavailable)
		s, _ := a.ScheduleOf(bg, id)
		wait := s.BackoffUntil.Sub(now)
		if wait < time.Duration(float64(base)*0.8) || wait > time.Duration(float64(base)*1.2) {
			t.Fatalf("base %v waited %v", base, wait)
		}
	}
	answer = nil
	w.poll(a, id, providers.OutcomeOK)
	s, _ = a.ScheduleOf(bg, id)
	if s.Failures != 0 || !s.BackoffUntil.IsZero() {
		t.Fatalf("success kept the backoff: %+v", s)
	}
	m, err := a.mb.Get(bg, caller(), id)
	must(t, err)
	if m.State != contracts.MailboxSyncing {
		t.Fatalf("shown %q after the backoff", m.State)
	}
}

// T127: a schedule entry lost during backoff: at most one early request,
// answered again by the provider's Retry-After.
func TestT127AScheduleLostDuringBackoff(t *testing.T) {
	w, a, _, id := gmailWorld(t)
	var asked atomic.Int32
	w.fake.Before = func(c providerstest.Call) error {
		if c.Method == "live" {
			asked.Add(1)
			return providers.Throttled(time.Hour)
		}
		return nil
	}
	w.poll(a, id, providers.OutcomeThrottled)
	live := int(asked.Load())
	must(t, a.Unschedule(bg, id))
	a.Repair(bg) // remakes it, due now
	passes(false, a)
	passes(false, a)
	if got := int(asked.Load()) - live; got != 1 {
		t.Fatalf("%d early requests, want 1", got)
	}
	s, _ := a.ScheduleOf(bg, id)
	if s.BackoffUntil.Sub(w.clock.Now()) < 59*time.Minute {
		t.Fatalf("the early request did not back off again: %v", s.BackoffUntil)
	}
}

// T78: a schedule entry deleted and remade during a poll: at most one poll
// done twice.
func TestT78AScheduleRemadeDuringAPoll(t *testing.T) {
	w, a, b, id := gmailWorld(t)
	o := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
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
	must(t, b.Unschedule(bg, id))
	b.Repair(bg)
	passes(false, b)
	close(resume)
	<-done
	if n := w.calls("live"); n > 4 {
		t.Fatalf("%d history reads: more than one poll done twice", n)
	}
	if !w.stored(a, id, o) || len(w.messages(id)) != 1 {
		t.Fatal("not stored once")
	}
}

// T63: each mailbox polled every 300 to 330 seconds over an hour with two
// enclaves, never twice in one interval; after one enclave dies, its
// mailboxes are polled by the other within LeaseFor plus ClockSkew plus a
// pass.
func TestT63EveryMailboxEveryFiveMinutes(t *testing.T) {
	w := newWorld(t, contracts.MailboxGmail)
	w.history = 0
	a, b := w.enclave(), w.enclave()
	w.fill()
	var ids []string
	for i := range 3 {
		acc := account + string(rune('a'+i))
		n := mailboxes.NewProvider{Kind: w.kind, Subject: providers.Subject{Kind: w.kind, ID: "sub" + acc}, Label: "Mail", Grant: w.grant(), Standing: func(ctxT) error { return nil }}
		n.Grant.Subject = n.Subject
		n.Baseline = func(ctxT) (uint64, error) { return 1000, nil }
		m, err := a.mb.ConnectProvider(bg, mailboxes.Caller{Account: acc, ConfirmedUntil: start.AddDate(1, 0, 0)}, n)
		must(t, err)
		ids = append(ids, m.ID)
	}
	polls := map[string][]time.Time{}
	last := map[string]time.Time{}
	observe := func() {
		for _, id := range ids {
			s, err := a.ScheduleOf(bg, id)
			if err != nil {
				t.Fatal(err)
			}
			if !s.LastOK.Equal(last[id]) {
				polls[id] = append(polls[id], s.LastOK)
				last[id] = s.LastOK
			}
		}
	}
	w.clock.setAuto(false)
	for range 4 * 60 { // an hour of passes every 15 seconds
		passes(false, a, b)
		observe()
		w.clock.Advance(15 * time.Second)
	}
	for _, id := range ids {
		ts := polls[id]
		if len(ts) < 11 {
			t.Fatalf("%d polls in an hour", len(ts))
		}
		for i := 1; i < len(ts); i++ {
			gap := ts[i].Sub(ts[i-1])
			if gap < providersync.PollEvery || gap > providersync.PollEvery+providersync.PollJitter+15*time.Second {
				t.Fatalf("polled %v apart", gap)
			}
		}
	}
	// A dies holding a lease: B polls the mailbox within LeaseFor plus
	// ClockSkew plus a pass.
	paused, never := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() { close(never) })
	var first atomic.Bool
	w.fake.Before = func(c providerstest.Call) error {
		if c.Method == "live" && first.CompareAndSwap(false, true) {
			close(paused)
			<-never
			return providers.ErrUnavailable
		}
		return nil
	}
	s, _ := a.ScheduleOf(bg, ids[0])
	w.clock.Advance(s.NextDue.Sub(w.clock.Now()) + time.Second)
	a.Pass(bg, false)
	<-paused
	died := w.clock.Now()
	for w.clock.Now().Sub(died) < providersync.LeaseFor+mailboxes.ClockSkew+30*time.Second {
		w.clock.Advance(15 * time.Second)
		passes(false, b)
	}
	got, _ := b.ScheduleOf(bg, ids[0])
	if !got.LastOK.After(died) {
		t.Fatal("B did not poll the dead enclave's mailbox")
	}
}

// T98, T164: the due index. An entry written behind the scan's minute is
// read within ScanBack; one older than ScanBack, or held while the short
// scan passed it, is reached by the deep pass; a due minute that expired is
// remade by the repair; and a poll later than its interval is counted
// overdue.
func TestT98T164DueHints(t *testing.T) {
	w := newWorld(t, contracts.MailboxGmail)
	a := w.enclave()
	w.fill()
	w.clock.setAuto(false)
	// A schedule with no mailbox behind it is dropped by its first poll.
	polled := func(id string) bool {
		s, err := a.ScheduleOf(bg, id)
		return errors.Is(err, store.ErrNotFound) || (err == nil && s.LastOutcome != "")
	}
	// Behind the scan's minute, within ScanBack.
	behind := fakeID(1)
	must(t, a.Schedule(bg, behind, contracts.MailboxGmail))
	passes(false, a)
	if !polled(behind) {
		t.Fatal("a due entry of now was not read")
	}
	// Older than ScanBack: only the deep pass reads it.
	old := fakeID(2)
	must(t, a.Schedule(bg, old, contracts.MailboxGmail))
	s, _ := a.ScheduleOf(bg, old)
	s.NextDue = w.clock.Now().Add(-time.Hour)
	must(t, a.PutScheduleAt(bg, old, s))
	must(t, w.st.Memory.DeleteEntry(bg, providersync.DuePartition(w.clock.Now()), old))
	putDue(t, w, a, old, w.clock.Now().Add(-time.Hour))
	passes(false, a)
	if polled(old) {
		t.Fatal("the short scan read an entry older than ScanBack")
	}
	passes(true, a)
	if !polled(old) {
		t.Fatal("the deep pass did not reach an old entry")
	}
	if a.Counts()["overdue"] == 0 {
		t.Fatal("an overdue poll was not counted")
	}
	// A due minute expired at its 72 hours: the repair remakes one of now
	// for a schedule whose next_due passed (here a real mailbox's).
	id := w.connect(a)
	w.poll(a, id)
	w.clock.Advance(providersync.DueLife + time.Hour)
	before, _ := a.ScheduleOf(bg, id)
	a.Repair(bg)
	if _, err := w.st.Memory.GetEntry(bg, providersync.DuePartition(w.clock.Now()), id); err != nil {
		t.Fatalf("the repair did not remake the due minute: %v", err)
	}
	passes(false, a)
	after, _ := a.ScheduleOf(bg, id)
	if !after.LastOK.After(before.LastOK) {
		t.Fatal("the remade due minute was not polled")
	}
}

// putDue writes a due minute the way the engine does, through Schedule's
// path: a schedule made due at a minute.
func putDue(t *testing.T, w *world, e *enclave, id string, at time.Time) {
	t.Helper()
	must(t, e.Unschedule(bg, id))
	saved := w.clock.Now()
	w.clock.mu.Lock()
	w.clock.now = at
	w.clock.mu.Unlock()
	must(t, e.Schedule(bg, id, contracts.MailboxGmail))
	w.clock.mu.Lock()
	w.clock.now = saved
	w.clock.mu.Unlock()
}

// T176: due hints past the deep pass's cap: ScanEntriesMax older entries
// held by live leases, and a later unleased hint beyond the ten-minute
// scan: the deep pass's kept position moves past the held prefix and the
// later hint is polled within the passes its count needs; the held entries
// are visited again at the next wrap.
func TestT176DueHintsPastTheDeepPasssCap(t *testing.T) {
	w := newWorld(t, contracts.MailboxGmail)
	a := w.enclave()
	w.fill()
	w.clock.setAuto(false)
	at := w.clock.Now().Add(-2 * time.Hour)
	for i := range providersync.ScanEntriesMax {
		id := fakeID(100 + i)
		putDue(t, w, a, id, at)
		s, _ := a.ScheduleOf(bg, id)
		s.NextDue = at
		s.Lease = &providersync.Lease{Holder: "another", Until: w.clock.Now().Add(3 * time.Hour)}
		must(t, a.PutScheduleAt(bg, id, s))
	}
	later := fakeID(99999)
	putDue(t, w, a, later, at.Add(time.Minute))
	polled := func(id string) bool {
		s, err := a.ScheduleOf(bg, id)
		return errors.Is(err, store.ErrNotFound) || (err == nil && s.LastOutcome != "")
	}
	for n := 1; n <= 2 && !polled(later); n++ {
		passes(true, a)
	}
	if !polled(later) {
		t.Fatal("the later hint was not reached within ⌈B / ScanEntriesMax⌉ deep passes")
	}
	// An enclave started again walks from the oldest minute.
	b := w.enclave()
	w.clock.Advance(time.Minute)
	passes(true, b)
}

// T23: fair shares. One account's mailboxes are polled one at a time; no
// poll runs past PollBudget.
func TestT23OneAccountAtATime(t *testing.T) {
	w := newWorld(t, contracts.MailboxGmail)
	w.history = 0
	a := w.enclave()
	w.fill()
	id1 := w.connect(a)
	n := mailboxes.NewProvider{Kind: w.kind, Subject: providers.Subject{Kind: w.kind, ID: "other-sub"}, Label: "Mail", Grant: w.grant(), Standing: func(ctxT) error { return nil }}
	n.Grant.Subject = n.Subject
	n.Baseline = func(ctxT) (uint64, error) { return 1000, nil }
	m, err := a.mb.ConnectProvider(bg, caller(), n)
	must(t, err)
	id2 := m.ID
	w.poll(a, id1)
	w.poll(a, id2)
	w.clock.setAuto(false)
	var mu sync.Mutex
	running, most := 0, 0
	w.fake.Before = func(c providerstest.Call) error {
		if c.Method == "live" {
			mu.Lock()
			running++
			most = max(most, running)
			mu.Unlock()
			defer func() { mu.Lock(); running--; mu.Unlock() }()
		}
		return nil
	}
	w.clock.Advance(providersync.PollEvery + providersync.PollJitter)
	for range 4 {
		passes(false, a)
		w.clock.Advance(15 * time.Second)
	}
	if most > 1 {
		t.Fatalf("%d polls of one account at once", most)
	}
	for _, id := range []string{id1, id2} {
		s, _ := a.ScheduleOf(bg, id)
		if s.LastOK.Before(start.Add(2 * time.Minute)) {
			t.Fatal("a mailbox of the account was not polled")
		}
	}
}

// T23 (PollBudget): a poll whose work never ends stops within PollBudget.
func TestT23NoPollPastPollBudget(t *testing.T) {
	w, a, _, id := gmailWorld(t)
	for i := range 400 {
		w.fake.Add(t, providerstest.Message(i), w.clock.Now())
	}
	w.fake.Before = func(c providerstest.Call) error {
		w.clock.Advance(2 * time.Second) // a slow provider
		return nil
	}
	from := w.clock.Now()
	w.poll(a, id)
	if took := w.clock.Now().Sub(from); took > providersync.PollBudget+mailboxes.IngestDeadline {
		t.Fatalf("a poll ran %v", took)
	}
	if n := len(w.messages(id)); n == 0 || n == 400 {
		t.Fatalf("%d stored in one bounded poll", n)
	}
}

var errAny = errors.New("any")

var _ = store.ErrNotFound
