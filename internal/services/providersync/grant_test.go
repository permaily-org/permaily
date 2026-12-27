package providersync_test

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/inbox"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/providerstest"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/services/notices"
	"github.com/permaily-org/permaily/internal/services/providersync"
	"github.com/permaily-org/permaily/internal/services/providersync/providersynctest"
	"github.com/permaily-org/permaily/internal/store"
)

// The grant, tokens and breaks (ADR 0042, "Tokens", "States", "Notices by
// mail").

func (w *world) grantOf(e *enclave, id string) *mailboxes.Grant {
	w.t.Helper()
	g, err := e.mb.Grant(bg, w.box(e, id))
	if err != nil {
		w.t.Fatalf("grant: %v", err)
	}
	return g
}

func refreshed(rotated string) providerstest.TokenAnswer {
	r := providers.Refreshed{AccessToken: providers.NewSecret(providerstest.FakeAccessToken), ExpiresAt: start.AddDate(1, 0, 0)}
	if rotated != "" {
		r.RefreshToken = providers.NewSecret(rotated)
	}
	return providerstest.TokenAnswer{Refreshed: r}
}

// connected is a Gmail mailbox connected in a fresh world whose tokens
// answer what the test queues, nothing refreshed yet.
func connected(t *testing.T, kind contracts.MailboxKind) (*world, *enclave, *enclave, string) {
	t.Helper()
	w := newWorld(t, kind)
	w.history = 0
	a, b := w.enclave(), w.enclave()
	w.fill()
	return w, a, b, w.connect(a)
}

// T13: a rotated refresh token is written to the grant at the version read
// before the access token is used; a failed write drops the access token
// and keeps the stored grant; no access token is ever written (the store
// forbids it in every write).
func TestT13ARotatedRefreshToken(t *testing.T) {
	w, a, b, id := connected(t, contracts.MailboxGmail)
	w.tokens.answer(refreshed("1//rotated"))
	var atFirstCall string
	var seen atomic.Bool
	w.fake.Before = func(c providerstest.Call) error {
		if seen.CompareAndSwap(false, true) {
			atFirstCall = w.grantOf(a, id).RefreshToken.Reveal()
		}
		return nil
	}
	w.poll(a, id, providers.OutcomeOK)
	if atFirstCall != "1//rotated" {
		t.Fatalf("the provider was called before the rotated token was written (%q)", atFirstCall)
	}
	// B's rotated token meets another write first: dropped, the step ends.
	w.tokens.answer(refreshed("1//lost"))
	cut := w.st.Cut(providersynctest.Match{Step: store.StepEntry, KeyPrefix: mailboxes.KeyGrant})
	calls := len(w.fake.Calls())
	done := pollIn(b, id)
	cut.Wait(t)
	cut.Fail(store.ErrConflict)
	<-done
	if len(w.fake.Calls()) != calls {
		t.Fatal("B read the provider with an access token whose grant write failed")
	}
	if got := w.grantOf(a, id).RefreshToken.Reveal(); got != "1//rotated" {
		t.Fatalf("the stored grant changed: %q", got)
	}
}

// T14: a grant copied from another mailbox, or one whose subject is not the
// record's, is not used, and nothing is read.
func TestT14AGrantCopiedFromAnotherMailbox(t *testing.T) {
	w, a, _, id := connected(t, contracts.MailboxGmail)
	n := mailboxes.NewProvider{Kind: w.kind, Subject: providers.Subject{Kind: w.kind, ID: "other-sub"}, Label: "Other", Grant: w.grant(), Standing: func(context.Context) error { return nil }}
	n.Baseline = func(context.Context) (uint64, error) { return 1, nil }
	other, err := a.mb.ConnectProvider(bg, caller(), n)
	must(t, err)
	theirs, err := w.st.Memory.GetEntry(bg, inbox.Partition(other.ID), mailboxes.KeyGrant)
	must(t, err)
	mine, err := w.st.Memory.GetEntry(bg, inbox.Partition(id), mailboxes.KeyGrant)
	must(t, err)
	copied := *mine
	copied.Value = theirs.Value
	w.st.SetEntry(copied)
	if got := w.poll(a, id); got != providers.OutcomeBroken {
		t.Fatalf("outcome %q", got)
	}
	if len(w.fake.Calls()) != 1 || w.tokens.count() != 0 {
		t.Fatal("a copied grant was used")
	}
	m, err := a.mb.Get(bg, caller(), id)
	must(t, err)
	if m.State != contracts.MailboxNeedsReauth {
		t.Fatalf("shown %q", m.State)
	}
}

