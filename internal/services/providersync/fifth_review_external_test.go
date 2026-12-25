package providersync_test

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/graph/graphtest"
	"github.com/permaily-org/permaily/internal/providers/providerstest"
)

func TestFifthReviewEnumerationFinishIsNotAdmissionTime(t *testing.T) {
	w, a, _, id := imapWorld(t)
	date := w.clock.Now().Add(2 * time.Hour)
	old := w.fake.Add(t, providerstest.Message(1), date)
	for i := 2; i <= 51; i++ {
		w.fake.Add(t, providerstest.Message(i), w.clock.Now())
	}
	w.settle(a, id, 3)
	if !w.stored(a, id, old) {
		t.Fatal("live future-dated message was not copied")
	}
	w.fake.Revalidate("INBOX")
	blocked := false
	w.hooks.set(func(h *hooks) {
		h.enumerate = func(src providers.Source, ctx context.Context, q providers.EnumerateRequest) (providers.Page, error) {
			if q.Scope.Folder == "INBOX" && q.From.UIDNext > 1 {
				blocked = true
				return providers.Page{}, providers.ErrUnavailable
			}
			return src.Enumerate(ctx, q)
		}
	})
	w.settle(a, id, 2)
	if !blocked {
		t.Fatal("did not reach second enumeration page")
	}
	if !w.stored(a, id, old) {
		t.Fatal("old copy did not survive unfinished enumeration")
	}
	w.clock.Advance(3 * time.Hour)
	w.hooks.set(func(h *hooks) { h.enumerate = nil })
	w.settle(a, id, 8)
	next := old
	for _, f := range readFolds(w, a, id) {
		if f.Name == old.Folder {
			next.UIDValidity = f.UIDValidity
		}
	}
	if next.UIDValidity == old.UIDValidity {
		t.Fatal("replacement epoch was not established")
	}
	if !w.stored(a, id, old) && !w.stored(a, id, next) {
		t.Fatalf("only copy lost: old state=%s; replacement=%v",
			w.claim(a, id, old).State, w.claim(a, id, next))
	}
}

func TestFifthReviewSlowGraphNestedFolderNeverCopies(t *testing.T) {
	w := realWorld(t, contracts.MailboxOutlook)
	w.history = 0
	g := w.real.gr
	f := g.CreateFolder("inbox", "one")
	f = g.CreateFolder(f, "two")
	f = g.CreateFolder(f, "three")
	a := w.enclave()
	w.fill()
	id := w.connect(a)
	w.settle(a, id, 4)
	g.Deliver(f, w.clock.Now(), providerstest.Message(1))
	g.OnRequest(func(graphtest.Request) {
		w.clock.Advance(14 * time.Second)
	})
	for i := 0; i < 24; i++ {
		w.poll(a, id)
		if sc, err := a.ScheduleOf(bg, id); err == nil &&
			sc.NextDue.After(w.clock.Now()) {
			w.clock.Advance(sc.NextDue.Sub(w.clock.Now()))
		}
	}
	if len(w.holds(id)) != 1 {
		t.Fatalf("supported nested folder never copies at 14 seconds per call: %v",
			a.Counts())
	}
}

// TestADeepFolderAtTheSlowestPace: at 24 seconds a call, a folder eight
// links below the root under the inbox is copied, one as deep under junk
// is never, and the inbox goes on being copied meanwhile, each within a
// bounded number of polls (the fifth review of #310, S2): the links read in
// one step are kept for the next, so the walk moves at any pace.
func TestADeepFolderAtTheSlowestPace(t *testing.T) {
	w := realWorld(t, contracts.MailboxOutlook)
	w.history = 0
	g := w.real.gr
	in, junk := "inbox", g.WellKnownID("junkemail")
	for i := 2; i <= providers.MaxFolderDepth; i++ {
		in = g.CreateFolder(in, fmt.Sprintf("in%d", i))
		junk = g.CreateFolder(junk, fmt.Sprintf("junk%d", i))
	}
	a := w.enclave()
	w.fill()
	id := w.connect(a)
	w.settle(a, id, 4)
	g.Deliver(in, w.clock.Now(), providerstest.Message(1))
	g.Deliver(junk, w.clock.Now(), providerstest.Message(2))
	g.OnRequest(func(graphtest.Request) { w.clock.Advance(24 * time.Second) })
	next, deepAt := 3, -1
	for i := 0; i < 60; i++ {
		if i%6 == 0 && next < 10 {
			g.Deliver("inbox", w.clock.Now(), providerstest.Message(next))
			next++
		}
		w.poll(a, id)
		if sc, err := a.ScheduleOf(bg, id); err == nil && sc.NextDue.After(w.clock.Now()) {
			w.clock.Advance(sc.NextDue.Sub(w.clock.Now()))
		}
		held := w.holds(id)
		if slices.Contains(held, 2) {
			t.Fatalf("poll %d: a message eight links under junk was copied: %v", i, held)
		}
		if deepAt < 0 && slices.Contains(held, 1) {
			deepAt = i
		}
	}
	held := w.holds(id)
	if deepAt < 0 {
		t.Fatalf("a folder eight links under the inbox never copied at 24 seconds a call: %v, %v", held, a.Counts())
	}
	for n := 3; n < next; n++ {
		if !slices.Contains(held, n) {
			t.Fatalf("the inbox stopped while a deep folder was placed: %v lacks %d, %v", held, n, a.Counts())
		}
	}
	t.Logf("deep folder copied at poll %d; counts %v", deepAt, a.Counts())
}
