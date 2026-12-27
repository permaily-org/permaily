package httpapi_test

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/httpapi"
	pv "github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
)

// The connect-time reservation (ADR 0042, "Memory": four at once, outside
// the poller's slots): a callback exchanges its code, and an IMAP connect
// or reconnect logs in, only once it holds one, and gives it back when the
// request's work ends; a reservation refused answers provider_failed
// before anything of the provider is read.
func TestConnectHoldsAReservation(t *testing.T) {
	var held, taken atomic.Int64
	refuse := atomic.Bool{}
	reserve := func(o *pv.Config, c *httpapi.ConnectConfig) {
		c.Reserve = func(context.Context) (func(), error) {
			if refuse.Load() {
				return nil, errors.New("no reservation")
			}
			held.Add(1)
			taken.Add(1)
			return func() { held.Add(-1) }, nil
		}
	}
	w := newConnectWorld(t, reserve)
	b := w.browser(w.signIn("acc_1", "ses_1"))

	// Refused: the callback consumes its trip and exchanges nothing.
	refuse.Store(true)
	answer, err := w.played.Authorize(contracts.MailboxGmail, b.start(contracts.ConnectStart{Provider: contracts.MailboxGmail, HistoryDays: 30}), gmailAda)
	if err != nil {
		t.Fatal(err)
	}
	if to, _ := b.back(answer); to != "/mailboxes#connect_error=provider_failed" {
		t.Fatal(to)
	}
	if n := w.played.Count("oauth2.googleapis.com", "/token"); n != 0 || w.prov.madeCount() != 0 || taken.Load() != 0 {
		t.Fatalf("exchanged %d, made %d, taken %d", n, w.prov.madeCount(), taken.Load())
	}
	imap := `{"host":"fastmail","username":"Ada@fastmail.com","app_password":"app-password-1","history_days":30}`
	if got := connectCode(t, b.do(http.MethodPost, "/api/v1/mailboxes/connect/imap", imap, true)); got != "provider_failed" || w.imap.Tries() != 0 {
		t.Fatalf("%s, tried %d", got, w.imap.Tries())
	}

	// Held: each request takes one and gives it back.
	refuse.Store(false)
	if to := b.connect(contracts.MailboxGmail, gmailAda, contracts.ConnectStart{HistoryDays: 30}); w.prov.madeCount() != 1 {
		t.Fatal(to)
	}
	if resp := b.do(http.MethodPost, "/api/v1/mailboxes/connect/imap", imap, true); resp.StatusCode != http.StatusCreated {
		t.Fatal(resp.StatusCode, connectCode(t, resp))
	}
	if taken.Load() != 2 || held.Load() != 0 {
		t.Fatalf("taken %d, held %d", taken.Load(), held.Load())
	}
}

// T71 at the routes: an image composed dormant (providers.open false, its
// connect configuration whole) answers providers_closed to the callback
// too, even with a trip entry and its cookie in place (one an open image
// began before a rollback): it consumes nothing, exchanges nothing, makes
// nothing.
func TestT71TheDormantCallbackConsumesNothing(t *testing.T) {
	w := newConnectWorld(t)
	b := w.browser(w.signIn("acc_1", "ses_1"))
	answer, err := w.played.Authorize(contracts.MailboxGmail, b.start(contracts.ConnectStart{Provider: contracts.MailboxGmail, HistoryDays: 30}), gmailAda)
	if err != nil {
		t.Fatal(err)
	}
	dormant := *w.cfg
	dormant.Providers.Open = false
	w.h = w.handler(&dormant)
	if to, _ := b.back(answer); to != "/mailboxes#connect_error=providers_closed" {
		t.Fatal(to)
	}
	if w.trips() != 1 || w.played.Count("oauth2.googleapis.com", "/token") != 0 || w.prov.madeCount() != 0 {
		t.Fatalf("trips %d, made %d", w.trips(), w.prov.madeCount())
	}
	// The same trip, back on the open image, still ends.
	w.h = w.handler(w.cfg)
	if to, _ := b.back(answer); !strings.HasPrefix(to, "/mailboxes/mbx_") {
		t.Fatal(to)
	}
}

