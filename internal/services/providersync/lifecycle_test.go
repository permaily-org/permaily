package providersync_test

import (
	"errors"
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

// sweptFully runs the mailboxes service's sweep past SweepGrace until an
// ended mailbox's partition is gone.
func (w *world) sweptFully(e *enclave) {
	w.t.Helper()
	w.clock.Advance(mailboxes.SweepGrace + time.Second)
	for range 4 {
		if err := e.mb.Sweep(bg); err != nil {
			w.t.Fatal(err)
		}
	}
}

// partition is every entry of a mailbox's partition.
func (w *world) partition(id string) []store.Entry {
	var out []store.Entry
	for _, e := range w.st.Memory.AllEntries() {
		if e.Partition == inbox.Partition(id) {
			out = append(out, e)
		}
	}
	return out
}

// T21: a step reads the record, then B disconnects: the step's writes end
// within IngestDeadline; the sweep's last pass after SweepGrace deletes
// what they left.
func TestT21AStepAcrossADisconnect(t *testing.T) {
	w, a, b, id := gmailWorld(t)
	w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	// A is stopped at its claim's write.
	cut := w.st.Cut(providersynctest.Match{Step: store.StepEntry, KeyPrefix: inbox.KeySeenProvider})
	done := pollIn(a, id)
	cut.Wait(t)
	must(t, b.mb.Disconnect(bg, caller(), id))
	w.clock.Advance(mailboxes.IngestDeadline + time.Second)
	cut.Release() // the write sent before the deadline lands
	<-done
	if n := w.st.Late(); n != 0 {
		t.Fatalf("%d store calls after the step's deadline", n)
	}
	w.sweptFully(b)
	if left := w.partition(id); len(left) != 0 {
		t.Fatalf("%d entries left after the sweep's last pass", len(left))
	}
	if n := len(w.messages(id)); n != 0 {
		t.Fatalf("%d copies left", n)
	}
}

// T40: every key a provider mailbox's life writes in its partition (grant,
// sync, fold#, away#, provider seen#, the copies) is deleted by the sweep;
// its schedule entry by the poller once the record has ended; its due
// minutes expire.
func TestT40EveryKeyOfAProviderMailboxIsDeleted(t *testing.T) {
	for _, kind := range []contracts.MailboxKind{contracts.MailboxGmail, contracts.MailboxOutlook, contracts.MailboxIMAP} {
		t.Run(string(kind), func(t *testing.T) {
			w := newWorld(t, kind)
			w.history = 0
			a := w.enclave()
			w.fill()
			id := w.connect(a)
			w.settle(a, id, 2)
			kept := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
			away := w.fake.Add(t, providerstest.Message(2), w.clock.Now())
			w.settle(a, id, 2)
			if kind == contracts.MailboxOutlook {
				// A copy kept away: moved under junk, watched by its away#.
				sub := w.fake.AddFolder(providerstest.GraphJunk, "")
				w.fake.Move(away, sub)
				w.settle(a, id, 2)
			}
			keys := map[string]bool{}
			for _, e := range w.partition(id) {
				k := e.Key
				if i := strings.IndexAny(k, "#"); i >= 0 {
					k = k[:i+1]
				}
				if strings.HasPrefix(e.Key, inbox.KeySeenProvider) {
					k = inbox.KeySeenProvider
				}
				keys[k] = true
			}
			want := []string{mailboxes.KeyGrant, mailboxes.KeySync, inbox.KeySeenProvider, "msg#"}
			if kind != contracts.MailboxGmail {
				want = append(want, mailboxes.KeyFold)
			}
			if kind == contracts.MailboxOutlook {
				want = append(want, mailboxes.KeyAway)
			}
			for _, k := range want {
				if !keys[k] && !(k == "msg#" && len(w.messages(id)) > 0) {
					t.Errorf("no %s entry was written: %v", k, keys)
				}
			}
			_ = kept
			must(t, a.mb.Disconnect(bg, caller(), id))
			w.sweptFully(a)
			if left := w.partition(id); len(left) != 0 {
				t.Fatalf("%d entries left: %v", len(left), left[0].Key)
			}
			if n := len(w.messages(id)); n != 0 {
				t.Fatalf("%d copies left", n)
			}
			if _, err := a.ScheduleOf(bg, id); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("the schedule entry outlived the sweep: %v", err)
			}
			// Due minutes expire 72 hours after their minute.
			w.clock.Advance(providersync.DueLife + time.Hour)
			for _, e := range w.st.Memory.AllEntries() {
				if strings.HasPrefix(e.Partition, providersync.PartitionDue) && e.Key == id && w.clock.Now().Before(e.ExpiresAt) {
					t.Fatalf("a due minute does not expire: %+v", e)
				}
			}
		})
	}
}

