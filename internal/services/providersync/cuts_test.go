package providersync_test

import (
	"errors"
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

// Two enclaves, cuts and stopped workers (ADR 0042, "Tests": "two enclaves"
// and "stopped-worker replay"). The invariant every test here asserts: no
// copy is deleted without evidence read after its checking write, and none
// is stored twice while its claim lives.

// gmailWorld is a Gmail world with two enclaves and a connected mailbox
// whose first poll ran.
func gmailWorld(t *testing.T) (*world, *enclave, *enclave, string) {
	t.Helper()
	w := newWorld(t, contracts.MailboxGmail)
	w.history = 0
	a, b := w.enclave(), w.enclave()
	w.fill()
	id := w.connect(a)
	w.poll(a, id, providers.OutcomeOK)
	return w, a, b, id
}

// pollIn runs a poll of id in e in its own goroutine; its outcome arrives
// on the channel.
func pollIn(e *enclave, id string) <-chan providers.Outcome {
	done := make(chan providers.Outcome, 1)
	go func() { done <- e.PollNow(bg, id) }()
	return done
}

// copiesOf counts the copies a mailbox holds of a message: every test
// here holds one message, so every item is one of its copies.
func (w *world) copiesOf(id string, _ []byte) int { return len(w.messages(id)) }

// T17: one message seen through A and B at once is stored once, its claim
// named by the occurrence.
func TestT17OneMessageThroughTwoEnclaves(t *testing.T) {
	w, a, b, id := gmailWorld(t)
	raw := providerstest.Message(1)
	o := w.fake.Add(t, raw, w.clock.Now())
	// A claims the message and stops before its read of it.
	cut := w.st.Cut(providersynctest.Match{Step: store.StepRaw})
	done := pollIn(a, id)
	cut.Wait(t)
	// B reads the same record: A's claim is younger than ClaimStale, so B
	// stops before the unit and stores nothing.
	w.poll(b, id)
	if n := len(w.messages(id)); n != 1 && n != 0 {
		t.Fatalf("%d copies while A holds the claim", n)
	}
	cut.Release()
	<-done
	w.poll(b, id)
	w.poll(a, id)
	if got := w.copiesOf(id, raw); got != 1 {
		t.Fatalf("%d copies, want 1", got)
	}
	k, err := inbox.ProviderSeenKey(w.box(a, id).Box.Key, o.Scope(), o.Identifier())
	must(t, err)
	if c := w.claim(a, id, o); c == nil || c.Key != inbox.KeySeen+k || c.Occurrence != o {
		t.Fatalf("the claim is not named by the occurrence: %+v", c)
	}
}

// T20: a step stopped after each write of a message (the claim, the raw
// object, the item, the mark): the next completes it, one message.
func TestT20AStepStoppedAfterEachWriteOfAMessage(t *testing.T) {
	for _, m := range []struct {
		name  string
		match providersynctest.Match
	}{
		{"claim", providersynctest.Match{Step: store.StepEntry, KeyPrefix: inbox.KeySeenProvider, Nth: 1}},
		{"raw", providersynctest.Match{Step: store.StepRaw}},
		{"item", providersynctest.Match{Step: store.StepItem}},
		{"mark", providersynctest.Match{Step: store.StepEntry, KeyPrefix: inbox.KeySeenProvider, Nth: 2}},
	} {
		t.Run(m.name, func(t *testing.T) {
			w, a, b, id := gmailWorld(t)
			raw := providerstest.Message(7)
			o := w.fake.Add(t, raw, w.clock.Now())
			// The write is made, then its worker dies: what came after it
			// in that step never happens.
			cut := w.st.Cut(m.match)
			done := pollIn(a, id)
			cut.Wait(t)
			cut.Ambiguous(providersynctest.ErrCut)
			<-done
			w.clock.Advance(mailboxes.ClaimStale + time.Second)
			w.settle(b, id, 3)
			if got := w.copiesOf(id, raw); got != 1 {
				t.Fatalf("%d copies, want 1", got)
			}
			if !w.stored(b, id, o) {
				t.Fatal("the message is not stored")
			}
		})
	}
}

// T76: stopped-worker replay at each write of a poll, with the other
// enclave taking over: no copy deleted without evidence, none stored twice.
func TestT76StoppedWorkerReplay(t *testing.T) {
	for _, m := range []struct {
		name  string
		match providersynctest.Match
		// del: the cut is in a deletion's writes, the message deleted at
		// the provider first.
		del bool
	}{
		{"cursor", providersynctest.Match{Step: store.StepEntry, KeyPrefix: mailboxes.KeySync}, false},
		{"claim", providersynctest.Match{Step: store.StepEntry, KeyPrefix: inbox.KeySeenProvider, Nth: 1}, false},
		{"raw", providersynctest.Match{Step: store.StepRaw}, false},
		{"item", providersynctest.Match{Step: store.StepItem}, false},
		{"mark", providersynctest.Match{Step: store.StepEntry, KeyPrefix: inbox.KeySeenProvider, Nth: 2}, false},
		{"checking", providersynctest.Match{Step: store.StepEntry, KeyPrefix: inbox.KeySeenProvider, Nth: 1}, true},
		{"reservation", providersynctest.Match{Step: store.StepEntry, KeyPrefix: mailboxes.KeyDeletions}, true},
		{"deleting", providersynctest.Match{Step: store.StepEntry, KeyPrefix: inbox.KeySeenProvider, Nth: 2}, true},
		{"the copy's deletion", providersynctest.Match{Step: store.StepDeleteRaw}, true},
		{"the claim's gone", providersynctest.Match{Step: store.StepEntry, KeyPrefix: inbox.KeySeenProvider, Nth: 3}, true},
	} {
		t.Run(m.name, func(t *testing.T) {
			w, a, b, id := gmailWorld(t)
			raw := providerstest.Message(9)
			o := w.fake.Add(t, raw, w.clock.Now())
			if m.del {
				w.poll(a, id)
				if !w.stored(a, id, o) {
					t.Fatal("not stored first")
				}
				w.fake.Relabel(o, "TRASH")
			}
			cut := w.st.Cut(m.match)
			done := pollIn(a, id)
			cut.Wait(t)
			// B takes over once A's claim is stale, A still stopped.
			w.clock.Advance(mailboxes.ClaimStale + time.Second)
			w.settle(b, id, 3)
			cut.Release()
			<-done
			w.settle(a, id, 2)
			w.settle(b, id, 2)
			if m.del {
				if w.copiesOf(id, raw) != 0 || w.stored(a, id, o) {
					t.Fatalf("the trashed message is still held")
				}
				return
			}
			if got := w.copiesOf(id, raw); got != 1 {
				t.Fatalf("%d copies, want 1", got)
			}
		})
	}
}

// T122 and T133: a mirrored deletion stopped after its deleting commit, at
// each of its writes (the mark, the raw object, the item, the claim's
// gone): whoever finds the claim older than ClaimStale finishes it, no
// item is left without its raw object, and a message restored at the
// provider after the commit is copied again as a new message once the
// claim is gone.
func TestT122T133AMirroredDeletionStoppedAfterItsCommit(t *testing.T) {
	for _, m := range []struct {
		name  string
		match providersynctest.Match
	}{
		{"mark", providersynctest.Match{Step: store.StepEntry, Partition: inbox.GonePartition}},
		{"raw", providersynctest.Match{Step: store.StepDeleteRaw}},
		{"item", providersynctest.Match{Step: store.StepDeleteItem}},
		{"claim", providersynctest.Match{Step: store.StepEntry, KeyPrefix: inbox.KeySeenProvider, Nth: 3}},
	} {
		t.Run(m.name, func(t *testing.T) {
			w, a, b, id := gmailWorld(t)
			raw := providerstest.Message(11)
			o := w.fake.Add(t, raw, w.clock.Now())
			w.poll(a, id)
			first := w.claim(a, id, o).Message
			w.fake.Relabel(o, "TRASH")
			cut := w.st.Cut(m.match)
			done := pollIn(a, id)
			cut.Wait(t)
			cut.Fail(providersynctest.ErrCut)
			<-done
			// Restored at the provider after the commit.
			w.fake.Relabel(o, "INBOX")
			w.clock.Advance(mailboxes.ClaimStale + time.Second)
			w.settle(b, id, 4)
			c := w.claim(b, id, o)
			if c == nil || c.State != mailboxes.ClaimStored || c.Message == first {
				t.Fatalf("the restore is not a new copy: %+v", c)
			}
			if w.body(id, first) != nil {
				t.Fatal("the first copy's raw object is left")
			}
			for _, msg := range w.messages(id) {
				if msg.ID == first {
					t.Fatal("the first copy's item is left")
				}
			}
			if got := w.copiesOf(id, raw); got != 1 {
				t.Fatalf("%d copies, want 1", got)
			}
		})
	}
}

// T134: two enclaves write checking on one claim at the same version: one
// wins and decides, the other discards its evidence.
func TestT134TwoCheckingWritesAtOneVersion(t *testing.T) {
	w, a, b, id := gmailWorld(t)
	raw := providerstest.Message(13)
	o := w.fake.Add(t, raw, w.clock.Now())
	w.poll(a, id)
	w.fake.Relabel(o, "SPAM")
	// A and B both read the stored claim; A's checking write waits until B
	// has written its own.
	cut := w.st.Cut(providersynctest.Match{Step: store.StepEntry, KeyPrefix: inbox.KeySeenProvider, Nth: 1})
	done := pollIn(a, id)
	cut.Wait(t)
	// The message is put back in the inbox before B reads its evidence: B,
	// whose checking write wins, keeps it.
	w.fake.Relabel(o, "INBOX")
	w.poll(b, id)
	cut.Release()
	<-done
	w.settle(a, id, 2)
	if !w.stored(a, id, o) {
		t.Fatal("a copy was deleted on evidence read before the winning checking write")
	}
	if got := w.copiesOf(id, raw); got != 1 {
		t.Fatalf("%d copies, want 1", got)
	}
}

// T135 (Gmail): A claims a message and dies before writing it; B reaches
// its unit: ErrClaimed, the cursor stays before it; after ClaimStale B
// takes the claim over and stores the message; only then does the cursor
// pass the unit.
func TestT135GmailAClaimLeftByADeadWorker(t *testing.T) {
	w, a, b, id := gmailWorld(t)
	raw := providerstest.Message(15)
	o := w.fake.Add(t, raw, w.clock.Now())
	before := readSync(w, a, id).GmailHistory
	cut := w.st.Cut(providersynctest.Match{Step: store.StepRaw})
	done := pollIn(a, id)
	cut.Wait(t)
	cut.Fail(providersynctest.ErrCut) // A dies
	<-done
	w.poll(b, id)
	if s := readSync(w, b, id); s.GmailHistory != before {
		t.Fatalf("the cursor passed a unit whose claim is young: %d", s.GmailHistory)
	}
	w.clock.Advance(mailboxes.ClaimStale + time.Second)
	w.settle(b, id, 2)
	if !w.stored(b, id, o) {
		t.Fatal("the stale claim was not taken over")
	}
	if s := readSync(w, b, id); s.GmailHistory <= before {
		t.Fatal("the cursor did not pass the unit once it was stored")
	}
}

// T131: the review's first order. A finds no claim for a message and is
// paused; B claims, stores, sees the move to trash, deletes the copy and
// moves the cursor; A resumes: it writes its claim first, then reads the
// message, finds TRASH, writes excluded, and stores nothing.
func TestT131AWritesItsClaimBeforeItReads(t *testing.T) {
	w, a, b, id := gmailWorld(t)
	raw := providerstest.Message(17)
	o := w.fake.Add(t, raw, w.clock.Now())
	// A is paused before its claim write.
	cut := w.st.Cut(providersynctest.Match{Step: store.StepEntry, KeyPrefix: inbox.KeySeenProvider, Nth: 1})
	done := pollIn(a, id)
	cut.Wait(t)
	// The first matching write was A's; B's go through.
	w.poll(b, id)
	if !w.stored(b, id, o) {
		t.Fatal("B did not store it")
	}
	w.fake.Relabel(o, "TRASH")
	w.settle(b, id, 2)
	if w.copiesOf(id, raw) != 0 {
		t.Fatal("B did not delete it")
	}
	cut.Release()
	<-done
	w.settle(a, id, 2)
	if w.copiesOf(id, raw) != 0 {
		t.Fatal("A stored a message it read in the trash")
	}
}

// T132: the review's second order. A writes checking for a held message;
// B reads the restore record, finds the claim checking and stops before
// that record; A reads the evidence (included) and writes stored back; B
// then passes the record with nothing to do.
func TestT132ACheckAndARestore(t *testing.T) {
	w, a, b, id := gmailWorld(t)
	raw := providerstest.Message(19)
	o := w.fake.Add(t, raw, w.clock.Now())
	w.poll(a, id)
	w.fake.Relabel(o, "TRASH")
	w.fake.Relabel(o, "INBOX") // the restore record
	var paused = make(chan struct{})
	var resume = make(chan struct{})
	first := true
	w.fake.Before = func(c providerstest.Call) error {
		if c.Method == "evidence" && first {
			first = false
			close(paused)
			<-resume
		}
		return nil
	}
	done := pollIn(a, id)
	<-paused
	w.poll(b, id) // finds checking, younger than ClaimStale: waits
	close(resume)
	<-done
	w.settle(b, id, 2)
	if !w.stored(a, id, o) {
		t.Fatal("a restored message's copy was deleted")
	}
	if got := w.copiesOf(id, raw); got != 1 {
		t.Fatalf("%d copies", got)
	}
}

// T154: incarnations. A mirrored deletion leaves the claim gone at its
// deleting version plus one; a restore's import takes it over at the
// version read, so the key's versions only grow; a delayed write from the
// deleted incarnation's checking fails.
func TestT154Incarnations(t *testing.T) {
	w, a, _, id := gmailWorld(t)
	o := w.fake.Add(t, providerstest.Message(21), w.clock.Now())
	w.poll(a, id)
	stale := *w.claim(a, id, o)
	w.fake.Relabel(o, "TRASH")
	w.settle(a, id, 2)
	gone := w.claim(a, id, o)
	if gone.State != mailboxes.ClaimGone || gone.Version <= stale.Version {
		t.Fatalf("the deletion did not write gone at a later version: %+v", gone)
	}
	w.fake.Relabel(o, "INBOX")
	w.settle(a, id, 2)
	back := w.claim(a, id, o)
	if back.State != mailboxes.ClaimStored || back.Version <= gone.Version {
		t.Fatalf("the restore did not take the gone claim over at a later version: %+v", back)
	}
	// A delayed checking write of the first incarnation fails.
	err := a.mb.Importer().Transit(bg, w.box(a, id), &stale, mailboxes.ClaimWrite{To: mailboxes.ClaimChecking})
	if !errors.Is(err, store.ErrConflict) {
		t.Fatalf("a stale incarnation's write: %v", err)
	}
}

// T196: a step's deadline at the store's boundary: a step whose clock passes
// its IngestDeadline during a pause just before a write sends nothing; the
// engine checks its context before each store call.
func TestT196AStepsDeadlineAtTheStoresBoundary(t *testing.T) {
	w, a, _, id := gmailWorld(t)
	o := w.fake.Add(t, providerstest.Message(23), w.clock.Now())
	paused, resume := make(chan struct{}), make(chan struct{})
	once := true
	w.fake.Before = func(c providerstest.Call) error {
		if c.Method == "raw" && once {
			once = false
			close(paused)
			<-resume
		}
		return nil
	}
	before := len(w.st.Ops())
	done := pollIn(a, id)
	<-paused
	w.clock.Advance(mailboxes.IngestDeadline + time.Second)
	close(resume)
	<-done
	if n := w.st.Late(); n != 0 {
		t.Fatalf("%d store calls after the step's deadline", n)
	}
	// A step cut by its deadline hands its poll on (D18): the next step,
	// under its own deadline, may store the message; no part is written
	// under the step's own deadline once it has passed.
	for _, op := range w.st.Ops()[before:] {
		if (op.Step == store.StepItem || op.Step == store.StepRaw) && op.Late {
			t.Fatalf("a part was written after the deadline: %+v", op)
		}
	}
	w.settle(a, id, 3)
	if !w.stored(a, id, o) {
		t.Fatal("the next poll did not store it")
	}
	_ = providersync.PollEvery
}
