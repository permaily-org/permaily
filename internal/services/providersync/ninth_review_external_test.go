package providersync_test

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/envelope"
	inboxpkg "github.com/permaily-org/permaily/internal/inbox"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/gmail/gmailtest"
	"github.com/permaily-org/permaily/internal/providers/graph/graphtest"
	"github.com/permaily-org/permaily/internal/providers/imap/imaptest"
	"github.com/permaily-org/permaily/internal/providers/providerstest"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/services/providersync"
	"github.com/permaily-org/permaily/internal/store"
)

var ninthJointLimits = []struct {
	kind  contracts.MailboxKind
	pace  time.Duration // a call (Gmail, Graph) or a command (IMAP)
	store time.Duration
	polls int
}{
	{contracts.MailboxGmail, 24 * time.Second, 2 * time.Second, 144},
	{contracts.MailboxGmail, 14 * time.Second, 3 * time.Second, 30},
	{contracts.MailboxGmail, time.Second, 4 * time.Second, 30},
	{contracts.MailboxOutlook, 24 * time.Second, 100 * time.Millisecond, 144},
	{contracts.MailboxOutlook, 14 * time.Second, 2 * time.Second, 30},
	{contracts.MailboxOutlook, time.Second, 3 * time.Second, 30},
	{contracts.MailboxIMAP, providersync.IMAPSlowestCommand, 2 * time.Second, 144},
	{contracts.MailboxIMAP, 3 * time.Second, 2 * time.Second, 30},
	{contracts.MailboxIMAP, time.Second, 3 * time.Second, 30},
}

func TestNinthJointSeveral(t *testing.T) {
	for _, r := range ninthJointLimits {
		for _, initial := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s-%s-%s-initial%t", r.kind, r.pace, r.store, initial), func(t *testing.T) { ninthJoint(t, r.kind, r.pace, r.store, r.polls, initial, true, 4) })
		}
	}
}
func ninthJoint(t *testing.T, kind contracts.MailboxKind, pace, storeDelay time.Duration, polls int, initial, within bool, messages int) {
	w := realWorld(t, kind)
	if initial {
		w.history = 30
	} else {
		w.history = 0
	}
	if kind == contracts.MailboxIMAP {
		w.withIMAPBound(providers.CallTimeout)
	}
	a := w.enclave()
	w.fill()
	var arrived providers.Occurrence
	var arrivals []providers.Occurrence
	if initial {
		for j := range messages {
			arrivals = append(arrivals, w.real.box.Add(t, providerstest.Message(19+j), w.clock.Now().Add(-24*time.Hour)))
		}
		arrived = arrivals[0]
	}
	id := w.connect(a)
	if !initial {
		w.settle(a, id, 4)
		for j := range messages {
			arrivals = append(arrivals, w.real.box.Add(t, providerstest.Message(19+j), w.clock.Now()))
		}
		arrived = arrivals[0]
	}
	slow := func(on bool) {
		switch kind {
		case contracts.MailboxGmail:
			w.real.gm.Configure(func(o *gmailtest.Options) {
				o.Hook = nil
				if on {
					o.Hook = func(*http.Request) *gmailtest.Answer { w.clock.Advance(pace); return nil }
				}
			})
		case contracts.MailboxOutlook:
			if on {
				w.real.gr.OnRequest(func(graphtest.Request) { w.clock.Advance(pace) })
			} else {
				w.real.gr.OnRequest(nil)
			}
		case contracts.MailboxIMAP:
			if on {
				w.real.im.SetScript(func(imaptest.Command) *imaptest.Reply { w.clock.Advance(pace); return nil })
			} else {
				w.real.im.SetScript(nil)
			}
		}
	}
	slow(true)
	previous := w.st.Interrupt
	delayed := func(ctx context.Context, step store.Step, p, k string) error {
		w.clock.Advance(storeDelay)
		return previous(ctx, step, p, k)
	}
	w.st.Interrupt = delayed
	copied := false
	for i := range polls {
		w.poll(a, id)
		sc, err := a.ScheduleOf(bg, id)
		must(t, err)
		if sc.NextDue.After(w.clock.Now()) {
			w.clock.Advance(sc.NextDue.Sub(w.clock.Now()))
		}
		// Inspect without changing the workload's clock.
		w.st.Interrupt = previous
		copied = true
		for _, o := range arrivals {
			if !w.stored(a, id, o) {
				copied = false
			}
		}
		if i%10 == 0 {
			t.Logf("poll=%d holds=%v outcome=%s", i, w.holds(id), sc.LastOutcome)
		}
		// The first polls may move the unit (durable progress); after
		// them, an import taken over at every poll is none.
		if !copied && !within && i >= 2 && sc.LastOutcome == providers.OutcomeOK {
			c := w.claim(a, id, arrived)
			if c != nil && c.State == mailboxes.ClaimImporting {
				t.Fatalf("a poll that left its import undone ended OK: counts=%v", a.Counts())
			}
		}
		w.st.Interrupt = delayed
		if copied {
			break
		}
	}
	w.st.Interrupt = previous
	if within && !copied {
		sc, err := a.ScheduleOf(bg, id)
		must(t, err)
		for _, o := range arrivals {
			t.Logf("claim: %+v", w.claim(a, id, o))
		}
		t.Logf("sync: %+v", readSync(w, a, id))
		t.Errorf("within the stated joint limit: incomplete copies after %d polls; holds=%v outcome=%s counts=%v", polls, w.holds(id), sc.LastOutcome, a.Counts())
	}
	if !copied {
		// The operation recovers when the sustained delay ends.
		slow(false)
		for range 8 {
			w.clock.Advance(providersync.PollEvery)
			w.poll(a, id)
		}
		for _, o := range arrivals {
			if !w.stored(a, id, o) {
				t.Errorf("still not terminal after the delays ended: %+v", w.claim(a, id, o))
			}
		}
	}
}