// T40 (the poller's half): a schedule entry whose mailbox has ended is
// deleted by the poller when it reads the record, with its due minute.
func TestT40ThePollerDropsAnEndedMailboxsSchedule(t *testing.T) {
	w, a, b, id := gmailWorld(t)
	must(t, b.mb.Disconnect(bg, caller(), id))
	if got := w.poll(a, id); got != providers.OutcomeEnded {
		t.Fatalf("outcome %q", got)
	}
	if _, err := a.ScheduleOf(bg, id); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("schedule kept: %v", err)
	}
}

// T61: a person's delete of a provider message: the copy and its kept
// decisions gone, the claim kept, nothing sent to the provider, and not
// copied again on the next poll or resync.
func TestT61APersonsDeleteOfAProviderMessage(t *testing.T) {
	w, a, _, id := gmailWorld(t)
	o := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	w.settle(a, id, 2)
	c := w.claim(a, id, o)
	box, err := a.mb.Open(bg, caller(), id, mailboxes.AccessDeleteMessages)
	must(t, err)
	calls := len(w.fake.Calls())
	n, err := inbox.NewReaderAt(w.st, w.clock.Now).Delete(bg, box, []string{c.Message})
	if err != nil || n != 1 {
		t.Fatalf("delete: %d %v", n, err)
	}
	if len(w.fake.Calls()) != calls {
		t.Fatal("the person's delete reached the provider")
	}
	if kept := w.claim(a, id, o); kept == nil || kept.State != mailboxes.ClaimStored {
		t.Fatalf("the claim was not kept: %+v", kept)
	}
	w.settle(a, id, 2)
	w.fake.LosePosition(t)
	w.settle(a, id, 6)
	if n := len(w.messages(id)); n != 0 {
		t.Fatalf("copied again: %d copies", n)
	}
}

// T26: paused not polled; closing, blocked, terms not agreed polled.
func TestT26WhoIsPolled(t *testing.T) {
	w, a, _, id := gmailWorld(t)
	w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	_, _, err := a.mb.Pause(bg, id)
	must(t, err)
	if got := w.poll(a, id); got != providers.OutcomePaused {
		t.Fatalf("paused: %q", got)
	}
	if n := len(w.messages(id)); n != 0 {
		t.Fatal("a paused mailbox was read")
	}
	_, _, err = a.mb.Resume(bg, id)
	must(t, err)
	for _, s := range []mailboxes.Standing{{Closing: true, TermsAgreed: true}, {TermsAgreed: false}} {
		w.accounts.Set(account, s)
		w.fake.Add(t, providerstest.Message(2), w.clock.Now())
		w.settle(a, id, 2)
		if got := w.poll(a, id); got != providers.OutcomeOK {
			t.Fatalf("%+v: %q", s, got)
		}
	}
	if n := len(w.messages(id)); n != 3 {
		t.Fatalf("%d copies, want 3", n)
	}
}

// T58: a provider whose secret was removed: provider_off, no break, no
// notice, nothing read.
func TestT58ASecretRemoved(t *testing.T) {
	w := newWorld(t, contracts.MailboxGmail)
	ready := true
	w.ready = func(contracts.MailboxKind) bool { return ready }
	a := w.enclave()
	w.fill()
	id := w.connect(a)
	w.poll(a, id, providers.OutcomeOK)
	ready = false
	calls := len(w.fake.Calls())
	if got := w.poll(a, id); got != providers.OutcomeOff {
		t.Fatalf("outcome %q", got)
	}
	if len(w.fake.Calls()) != calls || w.tokens.count() > 1 {
		t.Fatal("a kind off was read")
	}
	g, err := a.mb.Grant(bg, w.box(a, id))
	must(t, err)
	if g.State != mailboxes.GrantOK || len(w.queue.all()) != 0 {
		t.Fatal("a secret removed broke the grant or queued a notice")
	}
	m, err := a.mb.Get(bg, caller(), id)
	must(t, err)
	if m.State != contracts.MailboxProviderOff {
		t.Fatalf("shown %q", m.State)
	}
}