// T25: a broken grant (invalid_grant, a second 401, two polls of
// AUTHENTICATIONFAILED) is written broken at the version read; through A
// and B at once one transition and one queued notice; not polled while
// broken; connecting again resumes from the cursors.
func TestT25ABrokenGrant(t *testing.T) {
	t.Run("invalid_grant through A and B at once", func(t *testing.T) {
		w, a, b, id := connected(t, contracts.MailboxGmail)
		w.poll(a, id, providers.OutcomeOK)
		a.DropTokens()
		b.DropTokens()
		w.tokens.err = providers.ErrInvalidGrant
		var wg sync.WaitGroup
		for _, e := range []*enclave{a, b} {
			wg.Add(1)
			go func() { defer wg.Done(); e.PollNow(bg, id) }()
		}
		wg.Wait()
		g := w.grantOf(a, id)
		if g.State != mailboxes.GrantBroken || g.BrokenWhy != providers.WhyInvalidGrant || !g.Noticed {
			t.Fatalf("grant %+v", g)
		}
		if w.queue.distinct() != 1 || g.Version > 3 {
			t.Fatalf("%d notices queued", w.queue.distinct())
		}
		calls := len(w.fake.Calls())
		w.poll(a, id, providers.OutcomeBroken)
		if len(w.fake.Calls()) != calls {
			t.Fatal("polled while broken")
		}
		// Connecting again resumes from the cursors.
		w.tokens.err = nil
		o := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
		_, err := a.mb.ReconnectProvider(bg, caller(), id, mailboxes.Reconnection{Subject: w.subject(), RefreshToken: providers.NewSecret("1//new"), Scopes: w.grant().Scopes, Standing: func(context.Context) error { return nil }})
		must(t, err)
		before := readSync(w, a, id).GmailHistory
		w.settle(a, id, 2)
		if !w.stored(a, id, o) || readSync(w, a, id).GmailHistory <= before {
			t.Fatal("connecting again did not resume from the cursor")
		}
	})
	t.Run("a fresh token refused in two polls", func(t *testing.T) {
		// A fresh token refused at its first call breaks the grant only
		// when the poll before ended so too: once, it may be a token
		// invalidated between its refresh and its use (found by the
		// simulation, Outlook 680: the person was asked to reconnect a
		// grant whose refresh still worked).
		w, a, _, id := connected(t, contracts.MailboxGmail)
		bad := providerstest.TokenAnswer{Refreshed: providers.Refreshed{AccessToken: providers.NewSecret("ya29.refused"), ExpiresAt: start.AddDate(1, 0, 0)}}
		w.tokens.answer(bad, bad, bad, bad)
		w.poll(a, id)
		if g := w.grantOf(a, id); g.State == mailboxes.GrantBroken || w.tokens.count() != 2 {
			t.Fatalf("one poll: grant %+v after %d refreshes", g, w.tokens.count())
		}
		w.clock.Advance(providersync.PollEvery + providersync.PollJitter)
		w.poll(a, id)
		g := w.grantOf(a, id)
		if g.State != mailboxes.GrantBroken || g.BrokenWhy != providers.WhyUnauthorized || w.tokens.count() != 4 {
			t.Fatalf("two polls: grant %+v after %d refreshes", g, w.tokens.count())
		}
	})
	t.Run("AUTHENTICATIONFAILED in two polls", func(t *testing.T) {
		w := newWorld(t, contracts.MailboxIMAP)
		w.history = 0
		a := w.enclave()
		w.fill()
		id := w.connect(a)
		box := w.box(a, id)
		g := w.grantOf(a, id)
		g.IMAP.AppPassword = providers.NewSecret("a wrong one")
		w.st.Forbid() // the wrong password may be written
		must(t, a.mb.PutGrant(bg, box, g))
		w.poll(a, id, providers.OutcomeAuthenticationFailed)
		if w.grantOf(a, id).State != mailboxes.GrantOK {
			t.Fatal("one AUTHENTICATIONFAILED broke the grant")
		}
		w.poll(a, id, providers.OutcomeAuthenticationFailed, providers.OutcomeBroken)
		if g := w.grantOf(a, id); g.State != mailboxes.GrantBroken || g.BrokenWhy != providers.WhyLoginFailed {
			t.Fatalf("two did not: %+v", g)
		}
	})
}