func TestNinthOracleIMAPAcceptsFreshNonEvidence(t *testing.T) {
	w, a, _, id := connected(t, contracts.MailboxIMAP)
	occ := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	w.settle(a, id, 3)
	c := w.claim(a, id, occ)
	if c == nil || c.State != mailboxes.ClaimStored {
		t.Fatal("setup: not stored")
	}
	box := w.box(a, id)
	must(t, a.mb.Importer().Transit(bg, box, c, mailboxes.ClaimWrite{To: mailboxes.ClaimChecking}))
	sched := newSimSched()
	p := newSimProvider(contracts.MailboxIMAP, sched)
	key := simOccKey(occ)
	// The provider's actual message is gone. The fresh response below says
	// FactNone, so the engine has received no accepted evidence of that.
	p.occ[key] = &simOcc{key: key, o: occ, n: 1, status: stGone, statusLog: []simStatusAt{{seq: 10, st: stGone}}}
	p.seqNow.Store(11)
	src := &simSource{p: p, ctx: bg, budget: eighthBudget{}, token: p.accessToken()}
	type answer struct {
		ev  []providers.Evidence
		err error
	}
	answered := make(chan answer, 1)
	go func() {
		ev, err := src.Evidence(withActor(bg, "oracle-test"), providers.Scope{Kind: contracts.MailboxIMAP, Folder: occ.Folder}, []providers.Occurrence{occ})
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
	r := &simRun{script: &simScript{Kind: contracts.MailboxIMAP}, sched: sched, st: &simStore{Memory: w.st.Memory}, mailbox: id, prov: p}
	oracle := newSimOracle(r)
	oracle.mb = a.mb
	oracle.box = &box
	oracle.ctx = bg
	oracle.seq = 13
	v := &simClaimView{key: c.Key, occ: key, state: mailboxes.ClaimChecking, version: c.Version, lastSeq: 10, message: c.Message}
	oracle.claims[c.Key], oracle.byOcc[key] = v, v
	oracle.items[c.Message] = &simItemView{msg: c.Message, occ: key, visible: true}
	// Model an incorrect engine committing on an old proof after that
	// non-evidence response. Only the oracle is under test here.
	must(t, a.mb.Importer().Transit(bg, box, c, mailboxes.ClaimWrite{To: mailboxes.ClaimDeleting}))
	oracle.claimWritten(simOp{actor: "oracle-test", step: store.StepEntry, partition: inboxpkg.Partition(id), key: c.Key})
	if len(oracle.findings) == 0 {
		t.Fatalf("deleting justified=%v after a fresh FactNone and no accepted evidence", v.justified)
	}
}

func TestNinthJointLonger(t *testing.T) {
	for _, initial := range []bool{false, true} {
		t.Run(fmt.Sprintf("outlook-%t", initial), func(t *testing.T) {
			ninthJoint(t, contracts.MailboxOutlook, 14*time.Second, 2*time.Second, 144, initial, true, 4)
		})
	}
	t.Run("gmail-initial", func(t *testing.T) {
		ninthJoint(t, contracts.MailboxGmail, time.Second, 4*time.Second, 144, true, true, 4)
	})
}

func TestNinthJointLargerPage(t *testing.T) {
	ninthJoint(t, contracts.MailboxOutlook, 24*time.Second, 100*time.Millisecond, 144, false, true, 100)
}

func TestNinthSimModelsPresent(t *testing.T) {
	counts := map[string]int{}
	for seed := uint64(1); seed <= 200; seed++ {
		for _, k := range simKinds {
			s := generate(seed, k, 30)
			if s.Slow.Command > 0 {
				counts["imap_commands"]++
			}
			if s.Slow.Over > 0 {
				counts["imap_over"]++
			}
			for _, v := range s.Steps {
				if v.Added {
					counts[v.Op]++
				}
			}
		}
	}
	for _, name := range []string{"imap_commands", "imap_over", "folders", "reconnect", "fmove", "frole"} {
		if counts[name] == 0 {
			t.Errorf("model missing: %s", name)
		}
	}
	t.Logf("models: %v", counts)
}

func TestNinthLongRoundDelaysLiveReads(t *testing.T) {
	w := realWorld(t, contracts.MailboxOutlook)
	w.history = 0
	g := w.real.gr
	for i := range 4000 {
		g.Deliver("inbox", w.clock.Now().Add(-30*24*time.Hour), providerstest.Message(1000+i))
	}
	a := w.enclave()
	w.fill()
	id := w.connect(a)
	w.settle(a, id, 12)
	inbox := g.WellKnownID("inbox")
	// This is the checkpoint graphFolders writes when this included folder
	// owes an add-only round: retain Delta and enumerate through Backfill.
	var liveLink string
	for key, f := range readFolds(w, a, id) {
		if f.FolderID == inbox {
			liveLink = f.Delta
			f.Round = true
			f.Backfill = ""
			box := w.box(a, id)
			ent, err := w.st.Memory.GetEntry(bg, inboxpkg.Partition(id), key)
			must(t, err)
			plain, err := providersync.MarshalFold(f)
			must(t, err)
			ent.Value, err = envelope.SealText(box.Box.Key, plain, envelope.AAD(providersync.PurposeFold, id, key))
			must(t, err)
			must(t, w.st.Memory.PutEntry(bg, ent))
		}
	}
	if liveLink == "" {
		t.Fatal("setup: no live link")
	}
	var arrived string
	liveReads, roundPages := 0, 0
	g.OnRequest(func(r graphtest.Request) {
		w.clock.Advance(14 * time.Second)
		if r.Op == graphtest.OpDelta && r.Folder == inbox {
			if strings.Contains(r.RawQuery, "$deltatoken") || strings.Contains(r.RawQuery, "%24deltatoken") {
				liveReads++
			} else {
				roundPages++
				if roundPages == 2 {
					arrived = g.Deliver("inbox", w.clock.Now(), providerstest.Message(1))
				}
			}
		}
	})
	began := w.clock.Now()
	for range 3 {
		w.poll(a, id)
		sc, err := a.ScheduleOf(bg, id)
		must(t, err)
		if sc.NextDue.After(w.clock.Now()) {
			w.clock.Advance(sc.NextDue.Sub(w.clock.Now()))
		}
	}
	if arrived == "" {
		t.Fatal("setup: no arrival after the snapshot began")
	}
	roundPending := false
	for _, f := range readFolds(w, a, id) {
		if f.FolderID == inbox {
			roundPending = f.Round
		}
	}
	t.Logf("after %s: round pages %d, live reads %d, round pending %v, held=%v", w.clock.Now().Sub(began), roundPages, liveReads, roundPending, w.holds(id))
	if roundPending && liveReads == 0 && !slices.Contains(w.holds(id), 1) {
		t.Fatal("live mail waited behind the recovery snapshot for three polls")
	}
}
