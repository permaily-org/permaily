package providersync_test

import (
	"context"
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
