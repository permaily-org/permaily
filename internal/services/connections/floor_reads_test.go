package connections

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/inbox"
	"github.com/permaily-org/permaily/internal/services/receipts"
	"github.com/permaily-org/permaily/internal/services/webhooks"
	"github.com/permaily-org/permaily/internal/store"
	"github.com/permaily-org/permaily/internal/webhook"
)

// T82 (ADR 0042, E12): a provider mailbox whose vendor use the image
// closes (OpenForConnection refuses source_closed) gives a connection
// nothing: its search skips it and goes on with the others, its read and
// its attachments answer not found, recorded as withheld (refused outside
// the connection's scope, as for a mailbox it does not cover), and the
// consent preview shows it withheld (source_closed), writing no receipt.
// MCP's tools call the same service (internal/mcpapi), so they give
// nothing of it either.
func TestT82AMailboxClosedToVendorsGivesNothing(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	s := w.enclave()
	x := w.ask(claudeCode)
	x.scope = "mail.sender mail.subject mail.body mail.attachments"
	tok := w.connectAll(s, w.person(accountA), x)
	g := w.grant(s, x, tok.AccessToken)
	w.mbx.mu.Lock()
	w.mbx.closed = map[string]bool{mailboxID(1): true}
	w.mbx.mu.Unlock()

	page, rel, err := s.Search(ctx, g, contracts.VendorSearch{})
	if err != nil {
		t.Fatalf("a search with one mailbox closed: %v", err)
	}
	rel.Finish(true)
	if len(page.Messages) != 1 || page.Messages[0].ID != mailboxID(2)+".m100" {
		t.Fatalf("the other mailbox's mail: %+v", page.Messages)
	}

	before := len(w.rcpt.of(receipts.KindRefused))
	if _, _, err := s.Read(ctx, g, mailboxID(1)+".m001"); !errors.Is(err, contracts.ErrNotFound) {
		t.Fatalf("a read of the closed mailbox: %v", err)
	}
	if _, _, err := s.Attachment(ctx, g, mailboxID(1)+".m001", 0); !errors.Is(err, contracts.ErrNotFound) {
		t.Fatalf("an attachment of the closed mailbox: %v", err)
	}
	refused := w.rcpt.of(receipts.KindRefused)[before:]
	if len(refused) != 2 {
		t.Fatalf("%d refusals recorded", len(refused))
	}
	for _, r := range refused {
		if r.Refused == nil || r.Refused.Reason != receipts.RefusedOutsideScope || r.Refused.Mailbox != mailboxID(1) {
			t.Fatalf("not recorded withheld: %+v", r.Refused)
		}
	}
	if n := len(w.rcpt.of(receipts.KindRead)) + len(w.rcpt.of(receipts.KindAttachment)); n != 0 {
		t.Fatalf("%d receipts of mail given", n)
	}

	p := w.person(accountA)
	req := w.start(s, p, w.ask(claudeCode))
	all := w.rcpt.count()
	if _, err := s.Preview(ctx, p, req.ID, contracts.ConsentPreview{Draft: req.Draft, Mailbox: mailboxID(1), AskModel: true}); !errors.Is(err, contracts.ErrSourceClosed) {
		t.Fatalf("the preview of the closed mailbox: %v", err)
	}
	if w.rcpt.count() != all {
		t.Fatal("the preview wrote a receipt")
	}
}

// T83 (ADR 0042, E12): webhooks. Candidate selection skips a provider
// mailbox whose vendor use is closed, and the connection's other mailboxes
// go on; work queued while it was open is not sent once it is closed,
// because the recheck before every send opens through OpenForConnection.
func TestT83WebhooksSkipAMailboxClosedToVendors(t *testing.T) {
	t.Run("selection", func(t *testing.T) {
		w := newQueueWorld(t)
		c := w.newMail()
		w.rollback(c.mbx[0])
		w.deliver(c, 0, 61)
		w.passes(2)
		if len(w.sent()) != 0 {
			t.Fatal("told mail of a closed mailbox")
		}
		w.deliver(c, 1, 62)
		w.passes(2)
		if got := w.sent(); len(got) != 1 || !got[0].Since.Equal(w.at(62)) {
			t.Fatalf("the open mailbox's notice: %+v", got)
		}
	})
	t.Run("queued while open", func(t *testing.T) {
		w := newQueueWorld(t)
		c := w.newMail()
		w.deliver(c, 0, 61)
		w.calls.mu.Lock()
		w.calls.script = []webhook.Outcome{webhook.OutcomeStatus}
		w.calls.mu.Unlock()
		w.pass()
		got := w.sent()
		if len(got) != 1 {
			t.Fatalf("the first attempt: %+v", got)
		}
		w.rollback(c.mbx[0])
		w.retry()
		w.within(webhook.MinInterval, 10*webhook.MinInterval)
		if got := w.sent(); len(got) != 1 {
			t.Fatalf("queued work sent once closed: %+v", got)
		}
	})
}

