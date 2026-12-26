package providersync_test

import (
	"context"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/inbox"
	"github.com/permaily-org/permaily/internal/keys"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/services/mailboxes/mailboxestest"
	"github.com/permaily-org/permaily/internal/services/notices"
	"github.com/permaily-org/permaily/internal/services/providersync"
	"github.com/permaily-org/permaily/internal/store"
)

// simRun is one life of one provider mailbox, played in a bubble: a store,
// two enclaves (each an engine over its own mailboxes service, as
// world_test.go composes them), the provider, the person, and the oracle.
type simRun struct {
	t      *testing.T
	script *simScript
	rng    *rand.Rand

	sched    *simSched
	st       *simStore
	commits  *store.MemoryCommits
	keys     *keys.Local
	accounts *mailboxestest.Accounts
	cfg      providers.Config
	prov     *simProvider
	tokens   *simTokens
	oracle   *simOracle

	enclaves []*simEnclave
	gen      int
	// mailbox is the provider mailbox the life connected; ended once it
	// was disconnected.
	mailbox string
	ended   bool
	// person runs the person's actions; its WaitGroup ends with them.
	person sync.WaitGroup
	// faultsOn: the life's faults are armed.
	faultsOn bool
	// faultsStart, faultsEnd: when the faults began and stopped;
	// overChecked: overLimitTold has looked.
	faultsStart, faultsEnd time.Time
	overChecked            bool
	// next is the life's next step to play.
	next int
	// msgN numbers messages.
	msgN int
	// gnames are the script's Graph folders by name.
	gnames map[string]string
	// log is what happened, for a failure's report.
	log []string
	// stats count what the run did.
	stats map[string]int
}

// simEnclave is one enclave: its driver (passes, the deep pass, the
// repair, the mailboxes' sweep) and its engine.
type simEnclave struct {
	name   string
	eng    *providersync.Engine
	mb     *mailboxes.Service
	cancel context.CancelFunc
	done   chan struct{}
}

const simAccount = "acc_sim"

func simCaller() mailboxes.Caller {
	return mailboxes.Caller{Account: simAccount, ConfirmedUntil: time.Now().AddDate(1, 0, 0)}
}

// simNotices records the notices the engines queue.
type simNotices struct {
	mu  sync.Mutex
	got []notices.Notice
}

