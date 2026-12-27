package webhooks_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/services/webhooks"
	"github.com/permaily-org/permaily/internal/webhook"
)

// slowEval is the connections whose next evaluation takes its time on the
// world's clock (a turn that evaluates for that long), and then answers
// fail when set.
type slowEval struct {
	webhooks.Connections
	w    *world
	mu   sync.Mutex
	took time.Duration
	fail error
	// pendings counts the evaluations asked for.
	pendings int
}

func (s *slowEval) Pending(ctx context.Context, c string, after webhooks.Progress) (*webhooks.Evaluation, error) {
	s.mu.Lock()
	took, fail := s.took, s.fail
	s.took, s.fail = 0, nil
	s.pendings++
	s.mu.Unlock()
	s.w.clock.add(took)
	if fail != nil {
		return nil, fail
	}
	return s.Connections.Pending(ctx, c, after)
}

func (s *slowEval) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pendings
}

// next makes the next evaluation take took, then answer fail.
func (s *slowEval) next(took time.Duration, fail error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.took, s.fail = took, fail
}

// slowWorld is a world whose connection of new mail has a notice frozen
// and failed (its first call unanswered), or, with frozen false, a match
// not yet frozen; at is its message.
func slowWorld(t *testing.T, frozen bool) (*world, *slowEval, *webhooks.Service, *conn, webhooks.Cursor) {
	t.Helper()
	w := newWorld(t)
	slow := &slowEval{Connections: w.fake, w: w}
	w.conns = slow
	s := w.enclave()
	c := w.make(s, made{newMail: true})
	w.clock.add(time.Minute)
	at := w.deliver(s, c, 0, true)
	if frozen {
		w.sender.set(func(x *sender) { x.script = []webhook.Outcome{webhook.OutcomeNoAnswer} })
		s.Pass(ctx)
		if len(w.sender.all()) != 1 {
			t.Fatal("the first call was not made")
		}
		w.clock.add(webhook.Wait(1))
	}
	return w, slow, s, c, at
}

// ADR 0042 (choice 52, K9), a slow turn: the minute after a source check
// that failed counts from when it failed, not from when the turn began. A
// turn that evaluates for seventy seconds and then fails the check of a
// frozen notice, or of a match not yet frozen, checks nothing again for a
// minute from then, and again once that minute has passed.
func TestASlowTurnWaitsItsMinuteFromTheFailedCheck(t *testing.T) {
	for _, frozen := range []bool{true, false} {
		t.Run(map[bool]string{true: "frozen", false: "not yet frozen"}[frozen], func(t *testing.T) {
			w, slow, s, c, at := slowWorld(t, frozen)
			w.fake.Unavailable(at, true)
			slow.next(70*time.Second, nil)
			s.Pass(ctx)
			checks := w.fake.Checks(c.Connection)
			if checks == 0 {
				t.Fatal("no source checked")
			}
			calls := len(w.sender.all())
			w.every(5*time.Second, 55*time.Second, s)
			if n := w.fake.Checks(c.Connection); n != checks {
				t.Fatalf("checked again %d times within the minute after the failed check", n-checks)
			}
			w.fake.Unavailable(at, false)
			w.every(5*time.Second, 15*time.Second, s)
			if len(w.sender.all()) != calls+1 {
				t.Fatalf("not sent once the minute passed: %d calls, %d before", len(w.sender.all()), calls)
			}
		})
	}
}

// The same old instant elsewhere in the turn: a call that fails after a
// slow evaluation is retried after its wait counted from when it failed,
// and an evaluation that fails after running seventy seconds is due again
// in the due minute a minute after the failure (the due index keeps
// minutes), never in a minute already past.
func TestASlowTurnCountsItsRetriesFromWhenTheyFailed(t *testing.T) {
	t.Run("a failed call", func(t *testing.T) {
		w, slow, s, _, _ := slowWorld(t, true)
		w.sender.set(func(x *sender) { x.script = []webhook.Outcome{webhook.OutcomeNoAnswer} })
		slow.next(70*time.Second, nil)
		s.Pass(ctx)
		if len(w.sender.all()) != 2 {
			t.Fatalf("the retry was not made: %d calls", len(w.sender.all()))
		}
		w.every(5*time.Second, webhook.Wait(2)-5*time.Second, s)
		if n := len(w.sender.all()); n != 2 {
			t.Fatalf("called again %d times before its wait from the failure", n-2)
		}
		w.every(5*time.Second, 15*time.Second, s)
		if n := len(w.sender.all()); n != 3 {
			t.Fatalf("not called once its wait passed: %d calls", n)
		}
	})
	t.Run("a failed evaluation", func(t *testing.T) {
		// A settled connection (its first due entries gone), woken by new
		// mail whose evaluation runs seventy seconds and fails.
		w := newWorld(t)
		slow := &slowEval{Connections: w.fake, w: w}
		w.conns = slow
		s := w.enclave()
		c := w.make(s, made{newMail: true})
		w.every(5*time.Second, 15*time.Minute, s)
		if d := w.dueEntries(30*time.Minute, 30*time.Minute); len(d) != 0 {
			t.Fatalf("not settled: %v", d)
		}
		w.deliver(s, c, 0, true)
		slow.next(70*time.Second, errors.New("the rules did not answer"))
		s.Pass(ctx)
		before := slow.count()
		due := w.clock.now().Add(time.Minute).Truncate(time.Minute)
		for w.clock.now().Add(time.Second).Before(due) {
			w.clock.add(time.Second)
			w.run(s)
		}
		if n := slow.count(); n != before {
			t.Fatalf("evaluated again %d times before the due minute after the failure", n-before)
		}
		w.every(5*time.Second, 15*time.Second, s)
		if slow.count() == before {
			t.Fatal("not evaluated again once the minute passed")
		}
	})
}
