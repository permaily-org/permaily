package providersync_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/imap/imaptest"
	"github.com/permaily-org/permaily/internal/providers/providerstest"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/services/providersync"
	"github.com/permaily-org/permaily/internal/store"
)

func TestTwelfthOracleUndatedRescueAfterConnectionIsRequired(t *testing.T) {
	p := newSimProvider(contracts.MailboxGmail, newSimSched())
	p.mu.Lock()
	baseline := p.seq
	p.mu.Unlock()
	id := p.gmailAdd(simNewMsg{n: 1, date: time.Time{}}, []string{"TRASH"}, false)
	box := &mailboxes.ProviderBox{ConnectedAt: time.Now().Add(-time.Hour), HistoryDays: 30, RetentionDays: 90}
	p.mu.Lock()
	p.occ[simOccKey(providers.Occurrence{Kind: contracts.MailboxGmail, ID: id})].arrived = time.Now().Add(-30 * time.Minute)
	p.mu.Unlock()
	p.gmailRelabel(id, []string{"INBOX"}, false)
	p.refresh(1)
	p.mu.Lock()
	_, err := p.gmailHistory(providers.LiveRequest{From: providers.Position{HistoryID: baseline}, Limit: 10})
	p.mu.Unlock()
	must(t, err)
	r := &simRun{script: &simScript{Kind: contracts.MailboxGmail, RetentionDays: 90}, prov: p}
	o := newSimOracle(r)
	o.box = box
	oc := p.occOf(simOccKey(providers.Occurrence{Kind: contracts.MailboxGmail, ID: id}))
	if !oc.labelServed || oc.servedLive || oc.lost {
		t.Fatalf("setup: %+v", oc)
	}
	got, why := o.admissionByDate(oc, mailboxes.ProviderClaim{}, contracts.MailboxSync{})
	if got != expMust {
		t.Fatalf("included undated label served after connection, no reset: expectation %v (%s), want required copy", got, why)
	}
}

// Unlike the original R11 test's cut predicate, this forces an actual
// lost mark on the fixed code, then resumes through the second enclave.
func TestTwelfthIMAPLostMarkWithPrefixStoppedStillRecovers(t *testing.T) {
	w := realWorld(t, contracts.MailboxIMAP)
	w.withIMAPBound(providers.CallTimeout)
	w.history = 0
	makeEnclave := func() *enclave {
		return w.enclaveWith(func(c *providersync.Config) { c.Adapters[w.kind] = hookedAdapter{Adapter: w.real.adapter, h: &w.hooks} })
	}
	a, b := makeEnclave(), makeEnclave()
	w.fill()
	id := w.connect(a)
	w.settle(a, id, 4)
	var occs []providers.Occurrence
	for i := 1; i <= 20; i++ {
		occs = append(occs, w.real.im.Add(t, providerstest.Message(i), w.clock.Now()))
	}
	refused := false
	w.hooks.set(func(h *hooks) {
		h.raw = func(src providers.Source, ctx context.Context, occ providers.Occurrence, buf []byte) (providers.Fetched, error) {
			got, err := src.Raw(ctx, occ, buf)
			if occ == occs[0] && !refused {
				refused = true
				got.Class = providers.ClassExcluded
			}
			return got, err
		}
	})
	ctx, cancel := context.WithCancel(bg)
	defer cancel()
	previous := w.st.Interrupt
	w.real.im.SetScript(func(imaptest.Command) *imaptest.Reply { w.clock.Advance(2 * time.Second); return nil })
	lost := false
	var interrupt func(context.Context, store.Step, string, string) error
	interrupt = func(ctx context.Context, s store.Step, p, k string) error {
		w.clock.Advance(500 * time.Millisecond)
		if s == store.StepEntry && strings.HasPrefix(k, mailboxes.KeyFold) {
			w.st.Interrupt = previous
			fs := readFolds(w, a, id)
			c := w.claim(a, id, occs[0])
			w.st.Interrupt = interrupt
			for _, f := range fs {
				if c != nil && c.State == mailboxes.ClaimExcluded && f.Unit != nil && f.PassedOver.IsZero() {
					lost = true
					cancel()
					return fmt.Errorf("lost end write before mark became durable")
				}
			}
		}
		return previous(ctx, s, p, k)
	}
	w.st.Interrupt = interrupt
	a.PollNow(ctx, id)
	w.st.Interrupt = previous
	w.real.im.SetScript(nil)
	w.hooks.set(func(h *hooks) { h.raw = nil })
	if !refused || !lost {
		t.Fatalf("cut not reached: refused=%v lost=%v", refused, lost)
	}
	for range 12 {
		w.clock.Advance(providersync.PollEvery)
		w.poll(b, id)
	}
	for i, occ := range occs {
		if !w.stored(b, id, occ) {
			t.Errorf("message %d not recovered: %+v", i, w.claim(b, id, occ))
		}
	}
}