// T141 (ADR 0042, G7, choice 39): the model and vendor bits of a provider
// kind are independent. With vendors open and the model closed (the box
// opened with ModelClosed), every path that installs an Asker (a
// connection's search, read and attachment, the consent preview with the
// model, and webhook candidate evaluation) calls the discloser for that box
// with none, as without an Asker, so whatever needs the model is held and
// the model is never asked, while plain parts leave and the connection's
// other mailbox keeps its Asker; with both open the box keeps it too; with
// vendors closed (and with both closed) the mailbox is withheld, T82.
func TestT141TheModelBitTravelsWithTheBox(t *testing.T) {
	ctx := context.Background()
	for _, modelOpen := range []bool{false, true} {
		t.Run(map[bool]string{false: "model closed", true: "both open"}[modelOpen], func(t *testing.T) {
			w := newWorld(t)
			cfg := w.config(&store.Anchored{Records: w.mem, Commits: w.commits, Strict: true, Now: w.clock.now})
			cfg.Asker = modelAsker{}
			s, err := New(cfg)
			if err != nil {
				t.Fatal(err)
			}
			w.mbx.mu.Lock()
			w.mbx.modelClosed = map[string]bool{mailboxID(1): !modelOpen}
			w.mbx.mu.Unlock()
			x := w.ask(claudeCode)
			x.scope = "mail.sender mail.subject mail.body mail.attachments"
			tok := w.connectAll(s, w.person(accountA), x)
			g := w.grant(s, x, tok.AccessToken)
			w.disc.mu.Lock()
			w.disc.askings = nil
			w.disc.mu.Unlock()

			page, rel, err := s.Search(ctx, g, contracts.VendorSearch{})
			if err != nil {
				t.Fatal(err)
			}
			rel.Finish(false)
			if len(page.Messages) == 0 {
				t.Fatal("plain parts did not leave")
			}
			if _, rel, err := s.Read(ctx, g, mailboxID(1)+".m001"); err != nil {
				t.Fatal(err)
			} else {
				rel.Finish(false)
			}
			if _, rel, err := s.Attachment(ctx, g, mailboxID(1)+".m001", 0); err != nil {
				t.Fatal(err)
			} else {
				rel.Finish(false)
			}
			p := w.person(accountA)
			req := w.start(s, p, w.ask(claudeCode))
			all := w.rcpt.count()
			if _, err := s.Preview(ctx, p, req.ID, contracts.ConsentPreview{Draft: req.Draft, Mailbox: mailboxID(1), AskModel: true}); err != nil {
				t.Fatal(err)
			}
			if w.rcpt.count() != all {
				t.Fatal("the preview wrote a receipt")
			}
			w.disc.mu.Lock()
			asked := slices.Clone(w.disc.askings)
			w.disc.mu.Unlock()
			var one, two int
			for _, a := range asked {
				switch a.mailbox {
				case mailboxID(1):
					one++
					if a.ok != modelOpen {
						t.Fatalf("a call for the provider mailbox carried an Asker: %v (model open: %v)", a.ok, modelOpen)
					}
				case mailboxID(2):
					two++
					if !a.ok {
						t.Fatal("the forwarding mailbox lost its Asker")
					}
				}
			}
			if one < 4 || two == 0 {
				t.Fatalf("%d calls for the provider mailbox, %d for the other", one, two)
			}
		})
	}
	t.Run("webhook evaluation", func(t *testing.T) {
		w := newQueueWorld(t, func(c *Config) { c.Asker = modelAsker{} })
		c := w.newMail()
		w.mbx.mu.Lock()
		w.mbx.modelClosed = map[string]bool{c.mbx[0]: true}
		w.mbx.mu.Unlock()
		w.deliver(c, 0, 61)
		w.deliver(c, 1, 62)
		w.disc.mu.Lock()
		w.disc.askings = nil
		w.disc.mu.Unlock()
		if _, err := w.e.s.Pending(ctx, c.id, webhooks.Progress{Cursor: webhooks.Cursor{Received: w.at(60)}}); err != nil {
			t.Fatal(err)
		}
		w.disc.mu.Lock()
		asked := slices.Clone(w.disc.askings)
		w.disc.mu.Unlock()
		var evaluated int
		for _, a := range asked {
			if a.mailbox == c.mbx[0] && a.ok {
				t.Fatal("the provider mailbox's evaluation carried an Asker")
			}
			if a.mailbox == c.mbx[1] && a.ok {
				evaluated++
			}
		}
		if evaluated == 0 {
			t.Fatal("the forwarding mailbox's evaluation lost its Asker")
		}
	})
}

// failingAsker is a model that fails the test on any call.
type failingAsker struct{ t *testing.T }

