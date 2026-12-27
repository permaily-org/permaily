package providersync_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"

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

// quietCost is what one poll cost: provider requests (IMAP: commands), and
// the store's writes by what they wrote.
type quietCost struct {
	provider, sync, fold, schedule, other, deletes int
	// same: a sync write stored the state it found.
	same bool
}

// costOf polls once and answers what the poll cost.
func costOf(w *world, e *enclave, id string, provider func() int) (quietCost, providers.Outcome) {
	s0, _ := json.Marshal(readSync(w, e, id))
	before, p0 := len(w.st.Ops()), provider()
	out := w.poll(e, id)
	c := quietCost{provider: provider() - p0}
	s1, _ := json.Marshal(readSync(w, e, id))
	for _, o := range w.st.Ops()[before:] {
		switch {
		case o.Step == store.StepDeleteEntry:
			c.deletes++
		case o.Step != store.StepEntry:
		case o.Partition == inbox.Partition(id) && o.Key == mailboxes.KeySync:
			c.sync++
		case o.Partition == inbox.Partition(id) && len(o.Key) > len(mailboxes.KeyFold) && o.Key[:len(mailboxes.KeyFold)] == mailboxes.KeyFold:
			c.fold++
		case o.Partition != inbox.Partition(id):
			c.schedule++
		default:
			c.other++
		}
	}
	c.same = c.sync > 0 && bytes.Equal(s0, s1)
	return c, out
}

// providerCount counts a played provider's requests (IMAP: its commands).
func providerCount(w *world) func() int {
	var graphReqs atomic.Int64
	if w.real.gr != nil {
		w.real.gr.OnRequest(func(graphtest.Request) { graphReqs.Add(1) })
	}
	return func() int {
		switch {
		case w.real.gm != nil:
			return w.real.gm.Requests()
		case w.real.gr != nil:
			return int(graphReqs.Load())
		default:
			return len(w.real.im.Commands())
		}
	}
}

// TestAQuietPollWritesOnlyItsSchedule (quiet polls, 2026-12-27): a poll of
// a settled mailbox that finds nothing new writes its schedule (the lease
// taken and released, the next due minute) and no sync entry, though its
// rotation made a full turn; a sync write is one that changes it (the
// hourly away# pass's start). What it reads of the provider is unchanged.
// Twelve quiet polls a kind, an hour of them, through the real adapters.
func TestAQuietPollWritesOnlyItsSchedule(t *testing.T) {
	for _, kind := range []contracts.MailboxKind{contracts.MailboxGmail, contracts.MailboxOutlook, contracts.MailboxIMAP} {
		t.Run(string(kind), func(t *testing.T) {
			w := realWorld(t, kind)
			w.history = 0
			a := w.enclave()
			w.fill()
			id := w.connect(a)
			for i := range 5 {
				w.real.box.Add(t, providerstest.Message(i+1), w.clock.Now())
			}
			w.settle(a, id, 30)
			if n := len(w.messages(id)); n != 5 {
				t.Fatalf("setup: %d copies", n)
			}
			provider := providerCount(w)
			var sum quietCost
			for i := range 12 {
				w.clock.Advance(providersync.PollEvery + providersync.PollJitter)
				c, out := costOf(w, a, id, provider)
				if out != providers.OutcomeOK || c.same || c.other != 0 || c.schedule != 3 || c.deletes != 1 {
					t.Fatalf("quiet poll %d: outcome %s, cost %+v", i+1, out, c)
				}
				sum.provider += c.provider
				sum.sync += c.sync
				sum.fold += c.fold
				sum.schedule += c.schedule
				sum.deletes += c.deletes
			}
			t.Logf("12 quiet polls: provider %d, sync writes %d, fold# writes %d, schedule writes %d, deletes %d", sum.provider, sum.sync, sum.fold, sum.schedule, sum.deletes)
			// The hour's numbers, as ADR 0042's "Quiet polls" gives them.
			want := map[contracts.MailboxKind]quietCost{
				contracts.MailboxGmail:   {provider: 12, sync: 0, fold: 0, schedule: 36, deletes: 12},
				contracts.MailboxOutlook: {provider: 48, sync: 1, fold: 24, schedule: 36, deletes: 12},
				contracts.MailboxIMAP:    {provider: 62, sync: 0, fold: 2, schedule: 36, deletes: 12},
			}[kind]
			if sum != want {
				t.Fatalf("an hour of quiet polls cost %+v, want %+v", sum, want)
			}
			// New mail after the quiet hour is copied at the next poll.
			o := w.real.box.Add(t, providerstest.Message(9), w.clock.Now())
			w.clock.Advance(providersync.PollEvery + providersync.PollJitter)
			w.poll(a, id)
			if !w.stored(a, id, o) {
				t.Fatal("new mail after quiet polls was not copied")
			}
		})
	}
}

