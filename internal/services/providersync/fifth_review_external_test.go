package providersync_test

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/inbox"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/graph/graphtest"
	"github.com/permaily-org/permaily/internal/providers/providerstest"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/services/providersync"
	"github.com/permaily-org/permaily/internal/services/providersync/providersynctest"
	"github.com/permaily-org/permaily/internal/store"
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

// TestSlowIMAPAndGmailKeepUp: at 24 seconds a call, from connecting to the
// end, an IMAP mailbox and a Gmail one copy their history and their live
// mail within a bounded number of polls, and an IMAP folder reset meanwhile
// (its enumeration and its reconciliation) ends: a step has room for its
// session and one call more, so a slice read in one step is worked on in
// the next (kept), the live once read to its end leaves the poll's later
// steps to the history, and an owed reconciliation has a turn each poll
// (the fifth review of #310, found by the simulation's slow lives).
func TestSlowIMAPAndGmailKeepUp(t *testing.T) {
	for _, kind := range []contracts.MailboxKind{contracts.MailboxIMAP, contracts.MailboxGmail} {
		t.Run(string(kind), func(t *testing.T) {
			w := newWorld(t, kind)
			var hist []providers.Occurrence
			for i := 1; i <= 4; i++ {
				hist = append(hist, w.fake.Add(t, providerstest.Message(i), w.clock.Now().AddDate(0, 0, -3)))
			}
			// An IMAP session's opening (its login) costs a call's time
			// too; Gmail opens nothing.
			a := w.enclaveWith(func(cfg *providersync.Config) {
				if kind == contracts.MailboxIMAP {
					cfg.Adapters[kind] = slowOpen{Adapter: cfg.Adapters[kind], clock: w.clock, local: 24 * time.Second}
				}
			})
			w.fill()
			w.fake.Before = func(providerstest.Call) error {
				w.clock.Advance(24 * time.Second)
				return nil
			}
			id := w.connect(a)
			var live []providers.Occurrence
			const polls = 48
			for i := 0; i < polls; i++ {
				if i < 4 {
					live = append(live, w.fake.Add(t, providerstest.Message(10+i), w.clock.Now()))
				}
				if i == 6 && kind == contracts.MailboxIMAP {
					w.fake.Revalidate("INBOX")
				}
				w.poll(a, id)
				w.clock.Advance(providersync.PollEvery)
			}
			for _, o := range append(slices.Clone(hist), live...) {
				if kind == contracts.MailboxIMAP && o.Folder == "INBOX" {
					// After the reset, the copy is the old epoch's or the new one's.
					continue
				}
				if !w.stored(a, id, o) {
					t.Errorf("%v not copied within %d polls at 24 seconds a call (claim %+v); counts %v", o, polls, w.claim(a, id, o), a.Counts())
				}
			}
			if n := len(w.messages(id)); n < len(hist)+len(live) {
				t.Errorf("%d copies of %d messages within %d polls; counts %v", n, len(hist)+len(live), polls, a.Counts())
			}
			if s := readSync(w, a, id); s.Reconcile != nil || s.Resync != nil {
				t.Errorf("a reconciliation (%v) or resync (%v) still owed after %d polls; counts %v", s.Reconcile != nil, s.Resync != nil, polls, a.Counts())
			}
		})
	}
}

// TestALostPositionFinishesAClaimToldLive: an addition told live, its claim
// written and its body not read yet, then the provider loses the position:
// the listing that follows finishes the claim whatever its date, a date
// ahead included (the owner's ruling on choice 36, the fifth review of
// #310). IMAP has no such claim to finish: a lost position is a new
// UIDVALIDITY, the message another occurrence.
func TestALostPositionFinishesAClaimToldLive(t *testing.T) {
	for _, kind := range []contracts.MailboxKind{contracts.MailboxGmail, contracts.MailboxOutlook} {
		t.Run(string(kind), func(t *testing.T) {
			w := newWorld(t, kind)
			a := w.enclave()
			w.fill()
			id := w.connect(a)
			w.settle(a, id, 2)
			o := w.fake.Add(t, providerstest.Message(1), w.clock.Now().AddDate(0, 0, 3))
			failed := false
			w.fake.Before = func(c providerstest.Call) error {
				if c.Method == "raw" && !failed {
					failed = true
					return providers.ErrUnavailable
				}
				return nil
			}
			w.poll(a, id)
			if !failed {
				t.Fatal("the body was never asked")
			}
			if c := w.claim(a, id, o); c == nil || c.State != mailboxes.ClaimImporting {
				t.Fatalf("the claim told live: %+v", c)
			}
			w.fake.LosePosition(t)
			w.settle(a, id, 8)
			if !w.stored(a, id, o) {
				t.Fatalf("a claim told live and dated ahead was not finished after the position was lost: %+v; %v", w.claim(a, id, o), a.Counts())
			}
		})
	}
}