// T198: Outlook mailboxes made by a build with the switch on, then read by
// one with it off: no step taken, the grant never opened, no token
// refreshed; shown provider_off; Gmail beside them polled as before.
func TestT198OutlookOffNoPoll(t *testing.T) {
	w := newWorld(t, contracts.MailboxOutlook)
	w.history = 0
	a := w.enclave()
	w.fill()
	id := w.connect(a)
	w.settle(a, id, 2)
	// A rollback to a build with Outlook off.
	w.cfg.OutlookOpen, w.cfg.MicrosoftClientID = false, ""
	off := w.enclave()
	w.fill()
	calls, refreshes := len(w.fake.Calls()), w.tokens.count()
	if got := w.poll(off, id); got != providers.OutcomeOff {
		t.Fatalf("outcome %q", got)
	}
	if len(w.fake.Calls()) != calls || w.tokens.count() != refreshes {
		t.Fatal("an Outlook mailbox was read with Outlook off")
	}
	if _, err := off.ScheduleOf(bg, id); err != nil {
		t.Fatalf("the schedule went: %v", err)
	}
	m, err := off.mb.Get(bg, caller(), id)
	must(t, err)
	if m.State != contracts.MailboxProviderOff {
		t.Fatalf("shown %q", m.State)
	}
	if len(w.queue.all()) != 0 {
		t.Fatal("a notice was queued")
	}
}

// T145: account removal that closes the list and fails before ending the
// mailbox: no step starts after the close (the step's listed read
// refuses); the repair remakes no schedule.
func TestT145AClosedListStopsSteps(t *testing.T) {
	w, a, _, id := gmailWorld(t)
	// The removal closes the list and stops before ending the mailbox.
	fail := errors.New("stopped")
	cut := w.st.Cut(providersynctest.Match{Step: store.StepRecord, KeyPrefix: "record#mailbox-"})
	go func() { _ = a.mb.RemoveAccount(bg, account) }()
	cut.Wait(t)
	cut.Fail(fail)
	w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	calls := len(w.fake.Calls())
	got := w.poll(a, id)
	if got != providers.OutcomeEnded {
		t.Fatalf("outcome %q", got)
	}
	if len(w.fake.Calls()) != calls {
		t.Fatal("a step read the provider after the list closed")
	}
	a.Repair(bg)
	if _, err := a.ScheduleOf(bg, id); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("the repair remade a schedule: %v", err)
	}
}

// T195 (the engine's half): honest storage keeps sync: no providersync path
// deletes the sync key, which outlives every lifetime the record uses.
func TestT195NoPathDeletesSync(t *testing.T) {
	for _, kind := range []contracts.MailboxKind{contracts.MailboxGmail, contracts.MailboxOutlook, contracts.MailboxIMAP} {
		t.Run(string(kind), func(t *testing.T) {
			w := newWorld(t, kind)
			a := w.enclave()
			w.fill()
			id := w.connect(a)
			w.fake.Add(t, providerstest.Message(1), w.clock.Now().Add(-time.Hour))
			w.settle(a, id, 3)
			o := w.fake.Add(t, providerstest.Message(2), w.clock.Now())
			w.settle(a, id, 2)
			w.fake.Delete(t, o)
			w.fake.LosePosition(t)
			w.clock.Advance(providersync.PresenceEvery)
			w.settle(a, id, 6)
			a.Repair(bg)
			if n := w.st.Count(store.StepDeleteEntry, inbox.Partition(id), mailboxes.KeySync); n != 0 {
				t.Fatalf("the sync key was deleted %d times", n)
			}
			w.clock.Advance(91*24*time.Hour + providersync.DueLife)
			if readSync(w, a, id) == nil {
				t.Fatal("sync did not outlive the record's lifetimes")
			}
		})
	}
}
