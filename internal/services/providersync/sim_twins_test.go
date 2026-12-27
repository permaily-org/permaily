package providersync_test

import (
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	inboxpkg "github.com/permaily-org/permaily/internal/inbox"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/imap/imaptest"
	"github.com/permaily-org/permaily/internal/providers/providerstest"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/services/providersync"
	"github.com/permaily-org/permaily/internal/services/providersync/providersynctest"
	"github.com/permaily-org/permaily/internal/store"
)

// The twins of W4 and X6 (docs/testing.md, "Twins"): the oracle takes a
// deletion as justified only by an accepted fact the engine was told after
// its checking write. Gmail has TestEighthReviewOracleAcceptsFreshNonEvidence
// and IMAP TestNinthOracleIMAPAcceptsFreshNonEvidence; this is Graph's: a
// FactNone (a 403, another 404) about a message the provider no longer has
// justifies nothing.
func TestTwinW4X6OracleGraphRefusesFreshNonEvidence(t *testing.T) {
	w, a, _, id := connected(t, contracts.MailboxOutlook)
	occ := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	w.settle(a, id, 3)
	c := w.claim(a, id, occ)
	if c == nil || c.State != mailboxes.ClaimStored {
		t.Fatal("setup: not stored")
	}
	box := w.box(a, id)
	must(t, a.mb.Importer().Transit(bg, box, c, mailboxes.ClaimWrite{To: mailboxes.ClaimChecking}))
	sched := newSimSched()
	p := newSimProvider(contracts.MailboxOutlook, sched)
	key := simOccKey(occ)
	// The provider's message is gone; the answer below is FactNone.
	p.occ[key] = &simOcc{key: key, o: occ, n: 1, status: stGone, statusLog: []simStatusAt{{seq: 10, st: stGone}}}
	p.seqNow.Store(11)
	src := &simSource{p: p, ctx: bg, budget: eighthBudget{}, token: p.accessToken()}
	type answer struct {
		ev  []providers.Evidence
		err error
	}
	answered := make(chan answer, 1)
	go func() {
		ev, err := src.Evidence(withActor(bg, "oracle-test"), providers.Scope{Kind: contracts.MailboxOutlook, Folder: "inbox"}, []providers.Occurrence{occ})
		answered <- answer{ev, err}
	}()
	<-sched.wake
	sched.mu.Lock()
	waiter := sched.waiting[0]
	sched.mu.Unlock()
	sched.release(waiter, simFate{none: true})
	ans := <-answered
	must(t, ans.err)
	if len(ans.ev) != 1 || ans.ev[0].Fact != providers.FactNone {
		t.Fatalf("setup: answer=%v", ans.ev)
	}
	r := &simRun{script: &simScript{Kind: contracts.MailboxOutlook}, sched: sched, st: &simStore{Memory: w.st.Memory}, mailbox: id, prov: p}
	oracle := newSimOracle(r)
	oracle.mb = a.mb
	oracle.box = &box
	oracle.ctx = bg
	oracle.seq = 13
	v := &simClaimView{key: c.Key, occ: key, state: mailboxes.ClaimChecking, version: c.Version, lastSeq: 10, message: c.Message}
	oracle.claims[c.Key], oracle.byOcc[key] = v, v
	oracle.items[c.Message] = &simItemView{msg: c.Message, occ: key, visible: true}
	// An engine committing on that non-evidence: only the oracle is under
	// test.
	must(t, a.mb.Importer().Transit(bg, box, c, mailboxes.ClaimWrite{To: mailboxes.ClaimDeleting}))
	oracle.claimWritten(simOp{actor: "oracle-test", step: store.StepEntry, partition: inboxpkg.Partition(id), key: c.Key})
	if len(oracle.findings) == 0 {
		t.Fatalf("deleting justified=%v after a fresh Graph FactNone and no accepted evidence", v.justified)
	}
	if got := oracle.findings[0].Rule; got != "deleting-unasked" {
		t.Errorf("rule %q, want deleting-unasked", got)
	}
}