// TestACutWithoutALostPositionKeepsAnAdditionToldLive: an addition told
// live and dated ahead, its step cut before its body (a failed read, as a
// crash or a deadline leaves it), with no position lost: the next steps
// copy it, for every provider (the owner's ruling on choice 36, the fifth
// review of #310).
func TestACutWithoutALostPositionKeepsAnAdditionToldLive(t *testing.T) {
	for _, kind := range []contracts.MailboxKind{contracts.MailboxGmail, contracts.MailboxOutlook, contracts.MailboxIMAP} {
		t.Run(string(kind), func(t *testing.T) {
			w := newWorld(t, kind)
			a := w.enclave()
			w.fill()
			id := w.connect(a)
			w.settle(a, id, 2)
			o := w.fake.Add(t, providerstest.Message(1), w.clock.Now().AddDate(0, 0, 3))
			failed := false
			w.fake.Before = func(c providerstest.Call) error {
				if c.Method == "raw" && !failed {
					failed = true
					return providers.ErrUnavailable
				}
				return nil
			}
			w.poll(a, id)
			if !failed {
				t.Fatal("the body was never asked")
			}
			w.settle(a, id, 8)
			if !w.stored(a, id, o) {
				t.Fatalf("an addition told live and dated ahead was lost after a cut: %+v; %v", w.claim(a, id, o), a.Counts())
			}
		})
	}
}

// TestAnEpochChangeEndsAnImportDatedAhead pins IMAP's named cost (the
// fifth review of #310, for the owner): an import claimed live and cut
// before its body, then the folder's UIDVALIDITY changes, the message
// dated three days ahead. The old occurrence's import ends with no call;
// the new epoch's listing refuses the new occurrence for its date; nothing
// ties the two without comparing content, so no copy is made, and none is
// deleted.
func TestAnEpochChangeEndsAnImportDatedAhead(t *testing.T) {
	w, a, _, id := imapWorld(t)
	o := w.fake.Add(t, providerstest.Message(1), w.clock.Now().AddDate(0, 0, 3))
	failed := false
	w.fake.Before = func(c providerstest.Call) error {
		if c.Method == "raw" && !failed {
			failed = true
			return providers.ErrUnavailable
		}
		return nil
	}
	w.poll(a, id)
	if c := w.claim(a, id, o); !failed || c == nil || c.State != mailboxes.ClaimImporting {
		t.Fatalf("the import was not cut before its body: %+v", c)
	}
	w.fake.Revalidate("INBOX")
	w.settle(a, id, 12)
	if c := w.claim(a, id, o); c == nil || c.State == mailboxes.ClaimImporting || c.State == mailboxes.ClaimStored {
		t.Fatalf("the old occurrence's import: %+v", c)
	}
	if n := len(w.messages(id)); n != 0 {
		t.Fatalf("%d copies: the cost is that none is made", n)
	}
}

// TestANewListingIsNeverAnsweredByAnOldOne: a Gmail resync's listing page,
// kept while its units are pending, never answers a later resync's first
// page, which lists what came since (the fifth review of #310: the kept
// listing page reused across resyncs lost mail).
func TestANewListingIsNeverAnsweredByAnOldOne(t *testing.T) {
	w := newWorld(t, contracts.MailboxGmail)
	a := w.enclave()
	w.fill()
	id := w.connect(a)
	w.settle(a, id, 2)
	w.fake.Add(t, providerstest.Message(1), w.clock.Now().AddDate(0, 0, -1))
	w.fake.LosePosition(t)
	failing := true
	w.fake.Before = func(c providerstest.Call) error {
		if c.Method == "raw" && failing {
			return providers.ErrUnavailable
		}
		return nil
	}
	w.poll(a, id)
	o := w.fake.Add(t, providerstest.Message(2), w.clock.Now().AddDate(0, 0, -1))
	w.fake.LosePosition(t)
	failing = false
	w.settle(a, id, 8)
	if !w.stored(a, id, o) {
		t.Fatalf("a message listed only by the second resync was not copied: %+v; %v", w.claim(a, id, o), a.Counts())
	}
}

