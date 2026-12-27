package providersync_test

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"slices"
	"strings"
	"sync"
	"testing/synctest"
	"time"
)

// The simulation's scheduler (docs/testing.md, "The simulation"). Every run
// lives in a testing/synctest bubble: time is the bubble's, which moves only
// when every goroutine in it is durably blocked. Each store call, provider
// call and token refresh an actor makes is a yield: the calling goroutine
// registers and waits. The controller (the bubble's root) waits until every
// goroutine is blocked (synctest.Wait), then picks one waiter by the seed's
// generator and decides its fate: go on, fail, land and lose the answer,
// answer late, or never answer. So one goroutine runs at a time between
// two yields, and which one is the seed's choice, never the runtime's.
//
// An actor is named by its context (simActor): an enclave's driver and the
// polls it dispatches carry the enclave's name, the person's actions "P".
// A call with no actor (the oracle's reads) does not yield.

type simActorKey struct{}

// withActor names the actor of every call made under ctx.
func withActor(ctx context.Context, name string) context.Context {
	return context.WithValue(ctx, simActorKey{}, name)
}

func actorOf(ctx context.Context) string {
	s, _ := ctx.Value(simActorKey{}).(string)
	return s
}

// A role names which of an enclave's own jobs a call comes from (its
// repair, its sweep; a poll and a pass have none), so that two of them
// making the same call at one instant are told apart by more than their
// arrival, which the runtime orders (TestSimDeterministic).
type simRoleKey struct{}

func withRole(ctx context.Context, role string) context.Context {
	return context.WithValue(ctx, simRoleKey{}, role)
}

func roleOf(ctx context.Context) string {
	s, _ := ctx.Value(simRoleKey{}).(string)
	return s
}

// simFate is what the controller decides for one call.
type simFate struct {
	// err fails the call before it does anything.
	err error
	// lost does the call (a write), then answers errLost.
	lost bool
	// delay holds the call that long before it goes on (a slow answer).
	delay time.Duration
	// never holds the call until its context ends.
	never bool
	// epoch changes the IMAP folder's UIDVALIDITY while the evidence call
	// runs, before it answers.
	epoch bool
	// none answers a provider's evidence with no fact (a Graph 403 or
	// another 404, an IMAP search completed without its result).
	none bool
}

func (f simFate) String() string {
	switch {
	case f.never:
		return "never"
	case f.lost:
		return "lost"
	case f.err != nil:
		return "fail:" + f.err.Error()
	case f.none:
		return "none"
	case f.delay > 0:
		return "slow:" + f.delay.String()
	}
	return "ok"
}

// errSimStore is a store call that failed, as a DynamoDB or S3 request can.
var errSimStore = errors.New("sim: the store did not answer")

// errSimLost is the answer of a write that landed and whose answer was lost.
var errSimLost = errors.New("sim: the write's answer was lost")

// simWaiter is one call waiting at a yield.
type simWaiter struct {
	actor string
	role  string
	// what: "store", "provider" or "token"; desc names the call.
	what, desc string
	// write: a store call that changes something (lost applies to it).
	write bool
	// resumed: a call going on after its wait; its fate is decided.
	resumed bool
	fate    chan simFate
	n       uint64 // arrival order, the last tie-break
}

func (w *simWaiter) sortKey() string {
	return w.actor + "\x00" + w.role + "\x00" + w.what + "\x00" + w.desc
}

// simSched holds the waiters and the dead enclaves.
type simSched struct {
	mu      sync.Mutex
	waiting []*simWaiter
	arrived uint64
	wake    chan struct{}
	// dead are the actors whose enclave stopped for good: their calls hang
	// until their context ends, and do nothing.
	dead map[string]bool
	// trace hashes every decision, so two runs of one seed can be compared.
	trace  uint64
	steps  int
	ties   int
	record []string
	keep   bool
}

func newSimSched() *simSched {
	return &simSched{wake: make(chan struct{}, 1), dead: map[string]bool{}}
}

func (s *simSched) signal() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// enclaveOf is the enclave part of an actor's name ("A", "B", "A2").
func enclaveOf(actor string) string {
	e, _, _ := strings.Cut(actor, "/")
	return e
}