func (a failingAsker) Ask(context.Context, *inbox.Question) (*inbox.Asked, error) {
	a.t.Error("the model was asked")
	return nil, contracts.ErrModelUnavailable
}

// T116 (ADR 0042, E12), pull request 1's half: every method of the
// connections service and of its webhooks' side, over a provider mailbox in
// an image with its model and vendor uses closed, with a model that fails
// on any call and a webhook egress that fails on any request: nothing of
// the mailbox is given, nothing asked, nothing sent. A method added to
// either interface without a case here fails it. The routes on the mux and
// MCP's tools over the composed image are pull request 9's half.
func TestT116EveryMethodWithBothUsesClosed(t *testing.T) {
	ctx := context.Background()
	w := newQueueWorld(t, func(c *Config) { c.Asker = failingAsker{t} })
	w.calls.mu.Lock()
	w.calls.script = nil
	w.calls.mu.Unlock()
	c := w.newMail()
	closed := c.mbx[0]
	w.mbx.mu.Lock()
	w.mbx.closed = map[string]bool{closed: true}
	w.mbx.modelClosed = map[string]bool{closed: true}
	w.mbx.mu.Unlock()
	a := w.deliver(c, 0, 61)
	g := w.grant(w.e.s, c.ask, c.tok.AccessToken)
	s := w.e.s
	account := w.accountOf(w.e, c.id)
	p := w.person(account)

	cases := map[string]func(t *testing.T){
		"Info": func(t *testing.T) {
			if _, err := s.Info(ctx, g); err != nil {
				t.Fatal(err)
			}
		},
		"Search": func(t *testing.T) {
			page, rel, err := s.Search(ctx, g, contracts.VendorSearch{})
			if err != nil {
				t.Fatal(err)
			}
			rel.Finish(false)
			for _, m := range page.Messages {
				if strings.HasPrefix(m.ID, closed+".") {
					t.Fatalf("searched %s", m.ID)
				}
			}
		},
		"Read": func(t *testing.T) {
			if _, _, err := s.Read(ctx, g, closed+"."+a.Message); !errors.Is(err, contracts.ErrNotFound) {
				t.Fatal(err)
			}
		},
		"Attachment": func(t *testing.T) {
			if _, _, err := s.Attachment(ctx, g, closed+"."+a.Message, 0); err == nil {
				t.Fatal("an attachment of the closed mailbox")
			}
		},
		"Preview": func(t *testing.T) {
			req := w.start(s, p, w.ask(claudeCode))
			d := req.Draft
			d.Mailboxes = []string{closed}
			if _, err := s.Preview(ctx, p, req.ID, contracts.ConsentPreview{Draft: d, Mailbox: closed, AskModel: true}); !errors.Is(err, contracts.ErrSourceClosed) {
				t.Fatal(err)
			}
		},
		"Pending": func(t *testing.T) {
			e, err := s.Pending(ctx, c.id, webhooks.Progress{Cursor: webhooks.Cursor{Received: w.at(60)}})
			if err != nil || e.Match != nil {
				t.Fatalf("%+v %v", e, err)
			}
		},
		"Recheck": func(t *testing.T) {
			sub, err := s.Subscription(ctx, c.id)
			if err != nil {
				t.Fatal(err)
			}
			if ok, err := s.Recheck(ctx, c.id, webhooks.Match{Basis: sub.Basis, Messages: []webhooks.Cursor{a}}); ok || err != nil {
				t.Fatalf("%v %v", ok, err)
			}
		},
		"Admit": func(t *testing.T) {
			sub, _, err := s.Admit(ctx, c.id, &webhooks.Match{Messages: []webhooks.Cursor{a}})
			if err != nil || sub.Calls {
				t.Fatalf("%+v %v", sub, err)
			}
		},
		"queue": func(t *testing.T) {
			w.within(10*time.Second, 5*time.Minute)
			if n := len(w.calls.all()); n != 0 {
				t.Fatalf("%d webhook calls", n)
			}
		},
	}
	// The methods that read no mail of any mailbox: the authorization
	// server's, the person's list, and what the webhooks' side reads of a
	// connection's record alone.
	mailless := []string{
		"Start", "Decide", "List", "Get", "Revoke", "RevokeDevice", "Renew", "Push", "Token", "RevokeToken", "Check", "Refuse", "Refused",
		"Subscription", "Webhooks", "Stop",
	}
	for _, it := range []reflect.Type{reflect.TypeFor[API](), reflect.TypeFor[webhooks.Connections]()} {
		for i := range it.NumMethod() {
			name := it.Method(i).Name
			if _, ok := cases[name]; !ok && !slices.Contains(mailless, name) {
				t.Errorf("%s.%s has no case", it.Name(), name)
			}
		}
	}
	for name, run := range cases {
		t.Run(name, run)
	}
	for _, x := range w.disc.askings {
		if x.mailbox == closed {
			t.Fatal("the closed mailbox was read")
		}
	}
}
