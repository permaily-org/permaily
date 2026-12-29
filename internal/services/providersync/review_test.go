package providersync_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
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

// F5 and G8: a live Graph message whose import a cut left importing, then
// finished by a reconciliation (no listing gives it a date), is still
// stored as live: its origin is the one its claim stored when the live
// stream made it, whatever the sender's Date header says.
func TestF5AReconciliationKeepsALiveOrigin(t *testing.T) {
	w, a, _, id := graphWorld(t)
	// A sender's Date header a year old: what a sender writes is no
	// origin (G8); the claim's stored one is.
	raw := append([]byte("Date: "+w.clock.Now().AddDate(-1, 0, 0).Format(time.RFC1123Z)+"\r\n"), providerstest.Message(1)...)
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

// F8: a person's half-done delete whose finish fails is not dropped: the
// unit that met it waits and the next poll finishes it.
func TestF8AFailedFinishOfAPersonsDeleteIsKept(t *testing.T) {
	w, a, _, id := gmailWorld(t)
	o := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	w.settle(a, id, 2)
	box, err := a.mb.Open(bg, caller(), id, mailboxes.AccessDeleteMessages)
	must(t, err)
	reader := inbox.NewReaderAt(w.st, w.clock.Now)
	msg := w.claim(a, id, o).Message
	cut := w.st.Cut(providersynctest.Match{Step: store.StepEntry, KeyPrefix: inbox.KeySeenProvider})
	go func() { cut.Wait(t); cut.Ambiguous(providersynctest.ErrCut) }()
	if _, err := reader.Delete(bg, box, []string{msg}); err == nil {
		t.Fatal("the delete's lost answer was not an error")
	}
	// The record that names the message comes; the finish fails once.
	w.fake.Relabel(o, "STARRED", "INBOX")
	fail := w.st.Cut(providersynctest.Match{Step: store.StepDeleteItem})
	done := pollIn(a, id)
	fail.Wait(t)
	fail.Fail(providersynctest.ErrCut)
	<-done
	w.settle(a, id, 3)
	if n := len(w.messages(id)); n != 0 {
		t.Fatalf("%d copies: a failed finish of the person's delete was dropped", n)
	}
}

// slow makes every call of a kind the hook names take d of the played clock.
func slow(w *world, d time.Duration, evidence, enumerate bool) {
	w.hooks.set(func(h *hooks) {
		if evidence {
			h.evidence = func(src providers.Source, ctx context.Context, s providers.Scope, os []providers.Occurrence) ([]providers.Evidence, error) {
				w.clock.Advance(d)
				return src.Evidence(ctx, s, os)
			}
		}
		if enumerate {
			h.enumerate = func(src providers.Source, ctx context.Context, r providers.EnumerateRequest) (providers.Page, error) {
				w.clock.Advance(d)
				return src.Enumerate(ctx, r)
			}
		}
	})
}

// folderClaims are an IMAP folder's claims, in key order.
func folderClaims(w *world, a *enclave, id, folder string) []mailboxes.ProviderClaim {
	return slices.DeleteFunc(claims(w, a, id), func(c mailboxes.ProviderClaim) bool { return c.Occurrence.Folder != folder })
}

// F9: a vanished IMAP folder's pass walks every page of its claims: past
// a first hundred that hold nothing it still finds the held ones, and its
// cursor is dropped only after a whole walk found nothing held.
func TestF9AVanishedFolderWalksEveryPage(t *testing.T) {
	w, a, _, id := imapWorld(t)
	w.fake.AddFolder("X", "")
	w.settle(a, id, 2)
	for i := range 150 {
		w.fake.AddTo("X", providerstest.Message(i+1), w.clock.Now())
	}
	w.settle(a, id, 6)
	cs := folderClaims(w, a, id, "X")
	if len(cs) != 150 {
		t.Fatalf("%d claims", len(cs))
	}
	for _, c := range cs[:100] {
		w.fake.Delete(t, c.Occurrence)
	}
	w.presence(a, id)
	w.presence(a, id)
	if n := len(w.messages(id)); n != 50 {
		t.Fatalf("%d copies after the first hundred went", n)
	}
	w.fake.DeleteFolder("X")
	for range 3 {
		w.presence(a, id)
		w.clock.Advance(providersync.MissingFor)
	}
	if n := len(w.messages(id)); n != 0 {
		t.Fatalf("%d copies of a folder deleted for good kept", n)
	}
}

// F9: a presence pass cut by time resumes where it stopped: a message
// expunged among the claims of a third page is mirrored, though no step
// can walk three pages.
func TestF9APresencePassResumes(t *testing.T) {
	w, a, _, id := imapWorld(t)
	for i := range 250 {
		w.fake.Add(t, providerstest.Message(i+1), w.clock.Now())
	}
	w.settle(a, id, 8)
	cs := folderClaims(w, a, id, "INBOX")
	if len(cs) != 250 {
		t.Fatalf("%d claims", len(cs))
	}
	w.fake.Delete(t, cs[240].Occurrence)
	slow(w, 28*time.Second, true, false)
	for range 6 {
		w.presence(a, id)
	}
	if w.stored(a, id, cs[240].Occurrence) {
		t.Fatal("a pass cut by time never reached its third page")
	}
}

// F10: an IMAP folder with a long backlog does not hold the others: the
// rotation moves on after each bounded slice, so new mail in the inbox is
// copied while another folder's history is still being read.
func TestF10ABacklogDoesNotHoldTheOtherFolders(t *testing.T) {
	w := newWorld(t, contracts.MailboxIMAP)
	w.fake.AddFolder("Big", "")
	for i := range 1500 {
		w.fake.AddTo("Big", []byte(fmt.Sprintf("Subject: old %d\r\n\r\nold %d\r\n", i, i)), w.clock.Now().Add(-48*time.Hour))
	}
	a := w.enclave()
	w.fill()
	id := w.connect(a)
	slow(w, 20*time.Second, false, true)
	w.poll(a, id)
	w.clock.Advance(providersync.PollEvery)
	o := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	w.poll(a, id)
	if !w.stored(a, id, o) {
		t.Fatalf("new mail waited behind another folder's backlog (%d copies so far)", len(w.messages(id)))
	}
}

// F13: a refresh that rotates the refresh token writes the grant, and the
// step carries the grant it wrote: a second 401 in that step breaks the
// grant and tells the person (Microsoft rotates at every refresh).
func TestF13ABreakAfterARotation(t *testing.T) {
	w, a, _, id := connected(t, contracts.MailboxOutlook)
	refused := func(rotated string) providerstest.TokenAnswer {
		return providerstest.TokenAnswer{Refreshed: providers.Refreshed{AccessToken: providers.NewSecret("refused-token"), RefreshToken: providers.NewSecret(rotated), ExpiresAt: start.AddDate(1, 0, 0)}}
	}
	w.tokens.answer(refused("M.rotated-1"), refused("M.rotated-2"), refused("M.rotated-3"), refused("M.rotated-4"))
	// Refused at its first call in two polls in a row (D33).
	w.poll(a, id)
	w.clock.Advance(providersync.PollEvery + providersync.PollJitter)
	w.poll(a, id)
	g := w.grantOf(a, id)
	if g.State != mailboxes.GrantBroken || g.BrokenWhy != providers.WhyUnauthorized || len(w.queue.all()) != 1 {
		t.Fatalf("grant %+v, %d notices, counts %v", g, len(w.queue.all()), a.Counts())
	}
}

// F14: a threshold of three counts one outcome in a row: a timeout and then
// two identity answers break nothing; a third identity answer in a row does.
func TestF14OneStreakPerOutcome(t *testing.T) {
	w, a, _, id := connected(t, contracts.MailboxOutlook)
	w.tokens.answer(
		providerstest.TokenAnswer{Err: &providers.Failure{Outcome: providers.OutcomeTimeout}},
		providerstest.TokenAnswer{Err: providers.ErrIdentity},
		providerstest.TokenAnswer{Err: providers.ErrIdentity},
		providerstest.TokenAnswer{Err: providers.ErrIdentity},
	)
	for i := range 4 {
		w.poll(a, id)
		if g := w.grantOf(a, id); (i < 3) != (g.State == mailboxes.GrantOK) {
			s, _ := a.ScheduleOf(bg, id)
			t.Fatalf("after %d polls: grant %s, schedule %+v", i+1, g.State, s)
		}
		w.clock.Advance(2 * time.Hour)
	}
}

// F15: a poll whose next due minute could not be written keeps the due
// entry it was found by, so the next pass finds the mailbox again instead
// of waiting for the hourly repair.
func TestF15ADueEntryIsKeptUntilItsReplacementIsWritten(t *testing.T) {
	w, a, _, id := gmailWorld(t)
	s, err := a.ScheduleOf(bg, id)
	must(t, err)
	w.clock.Advance(s.NextDue.Sub(w.clock.Now()))
	found := providersync.DuePartition(w.clock.Now())
	if _, err := w.st.Memory.GetEntry(bg, found, id); err != nil {
		t.Fatalf("no due entry: %v", err)
	}
	// The release's due write is the first write to another due minute.
	var mu sync.Mutex
	failed := false
	prev := w.st.Interrupt
	w.st.Interrupt = func(ctx context.Context, step store.Step, partition, key string) error {
		mu.Lock()
		defer mu.Unlock()
		if step == store.StepEntry && strings.HasPrefix(partition, providersync.PartitionDue) && partition != found && !failed {
			failed = true
			return providersynctest.ErrCut
		}
		return nil
	}
	a.PollNow(bg, id)
	w.st.Interrupt = prev
	if !failed {
		t.Fatal("no due write")
	}
	if _, err := w.st.Memory.GetEntry(bg, found, id); err != nil {
		t.Fatalf("the due entry the poll was found by is gone, its replacement unwritten: %v", err)
	}
}

// F6: a count goes with the claim it counts. The claim's terminal write
// lands and the step's sync write after it fails: the unit is taken again,
// and its replay counts what the lost write held, once.
func TestF6ACountSurvivesALostSyncWrite(t *testing.T) {
	t.Run("history stored", func(t *testing.T) {
		w := newWorld(t, contracts.MailboxGmail)
		o := w.fake.Add(t, providerstest.Message(1), w.clock.Now().Add(-48*time.Hour))
		a := w.enclave()
		w.fill()
		id := w.connect(a)
		// The sync write after the claim's mark fails.
		marked := func() bool { return w.stored(a, id, o) }
		cutAt(t, w, a, id, mailboxes.KeySync, marked)
		w.settle(a, id, 4)
		if s := readSync(w, a, id); s.Import.Stored != 1 || s.Import.Bytes != int64(len(providerstest.Message(1))) {
			t.Fatalf("history counted %+v", s.Import)
		}
	})
	t.Run("too large", func(t *testing.T) {
		w, a, _, id := gmailWorld(t)
		o := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
		w.hooks.set(func(h *hooks) {
			h.raw = func(providers.Source, context.Context, providers.Occurrence, []byte) (providers.Fetched, error) {
				return providers.Fetched{}, providers.ErrTooLarge
			}
		})
		ended := func() bool {
			c := w.claim(a, id, o)
			return c != nil && c.State == mailboxes.ClaimExcluded
		}
		cutAt(t, w, a, id, mailboxes.KeySync, ended)
		w.settle(a, id, 4)
		if s := readSync(w, a, id); s.TooLarge != 1 {
			t.Fatalf("too large counted %d times", s.TooLarge)
		}
	})
}

// F10's sibling in Graph: a folder whose round has many pages does not
// hold the other folders' deltas: the rotation moves on after each page.
func TestF10AGraphRoundDoesNotHoldTheOtherFolders(t *testing.T) {
	w := newWorld(t, contracts.MailboxOutlook)
	big := w.fake.AddFolder("", "")
	for i := range 1500 {
		w.fake.AddTo(big, []byte(fmt.Sprintf("Subject: old %d\r\n\r\nold %d\r\n", i, i)), w.clock.Now().Add(-48*time.Hour))
	}
	a := w.enclave()
	w.fill()
	id := w.connect(a)
	slow(w, 20*time.Second, false, true)
	w.poll(a, id)
	w.clock.Advance(providersync.PollEvery)
	o := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	w.poll(a, id)
	w.clock.Advance(providersync.PollEvery)
	w.poll(a, id)
	if !w.stored(a, id, o) {
		t.Fatalf("new mail waited behind another folder's round (%d copies so far)", len(w.messages(id)))
	}
}

// Found by T187's horizon: a Graph that answers every request, slowly (2
// seconds each), under live load, never backs the mailbox off. A step sizes
// what it opens by the time its requests take, not only by its bucket, and
// a step whose own deadline cuts a request is a step out of time, not a
// provider that did not answer.
func TestASlowGraphIsNoFailure(t *testing.T) {
	w, a, _, id := graphWorld(t)
	w.fake.Before = func(providerstest.Call) error {
		w.clock.Advance(2 * time.Second)
		return nil
	}
	var live []providers.Occurrence
	for range 4 {
		for range 60 {
			live = append(live, w.fake.Add(t, providerstest.Message(len(live)+1), w.clock.Now()))
		}
		if got := w.poll(a, id); got != providers.OutcomeOK {
			s, _ := a.ScheduleOf(bg, id)
			t.Fatalf("a slow Graph: %q, schedule %+v", got, s)
		}
		w.clock.Advance(providersync.PollEvery)
	}
	copied := 0
	for _, o := range live {
		if w.stored(a, id, o) {
			copied++
		}
	}
	if copied == 0 {
		t.Fatal("nothing copied")
	}
	t.Logf("%d of %d copied, %d steps out of time", copied, len(live), a.Counts()["step_out_of_time"])
}

// F8 in IMAP's folder passes: the presence pass meets a person's half-done
// delete whose finish fails: the pass ends with the failure, and the next
// one finishes it.
func TestF8AFolderPassKeepsAnOwedFinish(t *testing.T) {
	w, a, _, id := imapWorld(t)
	o := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	w.settle(a, id, 2)
	box, err := a.mb.Open(bg, caller(), id, mailboxes.AccessDeleteMessages)
	must(t, err)
	reader := inbox.NewReaderAt(w.st, w.clock.Now)
	cut := w.st.Cut(providersynctest.Match{Step: store.StepEntry, KeyPrefix: inbox.KeySeenProvider})
	go func() { cut.Wait(t); cut.Ambiguous(providersynctest.ErrCut) }()
	if _, err := reader.Delete(bg, box, []string{w.claim(a, id, o).Message}); err == nil {
		t.Fatal("the delete's lost answer was not an error")
	}
	fail := w.st.Cut(providersynctest.Match{Step: store.StepDeleteItem})
	w.clock.Advance(providersync.PresenceEvery)
	done := pollIn(a, id)
	fail.Wait(t)
	fail.Fail(providersynctest.ErrCut)
	<-done
	w.presence(a, id)
	if n := len(w.messages(id)); n != 0 {
		t.Fatalf("%d copies: the owed finish was dropped", n)
	}
}

// The interleaving of TestT155T174TheReviewsTakeover made its own (the
// flake's): a stale takeover reads TRASH and finishes the deletion, and the
// step is cut, or not, between the claim's gone and the unit's end write;
// then the message is restored. Both endings: nothing held while it is in
// the trash, the restore copied again; and the replay after the cut asks
// the provider nothing more for the message it already decided.
func TestACutBetweenADeletionAndItsUnitsEnd(t *testing.T) {
	for _, cut := range []bool{false, true} {
		t.Run(fmt.Sprintf("cut %v", cut), func(t *testing.T) {
			w, a, b, id := gmailWorld(t)
			o := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
			// A publishes the copy and stops before its mark, for good.
			mark := w.st.Cut(providersynctest.Match{Step: store.StepEntry, KeyPrefix: inbox.KeySeenProvider, Nth: 2})
			done := pollIn(a, id)
			mark.Wait(t)
			w.fake.Relabel(o, "TRASH")
			w.clock.Advance(mailboxes.ClaimStale + time.Second)
			raws := 0
			w.fake.Before = func(c providerstest.Call) error {
				if c.Method == "raw" {
					raws++
				}
				return nil
			}
			if cut {
				gone := func() bool { c := w.claim(b, id, o); return c != nil && c.State == mailboxes.ClaimGone }
				cutAt(t, w, b, id, mailboxes.KeySync, gone)
			}
			w.settle(b, id, 3)
			if c := w.claim(b, id, o); len(w.messages(id)) != 0 || c.State != mailboxes.ClaimGone && c.State != mailboxes.ClaimExcluded {
				t.Fatalf("in the trash: %d copies, claim %s", len(w.messages(id)), c.State)
			}
			if raws != 1 {
				t.Errorf("the body was read %d times", raws)
			}
			mark.Release()
			<-done
			w.fake.Relabel(o, "INBOX")
			w.settle(b, id, 3)
			if !w.stored(b, id, o) || len(w.messages(id)) != 1 {
				t.Fatalf("the restore: stored %v, %d copies", w.stored(b, id, o), len(w.messages(id)))
			}
		})
	}
}

// G5: a person's delete whose answer is lost, landing while the engine
// reads a held copy's evidence: the check's write is refused, the claim
// is read again and found Deleted, and the person's delete is finished
// before the unit moves on; never a unit that ends with the copy readable.
func TestG5APersonsDeleteDuringACheckIsFinished(t *testing.T) {
	w, a, _, id := gmailWorld(t)
	o := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	w.settle(a, id, 2)
	box, err := a.mb.Open(bg, caller(), id, mailboxes.AccessDeleteMessages)
	must(t, err)
	reader := inbox.NewReaderAt(w.st, w.clock.Now)
	msg := w.claim(a, id, o).Message
	// A change of unknown labels: the held copy is checked.
	w.hooks.set(func(h *hooks) {
		h.live = func(src providers.Source, ctx context.Context, r providers.LiveRequest) (providers.Page, error) {
			p, err := src.Live(ctx, r)
			for i := range p.Units {
				for j := range p.Units[i].Changes {
					p.Units[i].Changes[j].Class, p.Units[i].Changes[j].Labels = providers.ClassUnknown, nil
				}
			}
			return p, err
		}
	})
	w.fake.Relabel(o, "INBOX", "STARRED")
	deleted := false
	w.fake.Before = func(c providerstest.Call) error {
		if c.Method == "evidence" && !deleted {
			deleted = true
			cut := w.st.Cut(providersynctest.Match{Step: store.StepEntry, KeyPrefix: inbox.KeySeenProvider})
			go func() { cut.Wait(t); cut.Ambiguous(providersynctest.ErrCut) }()
			if _, err := reader.Delete(bg, box, []string{msg}); err == nil {
				t.Error("the delete's lost answer was not an error")
			}
		}
		return nil
	}
	w.poll(a, id)
	if !deleted {
		t.Fatal("no check")
	}
	if n := len(w.messages(id)); n != 0 {
		t.Fatalf("%d copies readable after the unit that met the person's delete", n)
	}
}

// G2: a UIDVALIDITY change never takes away the only copy of a message
// the new epoch's enumeration would refuse. Seed a copy made by the old
// engine, which admitted any UID above the baseline as live. The folder's
// UIDVALIDITY changes: its old copy stays, kept (checked by nothing
// more), and no second one is made. A message the enumeration admits is
// copied again once its enumeration has finished, and its old copy goes.
func TestG2AResetKeepsWhatItsEnumerationRefuses(t *testing.T) {
	w, a, _, id := imapWorld(t)
	date := w.clock.Now().AddDate(0, 0, -10)
	old := w.fake.Add(t, providerstest.Message(1), date)
	b := w.box(a, id)
	imp := a.mb.Importer()
	legacy, err := imp.ClaimAs(bg, b, old, mailboxes.OriginLive, date)
	must(t, err)
	must(t, imp.Import(bg, b, legacy, mailboxes.ImportMessage{Raw: providerstest.Message(1), Origin: mailboxes.OriginLive, Date: date}))
	fresh := w.fake.Add(t, providerstest.Message(2), w.clock.Now())
	w.settle(a, id, 2)
	if !w.stored(a, id, old) || !w.stored(a, id, fresh) {
		t.Fatal("live mail not copied")
	}
	w.fake.Revalidate("INBOX")
	w.settle(a, id, 6)
	w.presence(a, id)
	w.settle(a, id, 4)
	c := w.claim(a, id, old)
	if c == nil || !c.Kept || len(w.messages(id)) != 2 {
		t.Fatalf("%d copies, the old copy's claim %+v", len(w.messages(id)), c)
	}
	if w.stored(a, id, fresh) {
		t.Fatal("the admitted message's old copy stayed")
	}
	// A later reconciliation asks nothing about the kept copy.
	asked := w.askedAbout(old)
	w.fake.Revalidate("INBOX")
	w.settle(a, id, 6)
	if w.askedAbout(old) != asked || !w.claim(a, id, old).Kept {
		t.Fatalf("the kept copy was checked again: %d → %d", asked, w.askedAbout(old))
	}
}

// liveOf says whether a Graph folder's entry in sync says live.
func liveOf(w *world, a *enclave, id, folder string) bool {
	h := ""
	for k, c := range readFolds(w, a, id) {
		if c.FolderID == folder {
			h = strings.TrimPrefix(k, mailboxes.KeyFold)
		}
	}
	for _, f := range readSync(w, a, id).Folders {
		if f.Folder == h {
			return f.Live
		}
	}
	return false
}

// G9: a reset of one Graph folder clears that folder's live only: another
// included folder keeps it, and a message moved into it is no copy kept
// away (no hourly check for ever).
func TestG9AResetClearsOnlyItsFolder(t *testing.T) {
	w, a, _, id := graphWorld(t)
	x := w.fake.AddFolder("", "")
	f := w.fake.AddFolder("", "")
	w.settle(a, id, 4)
	if !liveOf(w, a, id, f) {
		t.Fatal("F is not live")
	}
	w.fake.ExpireFolder(x)
	w.settle(a, id, 6)
	if !liveOf(w, a, id, f) {
		t.Fatal("a reset of X cleared F's live")
	}
	o := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	w.settle(a, id, 2)
	w.fake.Move(o, f)
	w.settle(a, id, 3)
	if !w.stored(a, id, o) || len(w.away(id)) != 0 {
		t.Fatalf("a move into a live folder kept away: %d entries", len(w.away(id)))
	}
}

// G4: a Graph folder's reset owes its reconciliation from the write that
// blanks its fold#: cut before the sync write that starts it, the next
// step starts it, and a message deleted for good while the position was
// lost is mirrored.
func TestG4AGraphResetOwesItsReconciliation(t *testing.T) {
	w, a, _, id := graphWorld(t)
	x := w.fake.AddFolder("", "")
	w.settle(a, id, 3)
	o := w.fake.AddTo(x, providerstest.Message(1), w.clock.Now())
	w.settle(a, id, 3)
	if !w.stored(a, id, o) {
		t.Fatal("not stored")
	}
	w.fake.ExpireFolder(x)
	w.fake.Delete(t, o)
	blank := func() bool {
		for _, c := range readFolds(w, a, id) {
			if c.FolderID == x && c.Delta == "" && readSync(w, a, id).Reconcile == nil {
				return true
			}
		}
		return false
	}
	cutAt(t, w, a, id, mailboxes.KeySync, blank)
	w.settle(a, id, 8)
	if w.stored(a, id, o) {
		t.Fatalf("a message deleted while X's position was lost kept its copy: %+v", readSync(w, a, id).Reconcile)
	}
}

// G6: Graph and IMAP count where their unit lives. An IMAP backfill stores
// history; the step's fold# write moves the folder's cursor past the unit,
// and the sync write after it fails: the count is not lost, nor taken
// twice.
func TestG6AFolderUnitsCountSurvivesALostSyncWrite(t *testing.T) {
	for _, kind := range []contracts.MailboxKind{contracts.MailboxIMAP, contracts.MailboxOutlook} {
		t.Run(string(kind), func(t *testing.T) {
			w := newWorld(t, kind)
			o := w.fake.Add(t, providerstest.Message(1), w.clock.Now().Add(-48*time.Hour))
			a := w.enclave()
			w.fill()
			id := w.connect(a)
			stored := func() bool { return w.stored(a, id, o) }
			cutAt(t, w, a, id, mailboxes.KeySync, stored)
			w.settle(a, id, 6)
			if !w.stored(a, id, o) {
				t.Fatal("not stored")
			}
			_, view, err := a.SyncView(bg, w.box(a, id).Box, kind)
			must(t, err)
			if view.Imported.Stored != 1 {
				t.Fatalf("history counted %d times", view.Imported.Stored)
			}
		})
	}
}

// G7: a unit's counted bits live with its unit, so no number of other
// units counted meanwhile makes a lost count pass for an evicted one: ten
// IMAP folders import their history, the tenth's fold# write is lost after
// its claim's mark, and every message is counted once.
func TestG7ACountIsNeverTakenForAnEvictedOne(t *testing.T) {
	w := newWorld(t, contracts.MailboxIMAP)
	var last providers.Occurrence
	for i := range 10 {
		name := fmt.Sprintf("F%d", i)
		w.fake.AddFolder(name, "")
		last = w.fake.AddTo(name, providerstest.Message(i+1), w.clock.Now().Add(-48*time.Hour))
	}
	a := w.enclave()
	w.fill()
	id := w.connect(a)
	stored := func() bool { return w.stored(a, id, last) }
	cutAt(t, w, a, id, mailboxes.KeyFold, stored)
	w.settle(a, id, 8)
	if c := mailboxCounts(w, a, id); c.Stored != 10 || len(w.messages(id)) != 10 {
		t.Fatalf("%d copies, counted %+v", len(w.messages(id)), c)
	}
}

// G10: what an enclave keeps of a mailbox in its memory is forgotten when
// the enclave has not polled it for ForgetAfter (another enclave polls it,
// say), and when a poll finds the mailbox ended; both counted.
func TestG10EndedAndIdleMailboxesAreForgotten(t *testing.T) {
	for _, kind := range []contracts.MailboxKind{contracts.MailboxGmail, contracts.MailboxOutlook, contracts.MailboxIMAP} {
		t.Run(string(kind), func(t *testing.T) {
			w := newWorld(t, kind)
			w.history = 0
			a := w.enclave()
			w.fill()
			id := w.connect(a)
			w.settle(a, id, 2)
			if !a.Remembered(id) {
				t.Fatal("nothing remembered")
			}
			w.clock.Advance(providersync.ForgetAfter)
			a.Prune()
			if a.Remembered(id) {
				t.Fatal("an idle mailbox is still remembered")
			}
			w.settle(a, id, 2)
			if !a.Remembered(id) {
				t.Fatal("nothing remembered again")
			}
			must(t, a.mb.Disconnect(bg, caller(), id))
			w.poll(a, id)
			if a.Remembered(id) || a.Counts()["mailbox_forgotten"] != 2 {
				t.Fatalf("an ended mailbox is still remembered: counts %v", a.Counts())
			}
		})
	}
}

// G6: a folder retired keeps its counts: they move to sync's own, so the
// person's view still says what was copied from it.
func TestG6ARetiredFolderKeepsItsCounts(t *testing.T) {
	w := newWorld(t, contracts.MailboxIMAP)
	w.fake.AddFolder("Old", "")
	o := w.fake.AddTo("Old", providerstest.Message(1), w.clock.Now().Add(-48*time.Hour))
	a := w.enclave()
	w.fill()
	id := w.connect(a)
	w.settle(a, id, 4)
	if !w.stored(a, id, o) || mailboxCounts(w, a, id).Stored != 1 {
		t.Fatalf("counted %+v", mailboxCounts(w, a, id))
	}
	w.fake.DeleteFolder("Old")
	for range 3 {
		w.presence(a, id)
		w.clock.Advance(providersync.MissingFor)
	}
	for _, c := range readFolds(w, a, id) {
		if c.Name == "Old" {
			t.Fatal("the folder was not retired")
		}
	}
	if c := mailboxCounts(w, a, id); c.Stored != 1 {
		t.Fatalf("a retired folder's counts: %+v", c)
	}
	_, view, err := a.SyncView(bg, w.box(a, id).Box, contracts.MailboxIMAP)
	must(t, err)
	if view.Imported.Stored != 1 {
		t.Fatalf("the view says %d copied", view.Imported.Stored)
	}
}

func TestReviewH4AnIMAPResetKeepsCumulativeCounts(t *testing.T) {
	w := newWorld(t, contracts.MailboxIMAP)
	o := w.fake.Add(t, providerstest.Message(1), w.clock.Now().Add(-48*time.Hour))
	a := w.enclave()
	w.fill()
	id := w.connect(a)
	w.settle(a, id, 4)
	if n := mailboxCounts(w, a, id).Stored; n != 1 {
		t.Fatalf("initial count %d", n)
	}
	w.fake.Delete(t, o)
	w.fake.Revalidate("INBOX")
	w.settle(a, id, 6)
	if n := mailboxCounts(w, a, id).Stored; n != 1 {
		t.Fatalf("reset erased cumulative count: got %d", n)
	}
}

func TestReviewH6FailedTerminalWriteDoesNotCountTwice(t *testing.T) {
	w, a, _, id := gmailWorld(t)
	w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	w.hooks.set(func(h *hooks) {
		h.raw = func(providers.Source, context.Context, providers.Occurrence, []byte) (providers.Fetched, error) {
			return providers.Fetched{}, providers.ErrTooLarge
		}
	})
	cut := w.st.Cut(providersynctest.Match{Step: store.StepEntry, KeyPrefix: inbox.KeySeenProvider, Nth: 2})
	done := pollIn(a, id)
	cut.Wait(t)
	cut.Fail(providersynctest.ErrCut)
	<-done
	w.clock.Advance(mailboxes.ClaimStale + time.Second)
	w.settle(a, id, 4)
	if n := readSync(w, a, id).TooLarge; n != 1 {
		t.Fatalf("one oversized message counted %d times", n)
	}
}

func TestReviewH1AResetDuringPresenceKeepsTheOnlyCopy(t *testing.T) {
	w, a, _, id := imapWorld(t)
	o := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	w.settle(a, id, 2)
	reset := false
	w.hooks.set(func(h *hooks) {
		h.evidence = func(src providers.Source, ctx context.Context, sc providers.Scope, os []providers.Occurrence) ([]providers.Evidence, error) {
			if !reset {
				reset = true
				w.fake.Revalidate("INBOX")
			}
			return src.Evidence(ctx, sc, os)
		}
		h.enumerate = func(src providers.Source, ctx context.Context, r providers.EnumerateRequest) (providers.Page, error) {
			if reset {
				return providers.Page{}, providers.ErrUnavailable
			}
			return src.Enumerate(ctx, r)
		}
	})
	w.presence(a, id)
	if !reset {
		t.Fatal("presence did not run")
	}
	if !w.stored(a, id, o) || len(w.messages(id)) != 1 {
		t.Fatal("only copy removed before new enumeration")
	}
}

func TestReviewH9PresenceFinishesARacedPersonsDelete(t *testing.T) {
	w, a, _, id := imapWorld(t)
	o := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	w.settle(a, id, 2)
	box, err := a.mb.Open(bg, caller(), id, mailboxes.AccessDeleteMessages)
	must(t, err)
	r := inbox.NewReaderAt(w.st, w.clock.Now)
	msg := w.claim(a, id, o).Message
	w.fake.Delete(t, o)
	deleted := false
	w.fake.Before = func(c providerstest.Call) error {
		if c.Method == "evidence" && !deleted {
			deleted = true
			cut := w.st.Cut(providersynctest.Match{Step: store.StepEntry, KeyPrefix: inbox.KeySeenProvider})
			go func() { cut.Wait(t); cut.Ambiguous(providersynctest.ErrCut) }()
			if _, err := r.Delete(bg, box, []string{msg}); err == nil {
				t.Error("delete should return lost answer")
			}
		}
		return nil
	}
	w.presence(a, id)
	if n := len(w.messages(id)); !deleted || n != 0 {
		t.Fatalf("presence advanced past person's delete, leaving %d readable copies", n)
	}
}

// The counts' ruling: a count a step moved and its end write did not keep
// is walked again from the claims. On another enclave, by the replay of
// the unit over a claim an earlier step of it made terminal; on the same
// enclave, whose cut step's unit moved in its fold# while sync's write
// failed (no replay), by what that enclave remembers.
func TestCountsLostWithAnEndWriteAreWalkedAgain(t *testing.T) {
	tooLarge := func(w *world) {
		w.hooks.set(func(h *hooks) {
			h.raw = func(providers.Source, context.Context, providers.Occurrence, []byte) (providers.Fetched, error) {
				return providers.Fetched{}, providers.ErrTooLarge
			}
		})
	}
	t.Run("replayed by another enclave", func(t *testing.T) {
		w, a, b, id := gmailWorld(t)
		o := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
		tooLarge(w)
		cutAt(t, w, a, id, mailboxes.KeySync, func() bool {
			c := w.claim(a, id, o)
			return c != nil && c.State == mailboxes.ClaimExcluded
		})
		w.settle(b, id, 3)
		if n := readSync(w, b, id).TooLarge; n != 1 {
			t.Fatalf("too large counted %d times", n)
		}
	})
	t.Run("a folder's unit moved", func(t *testing.T) {
		w, a, _, id := imapWorld(t)
		big := make([]byte, providers.MaxMessageBytes+1)
		copy(big, providerstest.Message(1))
		o := w.fake.Add(t, big, w.clock.Now())
		cutAt(t, w, a, id, mailboxes.KeySync, func() bool {
			c := w.claim(a, id, o)
			return c != nil && c.State == mailboxes.ClaimExcluded
		})
		w.settle(a, id, 3)
		if n := readSync(w, a, id).TooLarge; n != 1 {
			t.Fatalf("too large counted %d times", n)
		}
	})
}

// D4 (the simulation, P1): a live IMAP message with no date, published by
// a writer that stopped before its mark, then its folder's UIDVALIDITY
// changed. The stale import's takeover reads the old UID's body and the
// server answers it not found, which is no evidence about a published
// copy: the evidence is read, a greater UIDVALIDITY, and G2's rule keeps
// the copy the new epoch would not admit.
func TestD4AStaleImportAfterAResetKeepsItsPublishedCopy(t *testing.T) {
	w, a, b, id := imapWorld(t)
	o := w.fake.Add(t, providerstest.Message(1), time.Time{})
	cut := w.st.Cut(providersynctest.Match{Step: store.StepEntry, KeyPrefix: inbox.KeySeenProvider, Nth: 2})
	done := pollIn(a, id)
	cut.Wait(t)
	cut.Fail(providersynctest.ErrCut)
	<-done
	if c := w.claim(a, id, o); c == nil || c.State != mailboxes.ClaimImporting || len(w.messages(id)) != 1 {
		t.Fatalf("the writer did not stop between its copy and its mark: %+v, %d copies", c, len(w.messages(id)))
	}
	w.fake.Revalidate("INBOX")
	w.clock.Advance(mailboxes.ClaimStale + time.Second)
	w.settle(b, id, 6)
	c := w.claim(b, id, o)
	if len(w.messages(id)) != 1 || c == nil || c.State != mailboxes.ClaimStored || !c.Kept {
		t.Fatalf("the only copy: %d left, claim %+v", len(w.messages(id)), c)
	}
}

// D5 (the simulation, P2): after a reset, the folder becomes excluded
// before its new epoch's enumeration finished. No enumeration will read it
// again, so its old epoch's copy is kept at once, and the reconciliation
// that owed it ends.
func TestD5AnOldEpochInAFolderNoLongerReadIsKept(t *testing.T) {
	w, a, _, id := imapWorld(t)
	w.fake.AddFolder("Work", "")
	o := w.fake.AddTo("Work", providerstest.Message(1), w.clock.Now())
	w.settle(a, id, 4)
	if !w.stored(a, id, o) {
		t.Fatal("not copied")
	}
	w.fake.Revalidate("Work")
	excluded := false
	w.hooks.set(func(h *hooks) {
		h.enumerate = func(src providers.Source, ctx context.Context, r providers.EnumerateRequest) (providers.Page, error) {
			if r.Scope.Folder == "Work" {
				return providers.Page{}, providers.ErrUnavailable
			}
			return src.Enumerate(ctx, r)
		}
		h.folders = func(src providers.Source, ctx context.Context) (providers.FolderList, error) {
			l, err := src.Folders(ctx)
			for i := range l.Folders {
				if excluded && l.Folders[i].ID == "Work" {
					l.Folders[i].Roles, l.Folders[i].Class = []string{`\Trash`}, providers.ClassExcluded
				}
			}
			return l, err
		}
	})
	w.settle(a, id, 2)
	excluded = true
	w.settle(a, id, 8)
	c := w.claim(a, id, o)
	if s := readSync(w, a, id); c == nil || c.State != mailboxes.ClaimStored || !c.Kept || s.Reconcile != nil || len(w.messages(id)) != 1 {
		t.Fatalf("claim %+v, reconcile %+v, phase %s, %d copies", c, s.Reconcile, s.Phase, len(w.messages(id)))
	}
}

// D6 (the simulation, P3): the history's time bound ends the backfill
// while a claim of its unit is open (its writer stopped between its copy
// and its mark): the page is read once more and the claim ends through a
// refusal, never left importing.
func TestD6AHistoryStoppedEndsItsOpenClaims(t *testing.T) {
	for _, kind := range []contracts.MailboxKind{contracts.MailboxGmail, contracts.MailboxIMAP} {
		t.Run(string(kind), func(t *testing.T) {
			w := newWorld(t, kind)
			w.history = 30
			a := w.enclave()
			w.fill()
			o := w.fake.Add(t, providerstest.Message(1), w.clock.Now().AddDate(0, 0, -2))
			id := w.connect(a)
			cut := w.st.Cut(providersynctest.Match{Step: store.StepEntry, KeyPrefix: inbox.KeySeenProvider, Nth: 2})
			done := pollIn(a, id)
			cut.Wait(t)
			cut.Fail(providersynctest.ErrCut)
			<-done
			if c := w.claim(a, id, o); c == nil || c.State != mailboxes.ClaimImporting {
				t.Fatalf("no claim left open: %+v", c)
			}
			w.clock.Advance(providersync.HistoryTimeMax)
			w.settle(a, id, 6)
			c := w.claim(a, id, o)
			if s := readSync(w, a, id); c == nil || !c.Terminal() || s.Import.StoppedWhy != providersync.StoppedTime {
				t.Fatalf("claim %+v, stop %q", c, s.Import.StoppedWhy)
			}
		})
	}
}

// D1 (the simulation, P2): a Graph round's first page copied a message,
// and the step's end write was lost; the message is deleted for good;
// the round is read again from its first page, a new snapshot whose delta
// begins after the deletion. The round's end owes a reconciliation, which
// finds the message gone and deletes its copy.
func TestD1AGraphRoundStartedAgainOwesAReconciliation(t *testing.T) {
	w := newWorld(t, contracts.MailboxOutlook)
	w.history = 30
	a, b := w.enclave(), w.enclave()
	w.fill()
	o := w.fake.Add(t, providerstest.Message(1), w.clock.Now().AddDate(0, 0, -1))
	id := w.connect(a)
	cutAt(t, w, a, id, mailboxes.KeyFold, func() bool { return w.stored(a, id, o) })
	if !w.stored(a, id, o) {
		t.Fatal("not copied before the cut")
	}
	w.fake.Delete(t, o)
	w.settle(b, id, 8)
	if n := len(w.messages(id)); n != 0 {
		t.Fatalf("a copy of a message deleted for good stays: %d, claim %+v", n, w.claim(b, id, o))
	}
}

// D2 (the simulation, P3): a Gmail message too large is read once: a label
// change and a reset's enumeration pass over its claim, and it is counted
// once, by its claim.
func TestD2AGmailMessageTooLargeIsReadOnce(t *testing.T) {
	w, a, _, id := gmailWorld(t)
	o := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	raws := 0
	w.hooks.set(func(h *hooks) {
		h.raw = func(providers.Source, context.Context, providers.Occurrence, []byte) (providers.Fetched, error) {
			raws++
			return providers.Fetched{}, providers.ErrTooLarge
		}
	})
	w.settle(a, id, 3)
	w.fake.Relabel(o, "INBOX", "IMPORTANT")
	w.settle(a, id, 3)
	w.fake.LosePosition(t)
	w.settle(a, id, 6)
	if c := mailboxCounts(w, a, id); raws != 1 || c.TooLarge != 1 {
		t.Fatalf("%d reads, %d counted", raws, c.TooLarge)
	}
}

// The counts' ruling: the import's result is frozen when it ends. A
// message the import found too large is still shown once its claim
// expired (SeenFor) and a walk no longer counts it.
func TestTheImportsResultOutlivesItsClaims(t *testing.T) {
	w := newWorld(t, contracts.MailboxGmail)
	w.history = 30
	a := w.enclave()
	w.fill()
	w.fake.Add(t, providerstest.Message(1), w.clock.Now().AddDate(0, 0, -1))
	w.hooks.set(func(h *hooks) {
		h.raw = func(providers.Source, context.Context, providers.Occurrence, []byte) (providers.Fetched, error) {
			return providers.Fetched{}, providers.ErrTooLarge
		}
	})
	id := w.connect(a)
	w.settle(a, id, 4)
	if r := readSync(w, a, id).Import.Result; r == nil || r.TooLarge != 1 {
		t.Fatalf("the import's result: %+v", r)
	}
	w.clock.Advance(mailboxes.SeenFor + time.Hour)
	w.settle(a, id, 3)
	m, err := a.mb.Get(bg, caller(), id)
	must(t, err)
	if s := readSync(w, a, id); s.TooLarge != 0 || m.Sync.TooLarge != 1 {
		t.Fatalf("estimate %d, shown %d", s.TooLarge, m.Sync.TooLarge)
	}
}

// G2, found by the simulation: an old epoch's copy its reset kept is
// checked by nothing more, the hourly presence pass of its folder (now
// excluded, its fold# still at the old epoch) included.
func TestAKeptOldEpochIsNotCheckedByThePresencePass(t *testing.T) {
	w, a, _, id := imapWorld(t)
	w.fake.AddFolder("Work", "")
	o := w.fake.AddTo("Work", providerstest.Message(1), w.clock.Now())
	w.settle(a, id, 4)
	w.fake.Revalidate("Work")
	excluded := false
	w.hooks.set(func(h *hooks) {
		h.enumerate = func(src providers.Source, ctx context.Context, r providers.EnumerateRequest) (providers.Page, error) {
			if r.Scope.Folder == "Work" {
				return providers.Page{}, providers.ErrUnavailable
			}
			return src.Enumerate(ctx, r)
		}
		h.folders = func(src providers.Source, ctx context.Context) (providers.FolderList, error) {
			l, err := src.Folders(ctx)
			for i := range l.Folders {
				if excluded && l.Folders[i].ID == "Work" {
					l.Folders[i].Roles, l.Folders[i].Class = []string{`\Trash`}, providers.ClassExcluded
				}
			}
			return l, err
		}
	})
	w.settle(a, id, 2)
	excluded = true
	w.settle(a, id, 8)
	c := w.claim(a, id, o)
	if c == nil || !c.Kept {
		t.Fatalf("not kept: %+v", c)
	}
	for range 3 {
		w.presence(a, id)
	}
	if again := w.claim(a, id, o); again.Version != c.Version {
		t.Fatalf("a kept copy was written again by the presence pass: version %d, then %d", c.Version, again.Version)
	}
}

// Found by the simulation: Gmail's backfill passes over a claim the live
// stream excluded too complex; a message's bytes never change, and taking
// it over read its body again only to leave it to the live stream.
func TestTheBackfillPassesOverAMessageTooComplex(t *testing.T) {
	w := newWorld(t, contracts.MailboxGmail)
	w.history = 30
	a := w.enclave()
	w.fill()
	for i := range 3 {
		w.fake.Add(t, providerstest.Message(10+i), w.clock.Now().AddDate(0, 0, -1-i))
	}
	id := w.connect(a)
	var b strings.Builder
	b.WriteString("From: a@example.org\r\nTo: b@example.org\r\nSubject: wide\r\n")
	field := "X-Pad: " + strings.Repeat("a", 15000) + "\r\n"
	for b.Len() < inbox.MaxHeaderBytes+len(field) {
		b.WriteString(field)
	}
	b.WriteString("\r\nbody\r\n")
	o := w.fake.Add(t, []byte(b.String()), w.clock.Now())
	reads := 0
	w.hooks.set(func(h *hooks) {
		h.raw = func(src providers.Source, ctx context.Context, x providers.Occurrence, buf []byte) (providers.Fetched, error) {
			if x == o {
				reads++
			}
			return src.Raw(ctx, x, buf)
		}
	})
	w.settle(a, id, 6)
	if c := w.claim(a, id, o); reads != 1 || c == nil || c.ExcludedWhy != mailboxes.ExcludedTooComplex {
		t.Fatalf("%d reads, claim %+v", reads, c)
	}
}

// A parent kept between steps (H7) only spares a read: one that places the
// message anywhere but included is read again in the step, since only
// fresh evidence decides an exclusion (and, for a stale takeover, a
// deletion). Here a kept parent says junk while the message is in the
// inbox: the step reads it afresh and copies the message.
func TestAKeptParentIsNeverEvidence(t *testing.T) {
	w, a, _, id := graphWorld(t)
	o := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	a.KeepParent(id, o.ID, providerstest.GraphJunk)
	w.settle(a, id, 3)
	if !w.stored(a, id, o) {
		t.Fatalf("a kept parent decided an exclusion: claim %+v", w.claim(a, id, o))
	}
}