// T77: connecting again while a request with the old token is in flight:
// the old worker's grant write fails at the version read; it marks nothing
// broken; what it imports is the same account's mail.
func TestT77ConnectingAgainWhileAnOldTokenIsInFlight(t *testing.T) {
	w, a, _, id := connected(t, contracts.MailboxGmail)
	w.tokens.answer(refreshed("1//old-rotation"))
	cut := w.st.Cut(providersynctest.Match{Step: store.StepEntry, KeyPrefix: mailboxes.KeyGrant})
	done := pollIn(a, id)
	cut.Wait(t)
	_, err := a.mb.ReconnectProvider(bg, caller(), id, mailboxes.Reconnection{Subject: w.subject(), RefreshToken: providers.NewSecret("1//reconnected"), Scopes: w.grant().Scopes, Standing: func(context.Context) error { return nil }})
	if err != nil {
		// The cut holds the grant's first write: the reconnect waits on
		// nothing of it, but its own write comes after.
		t.Fatal(err)
	}
	cut.Release()
	<-done
	g := w.grantOf(a, id)
	if g.State != mailboxes.GrantOK || g.RefreshToken.Reveal() != "1//reconnected" {
		t.Fatalf("the old worker changed the new grant: %+v", g)
	}
	// An old worker whose refresh answers invalid_grant: its break meets the
	// new version and writes nothing.
	stale := *w.grantOf(a, id)
	_, err = a.mb.ReconnectProvider(bg, caller(), id, mailboxes.Reconnection{Subject: w.subject(), RefreshToken: providers.NewSecret("1//again"), Scopes: w.grant().Scopes, Standing: func(context.Context) error { return nil }})
	must(t, err)
	stale.State, stale.BrokenAt, stale.BreakID, stale.BrokenWhy = mailboxes.GrantBroken, w.clock.Now(), "0123456789abcdef0123456789abcdef", providers.WhyInvalidGrant
	if err := a.mb.PutGrant(bg, w.box(a, id), &stale); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("a stale break: %v", err)
	}
	if w.grantOf(a, id).State != mailboxes.GrantOK {
		t.Fatal("a stale worker broke the new grant")
	}
}

// T112, T115 and T204 (the engine's half): a refresh answered outside the
// allowlist, invalid_grant and an identity that names another account
// break the grant at once and store nothing of the answer; one with no ID
// token, or one that fails its checks, is backoff with the outcome
// identity, the third in a row breaking the grant; a refresh with no new
// refresh token keeps the stored one; no provider request is sent under
// an access token whose answer failed.
func TestT112T115T204RefreshAnswers(t *testing.T) {
	for _, c := range []struct {
		name string
		err  error
		why  string
	}{
		{"outside the allowlist", providers.ErrScopeRefused, providers.WhyScope},
		{"invalid_grant", providers.ErrInvalidGrant, providers.WhyInvalidGrant},
		{"another tid or oid", providers.ErrIdentityMismatch, providers.WhyIdentityMismatch},
	} {
		t.Run(c.name, func(t *testing.T) {
			w, a, _, id := connected(t, contracts.MailboxOutlook)
			w.tokens.answer(providerstest.TokenAnswer{Err: c.err})
			w.poll(a, id)
			g := w.grantOf(a, id)
			if g.State != mailboxes.GrantBroken || g.BrokenWhy != c.why || g.RefreshToken.Reveal() != "M.refresh-token" {
				t.Fatalf("grant %+v", g)
			}
			if len(w.fake.Calls()) != 0 {
				t.Fatal("a request was sent under a failed answer")
			}
		})
	}
	t.Run("identity three times", func(t *testing.T) {
		w, a, _, id := connected(t, contracts.MailboxOutlook)
		w.tokens.answer(providerstest.TokenAnswer{Err: providers.ErrIdentity}, providerstest.TokenAnswer{Err: providers.ErrIdentity}, providerstest.TokenAnswer{Err: providers.ErrIdentity})
		for i := range 3 {
			w.poll(a, id)
			g := w.grantOf(a, id)
			if (i < 2) != (g.State == mailboxes.GrantOK) {
				t.Fatalf("after %d: %+v", i+1, g)
			}
			if i < 2 {
				s, _ := a.ScheduleOf(bg, id)
				if s.LastOutcome != providers.OutcomeIdentity || !s.BackoffUntil.After(w.clock.Now()) {
					t.Fatalf("not backoff identity: %+v", s)
				}
			}
		}
		if len(w.fake.Calls()) != 0 {
			t.Fatal("a Graph request was sent under a failed answer")
		}
	})
	t.Run("no new refresh token", func(t *testing.T) {
		w, a, _, id := connected(t, contracts.MailboxOutlook)
		w.tokens.answer(refreshed(""))
		w.poll(a, id, providers.OutcomeOK)
		if g := w.grantOf(a, id); g.RefreshToken.Reveal() != "M.refresh-token" {
			t.Fatalf("the stored refresh token changed: %+v", g)
		}
	})
}