// TestAStaleImportAtTheSlowPace: at 22 seconds a call, an IMAP session's
// opening included, a live import cut before its body and taken over
// stale ends: copied when its message is still there, gone when it is not.
// IMAP: a body read first and found gone needs its folder's Evidence after
// it, which at that pace never fit the step, so the claim was taken over
// every step for a month (IMAP 1316); asked first, the Evidence ends a gone
// one, and one there is kept for the next step to begin with its body.
// Gmail: its 404 to the body is the Evidence's own answer, and asking it
// again never fit (Gmail 1890). The fifth review of #310, found by the
// simulation's slow lives.
func TestAStaleImportAtTheSlowPace(t *testing.T) {
	for _, kind := range []contracts.MailboxKind{contracts.MailboxIMAP, contracts.MailboxGmail} {
		for _, gone := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/%s", kind, map[bool]string{false: "present", true: "gone"}[gone]), func(t *testing.T) {
				w := newWorld(t, kind)
				a := w.enclaveWith(func(cfg *providersync.Config) {
					if kind == contracts.MailboxIMAP {
						cfg.Adapters[kind] = slowOpen{Adapter: cfg.Adapters[kind], clock: w.clock, local: 22 * time.Second}
					}
				})
				w.fill()
				id := w.connect(a)
				w.settle(a, id, 2)
				o := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
				failed := false
				w.fake.Before = func(c providerstest.Call) error {
					if c.Method == "raw" && !failed {
						failed = true
						return providers.ErrUnavailable
					}
					return nil
				}
				w.poll(a, id)
				if c := w.claim(a, id, o); !failed || c == nil || c.State != mailboxes.ClaimImporting {
					t.Fatalf("the import was not cut before its body: %+v", c)
				}
				if gone {
					w.fake.Delete(t, o)
				}
				w.clock.Advance(mailboxes.ClaimStale + time.Second)
				w.fake.Before = func(providerstest.Call) error {
					w.clock.Advance(22 * time.Second)
					return nil
				}
				const polls = 24
				for range polls {
					w.poll(a, id)
					w.clock.Advance(providersync.PollEvery)
				}
				c := w.claim(a, id, o)
				switch {
				case !gone && !w.stored(a, id, o):
					t.Fatalf("a message still there not copied within %d polls at 22 seconds a call: %+v; %v", polls, c, a.Counts())
				case gone && (c == nil || c.State != mailboxes.ClaimGone || len(w.messages(id)) != 0):
					t.Fatalf("a gone message's import not ended within %d polls at 22 seconds a call: %+v; %v", polls, c, a.Counts())
				}
			})
		}
	}
}

// TestACopyKeptAwayUnchangedIsWrittenNothing: a Graph copy kept away (its
// message moved under junk, excluded with no evidence) is looked at by
// every hourly pass and written nothing while it stays there; once its
// message leaves (deleted for good, or moved into junk itself, which is
// evidence), the next pass's check deletes it. The pass wrote its claim
// checking and back stored every hour for ever (the fifth review of #310,
// the owner's ruling on lives that never had a quiet hour).
func TestACopyKeptAwayUnchangedIsWrittenNothing(t *testing.T) {
	for _, leaves := range []string{"deleted", "into junk"} {
		t.Run(leaves, func(t *testing.T) {
			w, a, _, id := graphWorld(t)
			x := w.fake.AddFolder(providerstest.GraphJunk, "")
			w.settle(a, id, 3)
			o := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
			w.settle(a, id, 2)
			w.fake.Move(o, x)
			w.settle(a, id, 3)
			if len(w.away(id)) != 1 || !w.stored(a, id, o) {
				t.Fatalf("not kept away: %d away# entries", len(w.away(id)))
			}
			w.passHour(a, id)
			v := w.claim(a, id, o).Version
			for range 24 {
				w.passHour(a, id)
			}
			if c := w.claim(a, id, o); c.Version != v || len(w.away(id)) != 1 {
				t.Fatalf("a day of hourly passes over an unchanged copy wrote its claim %d times", c.Version-v)
			}
			switch leaves {
			case "deleted":
				w.fake.Delete(t, o)
			case "into junk":
				w.fake.Move(o, providerstest.GraphJunk)
			}
			w.passHour(a, id)
			if w.stored(a, id, o) || len(w.messages(id)) != 0 || len(w.away(id)) != 0 {
				t.Fatalf("its message gone after a quiet look, not acted on at the next pass: stored %v, %d copies, %d away# entries", w.stored(a, id, o), len(w.messages(id)), len(w.away(id)))
			}
		})
	}
}

