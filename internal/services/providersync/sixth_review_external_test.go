package providersync_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/inbox"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/graph/graphtest"
	"github.com/permaily-org/permaily/internal/providers/imap/imaptest"
	"github.com/permaily-org/permaily/internal/providers/providerstest"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/services/providersync"
	"github.com/permaily-org/permaily/internal/services/providersync/providersynctest"
	"github.com/permaily-org/permaily/internal/store"
)

// slowIMAPWorld is a real IMAP mailbox with one message copied, then
// expunged, and a new one arrived, every command from then on answering
// in pace (the sixth review, U1).
func slowIMAPWorld(t *testing.T, pace time.Duration) (w *world, a *enclave, id string, gone, arrived providers.Occurrence, counts map[string]int) {
	w = realWorld(t, contracts.MailboxIMAP)
	w.history = 0
	w.withIMAPBound(providers.CallTimeout)
	a = w.enclave()
	w.fill()
	id = w.connect(a)
	gone = w.real.im.Add(t, providerstest.Message(1), w.clock.Now())
	w.settle(a, id, 3)
	if !w.stored(a, id, gone) {
		t.Fatal("setup: not copied")
	}
	w.real.im.Delete(t, gone)
	arrived = w.real.im.Add(t, providerstest.Message(2), w.clock.Now())
	w.clock.Advance(providersync.PresenceEvery)
	counts = map[string]int{}
	w.real.im.SetScript(func(c imaptest.Command) *imaptest.Reply {
		counts[c.Name]++
		// A second at a time, so each bound ends when it falls due.
		for range int(pace / time.Second) {
			w.clock.Advance(time.Second)
		}
		return nil
	})
	return w, a, id, gone, arrived, counts
}

// TestSixthReviewRealIMAPAtTheSlowestPace: at IMAPSlowestCommand a
// command, every call fits its bound (providers.CallTimeout) and a step
// its session and a call more: new mail is copied and the expunged copy
// goes.
func TestSixthReviewRealIMAPAtTheSlowestPace(t *testing.T) {
	w, a, id, gone, arrived, counts := slowIMAPWorld(t, providersync.IMAPSlowestCommand)
	for range 8 {
		w.poll(a, id)
		w.clock.Advance(providersync.PollEvery)
	}
	if !w.stored(a, id, arrived) {
		t.Errorf("new mail never copied; commands=%v engine=%v claim=%+v", counts, a.Counts(), w.claim(a, id, arrived))
	}
	if c := w.claim(a, id, gone); c != nil && c.State != mailboxes.ClaimGone {
		t.Errorf("expunged copy remains; claim=%+v", c)
	}
}

// TestSixthReviewRealIMAP24: at 24 seconds a command a call of several
// commands passes its bound: the poll ends as a failure, backed off from,
// and the view shows it (no check since, a backoff); never a poll that
// ends OK having read nothing.
func TestSixthReviewRealIMAP24(t *testing.T) {
	w, a, id, _, _, counts := slowIMAPWorld(t, 24*time.Second)
	before := w.clock.Now()
	w.poll(a, id)
	sc, err := a.ScheduleOf(bg, id)
	must(t, err)
	if sc.LastOutcome == providers.OutcomeOK || sc.Failures == 0 || !sc.BackoffUntil.After(w.clock.Now()) {
		t.Fatalf("a poll at 24 s a command ended %s, %d failures, backoff %v; commands=%v engine=%v", sc.LastOutcome, sc.Failures, sc.BackoffUntil, counts, a.Counts())
	}
	_, v, err := a.SyncView(bg, w.box(a, id).Box, contracts.MailboxIMAP)
	must(t, err)
	if v.CheckedAt.After(before) || v.BackoffUntil.IsZero() {
		t.Fatalf("the view does not show it: checked %v, backoff %v", v.CheckedAt, v.BackoffUntil)
	}
}

func TestSixthReviewIncludedFolderRefusalLosesMail(t *testing.T) {
	w := realWorld(t, contracts.MailboxOutlook)
	w.history = 0
	g := w.real.gr
	f := g.CreateFolder("inbox", "moving")
	a := w.enclave()
	w.fill()
	id := w.connect(a)
	w.settle(a, id, 4)
	// The discovery snapshot says included. Move it after the refresh
	// walk, at its delta read, and return it after the refusal.
	moved := false
	g.Deliver(f, w.clock.Now(), providerstest.Message(1))
	g.OnRequest(func(r graphtest.Request) {
		if r.Op == graphtest.OpDelta && r.Folder == f && !moved {
			moved = true
			must(t, g.MoveFolder(f, g.WellKnownID("junkemail")))
		}
	})
	w.poll(a, id)
	if !moved {
		t.Fatal("did not reach folder")
	}
	t.Logf("after refuse held=%v folds=%+v", w.holds(id), readFolds(w, a, id))
	g.OnRequest(nil)
	must(t, g.MoveFolder(f, "inbox"))
	for range 18 {
		w.clock.Advance(providersync.PollEvery)
		w.poll(a, id)
	}
	if !slices.Contains(w.holds(id), 1) {
		t.Fatalf("message never copied after out-and-back: held=%v counts=%v folds=%+v", w.holds(id), a.Counts(), readFolds(w, a, id))
	}
}

