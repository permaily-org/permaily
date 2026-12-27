package providersync_test

import (
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/providerstest"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/services/providersync"
	"github.com/permaily-org/permaily/internal/services/providersync/providersynctest"
	"github.com/permaily-org/permaily/internal/store"
)

// Microsoft Graph (ADR 0042, "Graph, live", "Graph's folder changes",
// "Deletions").

func graphWorld(t *testing.T) (*world, *enclave, *enclave, string) {
	t.Helper()
	w := newWorld(t, contracts.MailboxOutlook)
	w.history = 0
	a, b := w.enclave(), w.enclave()
	w.fill()
	id := w.connect(a)
	w.settle(a, id, 3)
	return w, a, b, id
}

// away is a mailbox's away# entries.
func (w *world) away(id string) []store.Entry { return entries(w, id, mailboxes.KeyAway) }

// passHour plays the clock past the pass's hour and polls.
func (w *world) passHour(e *enclave, id string) {
	w.t.Helper()
	w.clock.Advance(providersync.AwayEvery)
	w.settle(e, id, 3)
}

// T30: a move between included folders, across polls: one message, its
// copy (and so its kept decisions) kept; a move to junk: deleted after the
// parentFolderId check.
func TestT30GraphMoves(t *testing.T) {
	w, a, _, id := graphWorld(t)
	o := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	w.settle(a, id, 2)
	first := w.claim(a, id, o).Message
	w.fake.Move(o, providerstest.GraphArchive)
	w.settle(a, id, 2)
	w.fake.Move(o, providerstest.GraphInbox)
	w.fake.Move(o, providerstest.GraphArchive)
	w.settle(a, id, 2)
	if c := w.claim(a, id, o); c == nil || c.Message != first || !w.stored(a, id, o) || len(w.messages(id)) != 1 {
		t.Fatalf("a move between included folders changed the copy: %+v", c)
	}
	if n := len(w.away(id)); n != 0 {
		t.Fatalf("%d away# entries left after moves into live folders", n)
	}
	w.fake.Exclude(t, o)
	w.settle(a, id, 2)
	if w.stored(a, id, o) || len(w.messages(id)) != 0 {
		t.Fatal("a move to junk was not a deletion")
	}
}

// T32: syncStateNotFound on a folder: that folder resyncs; the others are
// untouched.
func TestT32AFolderResyncs(t *testing.T) {
	w, a, _, id := graphWorld(t)
	inArchive := w.fake.AddTo(providerstest.GraphArchive, providerstest.Message(1), w.clock.Now())
	w.settle(a, id, 2)
	var reset atomic.Bool
	reset.Store(true)
	w.hooks.set(func(h *hooks) {
		h.live = func(src providers.Source, ctx ctxT, r providers.LiveRequest) (providers.Page, error) {
			if r.Scope.Folder == providerstest.GraphInbox && reset.CompareAndSwap(true, false) {
				return providers.Page{}, providers.ErrReset
			}
			return src.Live(ctx, r)
		}
	})
	rounds := map[string]int{}
	w.fake.Before = func(c providerstest.Call) error {
		if c.Method == "enumerate" && c.From.Link == "" {
			rounds[c.Scope.Folder]++
		}
		return nil
	}
	w.poll(a, id)
	w.fake.Before = nil
	if len(rounds) != 1 || rounds[providerstest.GraphInbox] != 1 {
		t.Fatalf("new rounds %v, want the reset folder's alone", rounds)
	}
	w.settle(a, id, 4)
	if !w.stored(a, id, inArchive) {
		t.Fatal("another folder's copy was touched")
	}
	if s := readSync(w, a, id); s.Phase != providersync.PhaseSyncing {
		t.Fatalf("phase %q", s.Phase)
	}
}