// TestARaw404IsTheEvidencesOwnAnswer: a stale import over a copy its
// earlier writer published, whose body's read answers not found, ends as
// its Evidence's same answer would: a Gmail 404 and, where it is evidence,
// a Graph ErrorItemNotFound delete the published copy (accepted evidence,
// F1), asked of the provider once; a Graph 404 that is no evidence deletes
// nothing (T207's rule). The fifth review of #310: asking the Evidence
// again after the body never fit a slow step.
func TestARaw404IsTheEvidencesOwnAnswer(t *testing.T) {
	for _, c := range []struct {
		name     string
		kind     contracts.MailboxKind
		evidence bool
	}{
		{"gmail", contracts.MailboxGmail, true},
		{"outlook, not found is evidence", contracts.MailboxOutlook, true},
		{"outlook, not found is no evidence", contracts.MailboxOutlook, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			w, a, id, o := publishedThenStale(t, c.kind)
			if c.kind == contracts.MailboxOutlook {
				w.fake.SetCapabilities(providers.Capabilities{NotFoundIsEvidence: c.evidence, WellKnownIsEvidence: true})
			}
			asked := 0
			w.hooks.set(func(h *hooks) {
				h.raw = func(providers.Source, ctxT, providers.Occurrence, []byte) (providers.Fetched, error) {
					return providers.Fetched{}, providers.ErrNotFound
				}
				h.evidence = func(src providers.Source, ctx ctxT, s providers.Scope, os []providers.Occurrence) ([]providers.Evidence, error) {
					asked++
					out := make([]providers.Evidence, len(os))
					for i, x := range os {
						out[i] = providers.Evidence{Occurrence: x, Fact: providers.FactNotFound, Proof: providers.ProofNotFound}
					}
					return out, nil
				}
			})
			w.poll(a, id)
			switch {
			case c.evidence && (w.stored(a, id, o) || len(w.messages(id)) != 0):
				t.Fatalf("claim %+v, %d copies: the 404 did not end the import", w.claim(a, id, o), len(w.messages(id)))
			case c.evidence && c.kind == contracts.MailboxGmail && asked != 0:
				t.Fatalf("the Evidence was asked %d times after the body's 404", asked)
			case !c.evidence && len(w.messages(id)) != 1:
				t.Fatalf("claim %+v: a 404 that is no evidence deleted a published copy", w.claim(a, id, o))
			}
		})
	}
}

// TestAnEnclaveBackAfterHoursWalksAgain: an enclave's walk of a Graph
// mailbox's folders is forgotten when it has not used it within KeepFor:
// back after two hours, while another enclave polled and passed a folder's
// move under junk, it walks again rather than taking its old walk for the
// listing, which reset that folder and reconciled every claim again (found
// by the simulation, Outlook 991, whose quiet hour broke). Back sooner (the
// orchestrator's check, five and twenty-five minutes), it reads on its walk
// and may reset that folder and reconcile again, on fresh evidence: nothing
// is copied from the folder now under junk and nothing is deleted. Each
// remedy tried for the shorter gap cost more (D30).
func TestAnEnclaveBackAfterHoursWalksAgain(t *testing.T) {
	for _, gap := range []time.Duration{5 * time.Minute, 25 * time.Minute, 2 * time.Hour} {
		t.Run(gap.String(), func(t *testing.T) {
			w := realWorld(t, contracts.MailboxOutlook)
			w.history = 0
			g := w.real.gr
			f := g.CreateFolder("inbox", "mine")
			a := w.enclave()
			b := w.enclave()
			w.fill()
			id := w.connect(a)
			w.settle(a, id, 4)
			w.clock.Advance(gap)
			if err := g.MoveFolder(f, g.WellKnownID("junkemail")); err != nil {
				t.Fatal(err)
			}
			for range 4 {
				w.poll(b, id)
				w.clock.Advance(providersync.PollEvery)
			}
			g.Deliver(f, w.clock.Now(), providerstest.Message(2))
			for range 2 {
				w.poll(a, id)
				w.clock.Advance(providersync.PollEvery)
			}
			if slices.Contains(w.holds(id), 2) {
				t.Fatal("copied from a folder moved under junk")
			}
			if c := a.Counts(); c["deleted"] > 0 || gap > providersync.KeepFor && (c["reset"] > 0 || c["reconciled"] > 0) {
				t.Fatalf("an enclave back took its old walk for the listing: %v", c)
			}
		})
	}
}