// yield waits for the controller's decision on one call, and answers it:
// the fate, or the context's error when it ends first.
func (s *simSched) yield(ctx context.Context, what, desc string, write bool) (simFate, error) {
	actor := actorOf(ctx)
	if actor == "" {
		return simFate{}, nil
	}
	s.mu.Lock()
	dead := s.dead[enclaveOf(actor)]
	s.mu.Unlock()
	if dead {
		<-ctx.Done()
		return simFate{}, ctx.Err()
	}
	w := &simWaiter{actor: actor, role: roleOf(ctx), what: what, desc: desc, write: write, fate: make(chan simFate, 1)}
	s.mu.Lock()
	s.arrived++
	w.n = s.arrived
	s.waiting = append(s.waiting, w)
	s.mu.Unlock()
	s.signal()
	select {
	case f := <-w.fate:
		if f.never {
			s.mu.Lock()
			dead := s.dead[enclaveOf(actor)]
			s.mu.Unlock()
			if _, ok := ctx.Deadline(); !ok && !dead {
				// A call under no deadline (a pass, the sweep) is not
				// held for ever: the SDK's own timeout ends it.
				f = simFate{err: errSimStore, delay: time.Minute}
			} else {
				<-ctx.Done()
				return simFate{}, ctx.Err()
			}
		}
		if f.delay > 0 {
			t := time.NewTimer(f.delay)
			defer t.Stop()
			select {
			case <-t.C:
			case <-ctx.Done():
				return simFate{}, ctx.Err()
			}
			// Answered late: the call goes on only when the controller lets
			// it, so two calls whose waits end at one instant never run at
			// once.
			if err := s.resume(ctx, actor, what, desc); err != nil {
				return simFate{}, err
			}
		}
		return f, ctx.Err()
	case <-ctx.Done():
		s.mu.Lock()
		s.waiting = slices.DeleteFunc(s.waiting, func(x *simWaiter) bool { return x == w })
		s.mu.Unlock()
		return simFate{}, ctx.Err()
	}
}

// resume waits for the controller again after a call's wait.
func (s *simSched) resume(ctx context.Context, actor, what, desc string) error {
	w := &simWaiter{actor: actor, role: roleOf(ctx), what: what, desc: desc + " (late)", resumed: true, fate: make(chan simFate, 1)}
	s.mu.Lock()
	s.arrived++
	w.n = s.arrived
	s.waiting = append(s.waiting, w)
	s.mu.Unlock()
	s.signal()
	select {
	case <-w.fate:
		return nil
	case <-ctx.Done():
		s.mu.Lock()
		s.waiting = slices.DeleteFunc(s.waiting, func(x *simWaiter) bool { return x == w })
		s.mu.Unlock()
		return ctx.Err()
	}
}

// quiet waits until every goroutine of the bubble but the controller is
// blocked, and answers the waiters in a fixed order.
func (s *simSched) quiet() []*simWaiter {
	synctest.Wait()
	s.mu.Lock()
	defer s.mu.Unlock()
	ws := slices.Clone(s.waiting)
	slices.SortFunc(ws, func(a, b *simWaiter) int {
		if c := cmp.Compare(a.sortKey(), b.sortKey()); c != 0 {
			return c
		}
		return cmp.Compare(a.n, b.n)
	})
	for i := 1; i < len(ws); i++ {
		if ws[i].sortKey() == ws[i-1].sortKey() {
			s.ties++
		}
	}
	return ws
}

// release gives w its fate.
func (s *simSched) release(w *simWaiter, f simFate) {
	s.mu.Lock()
	s.waiting = slices.DeleteFunc(s.waiting, func(x *simWaiter) bool { return x == w })
	s.steps++
	h := fnv.New64a()
	fmt.Fprintf(h, "%d|%s|%s|%s|%s|%s", s.trace, time.Now().UTC().Format(time.RFC3339Nano), w.actor, w.what, w.desc, f)
	s.trace = h.Sum64()
	if s.keep {
		s.record = append(s.record, fmt.Sprintf("%s %s %s %s %s", time.Now().UTC().Format("01-02 15:04:05.000000000"), w.actor, w.what, w.desc, f))
	}
	s.mu.Unlock()
	w.fate <- f
}

// note hashes a world event into the trace.
func (s *simSched) note(ev string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	h := fnv.New64a()
	fmt.Fprintf(h, "%d|%s|%s", s.trace, time.Now().UTC().Format(time.RFC3339Nano), ev)
	s.trace = h.Sum64()
	if s.keep {
		s.record = append(s.record, time.Now().UTC().Format("01-02 15:04:05.000000000")+" world "+ev)
	}
}

// kill stops an enclave for good: its waiting calls and every later one
// hang until their contexts end.
func (s *simSched) kill(enclave string) {
	s.mu.Lock()
	s.dead[enclave] = true
	var mine []*simWaiter
	for _, w := range s.waiting {
		if enclaveOf(w.actor) == enclave {
			mine = append(mine, w)
		}
	}
	s.mu.Unlock()
	for _, w := range mine {
		s.mu.Lock()
		s.waiting = slices.DeleteFunc(s.waiting, func(x *simWaiter) bool { return x == w })
		s.mu.Unlock()
		w.fate <- simFate{never: true}
	}
}

// simClock is the engines' clock (providersync.Clock): the bubble's time,
// with every wake of a wait or a timer going through the controller, so
// that two engine goroutines whose waits end at one instant never run at
// once either.
type simClock struct{ sched *simSched }

func (c simClock) Now() time.Time { return time.Now() }

func (c simClock) AfterFunc(d time.Duration, f func()) func() bool {
	t := time.AfterFunc(d, func() {
		_, _ = c.sched.yield(withActor(context.Background(), "~timer"), "clock", "timer", false)
		f()
	})
	return t.Stop
}

func (c simClock) Sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
	case <-ctx.Done():
		return ctx.Err()
	}
	_, err := c.sched.yield(ctx, "clock", "sleep", false)
	return err
}
