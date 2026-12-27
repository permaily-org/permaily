package httpapi_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/httpapi"
	pv "github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/oauth"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
)

// TestReconnectIMAPHoldsTheTestSubjects: the IMAP reconnect checks the
// subject against the test subjects after its login and before anything is
// written, as the first connection and the OAuth reconnects do (choice 33,
// T117; the security review's first P2).
func TestReconnectIMAPHoldsTheTestSubjects(t *testing.T) {
	other := pv.Subject{Kind: contracts.MailboxIMAP, Host: "fastmail", ID: "other@fastmail.com"}
	for _, tc := range []struct {
		name     string
		staging  bool
		subjects []pv.Subject
	}{
		{"a subject removed from the staging list", true, []pv.Subject{other}},
		{"an empty staging list", true, nil},
		{"a list compiled outside staging", false, []pv.Subject{other}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newConnectWorld(t)
			b := w.browser(w.signIn("acc_1", "ses_1"))
			m := decodeBody[contracts.Mailbox](t, b.do(http.MethodPost, "/api/v1/mailboxes/connect/imap", imapBody, true))
			subject := pv.Subject{Kind: contracts.MailboxIMAP, Host: "fastmail", ID: "ada@fastmail.com"}
			imp := &fakeImporter{boxes: map[string]mailboxes.ProviderBox{m.ID: {Account: "acc_1", Kind: contracts.MailboxIMAP, Subject: subject}}}
			w.rebuild(func(c *httpapi.ConnectConfig) {
				c.IMAPAccounts = httpapi.GrantIMAPAccounts{Importer: imp, Grants: fakeGrants{w.prov}}
				c.Staging = tc.staging
				c.Providers.TestSubjects = tc.subjects
			}, nil)
			w.imap.Accounts["fastmail\x00Ada@fastmail.com"] = "app-password-2"
			tries := w.imap.Tries()
			resp := b.do(http.MethodPost, "/api/v1/mailboxes/"+m.ID+"/reconnect/imap", `{"app_password":"app-password-2"}`, true)
			if code := connectCode(t, resp); code != "provider_failed" {
				t.Fatalf("%d %s", resp.StatusCode, code)
			}
			if g := w.prov.grants[m.ID]; g.Version != 0 || g.IMAP.AppPassword.Reveal() != "app-password-1" {
				t.Fatalf("the grant was written: version %d", g.Version)
			}
			if w.imap.Tries() != tries+1 {
				t.Fatalf("the login was not tried first: %d", w.imap.Tries()-tries)
			}
		})
	}
}

// TestConnectBodiesEndWithTheirValue: every new route's body is one JSON
// value and nothing after it, within its bound, read before any side effect
// (the security review's second P2).
func TestConnectBodiesEndWithTheirValue(t *testing.T) {
	pad := strings.Repeat(" ", 5<<10)
	tails := map[string]string{
		"a trailing object":           `{"extra":1}`,
		"garbage":                     `garbage`,
		"whitespace past the bound":   pad,
		"a second value after spaces": "  []",
	}
	for name, tail := range tails {
		t.Run(name, func(t *testing.T) {
			w := newConnectWorld(t)
			b := w.browser(w.signIn("acc_1", "ses_1"))
			seen := len(w.played.Seen())
			for path, body := range map[string]string{
				"/api/v1/mailboxes/connect/start": newGmail,
				"/api/v1/mailboxes/connect/imap":  imapBody,
			} {
				resp := b.do(http.MethodPost, path, body+tail, true)
				if code := connectCode(t, resp); code != "invalid_body" || len(resp.Header.Values("Set-Cookie")) != 0 {
					t.Fatalf("%s: %d %s", path, resp.StatusCode, code)
				}
			}
			if w.trips() != 0 || b.mailCookie() != "" || w.imap.Tries() != 0 || w.prov.madeCount() != 0 || len(w.played.Seen()) != seen {
				t.Fatalf("a side effect: trips %d, tries %d, made %d", w.trips(), w.imap.Tries(), w.prov.madeCount())
			}
			// The reconnect.
			m := decodeBody[contracts.Mailbox](t, b.do(http.MethodPost, "/api/v1/mailboxes/connect/imap", imapBody, true))
			subject := pv.Subject{Kind: contracts.MailboxIMAP, Host: "fastmail", ID: "ada@fastmail.com"}
			imp := &fakeImporter{boxes: map[string]mailboxes.ProviderBox{m.ID: {Account: "acc_1", Kind: contracts.MailboxIMAP, Subject: subject}}}
			w.rebuild(func(c *httpapi.ConnectConfig) {
				c.IMAPAccounts = httpapi.GrantIMAPAccounts{Importer: imp, Grants: fakeGrants{w.prov}}
			}, nil)
			tries := w.imap.Tries()
			resp := b.do(http.MethodPost, "/api/v1/mailboxes/"+m.ID+"/reconnect/imap", `{"app_password":"app-password-1"}`+tail, true)
			if code := connectCode(t, resp); code != "invalid_body" || w.imap.Tries() != tries || w.prov.grants[m.ID].Version != 0 {
				t.Fatalf("reconnect: %d %s", resp.StatusCode, code)
			}
			// The operator's mail applications.
			svc := &fakeMailAppService{apps: map[string]contracts.ProviderApp{}}
			cfg := pv.Closed()
			cfg.GoogleClientID = "mail"
			h := httpapi.MailApps(svc, cfg, discardLog())
			rec := doOn(h, "PUT", "/v1/admin/providers/"+oauth.AppGoogle, `{"client_id":"mail","client_secret":"s"}`+tail)
			if rec.Code != http.StatusBadRequest || len(svc.apps) != 0 {
				t.Fatalf("operator: %d %s", rec.Code, rec.Body.String())
			}
		})
	}
	// What each takes still: a value and white space within the bound.
	w := newConnectWorld(t)
	b := w.browser(w.signIn("acc_1", "ses_1"))
	if resp := b.do(http.MethodPost, "/api/v1/mailboxes/connect/start", newGmail+"\n  ", true); resp.StatusCode != http.StatusOK {
		t.Fatal(resp.StatusCode)
	}
}