func TestTwelfthBulkMoveOutageAndRestart(t *testing.T) {
	t.Parallel()
	for _, kind := range []contracts.MailboxKind{contracts.MailboxGmail, contracts.MailboxOutlook, contracts.MailboxIMAP} {
		t.Run(string(kind), func(t *testing.T) {
			w := newWorld(t, kind)
			w.history = 0
			a, b := w.enclave(), w.enclave()
			w.fill()
			id := w.connect(a)
			w.settle(a, id, 3)
			var occs []providers.Occurrence
			for i := range 500 {
				occs = append(occs, w.fake.Add(t, providerstest.Message(i+1), w.clock.Now()))
			}
			settle := func() {
				for i := range 24 {
					w.clock.Advance(providersync.PollEvery)
					w.poll([]*enclave{a, b}[i%2], id)
					n := 0
					for _, occ := range occs {
						if w.stored(b, id, occ) {
							n++
						}
					}
					if n == len(occs) {
						return
					}
				}
				t.Fatal("bulk not copied within twenty-four alternating polls")
			}
			settle()
			for i, occ := range occs {
				switch kind {
				case contracts.MailboxGmail:
					w.fake.Relabel(occ, "STARRED")
				case contracts.MailboxOutlook:
					occs[i] = w.fake.Move(occ, providerstest.GraphArchive)
				case contracts.MailboxIMAP:
					occs[i] = w.fake.Move(occ, "Archive")
				}
			}
			w.clock.Advance(time.Hour)
			settle()
			// Give deletions from the old IMAP folder their own presence pass.
			w.settle(b, id, 3)
			if kind == contracts.MailboxIMAP {
				// A move creates a new UID. All 500 new copies can arrive,
				// but only 300 old copies may go in the first hour.
				if n := len(w.messages(id)); n != 700 {
					t.Fatalf("after the first pass, %d copies, want 500 new and 200 waiting", n)
				}
				w.wantDeferred(a, id, true)
				w.clock.Advance(time.Hour + 5*time.Minute)
				w.poll(a, id, providers.OutcomeOK)
				w.wantDeferred(b, id, false)
			}
			if n := len(w.messages(id)); n != 500 {
				t.Fatalf("after bulk move, %d readable copies, want 500", n)
			}
			late := w.fake.Add(t, providerstest.Message(501), w.clock.Now())
			w.fake.Before = func(providerstest.Call) error { return providers.ErrUnavailable }
			for range 3 {
				w.clock.Advance(20 * time.Minute)
				w.poll(a, id)
			}
			if n := len(w.messages(id)); n != 500 {
				t.Fatalf("network outage changed copies to %d", n)
			}
			w.fake.Before = nil
			// A starts afresh, discarding all its kept pages and ancestry.
			a = w.enclave()
			w.fill()
			occs = append(occs, late)
			settle()
			if n := len(w.messages(id)); n != 501 {
				t.Fatalf("after recovery, %d readable copies, want 501", n)
			}
		})
	}
}
