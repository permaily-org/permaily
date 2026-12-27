package connections

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/inbox"
	"github.com/permaily-org/permaily/internal/keys"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/query"
	realmbx "github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/services/mailboxes/mailboxestest"
	"github.com/permaily-org/permaily/internal/services/webhooks"
	"github.com/permaily-org/permaily/internal/store"
)

// The provider-claim halves of T177 and T186 (ADR 0042, J1, K3) against
// real storage: the check Recheck and Admit run (checkSources) over the
// real mailboxes service, inbox's Reader and Discloser and one
// store.Memory, with a Gmail mailbox an open image made (ConnectProvider)
// and stored into (the Importer's claim, then Import), and a forwarding
// mailbox delivered to as SMTP does. The queue's half of each (what the
// worker does with a confirmed change, or with ErrSourceUnavailable) is
// played in floor_queue_test.go.

// storageWorld is that world: an account's Gmail mailbox and forwarding
// mailbox, each with one message, and a connection over both.
type storageWorld struct {
	t     *testing.T
	mem   *store.Memory
	mbx   *realmbx.Service
	s     *Service
	d     *connDoc
	pbox  realmbx.ProviderBox
	claim *realmbx.ProviderClaim
	// gmail and fwd are the two messages, as a match names them.
	gmail, fwd webhooks.Cursor

	mu sync.Mutex
	// claimReads counts reads of provider claims (keys under seen#p).
	claimReads int
	// fail answers its error to a step on a key, when set.
	fail func(step store.Step, key string) error
}

// storageMailboxes is connectionMailboxes over the real service; an
// opening of a mailbox in fail answers its error instead.
type storageMailboxes struct {
	Mailboxes
	m    *realmbx.Service
	fail map[string]error
}

func (c storageMailboxes) OpenForConnection(ctx context.Context, account, mailbox string) (inbox.Box, error) {
	if err := c.fail[mailbox]; err != nil {
		return inbox.Box{}, err
	}
	return c.m.OpenForConnection(ctx, account, mailbox)
}

// noSchedule is the poller's schedule, which these tests never run.
type noSchedule struct{}

func (noSchedule) Schedule(context.Context, string, contracts.MailboxKind) error { return nil }
func (noSchedule) Unschedule(context.Context, string) error                      { return nil }

const storageAccount = "acc_storageaaaaaaaaaaaaaaaaa"