func TestSixthReviewOrphanImportAfterRoundRefresh(t *testing.T) {
	w := realWorld(t, contracts.MailboxOutlook)
	w.history = 0
	a, b := w.enclave(), w.enclave()
	w.fill()
	id := w.connect(a)
	w.settle(a, id, 3)
	o := w.real.gr.Add(t, providerstest.Message(1), w.clock.Now())
	mark := w.st.Cut(providersynctest.Match{Step: store.StepEntry, KeyPrefix: inbox.KeySeenProvider, Nth: 2})
	done := pollIn(a, id)
	mark.Wait(t)
	mark.Fail(providersynctest.ErrCut)
	<-done
	if c := w.claim(a, id, o); c == nil || c.State != mailboxes.ClaimImporting || len(w.messages(id)) != 1 {
		t.Fatalf("setup: %+v", c)
	}
	// Another worker loses the delta position before it can end that claim;
	// the message is gone before the new round snapshot is made.
	w.real.gr.Purge(o.ID)
	w.real.gr.ExpireDeltaTokens()
	w.clock.Advance(mailboxes.ClaimStale + time.Second)
	for range 65 {
		w.poll(b, id)
		w.clock.Advance(providersync.PollEvery)
	}
	if c := w.claim(b, id, o); c.State != mailboxes.ClaimGone || len(w.messages(id)) != 0 {
		t.Fatalf("unfinished: %+v copies=%d counts=%v", c, len(w.messages(id)), b.Counts())
	}
}

func TestSixthReviewOrphanImportInExcludedFolder(t *testing.T) {
	w := realWorld(t, contracts.MailboxOutlook)
	w.history = 0
	g := w.real.gr
	f := g.CreateFolder("inbox", "moving")
	a, b := w.enclave(), w.enclave()
	w.fill()
	id := w.connect(a)
	w.settle(a, id, 3)
	mid := g.Deliver(f, w.clock.Now(), providerstest.Message(1))
	o := providers.Occurrence{Kind: contracts.MailboxOutlook, ID: mid}
	mark := w.st.Cut(providersynctest.Match{Step: store.StepEntry, KeyPrefix: inbox.KeySeenProvider, Nth: 2})
	done := pollIn(a, id)
	mark.Wait(t)
	mark.Fail(providersynctest.ErrCut)
	<-done
	if c := w.claim(a, id, o); c == nil || c.State != mailboxes.ClaimImporting || len(w.messages(id)) != 1 {
		t.Fatalf("setup: %+v", c)
	}
	must(t, g.MoveFolder(f, g.WellKnownID("junkemail")))
	w.clock.Advance(mailboxes.ClaimStale + time.Second)
	for range 65 {
		w.poll(b, id)
		w.clock.Advance(providersync.PollEvery)
	}
	if c := w.claim(b, id, o); c.State != mailboxes.ClaimStored {
		t.Fatalf("no event ends abandoned import: state=%s copies=%d counts=%v", c.State, len(w.messages(id)), b.Counts())
	}
}

func TestSixthReviewReleaseBreaksReconnectedGrant(t *testing.T) {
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
	// Reconnect while a poll is leaving its body-refusal path, before
	// release reads the grant. The raw hook writes the new grant at that point.
	fixed := false
	w.hooks.set(func(h *hooks) {
		h.raw = func(src providers.Source, ctx context.Context, o providers.Occurrence, buf []byte) (providers.Fetched, error) {
			if !fixed {
				fixed = true
				_, err := a.mb.ReconnectProvider(bg, caller(), id, mailboxes.Reconnection{Subject: w.subject(), RefreshToken: providers.NewSecret("1//new-good"), Scopes: w.grant().Scopes, Standing: func(context.Context) error { return nil }})
				must(t, err)
				return providers.Fetched{}, providers.ErrUnauthorized
			}
			return src.Raw(ctx, o, buf)
		}
	})
	w.poll(a, id)
	if !fixed {
		t.Fatal("setup: reconnect hook not reached")
	}
	if g := w.grantOf(a, id); g.State != mailboxes.GrantOK {
		t.Fatalf("fresh reconnect broken by old body refusal: %+v", g)
	}
}