// T101, T165 and T59: a grant written broken, then its worker dies before
// queuing: the next finder (here the repair, at 6 minutes) queues it once
// with its own time and the break's key; a crash after queuing and before
// noticed queues the same key again; a finder after 23 hours writes
// noticed without queuing. The notice names the kind only.
func TestT101T165T59TheBreaksNotice(t *testing.T) {
	w, a, b, id := connected(t, contracts.MailboxGmail)
	w.queue.fail = errors.New("the worker died before queuing")
	w.tokens.err = providers.ErrInvalidGrant
	w.poll(a, id)
	g := w.grantOf(a, id)
	if g.State != mailboxes.GrantBroken || g.Noticed || len(w.queue.all()) != 0 {
		t.Fatalf("grant %+v", g)
	}
	w.queue.fail = nil
	w.clock.Advance(6 * time.Minute)
	// The crash after queuing and before noticed.
	cut := w.st.Cut(providersynctest.Match{Step: store.StepEntry, KeyPrefix: mailboxes.KeyGrant})
	done := make(chan struct{})
	go func() { b.Repair(bg); close(done) }()
	cut.Wait(t)
	cut.Fail(providersynctest.ErrCut)
	<-done
	b.Wait() // the polls its repair dispatched
	a.Repair(bg)
	a.Wait()
	ns := w.queue.all()
	// At least twice, by the two finders: the poll b's repair dispatched may
	// tell it once more, under the same key, which the queue takes once.
	if len(ns) < 2 || w.queue.distinct() != 1 {
		t.Fatalf("%d queued under %d keys", len(ns), w.queue.distinct())
	}
	n := ns[0]
	if n.Key != notices.ReauthKey(account, id, g.BreakID) || !n.At.Equal(start.Add(time.Minute).Add(6*time.Minute)) && n.At.Before(g.BrokenAt.Add(6*time.Minute)) {
		t.Fatalf("notice %+v", n)
	}
	if n.Facts.Provider != contracts.MailboxGmail || n.Facts.Reason != notices.ReauthBroken || n.Facts.Vendor != "" || len(n.Facts.Parts) != 0 {
		t.Fatalf("facts %+v", n.Facts)
	}
	if !w.grantOf(a, id).Noticed {
		t.Fatal("noticed not written")
	}
	// A break found after 23 hours: noticed, nothing queued.
	_, err := a.mb.ReconnectProvider(bg, caller(), id, mailboxes.Reconnection{Subject: w.subject(), RefreshToken: providers.NewSecret("1//new"), Scopes: w.grant().Scopes, Standing: func(context.Context) error { return nil }})
	must(t, err)
	w.queue.fail = errors.New("died again")
	w.poll(a, id)
	w.queue.fail = nil
	w.clock.Advance(providersync.NoticeWindow + time.Minute)
	queued := len(w.queue.all())
	a.Repair(bg)
	a.Wait()
	if len(w.queue.all()) != queued || !w.grantOf(a, id).Noticed {
		t.Fatal("a break found after 23 hours was queued, or not written noticed")
	}
}

// recorder is a notices.Deliverer that fails while told to and records
// what it sends.
type recorder struct {
	mu   sync.Mutex
	fail bool
	sent []notices.Notice
}

func (r *recorder) Deliver(_ context.Context, n notices.Notice) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.fail {
		return errors.New("the mail system is down")
	}
	r.sent = append(r.sent, n)
	return nil
}

func (r *recorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.sent)
}

