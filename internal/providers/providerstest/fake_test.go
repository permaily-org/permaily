package providerstest

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
)

var at = time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

// The fake keeps the contract every adapter keeps, for each kind.
func TestTheFakeKeepsTheContract(t *testing.T) {
	for _, kind := range contracts.MailboxProviderKinds {
		t.Run(string(kind), func(t *testing.T) {
			Contract(t, Harness{Kind: kind, New: func(tb testing.TB) (providers.Adapter, providers.Credential, Mailbox) {
				f := NewFake(tb, kind)
				return f.Adapter(), f.Credential(), f
			}})
		})
	}
}

// recorder is a testing.TB that records what the fake fails instead of
// failing the test, so the fake's strictness itself is tested.
type recorder struct {
	testing.TB
	mu     sync.Mutex
	errors []string
}

func (r *recorder) Errorf(format string, args ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.errors = append(r.errors, format)
}

func (r *recorder) failed() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.errors)
}

func open(t *testing.T, f *Fake) providers.Source {
	t.Helper()
	s, err := f.Adapter().Open(context.Background(), f.Credential(), &Budget{})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// What no stored state excuses fails the test: two calls at once, two IMAP
// sessions, malformed occurrences, evidence out of its scope, a limit out
// of range, a Raw with no room, a credential of another kind.
func TestTheFakeIsStrict(t *testing.T) {
	ctx := context.Background()
	r := &recorder{TB: t}
	g := NewFake(r, contracts.MailboxGmail)
	s := open(t, g)
	o := g.Add(r, Message(1), at)
	if _, err := s.Raw(ctx, providers.Occurrence{Kind: contracts.MailboxGmail}, make([]byte, 10)); !errors.Is(err, providers.ErrInvalid) || r.failed() != 1 {
		t.Fatalf("a malformed occurrence: %v", err)
	}
	if _, err := s.Raw(ctx, o, nil); err == nil || r.failed() != 2 {
		t.Fatal("no room")
	}
	if _, err := s.Live(ctx, providers.LiveRequest{Scope: g.Scope(), Limit: providers.GmailHistoryMax + 1}); err == nil || r.failed() != 3 {
		t.Fatal("a limit out of range")
	}
	if _, err := s.Live(ctx, providers.LiveRequest{Scope: providers.Scope{Kind: contracts.MailboxGmail, Folder: "x"}, Limit: 1}); err == nil || r.failed() != 4 {
		t.Fatal("a scope of another shape")
	}
	if _, err := s.Evidence(ctx, g.Scope(), []providers.Occurrence{{Kind: contracts.MailboxOutlook, ID: "x"}}); err == nil || r.failed() != 5 {
		t.Fatal("evidence of another kind")
	}
	// Two calls at once.
	held, release := make(chan struct{}), make(chan struct{})
	g.Before = func(c Call) error {
		if c.Method == "raw" {
			close(held)
			<-release
		}
		return nil
	}
	done := make(chan error)
	go func() { _, err := s.Raw(ctx, o, make([]byte, 1<<10)); done <- err }()
	<-held
	if _, err := s.Baseline(ctx, g.Scope()); err == nil || r.failed() != 6 {
		t.Fatal("two calls at once")
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	g.Before = nil

	i := NewFake(r, contracts.MailboxIMAP)
	s1 := open(t, i)
	if _, err := i.Adapter().Open(ctx, i.Credential(), &Budget{}); err == nil || r.failed() != 7 {
		t.Fatal("two IMAP sessions")
	}
	inbox := i.Add(r, Message(2), at)
	if _, err := s1.Evidence(ctx, providers.Scope{Kind: contracts.MailboxIMAP, Folder: "Junk"}, []providers.Occurrence{inbox}); err == nil || r.failed() != 8 {
		t.Fatal("evidence out of its scope")
	}
	if _, err := i.Adapter().Open(ctx, g.Credential(), &Budget{}); err == nil || r.failed() != 9 {
		t.Fatal("another kind's credential")
	}
	_ = s1.Close()
	if _, err := s1.Folders(ctx); !errors.Is(err, providers.ErrClosed) || r.failed() != 9 {
		t.Fatalf("after close: %v", err)
	}
}

// A wrong IMAP password is refused at Open; Before fails a call with its
// error; a Graph continuation of another folder, or forged, is refused; a
// stale Gmail token too.
func TestTheFakeAnswersAsAProvider(t *testing.T) {
	ctx := context.Background()
	i := NewFake(t, contracts.MailboxIMAP)
	c := i.Credential()
	c.IMAP.AppPassword = providers.NewSecret("wrong")
	if _, err := i.Adapter().Open(ctx, c, &Budget{}); !errors.Is(err, providers.ErrAuthenticationFailed) {
		t.Fatalf("a wrong password: %v", err)
	}
	ended, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := i.Adapter().Open(ended, i.Credential(), &Budget{}); !errors.Is(err, context.Canceled) {
		t.Fatal("an ended context opens")
	}

	o := NewFake(t, contracts.MailboxOutlook)
	s := open(t, o)
	for n := range providers.GraphPageSize + 5 {
		o.Add(t, Message(n), at)
	}
	p, err := s.Live(ctx, providers.LiveRequest{Scope: o.Scope()})
	if err != nil || p.Done || len(p.Units) != 1 || len(p.Units[0].Changes) != providers.GraphPageSize {
		t.Fatalf("a round's first page: %+v %v", p, err)
	}
	other := providers.Scope{Kind: contracts.MailboxOutlook, Folder: GraphArchive}
	if _, err := s.Live(ctx, providers.LiveRequest{Scope: other, From: p.Next}); !errors.Is(err, providers.ErrContinuationRefused) {
		t.Fatalf("another folder's continuation: %v", err)
	}
	for _, forged := range []string{
		graphLink(GraphInbox, "skiptoken", "nope~1"), graphLink(GraphInbox, "deltatoken", "x"), graphLink(GraphInbox, "deltatoken", "999999999"),
		"https://graph.microsoft.com/v1.0/me/messages",
	} {
		if _, err := s.Live(ctx, providers.LiveRequest{Scope: o.Scope(), From: providers.Position{Link: forged}}); !errors.Is(err, providers.ErrContinuationRefused) {
			t.Errorf("%s: %v", forged, err)
		}
	}
	gone := providers.Scope{Kind: contracts.MailboxOutlook, Folder: "AQMkNowhere"}
	if _, err := s.Live(ctx, providers.LiveRequest{Scope: gone}); !errors.Is(err, providers.ErrNotFound) {
		t.Fatalf("a folder that is not there: %v", err)
	}
	stop := errors.New("stopped here")
	o.Before = func(Call) error { return stop }
	if _, err := s.Folders(ctx); !errors.Is(err, stop) {
		t.Fatal("Before's error")
	}
	o.Before = nil

	g := NewFake(t, contracts.MailboxGmail)
	gs := open(t, g)
	for n := range 3 {
		g.Add(t, Message(n), at)
	}
	page, err := gs.Live(ctx, providers.LiveRequest{Scope: g.Scope(), Limit: 1})
	if err != nil || page.Done {
		t.Fatalf("%+v %v", page, err)
	}
	if _, err := gs.Live(ctx, providers.LiveRequest{Scope: g.Scope(), From: providers.Position{PageToken: "nope~1"}, Limit: 1}); !errors.Is(err, providers.ErrInvalid) {
		t.Fatal("a token the fake did not issue")
	}
	if _, err := gs.Enumerate(ctx, providers.EnumerateRequest{Scope: g.Scope(), From: providers.Position{PageToken: page.Next.PageToken}, Limit: 1}); !errors.Is(err, providers.ErrInvalid) {
		t.Fatal("a history token used for a list")
	}
	// A wrong access token: Open sends nothing, the first request is refused.
	wrong := g.Credential()
	wrong.AccessToken = providers.NewSecret("x")
	ws, err := g.Adapter().Open(ctx, wrong, &Budget{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ws.Baseline(ctx, g.Scope()); !errors.Is(err, providers.ErrUnauthorized) {
		t.Fatal("a wrong token reads")
	}
}

// What each kind's played mailbox does with its state: Gmail's labels and
// pages, Graph's folders, moves and rounds, IMAP's folders, moves and
// UIDVALIDITY.
func TestTheFakesMailboxes(t *testing.T) {
	ctx := context.Background()

	t.Run("gmail", func(t *testing.T) {
		g := NewFake(t, contracts.MailboxGmail)
		s := open(t, g)
		base, _ := s.Baseline(ctx, g.Scope())
		sent := g.AddLabelled(Message(1), at, "SENT")
		self := g.AddLabelled(Message(2), at, "SENT", "INBOX")
		g.Relabel(self, "SENT", "INBOX", "STARRED")
		g.Delete(t, sent)
		var units []providers.Unit
		for from := base; ; {
			p, err := s.Live(ctx, providers.LiveRequest{Scope: g.Scope(), From: from, Limit: 2})
			if err != nil {
				t.Fatal(err)
			}
			units = append(units, p.Units...)
			if p.Done {
				if p.Head.HistoryID != base.HistoryID+4 {
					t.Fatalf("head %d", p.Head.HistoryID)
				}
				break
			}
			from = p.Next
		}
		kinds := []providers.ChangeKind{}
		for _, u := range units {
			kinds = append(kinds, u.Changes[0].Kind)
		}
		if len(units) != 4 || units[0].Changes[0].Class != providers.ClassExcluded || units[1].Changes[0].Class != providers.ClassIncluded ||
			kinds[2] != providers.ChangeChanged || kinds[3] != providers.ChangeRemoved {
			t.Fatalf("%+v", units)
		}
		if len(g.Calls()) == 0 || g.Requests() == 0 {
			t.Fatal("calls")
		}
	})

	t.Run("graph", func(t *testing.T) {
		o := NewFake(t, contracts.MailboxOutlook)
		s := open(t, o)
		sub := o.AddFolder(GraphJunk, "")
		lost := o.AddFolder("AQMkNotListed", "")
		l, err := s.Folders(ctx)
		if err != nil || l.ClassOf(sub) != providers.ClassExcluded || l.ClassOf(lost) != providers.ClassUnknown || l.ClassOf(GraphArchive) != providers.ClassIncluded {
			t.Fatalf("%+v %v", l, err)
		}
		o.MoveFolder(sub, GraphInbox)
		if l, _ = s.Folders(ctx); l.ClassOf(sub) != providers.ClassIncluded {
			t.Fatal("a folder moved out of junk")
		}
		m := o.AddTo(sub, Message(1), at)
		head := toHead(t, s, providers.Scope{Kind: contracts.MailboxOutlook, Folder: sub}, providers.Position{})
		o.Move(m, GraphArchive)
		p, err := s.Live(ctx, providers.LiveRequest{Scope: providers.Scope{Kind: contracts.MailboxOutlook, Folder: sub}, From: head})
		if err != nil || len(p.Units[0].Changes) != 1 || p.Units[0].Changes[0].Kind != providers.ChangeRemoved {
			t.Fatalf("a move out of the folder: %+v %v", p, err)
		}
		o.DeleteFolder(sub)
		if l, _ = s.Folders(ctx); l.ClassOf(sub) != providers.ClassUnknown {
			t.Fatal("a deleted folder is listed")
		}
		o.SetCapabilities(providers.Capabilities{})
		if o.Adapter().Capabilities().WellKnownIsEvidence {
			t.Fatal("capabilities")
		}
		e, err := s.Enumerate(ctx, providers.EnumerateRequest{Scope: providers.Scope{Kind: contracts.MailboxOutlook, Folder: GraphArchive}})
		if err != nil || !e.Done || len(e.Units[0].Changes) != 1 || e.Units[0].Changes[0].Kind != providers.ChangeAdded {
			t.Fatalf("an enumeration: %+v %v", e, err)
		}
	})

	t.Run("imap", func(t *testing.T) {
		i := NewFake(t, contracts.MailboxIMAP)
		s := open(t, i)
		i.AddFolder("Junk/Old", "")
		i.AddFolder("All Mail", `\All`)
		l, err := s.Folders(ctx)
		if err != nil || l.ClassOf("Junk/Old") != providers.ClassExcluded || l.ClassOf("All Mail") != providers.ClassNotRead || l.ClassOf("INBOX") != providers.ClassIncluded {
			t.Fatalf("%+v %v", l, err)
		}
		a := i.Add(t, Message(1), at)
		b := i.Move(a, "Archive")
		ev, err := s.Evidence(ctx, i.Scope(), []providers.Occurrence{a})
		if err != nil || ev[0].Fact != providers.FactNotFound || b.Folder != "Archive" {
			t.Fatalf("a move: %+v %v", ev, err)
		}
		i.AddFolder("Gone", "")
		g := i.AddTo("Gone", Message(2), at)
		i.DeleteFolder("Gone")
		gone := providers.Scope{Kind: contracts.MailboxIMAP, Folder: "Gone"}
		if ev, _ := s.Evidence(ctx, gone, []providers.Occurrence{g}); ev[0].Proof != providers.ProofNonexistent {
			t.Fatalf("a deleted folder: %+v", ev)
		}
		if _, err := s.Baseline(ctx, gone); !errors.Is(err, providers.ErrNotFound) {
			t.Fatal("a deleted folder's baseline")
		}
		if _, err := s.Raw(ctx, g, make([]byte, 100)); !errors.Is(err, providers.ErrNotFound) {
			t.Fatal("a deleted folder's message")
		}
		c := i.Add(t, Message(3), at)
		i.LosePosition(t)
		if ev, _ := s.Evidence(ctx, i.Scope(), []providers.Occurrence{c}); ev[0].Proof != providers.ProofGreaterValidity {
			t.Fatalf("a greater UIDVALIDITY: %+v", ev)
		}
		future := c
		future.UIDValidity += 1000
		if ev, _ := s.Evidence(ctx, i.Scope(), []providers.Occurrence{future}); ev[0].Fact != providers.FactNone || ev[0].Proof != providers.ReasonValidityDecreased {
			t.Fatalf("a smaller UIDVALIDITY: %+v", ev)
		}
		base, _ := s.Baseline(ctx, i.Scope())
		backfill, err := s.Enumerate(ctx, providers.EnumerateRequest{Scope: i.Scope(), From: providers.Position{UIDValidity: base.UIDValidity, UIDNext: 1}, Below: base.UIDNext, Limit: 1})
		if err != nil || len(backfill.Units) != 1 {
			t.Fatalf("an enumeration below the baseline: %+v %v", backfill, err)
		}
	})

	t.Run("raw too large", func(t *testing.T) {
		g := NewFake(t, contracts.MailboxGmail)
		s := open(t, g)
		o := g.Add(t, make([]byte, 100), at)
		if _, err := s.Raw(ctx, o, make([]byte, 99)); !errors.Is(err, providers.ErrTooLarge) {
			t.Fatal(err)
		}
		if got, err := s.Raw(ctx, o, make([]byte, 100)); err != nil || len(got.Body) != 100 || cap(got.Body) != 100 {
			t.Fatal(err)
		}
	})
}

// The fakes of the other seams.
func TestTheSmallFakes(t *testing.T) {
	ctx := context.Background()
	b := &Budget{}
	if err := b.Charge(ctx, 3); err != nil || b.Count() != 1 || b.Spent() != 3 {
		t.Fatal("budget")
	}
	ended, cancel := context.WithCancel(ctx)
	cancel()
	if err := b.Charge(ended, 1); !errors.Is(err, context.Canceled) || b.Count() != 1 {
		t.Fatal("an ended context is charged")
	}

	l := &IMAPLogin{
		List:     []providers.IMAPHost{{ID: "yahoo", Brand: "Yahoo", Host: "imap.mail.yahoo.com", FailureDomain: "yahoo"}},
		Accounts: map[string]string{"yahoo\x00a@yahoo.com": "pw"},
		Disabled: map[string]bool{"yahoo\x00off@yahoo.com": true},
	}
	acct := func(host, user, pw string) providers.IMAPAccount {
		return providers.IMAPAccount{Host: host, Username: user, AppPassword: providers.NewSecret(pw)}
	}
	if len(l.Hosts()) != 1 || l.Login(ctx, acct("yahoo", "a@yahoo.com", "pw"), b) != nil {
		t.Fatal("a login")
	}
	if !errors.Is(l.Login(ctx, acct("yahoo", "a@yahoo.com", "no"), b), providers.ErrAuthenticationFailed) ||
		!errors.Is(l.Login(ctx, acct("yahoo", "off@yahoo.com", ""), b), providers.ErrLoginDisabled) ||
		!errors.Is(l.Login(ctx, acct("gmail", "a", "pw"), b), providers.ErrInvalid) || l.Tries() != 3 {
		t.Fatal("refusals")
	}
	l.Err = providers.ErrUnavailable
	if !errors.Is(l.Login(ctx, acct("yahoo", "a@yahoo.com", "pw"), b), providers.ErrUnavailable) {
		t.Fatal("unreachable")
	}
	if !errors.Is(l.Login(ended, acct("yahoo", "a@yahoo.com", "pw"), b), context.Canceled) || l.Tries() != 4 {
		t.Fatal("an ended context logs in")
	}

	k := &Tokens{}
	k.Queue(TokenAnswer{Refreshed: providers.Refreshed{AccessToken: providers.NewSecret("a")}}, TokenAnswer{Err: providers.ErrInvalidGrant})
	r := providers.Refresh{Kind: contracts.MailboxOutlook, RefreshToken: providers.NewSecret("r"), Tenant: "t", Object: "o"}
	if got, err := k.Refresh(ctx, r, b); err != nil || got.AccessToken.Reveal() != "a" {
		t.Fatal("first")
	}
	if _, err := k.Refresh(ctx, r, b); !errors.Is(err, providers.ErrInvalidGrant) {
		t.Fatal("second")
	}
	if _, err := k.Refresh(ctx, r, b); !errors.Is(err, providers.ErrUnavailable) {
		t.Fatal("none queued")
	}
	if _, err := k.Refresh(ended, r, b); !errors.Is(err, context.Canceled) {
		t.Fatal("an ended context refreshes")
	}
	if asked := k.Asked(); len(asked) != 3 || !asked[0].HadToken || asked[0].Tenant != "t" {
		t.Fatalf("%+v", asked)
	}
}

// Revalidate gives one IMAP folder a greater UIDVALIDITY, its messages
// renumbered, the others unchanged; ExpireFolder makes one Graph folder's
// delta tokens unknown, the others' kept.
func TestTheFakesOneFolderResets(t *testing.T) {
	ctx := context.Background()
	t.Run("imap", func(t *testing.T) {
		f := NewFake(t, contracts.MailboxIMAP)
		f.AddFolder("Other", "")
		f.Add(t, Message(1), at)
		f.AddTo("Other", Message(2), at)
		s := open(t, f)
		inbox, _ := s.Baseline(ctx, f.Scope())
		other, _ := s.Baseline(ctx, providers.Scope{Kind: contracts.MailboxIMAP, Folder: "Other"})
		f.Revalidate("INBOX")
		if b, _ := s.Baseline(ctx, f.Scope()); b.UIDValidity <= inbox.UIDValidity {
			t.Fatalf("INBOX's epoch %d, was %d", b.UIDValidity, inbox.UIDValidity)
		}
		if b, _ := s.Baseline(ctx, providers.Scope{Kind: contracts.MailboxIMAP, Folder: "Other"}); b.UIDValidity != other.UIDValidity {
			t.Fatal("another folder's epoch changed")
		}
	})
	t.Run("graph", func(t *testing.T) {
		f := NewFake(t, contracts.MailboxOutlook)
		x := f.AddFolder("", "")
		s := open(t, f)
		head := func(folder string) providers.Position {
			t.Helper()
			for from := (providers.Position{}); ; {
				p, err := s.Enumerate(ctx, providers.EnumerateRequest{Scope: providers.Scope{Kind: contracts.MailboxOutlook, Folder: folder}, From: from, Limit: 10})
				if err != nil {
					t.Fatal(err)
				}
				if p.Done {
					return p.Head
				}
				from = p.Next
			}
		}
		inbox, other := head(GraphInbox), head(x)
		f.ExpireFolder(x)
		if _, err := s.Live(ctx, providers.LiveRequest{Scope: providers.Scope{Kind: contracts.MailboxOutlook, Folder: x}, From: other, Limit: 10}); !errors.Is(err, providers.ErrReset) {
			t.Fatalf("the expired folder's delta: %v", err)
		}
		if _, err := s.Live(ctx, providers.LiveRequest{Scope: providers.Scope{Kind: contracts.MailboxOutlook, Folder: GraphInbox}, From: inbox, Limit: 10}); err != nil {
			t.Fatalf("another folder's delta: %v", err)
		}
	})
}