func TestSixthReviewRetentionAllowanceStartsBeforeCopyExpires(t *testing.T) {
	now := time.Now()
	r := &simRun{script: &simScript{RetentionDays: 7}}
	o := newSimOracle(r)
	o.box = &mailboxes.ProviderBox{RetentionDays: 7}
	o.heldN[1] = true
	oc := &simOcc{n: 1, arrived: now.Add(-8 * 24 * time.Hour), date: now.Add(-8 * 24 * time.Hour), status: stIncluded, servedLive: true, everLive: true}
	// The provider arrival was eight days ago; the copy was first made
	// yesterday, after a seven-day outage. A valid removal ended that copy,
	// then the provider served a live restoration. It is owed a new copy.
	c := mailboxes.ProviderClaim{State: mailboxes.ClaimGone, ReceivedAt: now.Add(-24 * time.Hour), ExpiresAt: now.Add(6 * 24 * time.Hour)}
	got, why := o.expect(oc, c, contracts.MailboxSync{})
	if got != expMust {
		t.Fatalf("missing unexpired copy excused: expectation=%v reason=%s expiry=%s", got, why, c.ExpiresAt)
	}
}

type sixthSlowFolds struct {
	store.Entries
	clock *playClock
	on    bool
}

func (s *sixthSlowFolds) GetEntry(ctx context.Context, p, k string) (*store.Entry, error) {
	if s.on && strings.HasPrefix(k, mailboxes.KeyFold) {
		s.clock.Advance(5 * time.Second)
	}
	return s.Entries.GetEntry(ctx, p, k)
}
func TestSixthReviewSlowFoldReadsStarveInbox(t *testing.T) {
	w := newWorld(t, contracts.MailboxOutlook)
	w.history = 0
	for range 80 {
		w.fake.AddFolder(providerstest.GraphInbox, "")
	}
	slow := &sixthSlowFolds{Entries: w.st, clock: w.clock}
	a := w.enclaveWith(func(c *providersync.Config) { c.Entries = slow })
	w.fill()
	id := w.connect(a)
	w.settle(a, id, 8)
	o := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	slow.on = true
	for range 12 {
		w.poll(a, id)
		w.clock.Advance(providersync.PollEvery)
	}
	if !w.stored(a, id, o) {
		t.Fatalf("slow fold prerequisites starve inbox: %+v counts=%v", w.claim(a, id, o), a.Counts())
	}
}

// TestAMessagePastTheDepthBoundHoldsNoUnit: a message moved, while its
// unit is read, into a folder one link past MaxFolderDepth, which no
// listing places, is not copied (as partial_folders says) and its claim
// ends: before, its import ended unplaced at every takeover and held the
// unit, and the message behind it was never copied (found by the slow
// lives on fresh seeds, Outlook 29985: one claim taken over 9,351 times).
func TestAMessagePastTheDepthBoundHoldsNoUnit(t *testing.T) {
	w := realWorld(t, contracts.MailboxOutlook)
	w.history = 0
	g := w.real.gr
	deep := "inbox"
	for i := 2; i <= providers.MaxFolderDepth+1; i++ {
		deep = g.CreateFolder(deep, fmt.Sprintf("d%d", i))
	}
	a := w.enclave()
	w.fill()
	id := w.connect(a)
	w.settle(a, id, 4)
	first := g.Deliver("inbox", w.clock.Now(), providerstest.Message(1))
	g.Deliver("inbox", w.clock.Now(), providerstest.Message(2))
	// At a slow Graph's pace the unit's page is kept (H7), so its replay
	// names the moved message again.
	inbox := g.WellKnownID("inbox")
	read, moved := false, false
	g.OnRequest(func(r graphtest.Request) {
		w.clock.Advance(21 * time.Second)
		switch {
		case r.Op == graphtest.OpDelta && r.Folder == inbox && !read:
			read = true
		case read && !moved:
			// The request after the inbox's page: the page named it.
			moved = true
			g.Move(first, deep)
		}
	})
	for range 24 {
		w.poll(a, id)
		if sc, err := a.ScheduleOf(bg, id); err == nil && sc.NextDue.After(w.clock.Now()) {
			w.clock.Advance(sc.NextDue.Sub(w.clock.Now()))
		}
	}
	g.OnRequest(nil)
	if !moved {
		t.Fatal("setup: the move was not made")
	}
	if !slices.Contains(w.holds(id), 2) {
		t.Fatalf("the message behind one past the depth bound was not copied: held=%v counts=%v", w.holds(id), a.Counts())
	}
	if c := w.claim(a, id, providers.Occurrence{Kind: contracts.MailboxOutlook, ID: first}); c != nil && !c.Terminal() {
		t.Fatalf("the claim of a message past the depth bound is still %s", c.State)
	}
}
