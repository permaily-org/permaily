package providersync_test

import (
	"sync/atomic"
	"testing"

	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/providerstest"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/services/providersync"
)

// T179 (the full overlap, J3): a stable Graph page of the inbox whose
// prefix is held copies moved to another included folder (removals, each
// checked) and whose tail is an addition. A step checks the prefix, writes
// it terminal with its unit's nonce and hits its cutoff; a reset of another
// folder starts a reconciliation of every Graph claim, which checks the
// same claims before the unit's replay, its page write lost once; the
// unit's end write is lost too. The replay asks the provider nothing for
// the prefix and reaches its tail; the reconciliation's resumption asks
// nothing for the claims it checked and reaches its last; a claim one pass
// changed (deleted for good between them) is checked again by the other;
// the inbox's cursor never passes a claim that is not terminal. A counting
// transport holds each message to its calls: one check each by the unit
// and by the reconciliation, the deleted one's last, and the addition's
// parent, body and parent once.
func TestT179TheOverlap(t *testing.T) {
	w, a, b, id := graphWorld(t)
	other := w.fake.AddFolder("", "")
	reset := w.fake.AddFolder("", "")
	w.settle(a, id, 3)
	const prefix = 5
	var held []providers.Occurrence
	for i := range prefix {
		held = append(held, w.fake.Add(t, providerstest.Message(i+1), w.clock.Now()))
	}
	w.settle(a, id, 3)
	for _, o := range held {
		if !w.stored(a, id, o) {
			t.Fatal("not held")
		}
		w.fake.Move(o, other)
	}
	tail := w.fake.Add(t, providerstest.Message(100), w.clock.Now())
	// The counting transport, and the unit's cutoff after its prefix.
	// The step's cutoff once its prefix is checked: the tail's first call
	// fails, which ends the poll (its claim is left to be taken over).
	var ended atomic.Bool
	w.fake.Before = func(c providerstest.Call) error {
		for _, o := range c.Occurrences {
			if o == tail && ended.CompareAndSwap(false, true) {
				return providers.ErrUnavailable
			}
		}
		return nil
	}
	before := map[providers.Occurrence]int{}
	for _, o := range append(held, tail) {
		before[o] = w.askedAbout(o)
	}
	w.poll(a, id)
	asked := func(o providers.Occurrence) int { return w.askedAbout(o) - before[o] }
	for _, o := range held {
		if asked(o) != 1 {
			t.Fatalf("the unit asked about a held copy %d times", asked(o))
		}
	}
	unit := map[providers.Occurrence]string{}
	for _, o := range held {
		c := w.claim(a, id, o)
		if c == nil || c.State != mailboxes.ClaimStored || c.CheckedIn == "" {
			t.Fatalf("the prefix was not checked: %+v", c)
		}
		unit[o] = c.CheckedIn
	}
	if w.stored(a, id, tail) {
		t.Fatal("the step passed its cutoff")
	}
	w.fake.Before = nil
	w.clock.Advance(mailboxes.ClaimStale)
	// Between the passes, one of the prefix is deleted for good.
	gone := held[prefix-1]
	w.fake.Delete(t, gone)
	// The reconciliation, its page write lost once: another folder's reset
	// in B, whose sync write after its checks is cut.
	w.fake.ExpireFolder(reset)
	w.clock.Advance(providersync.PollEvery)
	reconciled := func() bool {
		n := 0
		for _, o := range held[:prefix-1] {
			if c := w.claim(b, id, o); c != nil && c.ReconciledIn != "" {
				n++
			}
		}
		return n == prefix-1
	}
	cutAt(t, w, b, id, mailboxes.KeySync, reconciled)
	// The unit's replay in A, its end write lost.
	stored := func() bool { return w.stored(a, id, tail) }
	// The reconciliation checked each once more; B's replay of the unit
	// asked nothing for the prefix and brought the tail.
	for _, o := range held[:prefix-1] {
		if asked(o) != 2 {
			t.Fatalf("after the reconciliation a held copy was asked about %d times, want 2", asked(o))
		}
	}
	tailAsked := asked(tail)
	cutAt(t, w, a, id, mailboxes.KeyFold, stored)
	// The resumption of the reconciliation after its lost page write, and
	// A's replay after its lost end write, ask nothing more of the prefix.
	for _, o := range held[:prefix-1] {
		if asked(o) != 2 {
			t.Fatalf("a resumption asked about a checked copy again: %d", asked(o))
		}
	}
	away := len(w.away(id)) > 0
	for range 6 {
		w.poll(a, id)
		w.poll(b, id)
		w.clock.Advance(providersync.PollEvery)
	}
	if !w.stored(a, id, tail) || w.stored(a, id, gone) {
		t.Fatalf("the tail held %v, the deleted copy held %v", w.stored(a, id, tail), w.stored(a, id, gone))
	}
	for _, o := range held[:prefix-1] {
		c := w.claim(a, id, o)
		if c.State != mailboxes.ClaimStored || c.CheckedIn != unit[o] || c.ReconciledIn == "" {
			t.Fatalf("a proof lost: %+v", c)
		}
		// One check by the unit, one by the reconciliation, and one by
		// the hourly pass when the reconciliation found it in a folder not
		// live (the reset cleared every folder's live) and kept it away.
		if n := asked(o); n != 2 && (n != 3 || !away) {
			t.Errorf("a held copy asked about %d times", n)
		}
	}
	// The deleted one: the unit's check, then the reconciliation's 404,
	// then nothing.
	if n := asked(gone); n < 2 || n > 3 {
		t.Errorf("the deleted copy asked about %d times", n)
	}
	// The tail: its parent, its body and its parent again, once, and a
	// check by the reconciliation it changed under (and the hourly pass's).
	if tailAsked < 3 || asked(tail) > tailAsked+2 {
		t.Errorf("the addition asked about %d times, %d by the replay", asked(tail), tailAsked)
	}
	if s := readSync(w, a, id); s.Reconcile != nil {
		t.Fatal("the reconciliation did not reach its last claim")
	}
}