// T92: a folder of 6,000 messages read completely by the unfiltered first
// round.
func TestT92AFolderOf6000(t *testing.T) {
	t.Parallel()
	w := newWorld(t, contracts.MailboxOutlook)
	w.history = 30
	a := w.enclave()
	w.fill()
	for i := range 6000 {
		w.fake.Add(t, providerstest.Message(i), w.clock.Now().Add(-time.Hour))
	}
	id := w.connect(a)
	for range 400 {
		w.poll(a, id)
		if s := readSync(w, a, id); s.Phase == providersync.PhaseSyncing {
			break
		}
		w.clock.Advance(providersync.PollEvery)
	}
	if n := len(w.messages(id)); n != 6000 {
		cs := claims(w, a, id)
		t.Fatalf("%d of 6000 copied by the first round: %d claims, %d stored, %d importing, %d excluded, %d gone; %+v", n, len(cs),
			countState(cs, mailboxes.ClaimStored), countState(cs, mailboxes.ClaimImporting), countState(cs, mailboxes.ClaimExcluded), countState(cs, mailboxes.ClaimGone), readSync(w, a, id))
	}
}

// T207 and T140 (evidence): Graph's undocumented evidences switched off.
// With wellKnownIsEvidence false a message found in junk keeps its copy,
// has its away# entry and is deleted only on ErrorItemNotFound; with
// notFoundIsEvidence false a 404 deletes nothing; with both false Graph
// deletes nothing; with both true, a move to junk and a 404 delete.
func TestT207GraphsEvidencesSwitchedOff(t *testing.T) {
	for _, c := range []struct{ wellKnown, notFound bool }{{true, true}, {false, true}, {true, false}, {false, false}} {
		t.Run(fmt.Sprintf("wellKnown=%v,notFound=%v", c.wellKnown, c.notFound), func(t *testing.T) {
			w, a, _, id := graphWorld(t)
			w.fake.SetCapabilities(providers.Capabilities{WellKnownIsEvidence: c.wellKnown, NotFoundIsEvidence: c.notFound})
			junked := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
			deleted := w.fake.Add(t, providerstest.Message(2), w.clock.Now())
			w.settle(a, id, 2)
			w.fake.Exclude(t, junked)
			w.fake.Delete(t, deleted)
			w.settle(a, id, 3)
			if got := w.stored(a, id, junked); got == c.wellKnown {
				t.Fatalf("in junk: stored %v", got)
			}
			if got := w.stored(a, id, deleted); got == c.notFound {
				t.Fatalf("404: stored %v", got)
			}
			if !c.wellKnown && len(w.away(id)) == 0 {
				t.Fatal("a copy in junk kept without its away# entry")
			}
			// Kept in junk and then deleted for good: only
			// ErrorItemNotFound, when it is evidence, deletes it.
			if !c.wellKnown {
				w.fake.Delete(t, junked)
				w.passHour(a, id)
				if got := w.stored(a, id, junked); got == c.notFound {
					t.Fatalf("deleted for good from junk: stored %v", got)
				}
			}
		})
	}
}

// T178: Graph copies kept away. A held message moved to C under junk: its
// removal's read names C, the away# entry is written before the claim goes
// back stored, the copy kept; deleted for good with C still listed: the
// next pass reads ErrorItemNotFound, deletes the copy and the entry; a
// message still in C across ten passes is kept; a kept-away message moved
// back to the inbox: the pass deletes the entry and keeps the copy.
func TestT178CopiesKeptAway(t *testing.T) {
	w, a, _, id := graphWorld(t)
	c := w.fake.AddFolder(providerstest.GraphJunk, "")
	goneLater := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	stays := w.fake.Add(t, providerstest.Message(2), w.clock.Now())
	back := w.fake.Add(t, providerstest.Message(3), w.clock.Now())
	w.settle(a, id, 2)
	for _, o := range []providers.Occurrence{goneLater, stays, back} {
		w.fake.Move(o, c)
	}
	w.settle(a, id, 3)
	if len(w.away(id)) != 3 || len(w.messages(id)) != 3 {
		t.Fatalf("%d away# entries, %d copies", len(w.away(id)), len(w.messages(id)))
	}
	w.fake.Delete(t, goneLater)
	w.fake.Move(back, providerstest.GraphInbox)
	for range 10 {
		w.passHour(a, id)
	}
	if w.stored(a, id, goneLater) {
		t.Fatal("a copy kept away and deleted for good was not mirrored")
	}
	if !w.stored(a, id, stays) || !w.stored(a, id, back) {
		t.Fatal("a copy kept away was deleted without its own evidence")
	}
	if n := len(w.away(id)); n != 1 {
		t.Fatalf("%d away# entries, want the one in C", n)
	}
}

