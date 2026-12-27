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

// jointRows are the joint limit of storage and provider (the ninth review,
// X1, as ruled): storage at 100 ms a call with the provider at its own limit
// (Gmail 24 s a call, Graph 20 s, IMAP 6 s a command), and storage at 500 ms
// with the provider within 5 s a call (2 s a command). Each holds for 1, 4
// and 100 messages in one unit, new mail and a first import, within a stated
// number of polls: what the work gives, polls ≈ n·c / (C − o), c the calls
// an import makes, C the calls a poll's PollBudget holds at the pace, o what
// a poll spends besides (Graph: a delta read for each of its folders, eight
// here, and discovery's share; Gmail and IMAP: a read or two), less the
// store's share; the bound is 1.5 times the count measured plus two polls.
// Graph between 20 and 25 s a call: an Outlook import needs its two calls in
// one step, so new mail may wait (TestTheGraphBandWaitsAndRecovers).
var jointRows = []struct {
	kind  contracts.MailboxKind
	pace  time.Duration // a call (Gmail, Graph) or a command (IMAP)
	store time.Duration
	// polls bounds new mail and a first import, for 1, 4 and 100
	// messages: {new, first} each.
	polls [3][2]int
}{
	{contracts.MailboxGmail, 24 * time.Second, 100 * time.Millisecond, [3][2]int{{2, 2}, {2, 2}, {19, 20}}},
	{contracts.MailboxGmail, 5 * time.Second, 500 * time.Millisecond, [3][2]int{{2, 2}, {2, 2}, {11, 10}}},
	{contracts.MailboxOutlook, 20 * time.Second, 100 * time.Millisecond, [3][2]int{{4, 6}, {6, 11}, {106, 167}}},
	{contracts.MailboxOutlook, 5 * time.Second, 500 * time.Millisecond, [3][2]int{{2, 2}, {2, 2}, {22, 19}}},
	{contracts.MailboxIMAP, providersync.IMAPSlowestCommand, 100 * time.Millisecond, [3][2]int{{2, 2}, {2, 2}, {11, 11}}},
	{contracts.MailboxIMAP, 2 * time.Second, 500 * time.Millisecond, [3][2]int{{2, 2}, {2, 2}, {8, 8}}},
}

// TestTheJointLimit plays each row's six cases within their stated polls.
func TestTheJointLimit(t *testing.T) {
	if testing.Short() || raceOn {
		t.Skip("hours of played time; run without -short and -race")
	}
	for _, r := range jointRows {
		for i, n := range []int{1, 4, 100} {
			for k, initial := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s-%s-%s-%d-initial%t", r.kind, r.pace, r.store, n, initial), func(t *testing.T) {
					t.Parallel()
					ninthJoint(t, r.kind, r.pace, r.store, r.polls[i][k], initial, true, n)
				})
			}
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
