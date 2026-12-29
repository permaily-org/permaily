package providersync_test

import (
	"fmt"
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

// A new UID in an already baselined folder can be an old message moving
// out of Junk. Exercise both FETCH commands of the real adapter.
func TestIMAPMovesUseTheProviderDate(t *testing.T) {
	w := realWorld(t, contracts.MailboxIMAP)
	w.history = 30
	a := w.enclave()
	w.fill()
	id := w.connect(a)
	connected := w.box(a, id).ConnectedAt
	im := w.real.im
	w.settle(a, id, 3)
	since := connected.AddDate(0, 0, -30).Add(-providersync.ConnectMargin)
	for i, tc := range []struct {
		when time.Time
		want string
	}{
		{since.Add(-time.Second), ""},
		{since, mailboxes.OriginHistory},
		{connected.Add(-time.Second), mailboxes.OriginHistory},
		{connected, mailboxes.OriginLive},
		{w.clock.Now(), mailboxes.OriginLive},
	} {
		o := im.AddTo("Junk", providerstest.Message(i+1), tc.when)
		moved := im.Move(o, "INBOX")
		w.settle(a, id, 2)
		c := w.claim(a, id, moved)
		if tc.want == "" {
			if c != nil {
				t.Error("a UID outside the history window was claimed")
			}
			continue
		}
		if c == nil || c.State != mailboxes.ClaimStored || c.Origin != tc.want || !c.Date.Equal(tc.when) {
			t.Errorf("move %d: want a stored %s copy dated %s, got %+v", i, tc.want, tc.when, c)
			continue
		}
		history, err := inbox.NewReaderAt(w.st, w.clock.Now).History(bg, w.box(a, id).Box, c.Message)
		must(t, err)
		if history != (tc.want == mailboxes.OriginHistory) {
			t.Errorf("move %d: webhook reader saw history=%v", i, history)
		}
	}
}

func TestIMAPMoveCannotReviveAnExpiredCopy(t *testing.T) {
	w, a, b, id := imapWorld(t)
	o := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	w.settle(a, id, 2)
	if !w.stored(a, id, o) {
		t.Fatal("setup: no live copy")
	}
	w.clock.Advance(time.Duration(contracts.MailboxRetentionDefault+2) * 24 * time.Hour)
	moved := w.fake.Move(o, "Archive")
	w.settle(b, id, 3)
	if w.claim(b, id, moved) != nil || len(w.messages(id)) != 0 {
		t.Fatal("moving the message brought back an expired copy")
	}
}

func TestIMAPMoveWithoutASecondDateStaysHistory(t *testing.T) {
	w := newWorld(t, contracts.MailboxIMAP)
	a := w.enclave()
	w.fill()
	id := w.connect(a)
	w.settle(a, id, 2)
	date := w.clock.Now().AddDate(0, 0, -5)
	o := w.fake.Add(t, providerstest.Message(1), date)
	w.hooks.set(func(h *hooks) {
		h.raw = func(s providers.Source, ctx ctxT, occ providers.Occurrence, b []byte) (providers.Fetched, error) {
			m, err := s.Raw(ctx, occ, b)
			m.Date = time.Time{}
			return m, err
		}
	})
	w.settle(a, id, 2)
	if c := w.claim(a, id, o); c == nil || c.State != mailboxes.ClaimStored || c.Origin != mailboxes.OriginHistory || !c.Date.Equal(date) {
		t.Fatalf("the date from the UID listing was lost: %+v", c)
	}
}

// A false absence for an entire page is indistinguishable from a real
// deletion. The next enclave must share the allowance and ask again.
func TestIMAPMassAbsenceIsBoundedAcrossEnclaves(t *testing.T) {
	w, a, b, id := imapWorld(t)
	const limit = 300
	for i := range limit + 3 {
		w.fake.Add(t, []byte(fmt.Sprintf("Subject: copy %d\r\n\r\nbody\r\n", i)), w.clock.Now())
	}
	w.settle(a, id, 4)
	if n := len(w.messages(id)); n != limit+3 {
		t.Fatalf("setup: %d copies", n)
	}
	w.hooks.set(func(h *hooks) {
		h.evidence = func(_ providers.Source, _ ctxT, _ providers.Scope, os []providers.Occurrence) ([]providers.Evidence, error) {
			out := make([]providers.Evidence, len(os))
			for i, o := range os {
				out[i] = providers.Evidence{Occurrence: o, Fact: providers.FactNotFound, Proof: providers.ProofAbsent}
			}
			return out, nil
		}
	})
	w.clock.Advance(providersync.PresenceEvery)
	w.poll(a, id, providers.OutcomeOK)
	w.wantDeferred(b, id, true)
	if n := len(w.messages(id)); n != 3 {
		t.Fatalf("after one false absence, %d copies left, want 3", n)
	}
	w.clock.Advance(providersync.PollEvery)
	w.poll(b, id, providers.OutcomeOK)
	w.wantDeferred(a, id, true)
	if a.Counts()["deletions_deferred"] == 0 || b.Counts()["deletions_deferred"] == 0 {
		t.Fatal("both pollers should report the hold, including the retry")
	}
	if n := len(w.messages(id)); n != 3 {
		t.Fatalf("another enclave spent a second allowance: %d copies left", n)
	}
	w.hooks.set(func(h *hooks) { h.evidence = nil })
	w.clock.Advance(time.Hour + 5*time.Minute)
	w.poll(b, id, providers.OutcomeOK)
	w.wantDeferred(a, id, false)
	if n := len(w.messages(id)); n != 3 {
		t.Fatalf("used stale evidence on retry: %d copies left", n)
	}
}

func (w *world) wantDeferred(a *enclave, id string, want bool) {
	w.t.Helper()
	_, v, err := a.SyncView(bg, w.box(a, id).Box, w.kind)
	if err != nil || v.DeletionsDeferred != want || !v.BackoffUntil.IsZero() {
		w.t.Fatalf("deletions deferred=%v (want %v), backoff=%v, error=%v", v.DeletionsDeferred, want, v.BackoffUntil, err)
	}
}

// The reservation succeeded but its answer did not arrive. The checking
// version has no authority to delete. Another enclave must ask again.
func TestLostDeletionReservationAnswer(t *testing.T) {
	w, a, b, id := gmailWorld(t)
	o := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	w.settle(a, id, 2)
	original := w.claim(a, id, o).Message
	p := inbox.Partition(id)
	window := func() uint64 {
		e, err := w.st.GetEntry(bg, p, mailboxes.KeyDeletions)
		must(t, err)
		return e.Version
	}
	before := window()
	w.fake.Relabel(o, "TRASH")
	cut := w.st.Cut(providersynctest.Match{Step: store.StepEntry, Partition: p, KeyPrefix: mailboxes.KeyDeletions})
	done := pollIn(a, id)
	cut.Wait(t)
	cut.Ambiguous(providersynctest.ErrCut)
	<-done
	if c := w.claim(b, id, o); c.State != mailboxes.ClaimChecking || window() != before+1 || len(w.messages(id)) != 1 {
		t.Fatal("an uncertain reservation must cost one slot and leave the copy alone")
	}
	w.fake.Relabel(o, "INBOX")
	w.clock.Advance(mailboxes.ClaimStale + time.Second)
	w.settle(b, id, 3)
	if c := w.claim(b, id, o); c.State != mailboxes.ClaimStored || c.Message != original || window() != before+1 {
		t.Fatal("a reservation without a deletion was reused or refunded")
	}
}

// No live unit or reconciliation names this check. Its only way back to
// a worker after a restart is the walk of unfinished claims.
func TestOrphanedCheckSurvivesADeferredDeletion(t *testing.T) {
	w, a, _, id := gmailWorld(t)
	o := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	w.settle(a, id, 2)
	c := w.claim(a, id, o)
	must(t, a.mb.Importer().Transit(bg, w.box(a, id), c, mailboxes.ClaimWrite{To: mailboxes.ClaimChecking}))
	must(t, w.st.DeleteEntry(bg, inbox.Partition(id), mailboxes.KeyDeletions))
	w.hooks.set(func(h *hooks) {
		h.evidence = func(_ providers.Source, _ ctxT, _ providers.Scope, os []providers.Occurrence) ([]providers.Evidence, error) {
			return []providers.Evidence{{Occurrence: os[0], Fact: providers.FactNotFound, Proof: providers.ProofNotFound}}, nil
		}
	})
	w.clock.Advance(providersync.TallyEvery + time.Minute)
	w.poll(a, id, providers.OutcomeOK)
	if a.Counts()["deletions_deferred"] == 0 || len(w.messages(id)) != 1 {
		t.Fatal("the abandoned check did not reach the limit")
	}
	b := w.enclave()
	w.clock.Advance(providersync.TallyEvery + time.Minute)
	w.settle(b, id, 3)
	if len(w.messages(id)) != 0 {
		t.Fatal("a restart forgot the deferred deletion of an orphaned copy")
	}
}

func TestIMAPMissingFolderLeavesRetainedCopiesAlone(t *testing.T) {
	w, a, b, id := imapWorld(t)
	w.fake.AddFolder("Projects", "")
	w.settle(a, id, 2)
	o := w.fake.AddTo("Projects", providerstest.Message(1), w.clock.Now())
	w.settle(a, id, 2)
	// A reset kept a copy that its enumeration would refuse (G2).
	c := w.claim(a, id, o)
	must(t, a.mb.Importer().Retain(bg, w.box(a, id), c))
	w.fake.DeleteFolder("Projects")
	w.poll(a, id)
	w.clock.Advance(providersync.MissingFor + time.Second)
	w.settle(b, id, 3)
	if !w.stored(b, id, o) || len(w.messages(id)) != 1 {
		t.Fatal("a later folder disappearance removed a retained copy")
	}
	for _, f := range readFolds(w, b, id) {
		if f.Name == "Projects" {
			t.Fatal("a retained copy kept its vanished folder in the rotation")
		}
	}
}

func TestIMAPMissingFolderRechecksTheDeferredPage(t *testing.T) {
	w, a, b, id := imapWorld(t)
	w.fake.AddFolder("Projects", "")
	w.settle(a, id, 2)
	for i := range providersync.ClaimPage + 1 {
		w.fake.AddTo("Projects", providerstest.Message(i+1), w.clock.Now())
	}
	w.settle(a, id, 3)
	if n := len(w.messages(id)); n != providersync.ClaimPage+1 {
		t.Fatalf("setup: %d copies", n)
	}
	w.fake.DeleteFolder("Projects")
	w.poll(a, id)
	w.clock.Advance(providersync.MissingFor + time.Second)
	must(t, w.st.DeleteEntry(bg, inbox.Partition(id), mailboxes.KeyDeletions))
	w.poll(a, id, providers.OutcomeOK)
	w.wantDeferred(b, id, true)
	for _, f := range readFolds(w, b, id) {
		if f.Name == "Projects" && (f.MissingAfter != "" || f.MissingHeld) {
			t.Fatal("the missing-folder walk advanced past its first undecided claim")
		}
	}
	w.clock.Advance(time.Hour + 5*time.Minute)
	w.settle(b, id, 3)
	w.wantDeferred(a, id, false)
	if got := len(w.messages(id)); got != 0 {
		t.Fatalf("a folder proved gone still has %d copies", got)
	}
}

// The hourly watcher of a Graph copy in a folder that has no live
// stream must retain its place and both proofs when removal is held.
func TestDeferredGraphAwayCheck(t *testing.T) {
	w, a, b, id := graphWorld(t)
	f := w.fake.AddFolder(providerstest.GraphJunk, "")
	o := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	w.settle(a, id, 2)
	w.fake.Move(o, f)
	w.settle(a, id, 3)
	before := w.claim(a, id, o)
	if before.CheckedIn == "" || len(w.away(id)) != 1 {
		t.Fatal("setup: no proof or away entry")
	}
	must(t, w.st.DeleteEntry(bg, inbox.Partition(id), mailboxes.KeyDeletions))
	w.fake.Delete(t, o)
	w.clock.Advance(providersync.AwayEvery)
	calls := w.askedAbout(o)
	w.poll(a, id, providers.OutcomeOK)
	w.wantDeferred(b, id, true)
	if n := w.askedAbout(o) - calls; n > 2 {
		t.Errorf("the same poll checked a deferred copy %d times, want at most the look and the check", n)
	}
	c := w.claim(b, id, o)
	if c.State != mailboxes.ClaimStored || c.CheckedIn != before.CheckedIn || c.ReconciledIn != before.ReconciledIn || len(w.away(id)) != 1 {
		t.Fatal("the deferred pass lost a proof, the copy or its watcher")
	}
	live := w.fake.Add(t, providerstest.Message(2), w.clock.Now())
	w.settle(b, id, 2)
	if !w.stored(a, id, live) || !w.stored(a, id, o) {
		t.Fatal("waiting for a deletion prevented an independent arrival")
	}
	w.clock.Advance(time.Hour + 5*time.Minute)
	w.settle(b, id, 3)
	w.wantDeferred(a, id, false)
	if len(w.away(id)) != 0 || len(w.messages(id)) != 1 || !w.stored(a, id, live) {
		t.Fatal("the next pass did not remove the copy and watcher")
	}
}

// Losing the allowance makes a mailbox wait a full window. The live
// unit, reconciliation or presence pass must retry the same message on
// fresh evidence. A real removal eventually wins and a restoration stays.
func TestDeferredDeletionsAreCheckedAgain(t *testing.T) {
	for _, kind := range []contracts.MailboxKind{contracts.MailboxGmail, contracts.MailboxOutlook, contracts.MailboxIMAP} {
		for _, reset := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/reset=%v", kind, reset), func(t *testing.T) {
				w := newWorld(t, kind)
				a, b := w.enclave(), w.enclave()
				w.fill()
				id := w.connect(a)
				w.settle(a, id, 3)
				o := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
				w.settle(a, id, 3)
				if !w.stored(a, id, o) {
					t.Fatal("setup: no live copy")
				}
				must(t, w.st.DeleteEntry(bg, inbox.Partition(id), mailboxes.KeyDeletions))
				if kind == contracts.MailboxGmail && !reset {
					w.fake.Relabel(o, "TRASH")
				} else {
					w.fake.Delete(t, o)
				}
				if reset {
					w.fake.LosePosition(t)
				}
				if kind == contracts.MailboxIMAP {
					w.clock.Advance(providersync.PresenceEvery)
				}
				// A reset may need a check before and after enumerating the
				// new epoch. Once the removal waits, no step of that same
				// poll may ask the provider about this occurrence again.
				for range 3 {
					before := a.Counts()["deletions_deferred"]
					w.hooks.set(func(h *hooks) {
						h.evidence = func(src providers.Source, ctx ctxT, scope providers.Scope, os []providers.Occurrence) ([]providers.Evidence, error) {
							for _, checked := range os {
								if checked == o && a.Counts()["deletions_deferred"] > before {
									t.Error("asked again in the same poll after deferring removal")
								}
							}
							return src.Evidence(ctx, scope, os)
						}
					})
					w.settle(a, id, 1)
				}
				w.hooks.set(func(h *hooks) { h.evidence = nil })
				w.wantDeferred(b, id, true)
				c := w.claim(b, id, o)
				if c == nil || c.State != mailboxes.ClaimStored || len(w.messages(id)) != 1 {
					t.Fatalf("a deferred deletion did not leave its copy stored: %+v", c)
				}
				if reset && readSync(w, b, id).Reconcile == nil {
					t.Fatal("reconciliation passed the deferred claim")
				}
				restore := kind == contracts.MailboxGmail && !reset
				if restore {
					w.fake.Relabel(o, "INBOX")
				}
				w.clock.Advance(time.Hour + 5*time.Minute)
				w.settle(b, id, 4)
				w.wantDeferred(a, id, false)
				if restore {
					if got := w.claim(a, id, o); got == nil || got.State != mailboxes.ClaimStored || got.Message != c.Message {
						t.Fatal("a stale observation removed the original copy after restoration")
					}
				} else if len(w.messages(id)) != 0 {
					t.Fatal("the provider still reports it gone, but the copy was left behind")
				}
				if reset && readSync(w, a, id).Reconcile != nil {
					t.Fatal("the reconciliation did not finish after refill")
				}
			})
		}
	}
}