func newStorageWorld(t *testing.T) *storageWorld {
	t.Helper()
	ctx := context.Background()
	w := &storageWorld{t: t, mem: store.NewMemory()}
	w.mem.Interrupt = func(_ context.Context, step store.Step, _, key string) error {
		w.mu.Lock()
		defer w.mu.Unlock()
		if step == store.StepRead && strings.HasPrefix(key, inbox.KeySeenProvider) {
			w.claimReads++
		}
		if w.fail != nil {
			return w.fail(step, key)
		}
		return nil
	}
	k, err := keys.NewLocal()
	if err != nil {
		t.Fatal(err)
	}
	// Vendors open, the model closed: a connection reads the Gmail mailbox.
	open := providers.Closed()
	open.Open, open.GoogleClientID = true, "client.apps.googleusercontent.com"
	for kind := range open.Uses {
		open.Uses[kind] = providers.Uses{Vendors: true}
	}
	w.mbx, err = realmbx.New(realmbx.Config{
		Records: &store.Anchored{Records: w.mem, Commits: store.NewMemoryCommits(), OnlyNewest: true, Strict: true, Now: time.Now},
		Storage: w.mem, Keys: k, Accounts: mailboxestest.NewAccounts(), Notifier: &mailboxestest.Notices{},
		Domain: "inbox.permaily.test", Providers: open, Scheduler: noSchedule{}, Now: time.Now,
		Log: slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	me := realmbx.Caller{Account: storageAccount, ConfirmedUntil: time.Now().Add(time.Hour)}
	subject := providers.Subject{Kind: contracts.MailboxGmail, ID: "109876543210987654321"}
	gm, err := w.mbx.ConnectProvider(ctx, me, realmbx.NewProvider{
		Kind: contracts.MailboxGmail, Subject: subject, Display: "me@example.com", HistoryDays: 30, Label: "Gmail",
		Grant: realmbx.Grant{
			RefreshToken: providers.NewSecret("1//0refresh"), Scopes: []string{"https://www.googleapis.com/auth/gmail.readonly"}, GrantedAt: time.Now(),
		},
		Standing: func(context.Context) error { return nil },
		Baseline: func(context.Context) (uint64, error) { return 4242, nil },
	})
	if err != nil {
		t.Fatalf("connect gmail: %v", err)
	}
	w.pbox, err = w.mbx.Importer().OpenProvider(ctx, gm.ID)
	if err != nil {
		t.Fatalf("open provider: %v", err)
	}
	w.claim = w.importGmail("18c2f0a1b2c3d4e5")
	fwd, err := w.mbx.Create(ctx, me, contracts.MailboxCreate{Label: "Work"})
	if err != nil {
		t.Fatal(err)
	}
	rcpt, err := w.mbx.Accept(ctx, fwd.Address)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.mbx.Deliver(ctx, "alice@example.org", []string{rcpt}, rawMail("forwarded")); err != nil {
		t.Fatal(err)
	}
	w.gmail, w.fwd = w.only(gm.ID), w.only(fwd.ID)
	w.s = &Service{cfg: Config{
		Mailboxes: storageMailboxes{m: w.mbx, fail: map[string]error{}},
		Discloser: modelGated{inbox.NewDiscloser(w.mem, query.Eval, w.mbx.Decisions())},
		Sources:   inbox.NewReader(w.mem), // as cmd/permaily-enclave composes it
		Now:       time.Now,
	}}
	w.d = &connDoc{Account: storageAccount, Mailboxes: []string{gm.ID, fwd.ID}}
	return w
}

func rawMail(subject string) []byte {
	return []byte("From: Alice <alice@example.org>\r\nTo: me@example.com\r\nSubject: " + subject + "\r\n" +
		"Date: " + time.Now().UTC().Format(time.RFC1123Z) + "\r\nContent-Type: text/plain\r\n\r\nHello, this is " + subject + ".\r\n")
}

// importGmail claims a Gmail message and stores it, live.
func (w *storageWorld) importGmail(id string) *realmbx.ProviderClaim {
	return w.importAs(id, realmbx.OriginLive)
}

// importAs claims a Gmail message and stores it with origin.
func (w *storageWorld) importAs(id, origin string) *realmbx.ProviderClaim {
	w.t.Helper()
	ctx := context.Background()
	c, err := w.mbx.Importer().Claim(ctx, w.pbox, providers.Occurrence{Kind: contracts.MailboxGmail, ID: id})
	if err != nil || !c.MayImport() {
		w.t.Fatalf("claim: %+v %v", c, err)
	}
	if err := w.mbx.Importer().Import(ctx, w.pbox, c, realmbx.ImportMessage{Raw: rawMail("from gmail"), Origin: origin, CheckedIn: "n1"}); err != nil {
		w.t.Fatalf("import: %v", err)
	}
	return c
}

// box is a mailbox opened for the connection's account.
func (w *storageWorld) box(mailbox string) inbox.Box {
	w.t.Helper()
	b, err := w.mbx.OpenForConnection(context.Background(), storageAccount, mailbox)
	if err != nil {
		w.t.Fatal(err)
	}
	return b
}

// only is the one message of a mailbox, as a match names it.
func (w *storageWorld) only(mailbox string) webhooks.Cursor {
	w.t.Helper()
	page, err := inbox.NewReader(w.mem).List(context.Background(), w.box(mailbox), "", 10)
	if err != nil || len(page.Messages) != 1 {
		w.t.Fatalf("the mailbox's messages: %+v %v", page, err)
	}
	m := page.Messages[0]
	return webhooks.Cursor{Received: m.ReceivedAt, Mailbox: mailbox, Message: m.ID}
}

// check runs the check Recheck and Admit run over the match.
func (w *storageWorld) check(msgs ...webhooks.Cursor) error {
	return w.s.checkSources(context.Background(), w.d, msgs)
}

func (w *storageWorld) reads() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.claimReads
}

func (w *storageWorld) failing(f func(step store.Step, key string) error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.fail = f
}

// transit moves the Gmail claim, read as it is, to each state in turn.
func (w *storageWorld) transit(to ...realmbx.ClaimState) {
	w.t.Helper()
	ctx := context.Background()
	c, err := w.mbx.Importer().Read(ctx, w.pbox, w.claim.Occurrence)
	if err != nil {
		w.t.Fatal(err)
	}
	for _, s := range to {
		if err := w.mbx.Importer().Transit(ctx, w.pbox, c, realmbx.ClaimWrite{To: s, CheckedAt: time.Now()}); err != nil {
			w.t.Fatalf("transit to %s: %v", s, err)
		}
	}
	w.claim = c
}

// failOn fails every step on a key with prefix.
func failOn(step store.Step, prefix string) func(store.Step, string) error {
	return func(s store.Step, key string) error {
		if s == step && strings.HasPrefix(key, prefix) {
			return errTransient
		}
		return nil
	}
}

// T186's storage half: the Gmail message's claim committed deleting (an
// hourly away pass's, a live removal's or a reconciliation's commit alike)
// and cut before inbox's Delete: no mark, the item opens, the claim reads
// deleting, so the match changed; the same once Finish wrote the mark and
// gone, and once a restored copy took the gone claim over under a new
// identifier. A claim read that fails: ErrSourceUnavailable, never a
// change, never a pass. A forwarded-only match reads no claim.
func TestT186StorageAMirroredDeletionIsSeenFromItsClaim(t *testing.T) {
	t.Run("stored: the match stands, its claim read once", func(t *testing.T) {
		w := newStorageWorld(t)
		before := w.reads()
		if err := w.check(w.gmail, w.fwd); err != nil {
			t.Fatalf("a standing match: %v", err)
		}
		if n := w.reads() - before; n != 1 {
			t.Fatalf("%d claim reads for one provider message", n)
		}
	})
	t.Run("deleting, before inbox's delete", func(t *testing.T) {
		w := newStorageWorld(t)
		w.transit(realmbx.ClaimChecking, realmbx.ClaimDeleting)
		if gone, err := inbox.NewReader(w.mem).Gone(context.Background(), w.pbox.Box, w.gmail.Message); err != nil || gone {
			t.Fatalf("the cut is not before the mark: %v %v", gone, err)
		}
		if err := w.check(w.gmail, w.fwd); !errors.Is(err, errSourceChanged) {
			t.Fatalf("a claim committed deleting: %v", err)
		}
		if err := w.check(w.fwd); err != nil {
			t.Fatalf("the forwarded message alone: %v", err)
		}
	})
	t.Run("gone, then taken over by a restored copy", func(t *testing.T) {
		w := newStorageWorld(t)
		w.transit(realmbx.ClaimChecking, realmbx.ClaimDeleting)
		if err := w.mbx.Importer().Finish(context.Background(), w.pbox, w.claim); err != nil {
			t.Fatal(err)
		}
		if err := w.check(w.gmail, w.fwd); !errors.Is(err, errSourceChanged) {
			t.Fatalf("a claim gone: %v", err)
		}
		restored := w.importGmail(w.claim.Occurrence.ID)
		if restored.Message == w.gmail.Message {
			t.Fatal("the restored copy kept the old identifier")
		}
		if err := w.check(w.gmail, w.fwd); !errors.Is(err, errSourceChanged) {
			t.Fatalf("a claim another copy took over: %v", err)
		}
	})
	t.Run("a claim read that fails", func(t *testing.T) {
		w := newStorageWorld(t)
		w.failing(failOn(store.StepRead, inbox.KeySeenProvider))
		if err := w.check(w.gmail, w.fwd); !errors.Is(err, webhooks.ErrSourceUnavailable) || errors.Is(err, errSourceChanged) {
			t.Fatalf("a failed claim read: %v", err)
		}
	})
	t.Run("a forwarded-only match reads no claim", func(t *testing.T) {
		w := newStorageWorld(t)
		before := w.reads()
		if err := w.check(w.fwd); err != nil {
			t.Fatalf("a forwarded match: %v", err)
		}
		if _, err := inbox.NewReader(w.mem).Delete(context.Background(), w.box(w.fwd.Mailbox), []string{w.fwd.Message}); err != nil {
			t.Fatal(err)
		}
		if err := w.check(w.fwd); !errors.Is(err, errSourceChanged) {
			t.Fatalf("a forwarded message deleted: %v", err)
		}
		if n := w.reads() - before; n != 0 {
			t.Fatalf("%d claim reads for forwarded mail", n)
		}
	})
}

// T177's storage half, for the provider source: the person's delete of the
// Gmail message commits its mark and is cut before the raw object and the
// item go: the check reads the mark and answers the match changed; after
// the sweep's pass (the item and the mark gone), the same. A mark read
// that fails: ErrSourceUnavailable.
func TestT177StorageADeletionIsSeenFromItsMark(t *testing.T) {
	t.Run("the mark, the item still there", func(t *testing.T) {
		w := newStorageWorld(t)
		// The delete is cut once its mark is written: nothing of the
		// message itself is deleted.
		w.failing(func(s store.Step, _ string) error {
			if s == store.StepDeleteRaw {
				return errTransient
			}
			return nil
		})
		if _, err := inbox.NewReader(w.mem).Delete(context.Background(), w.pbox.Box, []string{w.gmail.Message}); err == nil {
			t.Fatal("the delete was not cut")
		}
		w.failing(nil)
		if gone, err := inbox.NewReader(w.mem).Gone(context.Background(), w.pbox.Box, w.gmail.Message); err != nil || !gone {
			t.Fatalf("no mark: %v %v", gone, err)
		}
		if _, err := inbox.NewReader(w.mem).Get(context.Background(), w.pbox.Box, w.gmail.Message); err != nil {
			t.Fatalf("the item is not still there: %v", err)
		}
		if err := w.check(w.gmail, w.fwd); !errors.Is(err, errSourceChanged) {
			t.Fatalf("a message marked deleted: %v", err)
		}
	})
	t.Run("after the sweep's pass", func(t *testing.T) {
		w := newStorageWorld(t)
		if _, err := inbox.NewReader(w.mem).Delete(context.Background(), w.pbox.Box, []string{w.gmail.Message}); err != nil {
			t.Fatal(err)
		}
		if err := w.mem.DeleteEntry(context.Background(), inbox.GonePartition, inbox.GoneKey(w.pbox.Box.MailboxID, w.gmail.Message)); err != nil {
			t.Fatal(err)
		}
		if err := w.check(w.gmail, w.fwd); !errors.Is(err, errSourceChanged) {
			t.Fatalf("a message swept: %v", err)
		}
	})
	t.Run("a mark read that fails", func(t *testing.T) {
		w := newStorageWorld(t)
		w.failing(failOn(store.StepRead, inbox.GoneKey(w.pbox.Box.MailboxID, "")))
		if err := w.check(w.gmail, w.fwd); !errors.Is(err, webhooks.ErrSourceUnavailable) || errors.Is(err, errSourceChanged) {
			t.Fatalf("a failed mark read: %v", err)
		}
	})
}

// The check's edges over real storage (ADR 0042, I5, J6): an empty match
// never stands; a mailbox the connection no longer covers, or a message
// that is not one, is a confirmed change, and a confirmed change wins over
// a source that could not be read; a mailbox that cannot be opened, a
// service with no sources, a check whose context ends, and an admission
// whose permit leaves less than its second are ErrSourceUnavailable, never
// a pass.
func TestTheSourceCheckEdges(t *testing.T) {
	ctx := context.Background()
	changed := func(t *testing.T, err error) {
		t.Helper()
		if !errors.Is(err, errSourceChanged) {
			t.Fatalf("not a confirmed change: %v", err)
		}
	}
	unchecked := func(t *testing.T, err error) {
		t.Helper()
		if !errors.Is(err, webhooks.ErrSourceUnavailable) || errors.Is(err, errSourceChanged) {
			t.Fatalf("not unavailable: %v", err)
		}
	}
	w := newStorageWorld(t)
	changed(t, w.check())
	other := w.gmail
	other.Mailbox = "mbx_" + strings.Repeat("z", 26)
	changed(t, w.check(w.fwd, other))
	bad := w.fwd
	bad.Message = "not a message"
	changed(t, w.check(bad))

	// A mailbox that cannot be opened now: unavailable; beside a message
	// confirmed gone, the change wins.
	mb := w.s.cfg.Mailboxes.(storageMailboxes)
	mb.fail[w.gmail.Mailbox] = errTransient
	unchecked(t, w.check(w.gmail, w.fwd))
	changed(t, w.check(w.gmail, bad))
	delete(mb.fail, w.gmail.Mailbox)

	// A context that ended: nothing passes.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	unchecked(t, w.s.checkSources(cctx, w.d, []webhooks.Cursor{w.gmail, w.fwd}))

	// An admission whose permit leaves less than admitSlack: unavailable,
	// nothing read.
	before := w.reads()
	unchecked(t, w.s.admitSources(ctx, w.d, []webhooks.Cursor{w.gmail}, time.Now().Add(admitSlack/2)))
	if w.reads() != before {
		t.Fatal("a claim read with no time left")
	}
	if err := w.s.admitSources(ctx, w.d, []webhooks.Cursor{w.gmail, w.fwd}, time.Now().Add(oauthFresh)); err != nil {
		t.Fatalf("an admission with its time: %v", err)
	}

	// No sources: nothing checked, nothing passed over, nothing told.
	none := &Service{cfg: w.s.cfg}
	none.cfg.Sources = nil
	unchecked(t, none.checkSources(ctx, w.d, []webhooks.Cursor{w.fwd}))
	if _, err := none.passedOver(ctx, w.box(w.fwd.Mailbox), w.fwd.Message); !errors.Is(err, errNoSources) {
		t.Fatalf("passed over with no sources: %v", err)
	}
	// A message that is not one is passed over as not found.
	if over, err := w.s.passedOver(ctx, w.box(w.fwd.Mailbox), "not a message"); err != nil || !over {
		t.Fatalf("a message that is not one: %v %v", over, err)
	}
}

// T142's storage half (ADR 0042, choice 7): the evaluation passes over a
// message the Gmail mailbox imported from its history, read from its
// stored origin through the Sources the image composes (inbox's Reader),
// and evaluates a live one and a forwarded one; an origin that cannot be
// read is an error, never a pass.
func TestT142StorageHistoryIsPassedOverFromItsOrigin(t *testing.T) {
	ctx := context.Background()
	w := newStorageWorld(t)
	past := w.importAs("18c2f0a1b2c3d4ff", realmbx.OriginHistory)
	gmail := w.box(w.gmail.Mailbox)
	for _, c := range []struct {
		box  inbox.Box
		id   string
		over bool
	}{{gmail, past.Message, true}, {gmail, w.gmail.Message, false}, {w.box(w.fwd.Mailbox), w.fwd.Message, false}} {
		if over, err := w.s.passedOver(ctx, c.box, c.id); err != nil || over != c.over {
			t.Fatalf("passed over %v, %v; want %v", over, err, c.over)
		}
	}
	w.failing(func(s store.Step, _ string) error {
		if s == store.StepRead {
			return errTransient
		}
		return nil
	})
	if _, err := w.s.passedOver(ctx, gmail, past.Message); err == nil || errors.Is(err, contracts.ErrNotFound) {
		t.Fatalf("an origin that cannot be read: %v", err)
	}
}