// T148: two breaks at the same broken_at have two keys; a reconnect
// between the queuing and the send drops the notice at send (the queue's
// Current check); a finder 25 hours after the break writes noticed and
// queues nothing.
func TestT148BreaksAndTheSendTimeCheck(t *testing.T) {
	w := newWorld(t, contracts.MailboxGmail)
	w.history = 0
	rec := &recorder{fail: true}
	var engine atomic.Pointer[enclave]
	q, err := notices.New(notices.Config{
		Entries: w.st, Keys: w.keys, Deliverer: rec, Now: w.clock.Now,
		Current: func(ctx context.Context, n notices.Notice) (bool, error) { return engine.Load().NoticeCurrent(ctx, n) },
	})
	must(t, err)
	a := w.enclaveWith(func(c *providersync.Config) { c.Notices = q })
	engine.Store(a)
	w.fill()
	id := w.connect(a)
	w.tokens.err = providers.ErrInvalidGrant
	w.poll(a, id)
	first := w.grantOf(a, id)
	must(t, q.Drain(bg)) // the send fails: tried again later
	// Connected again before the next attempt: the notice is dropped.
	_, err = a.mb.ReconnectProvider(bg, caller(), id, mailboxes.Reconnection{Subject: w.subject(), RefreshToken: providers.NewSecret("1//new"), Scopes: w.grant().Scopes, Standing: func(context.Context) error { return nil }})
	must(t, err)
	rec.mu.Lock()
	rec.fail = false
	rec.mu.Unlock()
	w.clock.Advance(time.Hour)
	must(t, q.Drain(bg))
	if rec.count() != 0 {
		t.Fatal("a notice of a mended grant was sent")
	}
	// A second break at the same instant has another key.
	w.poll(a, id)
	second := w.grantOf(a, id)
	if second.BreakID == first.BreakID || notices.ReauthKey(account, id, second.BreakID) == notices.ReauthKey(account, id, first.BreakID) {
		t.Fatal("two breaks share a key")
	}
	w.clock.Advance(time.Hour)
	must(t, q.Drain(bg))
	if rec.count() != 1 {
		t.Fatalf("%d sent, want the second break's", rec.count())
	}
}

// T102: Gmail's weekly expiry across two enclaves with a lost cursor:
// connect again, then a 404 history, then a safe resync.
func TestT102TheWeeklyExpiry(t *testing.T) {
	w, a, b, id := connected(t, contracts.MailboxGmail)
	o := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	w.settle(a, id, 2)
	w.tokens.err = providers.ErrInvalidGrant
	a.PollNow(bg, id)
	w.clock.Advance(7 * 24 * time.Hour)
	w.fake.LosePosition(t)
	w.tokens.err = nil
	_, err := a.mb.ReconnectProvider(bg, caller(), id, mailboxes.Reconnection{Subject: w.subject(), RefreshToken: providers.NewSecret("1//week2"), Scopes: w.grant().Scopes, Standing: func(context.Context) error { return nil }})
	must(t, err)
	// The cursor lost too.
	must(t, w.st.Memory.DeleteEntry(bg, inbox.Partition(id), mailboxes.KeySync))
	o2 := w.fake.Add(t, providerstest.Message(2), w.clock.Now())
	w.settle(b, id, 4)
	w.settle(a, id, 4)
	if !w.stored(a, id, o) || !w.stored(a, id, o2) || len(w.messages(id)) != 2 {
		t.Fatalf("after the resync: %d copies", len(w.messages(id)))
	}
	if s := readSync(w, a, id); s.Phase != providersync.PhaseSyncing || s.Reconcile != nil {
		t.Fatalf("the resync did not end: %+v", s)
	}
}

var _ = slices.Contains[[]int]

// D33's bound (the orchestrator's check): a provider that answers 401 to
// every message read and 200 to everything else refreshes at most
// UnauthorizedRefreshes times a poll; the poll ends unauthorized, never OK,
// and the next poll that ends so breaks the grant, whatever call was
// refused. Unbounded, each poll refreshed for its whole budget and ended
// OK: the person was never told, and their mail had stopped.
func TestA401OnEveryReadIsBounded(t *testing.T) {
	w, a, _, id := connected(t, contracts.MailboxGmail)
	w.poll(a, id, providers.OutcomeOK)
	w.fake.Before = func(c providerstest.Call) error {
		if c.Method == "raw" {
			return providers.ErrUnauthorized
		}
		return nil
	}
	for i := range 3 {
		w.fake.Add(t, providerstest.Message(10+i), w.clock.Now())
	}
	var outcomes []providers.Outcome
	for range 4 {
		before := w.tokens.count()
		w.poll(a, id)
		if n := w.tokens.count() - before; n > providersync.UnauthorizedRefreshes+1 {
			t.Fatalf("%d refreshes in a poll", n)
		}
		s, _ := a.ScheduleOf(bg, id)
		outcomes = append(outcomes, s.LastOutcome)
		if g := w.grantOf(a, id); g.State == mailboxes.GrantBroken {
			if g.BrokenWhy != providers.WhyUnauthorized {
				t.Fatalf("broken for %s", g.BrokenWhy)
			}
			return
		}
		w.clock.Advance(providersync.PollEvery + providersync.PollJitter)
	}
	t.Fatalf("every body read refused for four polls, the grant still good: outcomes %v", outcomes)
}
