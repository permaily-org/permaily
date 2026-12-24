package providersync_test

import (
	"context"
	"slices"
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

// publishedThenStale leaves a Gmail message's claim importing over a copy
// its writer published (every part and the item written, the claim's mark
// cut), and plays the clock past ClaimStale, so the next import is a stale
// takeover.
func publishedThenStale(t *testing.T, kind contracts.MailboxKind) (*world, *enclave, string, providers.Occurrence) {
	t.Helper()
	w := newWorld(t, kind)
	w.history = 0
	a := w.enclave()
	w.fill()
	id := w.connect(a)
	w.settle(a, id, 3)
	o := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	cut := w.st.Cut(providersynctest.Match{Step: store.StepEntry, KeyPrefix: inbox.KeySeenProvider, Nth: 2})
	done := pollIn(a, id)
	cut.Wait(t)
	cut.Fail(providersynctest.ErrCut)
	<-done
	if c := w.claim(a, id, o); c == nil || c.State != mailboxes.ClaimImporting || len(w.messages(id)) != 1 {
		t.Fatalf("claim %+v, %d copies: want importing over a published copy", c, len(w.messages(id)))
	}
	w.clock.Advance(mailboxes.ClaimStale + time.Second)
	return w, a, id, o
}

// F1: a stale importing takeover whose message is then refused for a
// reason that is no evidence it is gone (too large, unreadable three times)
// never removes the copy its earlier writer published: the copy stands
// and the claim is marked stored over it.
func TestF1ARefusalIsNoDeletion(t *testing.T) {
	for name, raw := range map[string]func(providers.Source, context.Context, providers.Occurrence, []byte) (providers.Fetched, error){
		"too large": func(providers.Source, context.Context, providers.Occurrence, []byte) (providers.Fetched, error) {
			return providers.Fetched{}, providers.ErrTooLarge
		},
		"unreadable": func(providers.Source, context.Context, providers.Occurrence, []byte) (providers.Fetched, error) {
			return providers.Fetched{}, providers.ErrInvalid
		},
	} {
		t.Run(name, func(t *testing.T) {
			w, a, id, o := publishedThenStale(t, contracts.MailboxGmail)
			w.hooks.set(func(h *hooks) { h.raw = raw })
			for range 4 {
				w.poll(a, id)
				w.clock.Advance(mailboxes.ClaimStale + time.Second)
			}
			if !w.stored(a, id, o) || len(w.messages(id)) != 1 {
				t.Fatalf("claim %+v, %d copies: a refusal removed a published copy", w.claim(a, id, o), len(w.messages(id)))
			}
		})
	}
}

// F1: accepted evidence still deletes: the stale takeover finds the message
// in the trash, and the copy goes.
func TestF1EvidenceStillDeletesAStaleTakeover(t *testing.T) {
	w, a, id, o := publishedThenStale(t, contracts.MailboxGmail)
	w.fake.Exclude(t, o)
	w.settle(a, id, 3)
	if w.stored(a, id, o) || len(w.messages(id)) != 0 {
		t.Fatalf("claim %+v, %d copies: evidence did not delete", w.claim(a, id, o), len(w.messages(id)))
	}
}

// F1: a Graph stale takeover whose message is now in a child of junk (not
// evidence, choice 48) keeps the copy its earlier writer published.
func TestF1AGraphChildOfJunkIsNoDeletion(t *testing.T) {
	w, a, id, o := publishedThenStale(t, contracts.MailboxOutlook)
	w.fake.Move(o, w.fake.AddFolder(providerstest.GraphJunk, ""))
	for range 3 {
		w.poll(a, id)
		w.clock.Advance(mailboxes.ClaimStale + time.Second)
	}
	if !w.stored(a, id, o) || len(w.messages(id)) != 1 {
		t.Fatalf("claim %+v, %d copies: a child of junk removed a published copy", w.claim(a, id, o), len(w.messages(id)))
	}
}

// lostSync deletes a mailbox's sync entry, as a storage fault would (G4).
func lostSync(w *world, id string) {
	w.t.Helper()
	ent, err := w.st.Memory.GetEntry(bg, inbox.Partition(id), mailboxes.KeySync)
	must(w.t, err)
	must(w.t, w.st.Memory.DeleteEntryAt(bg, ent))
}

// F3: a lost checkpoint made again and its reset are one intent. Cut
// between the sync made again (Gmail's new baseline in it) and the write
// that starts the resync, the next step still resets: a message deleted
// for good while the position was lost is mirrored by the reconciliation.
func TestF3ALostCheckpointsResetSurvivesACut(t *testing.T) {
	for _, kind := range []contracts.MailboxKind{contracts.MailboxGmail, contracts.MailboxOutlook} {
		t.Run(string(kind), func(t *testing.T) {
			w := newWorld(t, kind)
			w.history = 0
			a := w.enclave()
			w.fill()
			id := w.connect(a)
			w.settle(a, id, 3)
			o := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
			w.settle(a, id, 3)
			if !w.stored(a, id, o) {
				t.Fatal("not stored")
			}
			lostSync(w, id)
			w.fake.Delete(t, o)
			cut := w.st.Cut(providersynctest.Match{Step: store.StepEntry, KeyPrefix: mailboxes.KeySync, Nth: 2})
			done := pollIn(a, id)
			cut.Wait(t)
			cut.Fail(providersynctest.ErrCut)
			<-done
			w.settle(a, id, 6)
			if w.stored(a, id, o) || len(w.messages(id)) != 0 {
				t.Fatalf("a message deleted while the checkpoint was lost kept its copy: %+v", readSync(w, a, id))
			}
		})
	}
}

// cutAt polls until a write whose key starts with prefix is reached while
// when() holds, and fails that write; the other writes go through.
func cutAt(t *testing.T, w *world, a *enclave, id, prefix string, when func() bool) {
	t.Helper()
	cut := w.st.Cut(providersynctest.Match{Step: store.StepEntry, KeyPrefix: prefix})
	for range 40 {
		done := pollIn(a, id)
		for polling := true; polling; {
			select {
			case <-cut.Reached():
				if when() {
					cut.Fail(providersynctest.ErrCut)
					<-done
					return
				}
				next := w.st.Cut(providersynctest.Match{Step: store.StepEntry, KeyPrefix: prefix})
				cut.Release()
				cut = next
			case <-done:
				// The cut waits for the next poll.
				polling = false
			}
		}
		w.clock.Advance(providersync.PollEvery)
	}
	t.Fatal("the window was never reached")
}

// F3: an IMAP reset's new epoch and the reconciliation of the old one are
// one intent: cut after one and before the other, the old epoch's copies
// still go, and nothing is held twice.
func TestF3AnIMAPResetSurvivesACut(t *testing.T) {
	w, a, _, id := imapWorld(t)
	o := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	w.settle(a, id, 2)
	if !w.stored(a, id, o) {
		t.Fatal("not stored")
	}
	w.fake.Revalidate("INBOX")
	// The new epoch written, the resync not yet.
	window := func() bool {
		s := readSync(w, a, id)
		for _, f := range readFolds(w, a, id) {
			if f.Reset && s.Reconcile == nil {
				return true
			}
		}
		return false
	}
	cutAt(t, w, a, id, mailboxes.KeySync, window)
	w.settle(a, id, 6)
	w.presence(a, id)
	if w.stored(a, id, o) || len(w.messages(id)) != 1 {
		t.Fatalf("%d copies, the old epoch's stored %v", len(w.messages(id)), w.stored(a, id, o))
	}
}

// F3: Graph's mark of a folder gone for good and the reconciliation it
// starts are one intent: cut after the mark and before the write that
// starts it, the next step starts it, and the folder's copies go.
func TestF3AGoneFolderSurvivesACut(t *testing.T) {
	w, a, _, id := graphWorld(t)
	c := w.fake.AddFolder("", "")
	w.settle(a, id, 2)
	o := w.fake.AddTo(c, providerstest.Message(1), w.clock.Now())
	w.settle(a, id, 2)
	if !w.stored(a, id, o) {
		t.Fatal("not stored")
	}
	w.fake.DeleteFolder(c)
	marked := func() bool {
		for _, f := range readFolds(w, a, id) {
			if f.Role == "gone" {
				return true
			}
		}
		return false
	}
	cutAt(t, w, a, id, mailboxes.KeySync, marked)
	if !marked() {
		t.Fatal("the folder was never marked gone")
	}
	w.settle(a, id, 8)
	if w.stored(a, id, o) {
		t.Fatalf("the gone folder's copy was kept: %+v", readSync(w, a, id))
	}
}

// without drops o from every page a listing answers.
func without(o providers.Occurrence, p providers.Page) providers.Page {
	for i := range p.Units {
		p.Units[i].Changes = slices.DeleteFunc(slices.Clone(p.Units[i].Changes), func(c providers.Change) bool { return c.Occurrence == o })
	}
	return p
}

// F5: a live Graph message whose import a cut left importing, then finished
// by a reconciliation (no listing gives it a date), is still stored as
// live: its origin is rebuilt from the message's own date.
func TestF5AReconciliationKeepsALiveOrigin(t *testing.T) {
	w, a, _, id := graphWorld(t)
	raw := append([]byte("Date: "+w.clock.Now().Format(time.RFC1123Z)+"\r\n"), providerstest.Message(1)...)
	o := w.fake.Add(t, raw, w.clock.Now())
	cut := w.st.Cut(providersynctest.Match{Step: store.StepRaw})
	done := pollIn(a, id)
	cut.Wait(t)
	cut.Fail(providersynctest.ErrCut)
	<-done
	if c := w.claim(a, id, o); c == nil || c.State != mailboxes.ClaimImporting {
		t.Fatalf("claim %+v", c)
	}
	// Only the reconciliation names the message from now on.
	w.hooks.set(func(h *hooks) {
		h.live = func(src providers.Source, ctx context.Context, r providers.LiveRequest) (providers.Page, error) {
			p, err := src.Live(ctx, r)
			return without(o, p), err
		}
		h.enumerate = func(src providers.Source, ctx context.Context, r providers.EnumerateRequest) (providers.Page, error) {
			p, err := src.Enumerate(ctx, r)
			return without(o, p), err
		}
	})
	lostSync(w, id)
	w.clock.Advance(mailboxes.ClaimStale + time.Second)
	w.settle(a, id, 6)
	if !w.stored(a, id, o) {
		t.Fatalf("claim %+v", w.claim(a, id, o))
	}
	history, err := inbox.NewReaderAt(w.st, w.clock.Now).History(bg, w.box(a, id).Box, w.claim(a, id, o).Message)
	if err != nil || history {
		t.Fatalf("a live message stored as history: %v %v", history, err)
	}
}