// TestAnEnclaveBackOnAnOldWalkKeepsWhatTheOtherCopied: the other direction
// of D30's stated cost (the orchestrator's check). While A is away for
// twenty-five minutes, a folder is created and another moved out of junk,
// and B copies a message from each; A comes back on its old walk, which
// does not list the first and has the second excluded. Both copies stay,
// and a new message in each is copied once A's next walk is done.
func TestAnEnclaveBackOnAnOldWalkKeepsWhatTheOtherCopied(t *testing.T) {
	w := realWorld(t, contracts.MailboxOutlook)
	w.history = 0
	g := w.real.gr
	out := g.CreateFolder(g.WellKnownID("junkemail"), "out")
	a := w.enclave()
	b := w.enclave()
	w.fill()
	id := w.connect(a)
	w.settle(a, id, 4)
	w.clock.Advance(25 * time.Minute)
	made := g.CreateFolder("inbox", "made")
	if err := g.MoveFolder(out, "inbox"); err != nil {
		t.Fatal(err)
	}
	g.Deliver(made, w.clock.Now(), providerstest.Message(1))
	g.Deliver(out, w.clock.Now(), providerstest.Message(2))
	for range 4 {
		w.poll(b, id)
		w.clock.Advance(providersync.PollEvery)
	}
	if h := w.holds(id); !slices.Contains(h, 1) || !slices.Contains(h, 2) {
		t.Fatalf("B did not copy both: %v", h)
	}
	w.poll(a, id)
	if a.Counts()["walk_stale"] > 0 {
		t.Fatal("A walked again: its old walk is not what this checks")
	}
	w.clock.Advance(providersync.PollEvery)
	if h := w.holds(id); !slices.Contains(h, 1) || !slices.Contains(h, 2) {
		t.Fatalf("A on its old walk removed what B copied: %v; %v", h, a.Counts())
	}
	g.Deliver(made, w.clock.Now(), providerstest.Message(3))
	g.Deliver(out, w.clock.Now(), providerstest.Message(4))
	for range 3 {
		w.poll(a, id)
		w.clock.Advance(providersync.PollEvery)
	}
	h := w.holds(id)
	for _, n := range []int{1, 2, 3, 4} {
		if !slices.Contains(h, n) {
			t.Fatalf("message %d not held after A's next walk: %v; %v", n, h, a.Counts())
		}
	}
}

// TestAWaitingUnitDoesNotHideNewMail: a Graph delta unit waiting on another
// enclave's younger claim does not keep its page: the folder's next read
// brings mail that came since, copied while the claim waits; kept, the
// page stood for the folder's live read for KeepFor and new mail waited an
// hour (found by the simulation, Outlook 6284).
func TestAWaitingUnitDoesNotHideNewMail(t *testing.T) {
	w, a, b, id := graphWorld(t)
	w.settle(a, id, 3)
	x := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	failed := false
	w.fake.Before = func(c providerstest.Call) error {
		if c.Method == "raw" && !failed {
			failed = true
			return providers.ErrUnavailable
		}
		return nil
	}
	w.poll(b, id)
	if c := w.claim(b, id, x); !failed || c == nil || c.State != mailboxes.ClaimImporting {
		t.Fatalf("B's import was not cut before its body: %+v", c)
	}
	w.fake.Before = nil
	w.poll(a, id)
	y := w.fake.Add(t, providerstest.Message(2), w.clock.Now())
	w.clock.Advance(20 * time.Second)
	w.poll(a, id)
	if !w.stored(a, id, y) {
		t.Fatalf("new mail waited behind a unit waiting on a younger claim: %+v; %v", w.claim(a, id, y), a.Counts())
	}
}