// The twin of X4 (docs/testing.md, "Twins"): Graph's long round held a
// folder's new mail back until X4 read a page of its live delta first each
// poll. IMAP's history enumeration takes turns with the folder's live read
// (imapVisit, the fifth review's history turns), so new mail is copied
// while a long enumeration is still under way.
func TestTwinX4IMAPLongEnumerationDoesNotHoldNewMailBack(t *testing.T) {
	w := realWorld(t, contracts.MailboxIMAP)
	w.withIMAPBound(providers.CallTimeout)
	const history = 300
	for i := range history {
		w.real.im.Add(t, providerstest.Message(10+i), w.clock.Now().AddDate(0, 0, -2))
	}
	a := w.enclave()
	w.fill()
	id := w.connect(a)
	w.real.im.SetScript(func(imaptest.Command) *imaptest.Reply {
		for range 3 {
			w.clock.Advance(time.Second)
		}
		return nil
	})
	w.poll(a, id)
	w.clock.Advance(providersync.PollEvery)
	arrived := w.real.im.Add(t, providerstest.Message(1), w.clock.Now())
	polls := 0
	for ; polls < 3 && !w.stored(a, id, arrived); polls++ {
		w.poll(a, id)
		w.clock.Advance(providersync.PollEvery)
	}
	held := len(w.messages(id))
	if !w.stored(a, id, arrived) {
		t.Fatalf("new mail waited behind the enumeration: not copied in %d polls (%d copies held; engine %v)", polls, held, a.Counts())
	}
	if held >= history+1 {
		t.Fatalf("setup: the enumeration had ended (%d copies), nothing was held back to test", held)
	}
	t.Logf("new mail copied in %d polls with %d of %d history copies made", polls, held-1, history)
}

// The twin of D35 (docs/testing.md, "Twins"): a stale import over a
// published copy ends deleting on evidence and its enclave stops before the
// copy's delete; the other enclave finishes it. Gmail and Graph have
// TestADeletionStoppedBeforeItsCopysDeleteIsFinished; this is IMAP's (an
// expunged UID absent from a completed search).
func TestTwinD35IMAPDeletionStoppedBeforeItsCopysDeleteIsFinished(t *testing.T) {
	for _, kind := range []contracts.MailboxKind{contracts.MailboxIMAP} {
		t.Run(string(kind), func(t *testing.T) {
			w := newWorld(t, kind)
			w.fake.SetCapabilities(providers.Capabilities{NotFoundIsEvidence: true, WellKnownIsEvidence: true})
			a, b := w.enclave(), w.enclave()
			w.fill()
			id := w.connect(a)
			w.settle(a, id, 2)
			o := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
			mark := w.st.Cut(providersynctest.Match{Step: store.StepEntry, KeyPrefix: inboxpkg.KeySeenProvider, Nth: 2})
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
			// A stops for good. The expunged UID is named by no later read
			// of its folder, so the walk of the claims finds it: within
			// TallyEvery and the walk's polls (D35), not Gmail's and
			// Graph's replay.
			w.clock.Advance(mailboxes.ClaimStale + time.Second)
			stopped := w.clock.Now()
			finished := func() bool {
				c := w.claim(b, id, o)
				return c != nil && c.State == mailboxes.ClaimGone && len(w.messages(id)) == 0
			}
			for !finished() && w.clock.Now().Sub(stopped) < providersync.TallyEvery+time.Hour {
				w.poll(b, id)
				w.clock.Advance(providersync.PollEvery)
			}
			if !finished() {
				t.Fatalf("a deletion stopped before its copy's delete stays past TallyEvery: %+v, %d copies", w.claim(b, id, o), len(w.messages(id)))
			}
			t.Logf("finished %v after the stop", w.clock.Now().Sub(stopped))
		})
	}
}

// D34's twins for Gmail and IMAP (the owner's ruling on the 6e findings):
// while another enclave's younger claim holds a unit, Gmail and IMAP hold
// the later mail of that stream until the claim is stale, ClaimStale (70 s,
// under a poll): not copied 20 s after it came, copied at the first poll
// after ClaimStale. Gmail's history is one ordered stream and the waiting
// unit ends the poll; IMAP keeps its live slice while its unit waits. D34's
// stronger rule, the next read bringing what came since, is Graph's alone
// (TestAWaitingUnitDoesNotHideNewMail).
func TestTwinD34GmailAndIMAPHoldLaterMailUntilClaimStale(t *testing.T) {
	for _, kind := range []contracts.MailboxKind{contracts.MailboxGmail, contracts.MailboxIMAP} {
		t.Run(string(kind), func(t *testing.T) {
			w := newWorld(t, kind)
			w.history = 0
			a, b := w.enclave(), w.enclave()
			w.fill()
			id := w.connect(a)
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
				t.Fatalf("setup: B's import was not cut before its body: %+v", c)
			}
			w.fake.Before = nil
			w.poll(a, id)
			y := w.fake.Add(t, providerstest.Message(2), w.clock.Now())
			w.clock.Advance(20 * time.Second)
			w.poll(a, id)
			if w.stored(a, id, y) {
				t.Fatal("the later mail was copied while the younger claim held its unit: the bound changed, restate it")
			}
			w.clock.Advance(mailboxes.ClaimStale)
			w.poll(a, id)
			if !w.stored(a, id, y) || !w.stored(a, id, x) {
				t.Fatalf("at the first poll after ClaimStale: later %v, held %v; %v", w.stored(a, id, y), w.stored(a, id, x), a.Counts())
			}
		})
	}
}
