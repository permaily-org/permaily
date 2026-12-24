package providersync_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/inbox"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/providerstest"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/services/providersync"
	"github.com/permaily-org/permaily/internal/services/providersync/providersynctest"
	"github.com/permaily-org/permaily/internal/store"
)

// The review of #310 (F1 to F16): each finding's failing test.

// F12: an away# entry whose claim is no longer there (expired, or deleted
// with its partition's other entries out of order) is done with, never
// dereferenced: the pass goes on and the mailbox's other copies stay.
func TestF12AnAwayEntryWithoutItsClaim(t *testing.T) {
	w, a, _, id := graphWorld(t)
	c := w.fake.AddFolder(providerstest.GraphJunk, "")
	away := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	kept := w.fake.Add(t, providerstest.Message(2), w.clock.Now())
	w.settle(a, id, 2)
	w.fake.Move(away, c)
	w.settle(a, id, 3)
	if len(w.away(id)) != 1 {
		t.Fatalf("%d away# entries", len(w.away(id)))
	}
	claimKey := inbox.KeySeen + strings.TrimPrefix(w.away(id)[0].Key, "away#")
	ent, err := w.st.Memory.GetEntry(bg, inbox.Partition(id), claimKey)
	must(t, err)
	must(t, w.st.Memory.DeleteEntryAt(bg, ent))
	w.clock.Advance(providersync.AwayEvery)
	w.poll(a, id, providers.OutcomeOK)
	if !w.stored(a, id, kept) || a.Counts()["step_panic"] != 0 {
		t.Fatalf("another copy lost, or a panic recovered: %v", a.Counts())
	}
}

// F12: a panic in one mailbox's step, in the step's goroutine or in one it
// starts, never ends the process: it is recovered, counted and logged as a
// fixed kind (never its value), the mailbox backs off, and a later poll
// goes on.
func TestF12APanicEndsOneStepOnly(t *testing.T) {
	for _, kind := range []contracts.MailboxKind{contracts.MailboxGmail, contracts.MailboxOutlook, contracts.MailboxIMAP} {
		t.Run(string(kind), func(t *testing.T) {
			w := newWorld(t, kind)
			w.history = 0
			a := w.enclave()
			w.fill()
			id := w.connect(a)
			w.settle(a, id, 3)
			o := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
			w.hooks.set(func(h *hooks) {
				h.raw = func(providers.Source, context.Context, providers.Occurrence, []byte) (providers.Fetched, error) {
					panic("a secret the log must not hold")
				}
			})
			if got := w.poll(a, id); got != providers.OutcomeUnavailable {
				t.Fatalf("a panicking step: %q", got)
			}
			s, err := a.ScheduleOf(bg, id)
			must(t, err)
			if s.Failures != 1 || !s.BackoffUntil.After(w.clock.Now()) {
				t.Fatalf("not backed off: %+v", s)
			}
			if a.Counts()["step_panic"] != 1 || strings.Contains(w.logs.String(), "secret") || !strings.Contains(w.logs.String(), "step_panic") {
				t.Fatalf("counts %v, logs %s", a.Counts(), w.logs.String())
			}
			w.hooks.set(func(h *hooks) { h.raw = nil })
			w.clock.Advance(providersync.Backoff[0] * 2)
			w.settle(a, id, 3)
			if !w.stored(a, id, o) {
				t.Fatal("the mailbox did not go on")
			}
		})
	}
}

// F2: Gmail's backfill passes over finished claims only. A claim a dead
// worker left importing is finished (its own unit resumed, or taken over
// once stale), and the backfill does not end while it is unfinished.
func TestF2TheBackfillLeavesNoUnfinishedClaim(t *testing.T) {
	w := newWorld(t, contracts.MailboxGmail)
	o := w.fake.Add(t, providerstest.Message(1), w.clock.Now().Add(-48*time.Hour))
	a := w.enclave()
	w.fill()
	id := w.connect(a)
	cut := w.st.Cut(providersynctest.Match{Step: store.StepRaw})
	done := pollIn(a, id)
	cut.Wait(t)
	cut.Fail(providersynctest.ErrCut)
	<-done
	if c := w.claim(a, id, o); c == nil || c.State != mailboxes.ClaimImporting {
		t.Fatalf("claim %+v, want importing", c)
	}
	w.clock.Advance(providersync.PollEvery)
	w.poll(a, id)
	if s := readSync(w, a, id); !w.stored(a, id, o) && (s.Backfill == nil || s.Backfill.Done) {
		t.Fatalf("the backfill ended past an importing claim: %+v", s.Backfill)
	}
	w.clock.Advance(mailboxes.ClaimStale + time.Second)
	w.settle(a, id, 3)
	if !w.stored(a, id, o) {
		t.Fatalf("an importing claim left behind: %+v", w.claim(a, id, o))
	}
}