// T71's malformed half: in a dormant image every connect route answers
// providers_closed before it reads anything of what it was sent, so a
// malformed body or callback answers as a well-formed one does; the
// session is still checked first, and nothing is made.
func TestT71TheDormantRoutesReadNoPayload(t *testing.T) {
	w := newConnectWorld(t)
	dormant := *w.cfg
	dormant.Providers.Open = false
	w.h = w.handler(&dormant)
	b := w.browser(w.signIn("acc_1", "ses_1"))
	for path, body := range map[string]string{
		"/api/v1/mailboxes/connect/start":        `not json`,
		"/api/v1/mailboxes/connect/imap":         `{"host":`,
		"/api/v1/mailboxes/mbx_x/reconnect/imap": `[]`,
	} {
		for _, payload := range []string{body, `{}`, `{"provider":"gmail","history_days":30}`} {
			if got := connectCode(t, b.do(http.MethodPost, path, payload, true)); got != "providers_closed" {
				t.Errorf("%s %q: %s", path, payload, got)
			}
		}
	}
	for _, q := range []string{"", "state=short", "code=c&code=d&state=" + strings.Repeat("a", 43), "error=x&code=c&state=" + strings.Repeat("a", 43), "state=" + strings.Repeat("a", 43) + "&code=c"} {
		resp := b.do(http.MethodGet, httpapi.MailConnectCallback+"?"+q, "", false)
		if to := resp.Header.Get("Location"); resp.StatusCode != http.StatusSeeOther || to != "/mailboxes#connect_error=providers_closed" {
			t.Errorf("callback %q: %d %s", q, resp.StatusCode, to)
		}
	}
	// Without a session, the session's refusal comes first.
	anon := w.browser("")
	if resp := anon.do(http.MethodPost, "/api/v1/mailboxes/connect/start", `not json`, true); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("signed out: %d", resp.StatusCode)
	}
	if w.trips() != 0 || w.imap.Tries() != 0 || w.prov.madeCount() != 0 {
		t.Fatal("something was made")
	}
}

// An IMAP trial login, at a connection and at a reconnection, takes one of
// its failure domain's sessions (ADR 0042, G16; providersync's IMAPTrial)
// before it dials, and gives it back; refused, it answers provider_failed
// and tries nothing.
func TestTheIMAPTrialTakesASession(t *testing.T) {
	var asked []string
	var held atomic.Int64
	busy := atomic.Bool{}
	trial := func(o *pv.Config, c *httpapi.ConnectConfig) {
		c.IMAPTrial = func(_ context.Context, host string) (func(), error) {
			asked = append(asked, host)
			if busy.Load() {
				return nil, pv.ErrBusy
			}
			held.Add(1)
			return func() { held.Add(-1) }, nil
		}
	}
	w := newConnectWorld(t, trial)
	b := w.browser(w.signIn("acc_1", "ses_1"))
	imap := `{"host":"fastmail","username":"Ada@fastmail.com","app_password":"app-password-1","history_days":30}`
	busy.Store(true)
	if got := connectCode(t, b.do(http.MethodPost, "/api/v1/mailboxes/connect/imap", imap, true)); got != "provider_failed" || w.imap.Tries() != 0 {
		t.Fatalf("busy: %s, tried %d", got, w.imap.Tries())
	}
	busy.Store(false)
	resp := b.do(http.MethodPost, "/api/v1/mailboxes/connect/imap", imap, true)
	if resp.StatusCode != http.StatusCreated {
		t.Fatal(resp.StatusCode, connectCode(t, resp))
	}
	if len(asked) != 2 || asked[0] != "fastmail" || held.Load() != 0 || w.imap.Tries() != 1 {
		t.Fatalf("asked %v, held %d, tried %d", asked, held.Load(), w.imap.Tries())
	}
	// A reconnection's login takes one too, and logs in only once it does.
	m := decodeBody[contracts.Mailbox](t, resp)
	subject := pv.Subject{Kind: contracts.MailboxIMAP, Host: "fastmail", ID: "ada@fastmail.com"}
	imp := &fakeImporter{boxes: map[string]mailboxes.ProviderBox{m.ID: {Account: "acc_1", Kind: contracts.MailboxIMAP, Subject: subject}}}
	w.rebuild(func(c *httpapi.ConnectConfig) {
		c.IMAPAccounts = httpapi.GrantIMAPAccounts{Importer: imp, Grants: fakeGrants{w.prov}}
	}, nil)
	w.imap.Accounts["fastmail\x00Ada@fastmail.com"] = "app-password-2"
	busy.Store(true)
	if got := connectCode(t, b.do(http.MethodPost, "/api/v1/mailboxes/"+m.ID+"/reconnect/imap", `{"app_password":"app-password-2"}`, true)); got != "provider_failed" || w.imap.Tries() != 1 {
		t.Fatalf("busy at a reconnection: %s, tried %d", got, w.imap.Tries())
	}
	if len(asked) != 3 || asked[2] != "fastmail" || held.Load() != 0 {
		t.Fatalf("asked %v, held %d", asked, held.Load())
	}
}