// T183: Graph additions and the excluded folders: a live addition moved
// into junk before its first parent read is excluded with no body read; a
// round's addition moved before its body is downloaded once and dropped;
// a round's addition costs two message requests and a live one three.
func TestT183GraphAdditionsAndExcludedFolders(t *testing.T) {
	w, a, _, id := graphWorld(t)
	o := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	var raws, parents atomic.Int32
	moved := false
	w.fake.Before = func(c providerstest.Call) error {
		switch c.Method {
		case "evidence":
			if !moved {
				moved = true
				w.fake.Move(o, providerstest.GraphJunk)
			}
			parents.Add(1)
		case "raw":
			raws.Add(1)
		}
		return nil
	}
	w.settle(a, id, 2)
	if raws.Load() != 0 {
		t.Fatalf("%d bodies read of a live addition moved to junk before its parent read", raws.Load())
	}
	if c := w.claim(a, id, o); c == nil || c.State != mailboxes.ClaimExcluded {
		t.Fatalf("claim %+v", c)
	}
	// A plain live addition: parent, body, parent.
	w.fake.Before = func(c providerstest.Call) error {
		switch c.Method {
		case "evidence":
			parents.Add(1)
		case "raw":
			raws.Add(1)
		}
		return nil
	}
	raws.Store(0)
	parents.Store(0)
	w.fake.Add(t, providerstest.Message(2), w.clock.Now())
	w.settle(a, id, 2)
	if raws.Load() != 1 || parents.Load() != 2 {
		t.Fatalf("a live addition asked %d bodies and %d parents, want 1 and 2", raws.Load(), parents.Load())
	}
}

// T158 (b): the message itself moved into deleted items before its read:
// deleted; restored afterwards: the later delta change imports it as a new
// copy (choice 38).
func TestT158MovedIntoDeletedItemsAndBack(t *testing.T) {
	w, a, _, id := graphWorld(t)
	o := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	w.settle(a, id, 2)
	first := w.claim(a, id, o).Message
	w.fake.Move(o, providerstest.GraphDeleted)
	w.settle(a, id, 2)
	if w.stored(a, id, o) {
		t.Fatal("a message in deleted items kept its copy")
	}
	w.fake.Move(o, providerstest.GraphInbox)
	w.settle(a, id, 2)
	c := w.claim(a, id, o)
	if !w.stored(a, id, o) || c.Message == first {
		t.Fatalf("the restore is not a new copy: %+v", c)
	}
}

// T158 (a), T171 and T140 (folders): a removal of a message in C, C under
// deleted items: its one read names C, no evidence, nothing deleted; a
// folder moved into deleted items starts nothing and deletes nothing;
// emptied there, its disappearance starts a reconciliation that deletes its
// messages' copies on ErrorItemNotFound; moved back before that, its
// copies are kept.
func TestT158T171T140FoldersUnderDeletedItems(t *testing.T) {
	w, a, _, id := graphWorld(t)
	c := w.fake.AddFolder("", "")
	w.settle(a, id, 2)
	o := w.fake.AddTo(c, providerstest.Message(1), w.clock.Now())
	w.settle(a, id, 2)
	if !w.stored(a, id, o) {
		t.Fatal("not stored")
	}
	w.fake.MoveFolder(c, providerstest.GraphDeleted)
	w.settle(a, id, 3)
	if !w.stored(a, id, o) {
		t.Fatal("a folder moved under deleted items deleted a copy")
	}
	w.fake.MoveFolder(c, "")
	w.settle(a, id, 3)
	if !w.stored(a, id, o) {
		t.Fatal("a folder moved back lost its copy")
	}
	w.fake.MoveFolder(c, providerstest.GraphDeleted)
	w.settle(a, id, 2)
	w.fake.DeleteFolder(c) // deleted items emptied
	w.settle(a, id, 6)
	if w.stored(a, id, o) {
		t.Fatal("the folder's disappearance did not lead to its copy's deletion on ErrorItemNotFound")
	}
	if s := readSync(w, a, id); s.Reconcile != nil {
		t.Fatal("the reconciliation did not end")
	}
	for _, f := range readFolds(w, a, id) {
		if f.FolderID == c {
			t.Fatal("the gone folder's fold# was kept")
		}
	}
}