// TestTheRotationsPlaceIsWrittenWhenItMoves: with more folders than a poll
// settles (FoldersPerPoll), a quiet poll's turn ends elsewhere and its place
// is written, so the next poll, of either enclave, goes on from it; a poll
// whose sync write is lost leaves the place where it was, and the next one
// moves and writes it. Each folder is visited within the turns the record
// gives (TestFifteenthOrdinaryRotation keeps the bound at 190 folders).
func TestTheRotationsPlaceIsWrittenWhenItMoves(t *testing.T) {
	w := realWorld(t, contracts.MailboxIMAP)
	w.history = 0
	for i := range 60 {
		w.real.im.AddFolder(fmt.Sprintf("wide-%02d", i), "")
	}
	a, b := w.enclave(), w.enclave()
	w.fill()
	id := w.connect(a)
	w.settle(a, id, 20)
	provider := providerCount(w)
	n := len(readSync(w, a, id).Folders)
	if n <= providersync.FoldersPerPoll {
		t.Fatalf("setup: %d folders", n)
	}
	seen := map[int]bool{}
	for i, e := range []*enclave{a, b, a, b, a, b} {
		w.clock.Advance(providersync.PollEvery + providersync.PollJitter)
		before := readSync(w, a, id).NextFolder
		c, _ := costOf(w, e, id, provider)
		after := readSync(w, a, id).NextFolder
		if after == before || c.sync != 1 {
			t.Fatalf("poll %d: place %d to %d, cost %+v", i+1, before, after, c)
		}
		for k := range providersync.FoldersPerPoll {
			seen[(before+k)%n] = true
		}
	}
	if len(seen) != n {
		t.Fatalf("six turns of two enclaves visited %d of %d folders", len(seen), n)
	}
	// The sync write lost: the place stays, and the next poll moves it.
	w.clock.Advance(providersync.PollEvery + providersync.PollJitter)
	before := readSync(w, a, id).NextFolder
	cut := w.st.Cut(providersynctest.Match{Step: store.StepEntry, Partition: inbox.Partition(id), KeyPrefix: mailboxes.KeySync})
	done := pollIn(a, id)
	cut.Wait(t)
	cut.Fail(errors.New("the store failed"))
	<-done
	if got := readSync(w, a, id).NextFolder; got != before {
		t.Fatalf("a lost write moved the place from %d to %d", before, got)
	}
	w.clock.Advance(providersync.PollEvery + providersync.PollJitter)
	w.poll(b, id)
	if got := readSync(w, a, id).NextFolder; got == before {
		t.Fatalf("the place stayed at %d after a lost write", got)
	}
}

// TestTwoEnclavesInTurnKeepAQuietMailboxQuiet: enclaves taking a quiet
// mailbox's polls in turn write no sync entry, and new mail is copied by
// whichever polls next.
func TestTwoEnclavesInTurnKeepAQuietMailboxQuiet(t *testing.T) {
	for _, kind := range []contracts.MailboxKind{contracts.MailboxOutlook, contracts.MailboxIMAP} {
		t.Run(string(kind), func(t *testing.T) {
			w := realWorld(t, kind)
			w.history = 0
			a, b := w.enclave(), w.enclave()
			w.fill()
			id := w.connect(a)
			w.settle(a, id, 20)
			provider := providerCount(w)
			for i, e := range []*enclave{b, a, b, a, b, a} {
				w.clock.Advance(providersync.PollEvery + providersync.PollJitter)
				if c, out := costOf(w, e, id, provider); out != providers.OutcomeOK || c.same {
					t.Fatalf("poll %d: outcome %s, cost %+v", i+1, out, c)
				}
			}
			o := w.real.box.Add(t, providerstest.Message(1), w.clock.Now())
			w.clock.Advance(providersync.PollEvery + providersync.PollJitter)
			w.poll(b, id)
			if !w.stored(a, id, o) {
				t.Fatal("new mail was not copied by the enclave in turn")
			}
		})
	}
}
