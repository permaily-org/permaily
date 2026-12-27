package providersync_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/inbox"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/providerstest"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/services/providersync"
	"github.com/permaily-org/permaily/internal/store"
)

type seventhSlowFoldList struct {
	store.Entries
	clock *playClock
	on    bool
	calls int
}

type seventhSlowSync struct {
	store.Entries
	clock *playClock
	on    bool
}

func (s *seventhSlowSync) GetEntry(ctx context.Context, p, k string) (*store.Entry, error) {
	if s.on && k == mailboxes.KeySync {
		s.clock.Advance(40 * time.Second)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	return s.Entries.GetEntry(ctx, p, k)
}

// A store past the stated limit (5 s a call, sustained; here 40 s a sync
// read): nothing is lost, every poll that read no mail is told as a
// failure, never OK, and all of it recovers once the store does (the
// seventh review, V2 and its storage ruling; the review's test asked for
// the copy under the slow store, which the ruling places past the limit).
func TestSeventhReviewNoProgressStillOK(t *testing.T) {
	w, _, id, _, arrived, counts := slowIMAPWorld(t, providersync.IMAPSlowestCommand)
	slow := &seventhSlowSync{Entries: w.st, clock: w.clock, on: true}
	a := w.enclaveWith(func(c *providersync.Config) { c.Entries = slow })
	w.fill()
	next := func() {
		sc, err := a.ScheduleOf(bg, id)
		must(t, err)
		if sc.NextDue.After(w.clock.Now()) {
			w.clock.Advance(sc.NextDue.Sub(w.clock.Now()))
		}
	}
	for range 8 {
		w.poll(a, id)
		next()
		if w.stored(a, id, arrived) {
			continue
		}
		sc, err := a.ScheduleOf(bg, id)
		must(t, err)
		if sc.LastOutcome == providers.OutcomeOK {
			t.Fatalf("no progress but outcome=%s failures=%d commands=%v counts=%v", sc.LastOutcome, sc.Failures, counts, a.Counts())
		}
	}
	slow.on = false
	for range 8 {
		w.poll(a, id)
		next()
	}
	if !w.stored(a, id, arrived) {
		t.Fatalf("not copied once the store recovered: counts=%v", a.Counts())
	}
}

func (s *seventhSlowFoldList) ListEntries(ctx context.Context, p, prefix, after string, n int) ([]store.Entry, error) {
	if s.on && prefix == mailboxes.KeyFold {
		s.calls++
		s.clock.Advance(31 * time.Second)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	return s.Entries.ListEntries(ctx, p, prefix, after, n)
}

func TestSeventhReviewFoldListingMustResume(t *testing.T) {
	w := newWorld(t, contracts.MailboxOutlook)
	w.history = 0
	for range 120 {
		w.fake.AddFolder(providerstest.GraphInbox, "")
	}
	slow := &seventhSlowFoldList{Entries: w.st, clock: w.clock}
	a := w.enclaveWith(func(c *providersync.Config) { c.Entries = slow })
	w.fill()
	id := w.connect(a)
	w.settle(a, id, 12)
	if n := len(readFolds(w, a, id)); n <= 100 {
		t.Fatalf("setup: only %d folders", n)
	}
	o := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	slow.on = true
	for range 8 {
		w.poll(a, id)
		sc, err := a.ScheduleOf(bg, id)
		must(t, err)
		if sc.NextDue.After(w.clock.Now()) {
			w.clock.Advance(sc.NextDue.Sub(w.clock.Now()))
		}
	}
	if !w.stored(a, id, o) {
		t.Fatalf("new mail never copied: list calls=%d claim=%+v counts=%v", slow.calls, w.claim(a, id, o), a.Counts())
	}
}

func TestSeventhReviewSameInstantReconnectToken(t *testing.T) {
	w, a, _, id := connected(t, contracts.MailboxGmail)
	w.settle(a, id, 2)
	reconnect := func(token string) {
		_, err := a.mb.ReconnectProvider(bg, caller(), id, mailboxes.Reconnection{Subject: w.subject(), RefreshToken: providers.NewSecret(token), Scopes: w.grant().Scopes, Standing: func(context.Context) error { return nil }})
		must(t, err)
	}
	reconnect("1//first-new")
	w.poll(a, id)
	first := w.grantOf(a, id)
	n := w.tokens.count()
	reconnect("1//second-new")
	second := w.grantOf(a, id)
	if !first.GrantedAt.Equal(second.GrantedAt) {
		t.Fatalf("setup: time advanced %v -> %v", first.GrantedAt, second.GrantedAt)
	}
	w.poll(a, id)
	if w.tokens.count() == n {
		t.Fatalf("second reconnect reused first authorisation's access token; GrantedAt=%s versions=%d,%d", first.GrantedAt, first.Version, second.Version)
	}
}

func TestSeventhReviewSameInstantReconnectBroken(t *testing.T) {
	w, a, _, id := connected(t, contracts.MailboxGmail)
	w.settle(a, id, 2)
	w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	w.hooks.set(func(h *hooks) {
		h.raw = func(providers.Source, context.Context, providers.Occurrence, []byte) (providers.Fetched, error) {
			return providers.Fetched{}, providers.ErrUnauthorized
		}
	})
	for range 2 {
		w.poll(a, id)
		w.clock.Advance(providersync.PollEvery)
	}
	reconnect := func(token string) {
		_, err := a.mb.ReconnectProvider(bg, caller(), id, mailboxes.Reconnection{Subject: w.subject(), RefreshToken: providers.NewSecret(token), Scopes: w.grant().Scopes, Standing: func(context.Context) error { return nil }})
		must(t, err)
	}
	reconnect("1//first-new")
	first := w.grantOf(a, id)
	sc, err := a.ScheduleOf(bg, id)
	must(t, err)
	// An unauthorized preceding poll of this authorisation. The reproduction
	// sets only the precondition that release uses, independently of its cause.
	sc.LastOutcome, sc.Auth = providers.OutcomeUnauthorized, mailboxes.AuthOf(first)
	must(t, a.PutScheduleAt(bg, id, sc))
	fixed := false
	w.hooks.set(func(h *hooks) {
		h.raw = func(src providers.Source, ctx context.Context, o providers.Occurrence, b []byte) (providers.Fetched, error) {
			if !fixed {
				fixed = true
				reconnect("1//second-new")
				return providers.Fetched{}, providers.ErrUnauthorized
			}
			return src.Raw(ctx, o, b)
		}
	})
	w.poll(a, id)
	if !fixed {
		t.Fatal("setup: reconnect was not reached")
	}
	g := w.grantOf(a, id)
	if g.State != mailboxes.GrantOK {
		t.Fatalf("successful reconnect broken by old-token refusal; same GrantedAt=%s state=%s", g.GrantedAt, g.State)
	}
}

func TestSeventhReviewRetentionStillOneDayEarly(t *testing.T) {
	now := time.Now()
	r := &simRun{script: &simScript{RetentionDays: 7}}
	o := newSimOracle(r)
	o.box = &mailboxes.ProviderBox{RetentionDays: 7}
	o.heldN[1] = true
	oc := &simOcc{n: 1, arrived: now.Add(-8 * 24 * time.Hour), date: now.Add(-8 * 24 * time.Hour), status: stIncluded, servedLive: true, everLive: true}
	c := mailboxes.ProviderClaim{State: mailboxes.ClaimGone, ReceivedAt: now.Add(-6*24*time.Hour - time.Hour), ExpiresAt: now.Add(23 * time.Hour)}
	got, why := o.expect(oc, c, contracts.MailboxSync{})
	if got != expMust {
		t.Fatalf("required live restoration with 23h retention remaining excused: %v / %s", got, why)
	}
}

func TestSeventhReviewQuietAndDailyCosts(t *testing.T) {
	for _, kind := range []contracts.MailboxKind{contracts.MailboxGmail, contracts.MailboxOutlook, contracts.MailboxIMAP} {
		t.Run(string(kind), func(t *testing.T) {
			w := newWorld(t, kind)
			w.history = 0
			a := w.enclave()
			w.fill()
			id := w.connect(a)
			for n := 1; n <= 3; n++ {
				w.fake.Add(t, providerstest.Message(n), w.clock.Now())
			}
			w.settle(a, id, 5)
			measure := func(daily bool) {
				pi, si := len(w.fake.Calls()), len(w.st.Ops())
				began := w.clock.Now()
				until := began.Add(24 * time.Hour)
				added := false
				for w.clock.Now().Before(until) {
					sc, err := a.ScheduleOf(bg, id)
					must(t, err)
					if sc.NextDue.After(w.clock.Now()) {
						w.clock.Advance(sc.NextDue.Sub(w.clock.Now()))
					}
					if !w.clock.Now().Before(until) {
						break
					}
					if daily && !added && !w.clock.Now().Before(began.Add(12*time.Hour)) {
						w.fake.Add(t, providerstest.Message(9), w.clock.Now())
						added = true
					}
					w.poll(a, id)
				}
				calls := map[string]int{}
				writes := map[string]int{}
				for _, c := range w.fake.Calls()[pi:] {
					calls[c.Method]++
				}
				for _, op := range w.st.Ops()[si:] {
					if op.Step == store.StepRead {
						continue
					}
					label := string(op.Step)
					if op.Partition == inbox.Partition(id) {
						switch {
						case strings.HasPrefix(op.Key, mailboxes.KeyFold):
							label = "fold"
						case strings.HasPrefix(op.Key, inbox.KeySeenProvider):
							label = "claim"
						case op.Key == mailboxes.KeySync:
							label = "sync"
						}
					} else if strings.HasPrefix(op.Partition, providersync.PartitionSchedule) {
						label = "schedule"
					} else if strings.HasPrefix(op.Partition, providersync.PartitionDue) {
						label = "due"
					}
					writes[label]++
				}
				t.Logf("daily=%v: provider seam calls=%v store attempted writes=%v", daily, calls, writes)
				if !daily && writes["claim"] != 0 {
					t.Errorf("settled unchanged claims rewritten %d times", writes["claim"])
				}
			}
			measure(false)
			measure(true)
			if len(w.messages(id)) != 4 {
				t.Fatalf("daily delivery not copied: held=%v", w.holds(id))
			}
		})
	}
}
