package providersync_test

import (
	"context"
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

func TestSixthReviewRealIMAP24(t *testing.T) {
	w := realWorld(t, contracts.MailboxIMAP)
	w.history = 0
	a := w.enclave()
	w.fill()
	id := w.connect(a)
	o := w.real.im.Add(t, providerstest.Message(1), w.clock.Now())
	w.settle(a, id, 3)
	if !w.stored(a, id, o) {
		t.Fatal("setup: not copied")
	}
	w.real.im.Delete(t, o)
	n := w.real.im.Add(t, providerstest.Message(2), w.clock.Now())
	w.clock.Advance(providersync.PresenceEvery)
	counts := map[string]int{}
	w.real.im.SetScript(func(c imaptest.Command) *imaptest.Reply {
		counts[c.Name]++
		w.clock.Advance(24 * time.Second)
		return nil
	})
	for range 8 {
		w.poll(a, id)
		w.clock.Advance(providersync.PollEvery)
	}
	if !w.stored(a, id, n) {
		t.Errorf("new mail never copied; commands=%v engine=%v claim=%+v", counts, a.Counts(), w.claim(a, id, n))
	}
	if c := w.claim(a, id, o); c != nil && c.State != mailboxes.ClaimGone {
		t.Errorf("expunged copy remains; claim=%+v", c)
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