// TestADeletionStoppedBeforeItsCopysDeleteIsFinished: the orchestrator's
// case. A stale import over a published copy ends deleting (its message
// deleted at the provider: Graph's ErrorItemNotFound, Gmail's 404) and its
// enclave stops before Reader.Delete: the copy is still readable. The other
// enclave alone goes on: the unit the deletion came from was not passed (an
// effect not terminal holds it), so its replay names the claim again, which
// is taken over once stale and finished, the copy gone, within a poll past
// ClaimStale. Where no event names the message any more, the walk of the
// claims finds it (TestTheWalkFinishesAStoppedDeletion), within TallyEvery
// and the walk (D35).
func TestADeletionStoppedBeforeItsCopysDeleteIsFinished(t *testing.T) {
	for _, kind := range []contracts.MailboxKind{contracts.MailboxGmail, contracts.MailboxOutlook} {
		t.Run(string(kind), func(t *testing.T) {
			w := newWorld(t, kind)
			w.fake.SetCapabilities(providers.Capabilities{NotFoundIsEvidence: true, WellKnownIsEvidence: true})
			a, b := w.enclave(), w.enclave()
			w.fill()
			id := w.connect(a)
			w.settle(a, id, 2)
			o := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
			mark := w.st.Cut(providersynctest.Match{Step: store.StepEntry, KeyPrefix: inbox.KeySeenProvider, Nth: 2})
			done := pollIn(a, id)
			mark.Wait(t)
			mark.Fail(providersynctest.ErrCut)
			<-done
			if c := w.claim(a, id, o); c == nil || c.State != mailboxes.ClaimImporting || len(w.messages(id)) != 1 {
				t.Fatalf("want importing over a published copy: %+v, %d copies", c, len(w.messages(id)))
			}
			w.fake.Delete(t, o)
			w.clock.Advance(mailboxes.ClaimStale + time.Second)
			del := w.st.Cut(providersynctest.Match{Step: store.StepDeleteRaw})
			done = pollIn(a, id)
			del.Wait(t)
			del.Fail(providersynctest.ErrCut)
			<-done
			if c := w.claim(a, id, o); c == nil || c.State != mailboxes.ClaimDeleting || len(w.messages(id)) != 1 {
				t.Fatalf("want deleting over a readable copy: %+v, %d copies", c, len(w.messages(id)))
			}
			// A stops for good.
			w.clock.Advance(mailboxes.ClaimStale + time.Second)
			for range 2 {
				w.poll(b, id)
				w.clock.Advance(providersync.PollEvery)
			}
			if c := w.claim(b, id, o); c == nil || c.State != mailboxes.ClaimGone || len(w.messages(id)) != 0 {
				t.Fatalf("a deletion stopped before its copy's delete stays: %+v, %d copies", c, len(w.messages(id)))
			}
		})
	}
}

// TestAnImportOverAPublishedCopyWhoseMessageGoesIsEnded: the orchestrator's
// question on D34. A's import published its copy and stopped before
// marking it stored; B's unit meets the claim younger than ClaimStale and
// waits, its delta page dropped (D34); the message is then deleted at the
// provider. B's next read, from the same link, names the message again
// (its removal), so the claim is taken over once stale and ended on that
// evidence, its copy deleted.
func TestAnImportOverAPublishedCopyWhoseMessageGoesIsEnded(t *testing.T) {
	w, a, b, id := graphWorld(t)
	w.fake.SetCapabilities(providers.Capabilities{NotFoundIsEvidence: true, WellKnownIsEvidence: true})
	w.settle(a, id, 3)
	o := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	mark := w.st.Cut(providersynctest.Match{Step: store.StepEntry, KeyPrefix: inbox.KeySeenProvider, Nth: 2})
	done := pollIn(a, id)
	mark.Wait(t)
	mark.Fail(providersynctest.ErrCut)
	<-done
	if c := w.claim(a, id, o); c == nil || c.State != mailboxes.ClaimImporting || len(w.messages(id)) != 1 {
		t.Fatalf("want importing over a published copy: %+v, %d copies", c, len(w.messages(id)))
	}
	w.poll(b, id) // the claim is young: B's unit waits, its page dropped
	w.fake.Delete(t, o)
	w.clock.Advance(mailboxes.ClaimStale + time.Second)
	for range 2 {
		w.poll(b, id)
		w.clock.Advance(providersync.PollEvery)
	}
	if c := w.claim(b, id, o); c == nil || c.State != mailboxes.ClaimGone || len(w.messages(id)) != 0 {
		t.Fatalf("an import over a published copy whose message went stays: %+v, %d copies; %v", c, len(w.messages(id)), b.Counts())
	}
}

