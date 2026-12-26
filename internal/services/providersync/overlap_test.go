package providersync_test

import (
	"sync/atomic"
	"testing"

	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/providerstest"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/services/providersync"
	"github.com/permaily-org/permaily/internal/services/providersync/providersynctest"
	"github.com/permaily-org/permaily/internal/store"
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

// T192 (L1), with its variants: a copy kept in X (under junk, never a
// cursor) whose message moves to F, included and live with its round
// complete; A's hourly pass looks, hands its watcher off (no write: the
// pass's checking write no longer comes before a handoff) and is paused at
// its step's end write. Until
// that write has succeeded nothing of the handoff is done. Meanwhile the
// message is back in X, F's delta position is lost, B's reset clears F's
// live and B's reconciliation keeps the copy away, and the message moves
// to F again; A's end write then conflicts, or is cut, or lands with its
// answer lost: in each the entry stays. The provider deletes the message for good before F's new
// round: the next pass deletes the copy and then its entry.
func TestT192TheStaleLive(t *testing.T) {
	for _, end := range []string{"conflicts", "cut", "lost after it was sent"} {
		t.Run(end, func(t *testing.T) {
			w, a, b, id := graphWorld(t)
			x := w.fake.AddFolder(providerstest.GraphJunk, "")
			f := w.fake.AddFolder("", "")
			w.settle(a, id, 3)
			o := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
			w.settle(a, id, 2)
			w.fake.Move(o, x)
			w.settle(a, id, 3)
			if len(w.away(id)) != 1 || !w.stored(a, id, o) {
				t.Fatalf("%d away# entries", len(w.away(id)))
			}
			w.fake.Move(o, f)
			w.clock.Advance(providersync.AwayEvery)
			sync := w.st.Cut(providersynctest.Match{Step: store.StepEntry, KeyPrefix: mailboxes.KeySync})
			done := pollIn(a, id)
			sync.Wait(t)
			if len(w.away(id)) != 1 {
				t.Fatal("the watcher was handed off before the step's end write")
			}
			// The message back in X, F's position lost: B's reset and
			// its reconciliation, which keeps the copy away; then the
			// message is in F again.
			w.fake.Move(o, x)
			w.fake.ExpireFolder(f)
			w.poll(b, id)
			w.settle(b, id, 2)
			w.fake.Move(o, f)
			switch end {
			case "conflicts":
				sync.Release()
			case "cut":
				sync.Fail(providersynctest.ErrCut)
			case "lost after it was sent":
				sync.Ambiguous(providersynctest.ErrCut)
			}
			<-done
			if len(w.away(id)) != 1 || !w.stored(a, id, o) {
				t.Fatalf("after A: %d away# entries, stored %v", len(w.away(id)), w.stored(a, id, o))
			}
			// Deleted for good before F's new round.
			w.fake.Delete(t, o)
			for range 3 {
				w.passHour(a, id)
			}
			if w.stored(a, id, o) || len(w.away(id)) != 0 {
				t.Fatalf("not mirrored: stored %v, %d away# entries", w.stored(a, id, o), len(w.away(id)))
			}
		})
	}
}

// K1: a handoff deletes the away# entry at the version it read, so one
// written again after that read stays: a look hands off a copy's watcher
// and, before its step's end write, the entry is written again (another
// writer's fresh generation); the end write succeeds, and the entry stays.
func TestAHandoffDeletesTheEntryItRead(t *testing.T) {
	w, a, _, id := graphWorld(t)
	x := w.fake.AddFolder(providerstest.GraphJunk, "")
	f := w.fake.AddFolder("", "")
	w.settle(a, id, 3)
	o := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	w.settle(a, id, 2)
	w.fake.Move(o, x)
	w.settle(a, id, 3)
	w.fake.Move(o, f)
	w.clock.Advance(providersync.AwayEvery)
	sync := w.st.Cut(providersynctest.Match{Step: store.StepEntry, KeyPrefix: mailboxes.KeySync})
	done := pollIn(a, id)
	sync.Wait(t)
	ents := w.away(id)
	if len(ents) != 1 {
		t.Fatalf("%d away# entries at the end write", len(ents))
	}
	again := ents[0]
	if err := w.st.Memory.PutEntry(bg, &again); err != nil {
		t.Fatal(err)
	}
	sync.Release()
	<-done
	if got := w.away(id); len(got) != 1 || got[0].Version != again.Version {
		t.Fatalf("the entry written after the look's read was deleted: %v", got)
	}
}

// T194's backdated arrival (O2): while the sync state is lost, a message
// dated before the history window and another dated inside it arrive in an
// included folder; the round after the reset imports the second once and
// not the first, and the person's page says mail may not have been copied
// while catching up (choice 36's words, CaughtUp).
func TestT194ABackdatedArrival(t *testing.T) {
	w, a, b, id := graphWorld(t)
	f := w.fake.AddFolder("", "")
	w.settle(a, id, 3)
	held := w.fake.Add(t, providerstest.Message(3), w.clock.Now())
	w.settle(a, id, 2)
	lostSync(w, id)
	old := w.fake.AddTo(f, providerstest.Message(1), w.clock.Now().AddDate(0, 0, -3))
	fresh := w.fake.AddTo(f, providerstest.Message(2), w.clock.Now())
	w.settle(b, id, 4)
	w.settle(a, id, 2)
	if w.stored(a, id, old) || !w.stored(a, id, fresh) || !w.stored(a, id, held) || len(w.messages(id)) != 2 {
		t.Fatalf("old %v, fresh %v, %d copies", w.stored(a, id, old), w.stored(a, id, fresh), len(w.messages(id)))
	}
	_, view, err := a.SyncView(bg, w.box(a, id).Box, w.kind)
	if err != nil || !view.CaughtUp {
		t.Fatalf("the page does not say a reset ran: %+v %v", view, err)
	}
}
