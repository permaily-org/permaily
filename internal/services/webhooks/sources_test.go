package webhooks_test

import (
	"bytes"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/services/webhooks"
	"github.com/permaily-org/permaily/internal/webhook"
)

// ADR 0042 (I5, J6, choice 52): a frozen notice a source of whose match
// cannot be checked, in Recheck or in Admit, is not sent, keeps its
// identifier and body, and is due again a minute later, never sooner and
// never past its GiveUpAfter; once the source answers, the same bytes go.
func TestAFrozenNoticeWhoseSourceCannotBeCheckedWaitsAMinute(t *testing.T) {
	for _, where := range []string{"recheck", "admit"} {
		t.Run(where, func(t *testing.T) {
			w := newWorld(t)
			h := &hooks{Connections: w.fake}
			w.conns = h
			s := w.enclave()
			c := w.make(s, made{newMail: true})
			w.clock.add(time.Minute)
			at := w.deliver(s, c, 0, true)
			w.sender.set(func(x *sender) { x.script = []webhook.Outcome{webhook.OutcomeNoAnswer} })
			s.Pass(ctx)
			first := w.sender.all()
			if len(first) != 1 {
				t.Fatalf("%d calls", len(first))
			}
			if where == "recheck" {
				w.fake.Unavailable(at, true)
			} else {
				h.afterRecheck = func() { h.afterRecheck = nil; w.fake.Unavailable(at, true) }
			}
			w.clock.add(webhook.Wait(1))
			s.Pass(ctx)
			checks := w.fake.Checks(c.Connection)
			w.every(5*time.Second, 50*time.Second, s)
			if len(w.sender.all()) != 1 || w.fake.Checks(c.Connection) != checks {
				t.Fatalf("sent or checked again within the minute: %d calls, %d checks then %d", len(w.sender.all()), checks, w.fake.Checks(c.Connection))
			}
			w.fake.Unavailable(at, false)
			w.every(5*time.Second, 15*time.Second, s)
			calls := w.sender.all()
			if len(calls) != 2 || calls[1].ID != first[0].ID || !bytes.Equal(calls[1].Body, first[0].Body) {
				t.Fatalf("not the frozen notice: %d calls", len(calls))
			}
		})
	}
	t.Run("never past GiveUpAfter", func(t *testing.T) {
		w := newWorld(t)
		s := w.enclave()
		c := w.make(s, made{newMail: true})
		w.clock.add(time.Minute)
		at := w.deliver(s, c, 0, true)
		w.sender.set(func(x *sender) { x.script = []webhook.Outcome{webhook.OutcomeNoAnswer} })
		w.run(s)
		w.fake.Unavailable(at, true)
		w.clock.add(webhook.GiveUpAfter - 30*time.Second)
		w.run(s)
		w.clock.add(31 * time.Second)
		w.run(s)
		if skipped(s, webhooks.SkipGivenUp) != 1 {
			t.Fatal("not given up at its GiveUpAfter")
		}
	})
}

// ADR 0042 (K9): a match not yet frozen whose source cannot be checked is
// rewound, and its connection's new mail is not evaluated, nor any wake
// set, before the minute that check set: a hint and a restart run turns
// that evaluate nothing; at the minute it is evaluated and checked again.
func TestAMatchNotFrozenWhoseSourceCannotBeCheckedWaitsItsMinute(t *testing.T) {
	w := newWorld(t)
	s := w.enclave()
	c := w.make(s, made{newMail: true})
	w.clock.add(time.Minute)
	at := w.deliver(s, c, 0, true)
	w.fake.Unavailable(at, true)
	w.run(s)
	if len(w.sender.all()) != 0 || skipped(s, webhooks.SkipChanged) != 1 {
		t.Fatal("not rewound")
	}
	evaluated, checks := w.fake.Evaluated(c.Connection)[at], w.fake.Checks(c.Connection)
	w.deliver(s, c, 1, false)
	w.clock.add(time.Second)
	w.run(s)
	again := w.enclave()
	w.run(again)
	w.every(5*time.Second, 40*time.Second, s)
	if w.fake.Evaluated(c.Connection)[at] != evaluated || w.fake.Checks(c.Connection) != checks {
		t.Fatal("evaluated or checked before its minute")
	}
	w.fake.Unavailable(at, false)
	w.every(5*time.Second, 30*time.Second, s)
	if w.fake.Evaluated(c.Connection)[at] != evaluated+1 || len(w.sender.all()) != 1 {
		t.Fatalf("not evaluated once at its minute: %d calls", len(w.sender.all()))
	}
}