// TestGmailsHistoryPageIsKeptForItsBodies: at 24 seconds a call, a Gmail
// history page's records are worked on over a poll's steps from the page
// read once, each body its own call, not the page read again for every
// message (found by the slow lives on fresh seeds, Gmail 15222).
func TestGmailsHistoryPageIsKeptForItsBodies(t *testing.T) {
	w := newWorld(t, contracts.MailboxGmail)
	a := w.enclave()
	w.fill()
	id := w.connect(a)
	w.settle(a, id, 2)
	var live []providers.Occurrence
	for i := range 6 {
		live = append(live, w.fake.Add(t, providerstest.Message(10+i), w.clock.Now()))
	}
	calls := map[string]int{}
	w.fake.Before = func(c providerstest.Call) error {
		calls[c.Method]++
		w.clock.Advance(24 * time.Second)
		return nil
	}
	w.poll(a, id)
	for _, o := range live {
		if !w.stored(a, id, o) {
			t.Fatalf("not copied within a poll at 24 seconds a call: calls %v; %v", calls, a.Counts())
		}
	}
}

// TestADeepImportSharingItsStepWithThePass: at 21 seconds a call, a folder
// eight links below the root holds two messages; the first's import is cut
// before its body and taken over stale, while the hourly pass over copies
// kept away shares every step's requests (K4). Each import's calls wait for
// one of the pass's, so the body and the parent after it take four calls'
// time: the import waits for a step it fits in, and both messages are
// copied within a bound of polls. Counted as its own two calls, the body
// was read with no time left for the parent after it, every time, and
// neither message was ever copied (found by the slow lives on fresh seeds,
// Outlook 13587).
func TestADeepImportSharingItsStepWithThePass(t *testing.T) {
	w := realWorld(t, contracts.MailboxOutlook)
	w.history = 0
	g := w.real.gr
	in := "inbox"
	for i := 2; i <= providers.MaxFolderDepth; i++ {
		in = g.CreateFolder(in, fmt.Sprintf("in%d", i))
	}
	away := g.CreateFolder(g.WellKnownID("junkemail"), "away")
	a := w.enclave()
	w.fill()
	id := w.connect(a)
	w.settle(a, id, 4)
	// Copies kept away, so the hourly pass has its share of every step.
	var kept []string
	for i := range 6 {
		kept = append(kept, g.Deliver("inbox", w.clock.Now(), providerstest.Message(20+i)))
	}
	w.settle(a, id, 4)
	for _, m := range kept {
		g.Move(m, away)
	}
	w.settle(a, id, 4)
	g.Deliver(in, w.clock.Now(), providerstest.Message(1))
	g.Deliver(in, w.clock.Now(), providerstest.Message(2))
	g.OnRequest(func(r graphtest.Request) {
		w.clock.Advance(21 * time.Second)
	})
	// The bound: a step's window (IngestDeadline less StepCutoff, 50 s)
	// holds two calls at 21 s, one of them the import's while the pass
	// shares; the message's parent and its eight links are nine calls, at
	// most nine steps of the folder's turn, which every poll gives it
	// first when cut (keptFirst); the import itself needs a step its body
	// and the parent after it fit in, the pass's share done (its page of
	// entries looked at); the second message needs only its own import,
	// its place kept. A cut unit's folder begins the next step, so the
	// chain moves a link a step; with the pass's entries and the folders'
	// rotation the bound is 16 polls (ADR 0042, D39).
	const polls = 16
	for i := 0; i < polls; i++ {
		if i%12 == 0 {
			w.clock.Advance(providersync.AwayEvery)
		}
		w.poll(a, id)
		if sc, err := a.ScheduleOf(bg, id); err == nil && sc.NextDue.After(w.clock.Now()) {
			w.clock.Advance(sc.NextDue.Sub(w.clock.Now()))
		}
		if h := w.holds(id); slices.Contains(h, 1) && slices.Contains(h, 2) {
			t.Logf("both copied at poll %d", i)
			return
		}
	}
	t.Fatalf("a deep folder's messages not copied within %d polls at 21 seconds a call beside the hourly pass: %v; %v", polls, w.holds(id), a.Counts())
}