// T184: the review's stale cleanup. A pass deletes a copy and is cut before
// deleting its away# entry; the message is restored, imported as a new copy
// and moved away again, which writes the entry again with a new
// generation; the stale delete conflicts, and the entry naming the live
// copy survives until that copy's deletion.
func TestT184TheStaleCleanup(t *testing.T) {
	w, a, b, id := graphWorld(t)
	c := w.fake.AddFolder(providerstest.GraphJunk, "")
	o := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	w.settle(a, id, 2)
	w.fake.Move(o, c)
	w.settle(a, id, 2)
	// Moved into deleted items itself: the pass's evidence.
	w.fake.Move(o, providerstest.GraphDeleted)
	// A's pass is cut before it deletes the entry.
	cut := w.st.Cut(providersynctest.Match{Step: store.StepDeleteEntry, KeyPrefix: mailboxes.KeyAway})
	w.clock.Advance(providersync.AwayEvery)
	done := pollIn(a, id)
	cut.Wait(t)
	if w.stored(a, id, o) {
		t.Fatal("the pass did not delete the copy before its entry")
	}
	// Restored into the inbox and imported by B as a new copy, then moved
	// away again.
	w.fake.Move(o, providerstest.GraphInbox)
	w.settle(b, id, 2)
	w.fake.Move(o, c)
	w.settle(b, id, 2)
	if !w.stored(b, id, o) || len(w.away(id)) != 1 {
		t.Fatalf("restore not kept away: %d entries", len(w.away(id)))
	}
	cut.Release()
	<-done
	if len(w.away(id)) != 1 {
		t.Fatal("the stale delete removed the entry naming the live copy")
	}
	w.fake.Delete(t, o)
	w.passHour(b, id)
	if w.stored(b, id, o) || len(w.away(id)) != 0 {
		t.Fatal("the live copy's deletion did not take its entry")
	}
}

// T185: into a folder with no delta yet: a held Inbox message moved into B,
// created after the last discovery, included and not live: the removal
// reads B and writes the entry; the message deleted for good before B's
// first round completes: the next pass reads ErrorItemNotFound and deletes
// the copy, then the entry. A message moved into B once B is live: its
// entry deleted at the step's handoff.
func TestT185IntoAFolderWithNoDeltaYet(t *testing.T) {
	w, a, _, id := graphWorld(t)
	o := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	p := w.fake.Add(t, providerstest.Message(2), w.clock.Now())
	w.settle(a, id, 2)
	nb := w.fake.AddFolder("", "")
	w.fake.Move(o, nb)
	// One poll: B is discovered and baselined, its round not complete when
	// the removal is read.
	w.poll(a, id)
	w.fake.Delete(t, o)
	w.settle(a, id, 2)
	w.passHour(a, id)
	if w.stored(a, id, o) {
		t.Fatal("a copy whose message was deleted for good in a folder with no delta yet was kept")
	}
	// B is live now: a move into it hands its entry off.
	w.fake.Move(p, nb)
	w.settle(a, id, 3)
	if !w.stored(a, id, p) || len(w.away(id)) != 0 {
		t.Fatalf("a move into a live folder kept its entry (%d)", len(w.away(id)))
	}
}

// T188: the hourly writer and the proofs: a held copy kept away whose check
// finds it unchanged keeps both proof slots; one found deleted clears them.
func TestT188TheAwayCheckKeepsBothSlots(t *testing.T) {
	w, a, _, id := graphWorld(t)
	c := w.fake.AddFolder(providerstest.GraphJunk, "")
	o := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	w.settle(a, id, 2)
	w.fake.Move(o, c)
	w.settle(a, id, 2)
	before := w.claim(a, id, o)
	if before.CheckedIn == "" {
		t.Fatalf("the removal's check left no unit proof: %+v", before)
	}
	w.passHour(a, id)
	after := w.claim(a, id, o)
	if after.CheckedIn != before.CheckedIn || after.ReconciledIn != before.ReconciledIn || after.Message != before.Message {
		t.Fatalf("the away check changed the slots: %+v → %+v", before, after)
	}
}