func (q *simNotices) Enqueue(_ context.Context, n notices.Notice) error {
	if err := n.Check(); err != nil || !n.Fresh(time.Now()) {
		return notices.ErrInvalid
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	q.got = append(q.got, n)
	return nil
}

// simLazy is the mailboxes service's Scheduler and SyncViewer before its
// engine exists.
type simLazy struct {
	mu sync.Mutex
	e  *providersync.Engine
}

func (l *simLazy) get() *providersync.Engine {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.e
}

func (l *simLazy) Schedule(ctx context.Context, mailbox string, kind contracts.MailboxKind) error {
	if e := l.get(); e != nil {
		return e.Schedule(ctx, mailbox, kind)
	}
	return nil
}

func (l *simLazy) Unschedule(ctx context.Context, mailbox string) error {
	if e := l.get(); e != nil {
		return e.Unschedule(ctx, mailbox)
	}
	return nil
}

func (l *simLazy) SyncView(ctx context.Context, b inbox.Box, kind contracts.MailboxKind) (contracts.MailboxState, contracts.MailboxSync, error) {
	return l.get().SyncView(ctx, b, kind)
}

func newSimRun(t *testing.T, sc *simScript) *simRun {
	k, err := keys.NewLocal()
	if err != nil {
		t.Fatal(err)
	}
	sched := newSimSched()
	r := &simRun{
		t: t, script: sc, rng: rand.New(rand.NewPCG(sc.Seed, sc.Seed^0x5eed)), sched: sched, st: newSimStore(sched),
		commits: store.NewMemoryCommits(), keys: k, accounts: mailboxestest.NewAccounts(), stats: map[string]int{},
	}
	r.cfg = providers.Closed()
	r.cfg.Open, r.cfg.GoogleClientID = true, "client.apps.googleusercontent.com"
	if sc.Kind == contracts.MailboxOutlook {
		r.cfg.OutlookOpen, r.cfg.MicrosoftClientID = true, "00000000-0000-0000-0000-000000000000"
	}
	r.prov = newSimProvider(sc.Kind, sched)
	r.prov.slice = sc.Slow.Slice
	r.prov.commands = sc.Slow.Command > 0
	r.prov.unlabelled = sc.Unlabelled
	r.tokens = &simTokens{p: r.prov}
	r.oracle = newSimOracle(r)
	return r
}

func (r *simRun) logf(format string, args ...any) {
	line := time.Now().UTC().Format("01-02 15:04:05") + " " + fmt.Sprintf(format, args...)
	r.log = append(r.log, line)
	r.sched.note(line)
}

// service is a mailboxes service over the deployment's store.
func (r *simRun) service(lazy *simLazy) *mailboxes.Service {
	records := &store.Anchored{Records: r.st.Memory, Commits: r.commits, OnlyNewest: true, Strict: true, Now: time.Now}
	cfg := mailboxes.Config{
		Records: records, Storage: r.st, Keys: r.keys, Accounts: r.accounts, Notifier: &mailboxestest.Notices{},
		Domain: "inbox.permaily.test", Now: time.Now, Providers: r.cfg, Log: slog.New(slog.DiscardHandler),
	}
	if lazy != nil {
		cfg.Scheduler, cfg.Sync = lazy, lazy
	}
	mb, err := mailboxes.New(cfg)
	if err != nil {
		r.t.Fatal(err)
	}
	return mb
}

// startEnclave starts an enclave and its driver.
func (r *simRun) startEnclave(name string) *simEnclave {
	lazy := &simLazy{}
	mb := r.service(lazy)
	notes := &simNotices{}
	cfg := providersync.Config{
		Entries: r.st, Keys: r.keys, Importer: mb.Importer(), Grants: mb,
		Adapters: map[contracts.MailboxKind]providers.Adapter{r.script.Kind: simAdapter{r.prov}},
		Tokens:   r.tokens, Notices: notes,
		IMAPHosts: []providers.IMAPHost{{ID: simIMAPHost, Brand: "Sim", Host: "imap.sim.test", FailureDomain: "sim"}},
		Index:     r.index,
		Reader:    inbox.NewReaderAt(r.st, time.Now),
		Log:       slog.New(slog.DiscardHandler),
		Clock:     simClock{r.sched},
	}
	e, err := providersync.New(cfg)
	if err != nil {
		r.t.Fatal(err)
	}
	lazy.mu.Lock()
	lazy.e = e
	lazy.mu.Unlock()
	ctx, cancel := context.WithCancel(withActor(r.t.Context(), name))
	en := &simEnclave{name: name, eng: e, mb: mb, cancel: cancel, done: make(chan struct{})}
	every := r.script.PassEvery
	go func() {
		defer close(en.done)
		defer e.Wait()
		var lastDeep, lastRepair, lastSweep time.Time
		// Each of the driver's turns starts when the controller lets it,
		// so a pass never runs beside a poll's last steps (the admission
		// both touch).
		turn := func(what string) bool {
			_, err := r.sched.yield(ctx, "driver", what, false)
			return err == nil
		}
		for ctx.Err() == nil {
			now := time.Now()
			deep := now.Sub(lastDeep) >= providersync.DeepEvery
			if deep {
				lastDeep = now
			}
			if turn("pass") && !e.Pass(ctx, deep) {
				lastDeep = time.Time{}
			}
			if now.Sub(lastRepair) >= providersync.RepairEvery && turn("repair") {
				lastRepair = now
				e.Repair(withRole(ctx, "repair"))
			}
			if now.Sub(lastSweep) >= 5*time.Minute && turn("sweep") {
				lastSweep = now
				_ = mb.Sweep(withRole(ctx, "sweep"))
			}
			t := time.NewTimer(every)
			select {
			case <-t.C:
			case <-ctx.Done():
				t.Stop()
			}
		}
	}()
	r.enclaves = append(r.enclaves, en)
	return en
}

// index lists ADR 0026's mailboxes index, as pull request 9 composes it.
func (r *simRun) index(ctx context.Context, after string, limit int) ([]string, error) {
	page, err := r.st.ListEntries(ctx, "mailboxes", "", after, limit)
	if err != nil {
		return nil, err
	}
	out := make([]string, len(page))
	for i, e := range page {
		out[i] = e.Key
	}
	return out, nil
}

// live are the enclaves still running.
func (r *simRun) live() []*simEnclave {
	var out []*simEnclave
	for _, e := range r.enclaves {
		select {
		case <-e.done:
		default:
			if !r.sched.dead[e.name] {
				out = append(out, e)
			}
		}
	}
	return out
}

// stopEnclave ends an enclave: crash stops it at once (its calls hang
// until their steps' deadlines, and do nothing); otherwise its driver ends
// and its polls finish.
func (r *simRun) stopEnclave(e *simEnclave, crash bool) {
	if crash {
		r.sched.kill(e.name)
	}
	e.cancel()
}

// person runs one of the person's actions as its own actor.
func (r *simRun) personDo(what string, f func(ctx context.Context) error) {
	r.person.Add(1)
	ctx := withActor(r.t.Context(), "P")
	go func() {
		defer r.person.Done()
		// A person's request ends at its deadline, as an HTTP request does.
		ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
		defer cancel()
		if err := f(ctx); err != nil {
			r.oracle.personResult(what, err)
		}
	}()
}

// fate decides a waiting call's fate, by the run's generator.
func (r *simRun) fate(w *simWaiter) simFate {
	if w.resumed {
		return simFate{}
	}
	f := r.script.Faults
	roll := func(perMille int) bool { return perMille > 0 && r.rng.IntN(1000) < perMille }
	switch w.what {
	case "store":
		lat := time.Duration(1+r.rng.IntN(20)) * time.Millisecond
		if strings.HasPrefix(w.desc, "record") || strings.Contains(w.desc, " system ") {
			return simFate{delay: lat}
		}
		if slow := r.script.Slow; !w.write {
			// A slow life's reads, to its end: some slow, some held to
			// their deadline.
			switch {
			case roll(slow.StoreBlock):
				r.stats["store_blocked"]++
				return simFate{never: true}
			case roll(slow.StoreSlow):
				r.stats["store_slow_read"]++
				return simFate{delay: time.Duration(1+r.rng.IntN(12)) * time.Second}
			}
		}
		if !r.faultsOn {
			return simFate{delay: lat}
		}
		switch {
		case roll(f.StoreNever):
			r.stats["store_never"]++
			return simFate{never: true}
		case roll(f.StoreFail):
			r.stats["store_fail"]++
			return simFate{err: errSimStore}
		case w.write && roll(f.StoreLost) && (strings.Contains(w.desc, " mailbox#") || strings.Contains(w.desc, " providers#")):
			r.stats["store_lost"]++
			return simFate{lost: true, delay: lat}
		case !w.write && roll(f.StoreSlowRead):
			r.stats["store_slow_read"]++
			return simFate{delay: time.Duration(1+r.rng.IntN(12)) * time.Second}
		case roll(f.StoreSlow):
			r.stats["store_slow"]++
			return simFate{delay: time.Duration(1+r.rng.IntN(70)) * time.Second}
		}
		return simFate{delay: lat}
	case "driver", "clock":
		return simFate{}
	case "provider", "token":
		lat := time.Duration(50+r.rng.IntN(700)) * time.Millisecond
		if w.what == "provider" && r.script.Slow.Pace > 0 {
			// A slow life's provider, to its end.
			lat = r.script.Slow.Pace
			c := r.script.Slow.Command
			if o := r.script.Slow.Over; o > 0 && r.faultsOn {
				c = o
			}
			if c > 0 {
				// A slow IMAP server: a call costs its commands, bounded
				// whole, as the real adapter's (U1).
				lat = c * time.Duration(imapCommands(w.desc))
				if lat >= providers.CallTimeout {
					r.stats["prov_timeout"]++
					return simFate{err: providers.ErrTimeout, delay: providers.CallTimeout}
				}
			}
		}
		if !r.faultsOn {
			return simFate{delay: lat}
		}
		switch {
		case roll(f.ProvNever):
			r.stats["prov_never"]++
			return simFate{never: true}
		case roll(f.ProvThrottle):
			r.stats["prov_throttle"]++
			return simFate{err: providers.Throttled([]time.Duration{0, 30 * time.Second, 2 * time.Minute, 20 * time.Minute}[r.rng.IntN(4)])}
		case roll(f.ProvFail):
			r.stats["prov_fail"]++
			return simFate{err: []error{providers.ErrUnavailable, providers.ErrTimeout}[r.rng.IntN(2)]}
		case w.what == "provider" && strings.HasPrefix(w.desc, "live") && r.script.Kind == contracts.MailboxGmail && roll(f.ProvPage):
			r.stats["prov_page"]++
			return simFate{err: providers.ErrPageTooLarge}
		case w.what == "provider" && strings.HasPrefix(w.desc, "evidence") && r.script.Kind != contracts.MailboxGmail && roll(f.ProvNone):
			// Gmail's evidence is labels or a 404, never no fact.
			r.stats["prov_none"]++
			return simFate{none: true, delay: lat}
		case w.what == "provider" && strings.HasPrefix(w.desc, "evidence") && r.script.Kind == contracts.MailboxIMAP && roll(f.ProvEpoch):
			r.stats["prov_epoch"]++
			return simFate{epoch: true, delay: lat}
		case roll(f.ProvSlow):
			// Half near the call's timeout; one past it is the adapter's
			// timeout at providers.CallTimeout (R3).
			d := time.Duration(2+r.rng.IntN(23)) * time.Second
			if r.rng.IntN(2) == 0 {
				d = providers.CallTimeout - 5*time.Second + time.Duration(r.rng.IntN(10_000))*time.Millisecond
			}
			if d >= providers.CallTimeout {
				r.stats["prov_timeout"]++
				return simFate{err: providers.ErrTimeout, delay: providers.CallTimeout}
			}
			r.stats["prov_slow"]++
			return simFate{delay: d}
		}
		return simFate{delay: lat}
	}
	return simFate{}
}

// play runs the world until until: each turn it waits for every goroutine
// to block, lets the oracle look, plays a due step of the life or lets one
// waiting call go on, and lets time move only when nothing waits.
func (r *simRun) play(until time.Time) {
	for {
		ws := r.sched.quiet()
		r.oracle.observe()
		if r.prov.takeChanged() {
			// A change the provider made during a call (ProvEpoch).
			r.oracle.afterWorld()
		}
		if r.oracle.stop() {
			return
		}
		now := time.Now()
		var due *simStep
		if r.next < len(r.script.Steps) {
			due = &r.script.Steps[r.next]
		}
		dueAt := time.Time{}
		if due != nil {
			dueAt = r.script.Start.Add(due.At)
		}
		if due != nil && !dueAt.After(now) && !dueAt.After(until) && (len(ws) == 0 || r.rng.IntN(3) == 0) {
			r.next++
			r.apply(*due)
			r.oracle.afterWorld()
			continue
		}
		if len(ws) > 0 {
			if r.sched.keep && os.Getenv("PROVIDERSYNC_SIM_WAITERS") != "" {
				var names []string
				for _, x := range ws {
					names = append(names, x.actor+" "+x.desc)
				}
				r.sched.record = append(r.sched.record, "  waiting: "+strings.Join(names, " | "))
			}
			w := ws[r.rng.IntN(len(ws))]
			r.sched.release(w, r.fate(w))
			continue
		}
		next := until
		if due != nil && dueAt.Before(next) {
			next = dueAt
		}
		if !now.Before(until) {
			return
		}
		t := time.NewTimer(next.Sub(now))
		select {
		case <-t.C:
		case <-r.sched.wake:
			t.Stop()
		}
	}
}

// shutdown stops every enclave and the person, and lets their goroutines
// end.
func (r *simRun) shutdown() {
	for _, e := range r.enclaves {
		e.cancel()
	}
	done := make(chan struct{})
	go func() {
		for _, e := range r.enclaves {
			<-e.done
		}
		r.person.Wait()
		close(done)
	}()
	for {
		ws := r.sched.quiet()
		select {
		case <-done:
			return
		default:
		}
		for _, w := range ws {
			r.sched.release(w, simFate{})
		}
		if len(ws) == 0 {
			t := time.NewTimer(time.Minute)
			select {
			case <-t.C:
			case <-r.sched.wake:
				t.Stop()
			case <-done:
				t.Stop()
				return
			}
		}
	}
}

// imapCommands is how many commands the real IMAP adapter sends for a seam
// call of desc, at most: the session's opening four (the greeting,
// CAPABILITY, AUTHENTICATE and the CAPABILITY after it), a presence or
// reconciliation's Evidence four (EXAMINE, UID SEARCH, the FETCH that
// confirms an absence, a LIST), an enumeration three, a live page or a
// body two, a listing or a baseline one.
func imapCommands(desc string) int {
	switch {
	case desc == "open", strings.HasPrefix(desc, "evidence"):
		return 4
	case strings.HasPrefix(desc, "enumerate"):
		return 3
	case strings.HasPrefix(desc, "live"), desc == "raw":
		return 2
	}
	return 1
}

// overLimitTold checks, as an IMAP server past IMAPSlowestCommand stops
// being so, that no poll of that time was told OK: no session could open,
// so nothing was read, and a poll that ended OK would have said otherwise
// (U1, V2). It looks when the server stops being slow, through any
// enclave's engine, crashed or not (the schedule is in the store): looked
// at later, once an enclave restarted, the schedule tells the OK of a poll
// that read at the stated pace, not of one under the limit (X10, 56417).
func (r *simRun) overLimitTold() {
	if r.script.Slow.Over == 0 || r.overChecked || r.mailbox == "" || len(r.enclaves) == 0 || r.oracle.stop() {
		return
	}
	r.overChecked = true
	reader := r.enclaves[len(r.enclaves)-1]
	if live := r.live(); len(live) > 0 {
		reader = live[0]
	} else {
		r.stats["over_limit_none_live"]++
	}
	sc, err := reader.eng.ScheduleOf(context.Background(), r.mailbox)
	if err != nil {
		return
	}
	// A poll begun before the server slowed may end OK a little after.
	if sc.LastOK.After(r.faultsStart.Add(providersync.LeaseFor)) {
		r.oracle.fail("over-limit-ok", "P2", "a poll ended OK while every IMAP command took %s, past the stated %s", r.script.Slow.Over, providersync.IMAPSlowestCommand)
	}
	r.stats["over_limit"]++
}
