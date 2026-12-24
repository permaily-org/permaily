package mailboxes_test

import (
	"errors"
	"testing"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
)

var (
	gmailSubject   = providers.Subject{Kind: contracts.MailboxGmail, ID: "110248495921238986420"}
	outlookSubject = providers.Subject{Kind: contracts.MailboxOutlook, Tenant: "9188040d-6c67-4c5b-b112-36a304b66dad", Object: "00000000-0000-0000-66f3-3332eca7ea81"}
	imapSubject    = providers.Subject{Kind: contracts.MailboxIMAP, Host: "fastmail", ID: "me@fastmail.com"}
)

// openImage is an image that opened providers with the uses given for every
// kind; Outlook's switch as said.
func openImage(u providers.Uses, outlook bool) providers.Config {
	c := providers.Closed()
	c.Open, c.OutlookOpen, c.GoogleClientID = true, outlook, "client.apps.googleusercontent.com"
	for k := range c.Uses {
		c.Uses[k] = u
	}
	return c
}

func (w *world) provider(t *testing.T, e *enclave, account string, s providers.Subject) string {
	t.Helper()
	id, err := mailboxes.MakeProviderRecord(ctx, e.Service, account, s)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// T84 (the storage half) and the access table's column (ADR 0042, "The
// owner's legal gate", G7): with a use closed, AccessModel and a
// connection's read of a provider mailbox are refused source_closed before
// anything of it is read, the person's own list, read, download, plain
// search and delete are not, and the model's bit travels with the box; a
// forwarding mailbox is as before.
func TestT84TheAccessTablesColumn(t *testing.T) {
	w := newWorld(t)
	e := w.enclave() // dormant: every use closed
	me := caller("acc_me", w.clock)
	fwd := e.mustCreate(t, me)
	gmail := w.provider(t, e, me.Account, gmailSubject)
	own := []mailboxes.Access{mailboxes.AccessListMessages, mailboxes.AccessReadMessage, mailboxes.AccessDownload, mailboxes.AccessSearch, mailboxes.AccessDeleteMessages}
	for _, a := range own {
		b, err := e.Open(ctx, me, gmail, a)
		if err != nil || b.MailboxID != gmail || len(b.Key) == 0 || !b.ModelClosed {
			t.Fatalf("the person's own access %d: %+v %v", a, b.ModelClosed, err)
		}
	}
	if _, err := e.Open(ctx, me, gmail, mailboxes.AccessModel); !errors.Is(err, contracts.ErrSourceClosed) {
		t.Fatalf("the model: %v", err)
	}
	if _, err := e.OpenForConnection(ctx, me.Account, gmail); !errors.Is(err, contracts.ErrSourceClosed) {
		t.Fatalf("a connection: %v", err)
	}
	for _, a := range append(own, mailboxes.AccessModel, mailboxes.AccessConnection) {
		b, err := e.Open(ctx, me, fwd.ID, a)
		if err != nil || b.ModelClosed {
			t.Fatalf("forwarding, access %d: %+v %v", a, b.ModelClosed, err)
		}
	}
	// The standing first, as for any access: a closing account's connection
	// is account_closing, terms not agreed refuse the model as a search.
	w.accounts.Set(me.Account, mailboxes.Standing{Closing: true, TermsAgreed: true})
	if _, err := e.OpenForConnection(ctx, me.Account, gmail); !errors.Is(err, contracts.ErrAccountClosing) {
		t.Fatalf("closing: %v", err)
	}
	w.accounts.Set(me.Account, mailboxes.Standing{})
	for _, id := range []string{gmail, fwd.ID} {
		if _, err := e.Open(ctx, me, id, mailboxes.AccessModel); !errors.Is(err, contracts.ErrTermsChanged) {
			t.Fatalf("terms not agreed: %v", err)
		}
	}
	w.accounts.Set(me.Account, mailboxes.Standing{TermsAgreed: true})

	// The two bits are independent (G7).
	for _, c := range []struct {
		uses                  providers.Uses
		modelOpen, vendorOpen bool
	}{
		{providers.Uses{}, false, false},
		{providers.Uses{Model: true}, true, false},
		{providers.Uses{Vendors: true}, false, true},
		{providers.Uses{Model: true, Vendors: true, DKIM: true}, true, true},
	} {
		w.providers = openImage(c.uses, true)
		o := w.enclave()
		b, err := o.Open(ctx, me, gmail, mailboxes.AccessModel)
		if c.modelOpen != (err == nil) || (err != nil && !errors.Is(err, contracts.ErrSourceClosed)) || (err == nil && b.ModelClosed) {
			t.Fatalf("%+v, the model: %v", c.uses, err)
		}
		b, err = o.OpenForConnection(ctx, me.Account, gmail)
		if c.vendorOpen != (err == nil) || (err != nil && !errors.Is(err, contracts.ErrSourceClosed)) || (err == nil && b.ModelClosed == c.modelOpen) {
			t.Fatalf("%+v, a connection: %+v %v", c.uses, b.ModelClosed, err)
		}
	}
}

// T198's uses and T197's: Outlook's uses stay closed while its switch is
// off, whatever the configuration's uses say, as do every kind's while the
// barrier is closed; Gmail and IMAP beside it are open.
func TestOutlooksUsesWhileItsSwitchIsOff(t *testing.T) {
	w := newWorld(t)
	e := w.enclave()
	me := caller("acc_me", w.clock)
	outlook := w.provider(t, e, me.Account, outlookSubject)
	imap := w.provider(t, e, me.Account, imapSubject)
	all := providers.Uses{Model: true, Vendors: true, DKIM: true}
	w.providers = openImage(all, false)
	o := w.enclave()
	if _, err := o.OpenForConnection(ctx, me.Account, outlook); !errors.Is(err, contracts.ErrSourceClosed) {
		t.Fatalf("outlook, a connection: %v", err)
	}
	if _, err := o.Open(ctx, me, outlook, mailboxes.AccessModel); !errors.Is(err, contracts.ErrSourceClosed) {
		t.Fatalf("outlook, the model: %v", err)
	}
	if b, err := o.Open(ctx, me, outlook, mailboxes.AccessReadMessage); err != nil || !b.ModelClosed {
		t.Fatalf("outlook, the person's read: %v", err)
	}
	if b, err := o.OpenForConnection(ctx, me.Account, imap); err != nil || b.ModelClosed {
		t.Fatalf("imap: %v", err)
	}
	// A barrier closed with uses that say open: closed.
	w.providers = openImage(all, true)
	w.providers.Open = false
	if _, err := w.enclave().OpenForConnection(ctx, me.Account, imap); !errors.Is(err, contracts.ErrSourceClosed) {
		t.Fatalf("a closed barrier: %v", err)
	}
}