// T187 (the turns): after its fixed calls a step alternates its Graph
// requests between the pass and live work, the pass first, a turn one side
// cannot use going to the other: of r requests the pass starts ⌈r/2⌉
// while it has an entry to check.
func TestT187ThePassesShare(t *testing.T) {
	for _, c := range []struct{ pass, live int }{{4, 3}, {4, 4}, {2, 7}, {7, 2}, {0, 5}, {5, 0}} {
		order := providersync.TurnsFor(c.pass, c.live)
		passes, lives := 0, 0
		for i, s := range order {
			if s == providersync.SidePass {
				passes++
			} else {
				lives++
			}
			r := i + 1
			if passes < c.pass && lives < c.live && passes < (r+1)/2 {
				t.Fatalf("%+v: the pass started %d of the first %d requests", c, passes, r)
			}
		}
		if passes != c.pass || lives != c.live {
			t.Fatalf("%+v: %d and %d", c, passes, lives)
		}
		if c.pass > 0 && c.live > 0 && order[0] != providersync.SidePass {
			t.Fatalf("%+v: the pass is not first", c)
		}
	}
}

// T189: Graph's bound: a stable live page of additions in a mailbox whose
// discovery takes D requests: the unit's calls stay within 3·A + R +
// k·(F + 3), F = 10 + D.
func TestT189GraphsBound(t *testing.T) {
	w, a, _, id := graphWorld(t)
	const additions = 20
	for i := range additions {
		w.fake.Add(t, providerstest.Message(i), w.clock.Now())
	}
	before := w.fake.Requests()
	steps := 0
	w.fake.Before = func(c providerstest.Call) error {
		if c.Method == "live" {
			steps++
		}
		return nil
	}
	w.settle(a, id, 6)
	used := w.fake.Requests() - before
	const f = 10 + 1 // the folder listing and its nine lookups, one page
	if limit := 3*additions + steps*(f+3); used > limit {
		t.Fatalf("%d requests over %d steps, past 3·A + k·(F + 3) = %d", used, steps, limit)
	}
}

// T157 (Graph): a page replayed under the same continuation that lists a
// later change for an item already checked has another digest: a new
// nonce, and the item checked again.
func TestT157AUnitReadAgainWithChangedEffects(t *testing.T) {
	w, a, _, id := graphWorld(t)
	o := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	w.settle(a, id, 2)
	nonce := w.claim(a, id, o).CheckedIn
	w.fake.Exclude(t, o)
	w.settle(a, id, 2)
	if w.stored(a, id, o) {
		t.Fatal("the later change was skipped by the earlier unit's proof")
	}
	if c := w.claim(a, id, o); c.CheckedIn == nonce {
		t.Fatal("the same nonce proved two readings")
	}
}

// T80 (Graph): with 0 days, a message arriving during the first round is
// stored as new mail.
func TestT80GraphDuringTheFirstRound(t *testing.T) {
	w := newWorld(t, contracts.MailboxOutlook)
	w.history = 0
	a := w.enclave()
	w.fill()
	id := w.connect(a)
	during := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	w.settle(a, id, 3)
	if !w.stored(a, id, during) {
		t.Fatal("a message of the first round dated after connecting was not stored")
	}
}

// T143 (Graph): a backdated message in the first round is not admitted
// (choice 36); a first round past a history bound still runs to its
// deltaLink, admits mail dated after connecting and polls live after it.
func TestT143GraphBackdatedInTheFirstRound(t *testing.T) {
	w := newWorld(t, contracts.MailboxOutlook)
	w.history = 0
	a := w.enclave()
	w.fill()
	id := w.connect(a)
	old := w.fake.Add(t, providerstest.Message(1), w.clock.Now().AddDate(-1, 0, 0))
	w.settle(a, id, 3)
	if w.stored(a, id, old) {
		t.Fatal("a backdated message of the first round was admitted")
	}
	// After the first round a delta item is added or only changed, Graph
	// does not say which: one no claim holds is judged by its date as in
	// the first round, so a year-old message added later is not copied
	// either (the eighth round's 49293 ruling; a cost the ADR states).
	later := w.fake.Add(t, providerstest.Message(2), w.clock.Now().AddDate(-1, 0, 0))
	w.settle(a, id, 2)
	if w.stored(a, id, later) {
		t.Fatal("a delta item of a message older than the window was copied")
	}
	recent := w.fake.Add(t, providerstest.Message(3), w.clock.Now())
	w.settle(a, id, 2)
	if !w.stored(a, id, recent) {
		t.Fatal("new mail after the first round was not copied")
	}
}
