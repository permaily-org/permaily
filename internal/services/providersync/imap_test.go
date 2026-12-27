package providersync_test

import (
	"fmt"
	"strings"
	"sync/atomic"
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

// IMAP (ADR 0042, "IMAP, live", "Presence", "Folders", "Resets").

func imapWorld(t *testing.T) (*world, *enclave, *enclave, string) {
	t.Helper()
	w := newWorld(t, contracts.MailboxIMAP)
	w.history = 0
	a, b := w.enclave(), w.enclave()
	w.fill()
	id := w.connect(a)
	w.settle(a, id, 2)
	return w, a, b, id
}

// presence plays the clock past a presence interval and polls.
func (w *world) presence(e *enclave, id string) {
	w.t.Helper()
	w.clock.Advance(providersync.PresenceEvery)
	w.settle(e, id, 3)
}

// T36 and T120: an IMAP move is a deletion and a new copy, nothing
// carried; two equal copies in one folder are two messages, deleting one
// leaves the other; A expunged and an identical B appended in the same
// poll: A's copy deleted, B a new copy; a UIDVALIDITY change deletes the
// folder's old copies and copies its messages again under the admission
// rule.
func TestT36T120IMAPMoves(t *testing.T) {
	w, a, _, id := imapWorld(t)
	raw := providerstest.Message(1)
	one := w.fake.Add(t, raw, w.clock.Now())
	two := w.fake.Add(t, raw, w.clock.Now()) // an equal copy
	w.settle(a, id, 2)
	if !w.stored(a, id, one) || !w.stored(a, id, two) || len(w.messages(id)) != 2 {
		t.Fatal("two equal messages are not two copies")
	}
	first := w.claim(a, id, one).Message
	moved := w.fake.Move(one, "Archive")
	w.presence(a, id)
	if w.stored(a, id, one) || !w.stored(a, id, moved) || !w.stored(a, id, two) {
		t.Fatal("a move is not a deletion and a new copy, the other copy kept")
	}
	if w.claim(a, id, moved).Message == first {
		t.Fatal("a move carried the copy")
	}
	// A expunged and an identical B appended in the same poll.
	w.fake.Delete(t, two)
	b := w.fake.Add(t, raw, w.clock.Now())
	w.presence(a, id)
	if w.stored(a, id, two) || !w.stored(a, id, b) {
		t.Fatal("A kept or B not a new copy")
	}
	// A UIDVALIDITY change.
	before := len(w.messages(id))
	w.fake.LosePosition(t)
	w.settle(a, id, 8)
	if w.stored(a, id, b) || w.stored(a, id, moved) {
		t.Fatal("the old epoch's copies were kept")
	}
	if got := len(w.messages(id)); got != before {
		t.Fatalf("%d copies after the new epoch, want %d copied again", got, before)
	}
	if s := readSync(w, a, id); s.Phase != providersync.PhaseSyncing || s.Reconcile != nil {
		t.Fatalf("the resync did not end: %+v", s)
	}
}

// T37: IMAP presence. Each UID SEARCH completed with its tagged OK under an
// unchanged UIDVALIDITY is evidence for its own UIDs only; a failed or cut
// command is evidence for nothing; deletions are found within the presence
// interval, with and without CONDSTORE.
func TestT37IMAPPresence(t *testing.T) {
	for _, condstore := range []bool{true, false} {
		t.Run(fmt.Sprint("condstore=", condstore), func(t *testing.T) {
			w, a, _, id := imapWorld(t)
			w.fake.SetCapabilities(providers.Capabilities{NotFoundIsEvidence: true, CondStore: condstore})
			kept := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
			gone := w.fake.Add(t, providerstest.Message(2), w.clock.Now())
			w.settle(a, id, 2)
			w.fake.Delete(t, gone)
			// A search cut by a BYE: evidence for nothing.
			var cut atomic.Bool
			cut.Store(true)
			w.fake.Before = func(c providerstest.Call) error {
				if c.Method == "evidence" && cut.Load() {
					return providers.ErrUnavailable
				}
				return nil
			}
			w.presence(a, id)
			if !w.stored(a, id, gone) {
				t.Fatal("a cut search deleted a copy")
			}
			cut.Store(false)
			w.presence(a, id)
			if w.stored(a, id, gone) || !w.stored(a, id, kept) {
				t.Fatal("a completed search did not decide its own UIDs alone")
			}
		})
	}
}

// T95 and T139: a folder missing from a complete LIST is marked; missing
// again from a complete LIST at least an hour later makes its claims
// candidates, decided by EXAMINE of their exact folder and UIDVALIDITY.
// Absent, present, absent: nothing deleted while EXAMINE answers OK with
// the same UIDVALIDITY; NO without a code, BAD, BYE, a timeout: nothing; a
// smaller UIDVALIDITY: nothing, logged; a truncated LIST: nothing.
func TestT95T139IMAPFoldersThatDisappear(t *testing.T) {
	w, a, _, id := imapWorld(t)
	w.fake.AddFolder("Projects", "")
	w.settle(a, id, 2)
	o := w.fake.AddTo("Projects", providerstest.Message(1), w.clock.Now())
	w.settle(a, id, 2)
	if !w.stored(a, id, o) {
		t.Fatal("not stored")
	}
	hidden := false
	truncated := false
	w.hooks.set(func(h *hooks) {
		h.folders = func(src providers.Source, ctx ctxT) (providers.FolderList, error) {
			l, err := src.Folders(ctx)
			if hidden {
				var keep []providers.Folder
				for _, f := range l.Folders {
					if f.ID != "Projects" {
						keep = append(keep, f)
					}
				}
				l.Folders = keep
			}
			if truncated {
				l.Complete = false
			}
			return l, err
		}
	})
	// Absent, present, absent, the folder still there: EXAMINE answers OK
	// with the same UIDVALIDITY, and only presence decides.
	hidden = true
	w.settle(a, id, 2)
	hidden = false
	w.settle(a, id, 2)
	hidden = true
	w.clock.Advance(providersync.MissingFor)
	w.settle(a, id, 3)
	if !w.stored(a, id, o) {
		t.Fatal("a folder's absence from LIST deleted a copy")
	}
	// No evidence of any kind deletes nothing.
	w.fake.DeleteFolder("Projects")
	for _, answer := range []providers.Evidence{{Fact: providers.FactNone}, {Fact: providers.FactNone, Proof: providers.ReasonValidityDecreased}} {
		answer := answer
		w.hooks.set(func(h *hooks) {
			h.evidence = func(src providers.Source, ctx ctxT, sc providers.Scope, os []providers.Occurrence) ([]providers.Evidence, error) {
				out := make([]providers.Evidence, len(os))
				for i, x := range os {
					out[i] = answer
					out[i].Occurrence = x
				}
				return out, nil
			}
		})
		w.clock.Advance(providersync.MissingFor)
		w.settle(a, id, 3)
		if !w.stored(a, id, o) {
			t.Fatalf("%+v deleted a copy", answer)
		}
	}
	if !strings.Contains(fmt.Sprint(a.Counts()), providers.ReasonValidityDecreased) {
		t.Fatal("a smaller UIDVALIDITY was not counted")
	}
	// A truncated LIST: nothing.
	w.hooks.set(func(h *hooks) { h.evidence = nil })
	truncated = true
	w.clock.Advance(providersync.MissingFor)
	w.settle(a, id, 3)
	if !w.stored(a, id, o) {
		t.Fatal("a truncated LIST deleted a copy")
	}
	// Complete again, the folder gone for good: NONEXISTENT proves its
	// epoch gone, and then its fold# and entry go.
	truncated = false
	w.clock.Advance(providersync.MissingFor)
	w.settle(a, id, 4)
	if w.stored(a, id, o) {
		t.Fatal("NONEXISTENT did not delete the vanished folder's copy")
	}
	h := len(readFolds(w, a, id))
	w.settle(a, id, 2)
	if got := len(readFolds(w, a, id)); got >= h && h > 6 {
		t.Fatalf("%d fold# entries kept", got)
	}
}

// T138: every fold# deleted while one folder's UIDVALIDITY changed and
// another folder was deleted: the reconciliation groups claims by the
// folder and epoch sealed in them; the old epoch's copies go on the
// greater UIDVALIDITY, the deleted folder's on NONEXISTENT; on a host
// without NONEXISTENT they stay; a folder new to sync.folders is only
// baselined.
func TestT138IMAPLostCursors(t *testing.T) {
	for _, nonexistent := range []bool{true, false} {
		t.Run(fmt.Sprint("nonexistent=", nonexistent), func(t *testing.T) {
			w, a, _, id := imapWorld(t)
			w.fake.AddFolder("Old", "")
			w.fake.AddFolder("Doomed", "")
			w.settle(a, id, 2)
			old := w.fake.AddTo("Old", providerstest.Message(1), w.clock.Now())
			doomed := w.fake.AddTo("Doomed", providerstest.Message(2), w.clock.Now())
			w.settle(a, id, 2)
			for _, e := range entries(w, id, mailboxes.KeyFold) {
				must(t, w.st.Memory.DeleteEntry(bg, inbox.Partition(id), e.Key))
			}
			w.fake.DeleteFolder("Doomed")
			w.fake.LosePosition(t) // every UIDVALIDITY greater
			w.fake.AddFolder("New", "")
			if !nonexistent {
				w.hooks.set(func(h *hooks) {
					h.evidence = func(src providers.Source, ctx ctxT, sc providers.Scope, os []providers.Occurrence) ([]providers.Evidence, error) {
						evs, err := src.Evidence(ctx, sc, os)
						for i := range evs {
							if evs[i].Proof == providers.ProofNonexistent {
								evs[i] = providers.Evidence{Occurrence: evs[i].Occurrence}
							}
						}
						return evs, err
					}
				})
			}
			w.settle(a, id, 10)
			if w.stored(a, id, old) {
				t.Fatal("the old epoch's copy was kept")
			}
			if got := w.stored(a, id, doomed); got == nonexistent {
				t.Fatalf("the deleted folder's copy: stored %v with NONEXISTENT %v", got, nonexistent)
			}
		})
	}
}

// T152: an IMAP mailbox of 200 folders: each poll visits at most 40
// folders in rotation from next_folder; every folder is visited within
// five polls and every presence check within 90 minutes.
func TestT152TwoHundredFolders(t *testing.T) {
	w, a, _, id := imapWorld(t)
	for i := range 194 {
		w.fake.AddFolder(fmt.Sprintf("F%03d", i), "")
	}
	visited := map[string]int{}
	w.fake.Before = func(c providerstest.Call) error {
		if c.Method == "live" {
			visited[c.Scope.Folder]++
		}
		return nil
	}
	for range 12 { // the baselines
		w.poll(a, id)
		w.clock.Advance(providersync.PollEvery)
	}
	clear(visited)
	most := 0
	for range 5 {
		before := 0
		for _, n := range visited {
			before += n
		}
		w.poll(a, id)
		after := 0
		for _, n := range visited {
			after += n
		}
		most = max(most, after-before)
		w.clock.Advance(providersync.PollEvery)
	}
	if most > providersync.FoldersPerPoll {
		t.Fatalf("a poll visited %d folders", most)
	}
	if len(visited) < 196 {
		t.Fatalf("%d folders visited within five polls", len(visited))
	}
	checked := 0
	for _, c := range readFolds(w, a, id) {
		if !c.PresenceCheckedAt.IsZero() && w.clock.Now().Sub(c.PresenceCheckedAt) <= 90*time.Minute {
			checked++
		}
	}
	if checked < 196 {
		t.Fatalf("%d presence checks within 90 minutes", checked)
	}
}

// T123 (IMAP): a range whose answer passed 1 MiB closes the session; the
// next one asks for half, and resumes.
func TestT123AnIMAPRangeHalved(t *testing.T) {
	w, a, _, id := imapWorld(t)
	var os []providers.Occurrence
	for i := range 30 {
		os = append(os, w.fake.Add(t, providerstest.Message(i), w.clock.Now()))
	}
	var limits []int
	w.hooks.set(func(h *hooks) {
		h.live = func(src providers.Source, ctx ctxT, r providers.LiveRequest) (providers.Page, error) {
			if r.Scope.Folder == "INBOX" {
				// The inbox's own requests: the rotation visits the
				// other folders between them (F10).
				limits = append(limits, r.Limit)
			}
			if r.Limit > 10 {
				return providers.Page{}, providers.ErrPageTooLarge
			}
			return src.Live(ctx, r)
		}
	})
	w.settle(a, id, 4)
	for _, o := range os {
		if !w.stored(a, id, o) {
			t.Fatalf("not resumed: limits %v", limits)
		}
	}
	if limits[0] != providers.IMAPSlice || limits[1] != providers.IMAPSlice/2 {
		t.Fatalf("limits %v", limits)
	}
}

// T80, T143 (IMAP): with 0 days, a message arriving between connecting and
// the first poll is stored as new mail; one appended above the baseline
// with an old INTERNALDATE is stored as live.
func TestT80T143IMAPAboveTheBaseline(t *testing.T) {
	w := newWorld(t, contracts.MailboxIMAP)
	w.history = 0
	a := w.enclave()
	w.fill()
	id := w.connect(a)
	between := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	w.clock.Advance(10 * time.Minute)
	w.settle(a, id, 2)
	if !w.stored(a, id, between) {
		t.Fatal("a message between connecting and the first poll was not stored")
	}
	old := w.fake.Add(t, providerstest.Message(2), w.clock.Now().AddDate(-1, 0, 0))
	w.settle(a, id, 2)
	if !w.stored(a, id, old) {
		t.Fatal("a backdated message above the baseline was not stored")
	}
	box, err := a.mb.Open(bg, caller(), id, mailboxes.AccessReadMessage)
	must(t, err)
	hist, err := inbox.NewReaderAt(w.st, w.clock.Now).History(bg, box, w.claim(a, id, old).Message)
	must(t, err)
	if hist {
		t.Fatal("a UID above the baseline is history")
	}
}

// T135 (IMAP): a claim left by a dead worker in a slice keeps the folder's
// cursor before the slice until it is taken over and stored.
func TestT135IMAPAClaimLeftByADeadWorker(t *testing.T) {
	w, a, b, id := imapWorld(t)
	o := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	cut := w.st.Cut(providersynctest.Match{Step: store.StepRaw})
	done := pollIn(a, id)
	cut.Wait(t)
	cut.Fail(providersynctest.ErrCut)
	<-done
	next := func() uint32 {
		for _, c := range readFolds(w, a, id) {
			if c.Name == "INBOX" {
				return c.UIDNext
			}
		}
		return 0
	}
	before := next()
	w.poll(b, id)
	if next() != before {
		t.Fatal("the cursor passed a slice whose claim is young")
	}
	w.clock.Advance(mailboxes.ClaimStale + time.Second)
	w.settle(b, id, 2)
	if !w.stored(b, id, o) || next() <= before {
		t.Fatal("the stale claim was not taken over, or the cursor stayed")
	}
}

// T162 and T175: recovery costs. A reconciliation that loses its page
// write resumes with no provider call repeated (by its nonce); one that
// loses sync starts a full recheck and asks again exactly once per claim;
// an excluded folder with no cursor starts no reset across ten polls; a
// folder that had a cursor, is now absent from discovery and whose fold#
// was deleted starts a reset whose claims are reconciled on their own
// evidence.
func TestT162T175RecoveryCosts(t *testing.T) {
	w, a, _, id := imapWorld(t)
	for i := range 5 {
		w.fake.Add(t, providerstest.Message(i), w.clock.Now())
	}
	w.settle(a, id, 2)
	var asked atomic.Int32
	w.hooks.set(func(h *hooks) {
		h.evidence = func(src providers.Source, ctx ctxT, sc providers.Scope, os []providers.Occurrence) ([]providers.Evidence, error) {
			asked.Add(int32(len(os)))
			return src.Evidence(ctx, sc, os)
		}
	})
	// An excluded folder with no cursor: no reset across ten polls.
	w.clock.Advance(providersync.PresenceEvery) // presence done first
	w.settle(a, id, 2)
	asked.Store(0)
	w.settle(a, id, 10)
	if s := readSync(w, a, id); s.Reconcile != nil || s.CaughtUp {
		t.Fatal("folders without a cursor started a reset")
	}
	// sync lost right after a presence pass: a full recheck, once per
	// claim.
	w.clock.Advance(providersync.PresenceEvery)
	w.poll(a, id)
	must(t, w.st.Memory.DeleteEntry(bg, inbox.Partition(id), mailboxes.KeySync))
	asked.Store(0)
	w.settle(a, id, 6)
	if s := readSync(w, a, id); s.Reconcile != nil {
		t.Fatal("the reconciliation did not end")
	}
	if got := asked.Load(); got != 5 {
		t.Fatalf("%d claims asked by the full recheck, want 5", got)
	}
	// A reconciliation whose page write is lost resumes with no call
	// repeated.
	w.clock.Advance(providersync.PresenceEvery)
	w.poll(a, id)
	must(t, w.st.Memory.DeleteEntry(bg, inbox.Partition(id), mailboxes.KeySync))
	cut := w.st.Cut(providersynctest.Match{Step: store.StepEntry, KeyPrefix: mailboxes.KeySync, Nth: 3})
	asked.Store(0)
	done := pollIn(a, id)
	go func() { cut.Wait(t); cut.Fail(store.ErrConflict) }()
	<-done
	w.settle(a, id, 6)
	if got := asked.Load(); got > 5 {
		t.Fatalf("%d claims asked after a lost page write, want at most 5", got)
	}
}

// T175 (folders): a folder's first fold# written and the sync write of its
// cursor cut: no claim of that folder is made; the folder then deleted at
// the provider: its fold# deleted, no reset. With the cursor written and
// claims made, its fold# deleted while the folder is absent: a reset whose
// claims are reconciled on their own evidence.
func TestT175AFoldersFirstCursor(t *testing.T) {
	w, a, _, id := imapWorld(t)
	w.fake.AddFolder("Fresh", "")
	o := w.fake.AddTo("Fresh", providerstest.Message(1), w.clock.Now())
	// The baseline's fold# write, then the sync write setting its cursor,
	// which is cut.
	fold := w.st.Cut(providersynctest.Match{Step: store.StepEntry, KeyPrefix: mailboxes.KeyFold})
	syncCut := w.st.Cut(providersynctest.Match{Step: store.StepEntry, KeyPrefix: mailboxes.KeySync})
	done := pollIn(a, id)
	fold.Wait(t)
	fold.Release()
	syncCut.Wait(t)
	syncCut.Fail(providersynctest.ErrCut)
	<-done
	if c := w.claim(a, id, o); c != nil {
		t.Fatalf("a claim was made from a folder without its cursor: %+v", c)
	}
	w.fake.DeleteFolder("Fresh")
	before := len(readFolds(w, a, id))
	w.settle(a, id, 2)
	if got := len(readFolds(w, a, id)); got != before-1 {
		t.Fatalf("%d fold# entries, want the orphan deleted (%d)", got, before-1)
	}
	if s := readSync(w, a, id); s.Reconcile != nil {
		t.Fatal("an orphan fold# started a reset")
	}
	// With a cursor and claims: its fold# lost while the folder is absent.
	w.fake.AddFolder("Kept", "")
	w.settle(a, id, 2)
	k := w.fake.AddTo("Kept", providerstest.Message(2), w.clock.Now())
	w.settle(a, id, 2)
	if !w.stored(a, id, k) {
		t.Fatal("not stored")
	}
	for key, c := range readFolds(w, a, id) {
		if c.Name == "Kept" {
			must(t, w.st.Memory.DeleteEntry(bg, inbox.Partition(id), key))
		}
	}
	w.fake.DeleteFolder("Kept")
	w.poll(a, id)
	if s := readSync(w, a, id); s.Reconcile == nil && !s.CaughtUp {
		t.Fatal("a lost fold# with claims behind it did not reset")
	}
	w.settle(a, id, 4)
	if w.stored(a, id, k) {
		t.Fatal("the reconciliation kept a copy its evidence proves gone")
	}
}

// A deletion committed and stopped before its finish, in a folder that
// then vanishes: the missing-folder pass finishes it (the fault sweeps'
// finding), so the copy does not stay readable.
func TestAStrandedDeletionInAVanishedFolder(t *testing.T) {
	w, a, _, id := imapWorld(t)
	w.fake.AddFolder("Old", "")
	w.settle(a, id, 2)
	o := w.fake.AddTo("Old", providerstest.Message(1), w.clock.Now())
	w.settle(a, id, 2)
	w.fake.Delete(t, o)
	// The presence pass commits deleting, and its finish fails.
	cut := w.st.Cut(providersynctest.Match{Step: store.StepDeleteRaw})
	w.clock.Advance(providersync.PresenceEvery)
	done := pollIn(a, id)
	cut.Wait(t)
	cut.Fail(providersynctest.ErrCut)
	<-done
	if c := w.claim(a, id, o); c == nil || c.State != mailboxes.ClaimDeleting {
		t.Fatalf("claim %+v", c)
	}
	w.fake.DeleteFolder("Old")
	w.clock.Advance(mailboxes.ClaimStale + providersync.MissingFor)
	w.settle(a, id, 2)
	w.clock.Advance(providersync.MissingFor)
	w.settle(a, id, 2)
	if n := len(w.messages(id)); n != 0 {
		t.Fatalf("%d copies: the stranded deletion was not finished", n)
	}
}

// IMAP: a slice answer with no message whose next UID and mod-sequence
// moved (messages appended and expunged between two polls) moves the
// folder's cursor with them.
func TestIMAPTheCursorFollowsAnEmptyAnswer(t *testing.T) {
	w, a, _, id := imapWorld(t)
	var inbox uint32
	for _, c := range readFolds(w, a, id) {
		if c.Name == "INBOX" {
			inbox = c.UIDNext
		}
	}
	w.hooks.set(func(h *hooks) {
		h.live = func(src providers.Source, ctx ctxT, r providers.LiveRequest) (providers.Page, error) {
			if r.Scope.Folder != "INBOX" {
				return src.Live(ctx, r)
			}
			return providers.Page{Done: true, Next: providers.Position{UIDValidity: r.From.UIDValidity, UIDNext: inbox + 3},
				Head: providers.Position{UIDValidity: r.From.UIDValidity, UIDNext: inbox + 5, ModSeq: 777}}, nil
		}
	})
	w.poll(a, id)
	for _, c := range readFolds(w, a, id) {
		if c.Name == "INBOX" && (c.UIDNext != inbox+5 || c.HighestModSeq != 777) {
			t.Fatalf("cursor %d mod-sequence %d", c.UIDNext, c.HighestModSeq)
		}
	}
}

// An IMAP reconciliation that meets a claim a dead worker left importing
// takes it over and decides it on its own reading (an import among the
// checks).
func TestIMAPAReconciliationMeetsAnImport(t *testing.T) {
	w, a, b, id := imapWorld(t)
	o := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	cut := w.st.Cut(providersynctest.Match{Step: store.StepRaw})
	done := pollIn(a, id)
	cut.Wait(t)
	cut.Fail(providersynctest.ErrCut)
	<-done
	// The cursor lost: a reconciliation of every claim.
	must(t, w.st.Memory.DeleteEntry(bg, inbox.Partition(id), mailboxes.KeySync))
	w.clock.Advance(mailboxes.ClaimStale + time.Second)
	w.settle(b, id, 6)
	if !w.stored(b, id, o) || len(w.messages(id)) != 1 {
		t.Fatal("the reconciliation did not decide the stale import")
	}
}
