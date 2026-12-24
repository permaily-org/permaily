package httpapi_test

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/httpapi"
	pv "github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/oauth"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/store"
)

var errDown = errors.New("the storage is down: mbx_secret acc_secret")

// downService is the mailboxes service with one method failing.
type downService struct {
	httpapi.MailboxesService
	list, get error
}

func (f *downService) List(ctx context.Context, c mailboxes.Caller) (*contracts.MailboxList, error) {
	if f.list != nil {
		return nil, f.list
	}
	return f.MailboxesService.List(ctx, c)
}

func (f *downService) Get(ctx context.Context, c mailboxes.Caller, id string) (*contracts.Mailbox, error) {
	if f.get != nil {
		return nil, f.get
	}
	return f.MailboxesService.Get(ctx, c, id)
}

// failingProvisioner answers err to both.
type failingProvisioner struct{ err error }

func (f failingProvisioner) ConnectProvider(context.Context, mailboxes.Caller, mailboxes.NewProvider) (contracts.Mailbox, error) {
	return contracts.Mailbox{}, f.err
}

func (f failingProvisioner) ReconnectProvider(context.Context, mailboxes.Caller, string, mailboxes.Reconnection) (contracts.Mailbox, error) {
	return contracts.Mailbox{}, f.err
}

type downEntries struct{ store.Entries }

func (downEntries) GetEntry(context.Context, string, string) (*store.Entry, error) {
	return nil, errDown
}

func (downEntries) PutEntry(context.Context, *store.Entry) error { return errDown }

type failingOpen struct{ *connectSessions }

func (failingOpen) SessionOpen(context.Context, string, string, int) (bool, error) {
	return false, errDown
}

type invalidLogin struct{ pv.IMAPLogin }

func (invalidLogin) Login(context.Context, pv.IMAPAccount, pv.Budget) error { return pv.ErrInvalid }

const imapBody = `{"host":"fastmail","username":"Ada@fastmail.com","app_password":"app-password-1","history_days":30}`

func (w *connectWorld) rebuild(edit func(*httpapi.ConnectConfig), svc httpapi.MailboxesService) {
	cfg := *w.cfg
	edit(&cfg)
	w.cfg = &cfg
	if svc == nil {
		svc = w.svc
	}
	w.h = httpapi.RefuseCrossSite(httpapi.MailboxesAPI(httpapi.MailboxesConfig{
		Service: svc, Sessions: w.sessions, Log: w.handlerLog(), Connect: &cfg,
	}))
}

func TestConnectStartFailures(t *testing.T) {
	w := newConnectWorld(t)
	b := w.browser(w.signIn("acc_1", "ses_1"))
	start := func(body string) (int, string) {
		resp := b.do(http.MethodPost, "/api/v1/mailboxes/connect/start", body, true)
		return resp.StatusCode, connectCode(t, resp)
	}
	lost := w.svc.Add("acc_1", "")
	w.svc.Change(lost.ID, func(m *contracts.Mailbox) { m.Kind = contracts.MailboxGmail })
	w.svc.MakeLost(lost.ID)
	if _, code := start(`{"provider":"gmail","mailbox":"` + lost.ID + `"}`); code != "mailbox_unreadable" {
		t.Fatal(code)
	}
	w.rebuild(func(*httpapi.ConnectConfig) {}, &downService{MailboxesService: w.svc, list: errDown})
	if status, _ := start(newGmail); status != http.StatusInternalServerError {
		t.Fatal(status)
	}
	w.rebuild(func(*httpapi.ConnectConfig) {}, &downService{MailboxesService: w.svc, get: errDown})
	if status, _ := start(`{"provider":"gmail","mailbox":"mbx_x"}`); status != http.StatusInternalServerError {
		t.Fatal(status)
	}
	w.rebuild(func(c *httpapi.ConnectConfig) {
		c.Trips = &oauth.Trips{Entries: downEntries{w.mem}, Keys: seedKeys("d")}
	}, nil)
	if status, _ := start(newGmail); status != http.StatusInternalServerError || b.mailCookie() != "" {
		t.Fatal(status)
	}
	// An OAuth client that cannot begin (no redirect address): closed.
	w.rebuild(func(c *httpapi.ConnectConfig) {
		c.OAuth = oauth.New(oauth.Config{HTTP: w.played.Transport(), Providers: c.Providers, Apps: w.apps})
	}, nil)
	if _, code := start(newGmail); code != "providers_closed" || w.trips() != 0 {
		t.Fatal(code)
	}
	w.quiet("mbx_secret", "acc_secret")
}

func TestConnectCallbackFailures(t *testing.T) {
	w := newConnectWorld(t)
	b := w.browser(w.signIn("acc_1", "ses_1"))
	answer, _ := w.played.Authorize(pvGmail, b.start(contracts.ConnectStart{Provider: pvGmail, HistoryDays: 30}), gmailAda)
	// The storage fails while the trip is read: provider_failed, logged
	// without identifiers.
	w.rebuild(func(c *httpapi.ConnectConfig) {
		c.Trips = &oauth.Trips{Entries: downEntries{w.mem}, Keys: seedKeys("deployment")}
	}, nil)
	if to, _ := b.back(answer); to != "/mailboxes#connect_error=provider_failed" || !strings.Contains(w.logs.String(), "internal error") {
		t.Fatal(to, w.logs.String())
	}
	w.quiet("mbx_secret", "acc_secret")

	for _, tc := range []struct {
		name string
		edit func(*httpapi.ConnectConfig)
		want string
	}{
		{"the service fails", func(c *httpapi.ConnectConfig) { c.Provisioner = failingProvisioner{errDown} }, "provider_failed"},
		{"the session check fails", func(c *httpapi.ConnectConfig) { c.Sessions = failingOpen{w.sessions} }, "provider_failed"},
		{"Gmail's adapter does not open", func(c *httpapi.ConnectConfig) { c.Gmail = &refusingAdapter{} }, "provider_failed"},
		{"a baseline of zero", func(c *httpapi.ConnectConfig) { c.Gmail = &zeroBaseline{} }, "provider_failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newConnectWorld(t)
			b := w.browser(w.signIn("acc_1", "ses_1"))
			w.rebuild(tc.edit, nil)
			if to := b.connect(pvGmail, gmailAda, contracts.ConnectStart{HistoryDays: 30}); to != "/mailboxes#connect_error="+tc.want {
				t.Fatal(to)
			}
		})
	}
	t.Run("connecting again fails at the service", func(t *testing.T) {
		w := newConnectWorld(t)
		b := w.browser(w.signIn("acc_1", "ses_1"))
		id := strings.TrimPrefix(b.connect(pvGmail, gmailAda, contracts.ConnectStart{HistoryDays: 30}), "/mailboxes/")
		w.rebuild(func(c *httpapi.ConnectConfig) { c.Provisioner = failingProvisioner{contracts.ErrTooManyReconnects} }, nil)
		if to := b.connect(pvGmail, gmailAda, contracts.ConnectStart{Mailbox: id}); to != "/mailboxes#connect_error=too_many_reconnects" {
			t.Fatal(to)
		}
	})
	t.Run("a trip of a kind no trip has", func(t *testing.T) {
		w := newConnectWorld(t)
		state := oauth.NewState()
		cookie, _ := w.cfg.Trips.Put(context.Background(), state, oauth.Trip{Account: "acc_1", Provider: contracts.MailboxIMAP, Verifier: "v", Nonce: "n"})
		b := w.browser("")
		b.jar.SetCookies(&url.URL{Scheme: "https", Host: connectHost}, []*http.Cookie{{Name: httpapi.MailConnectCookie, Value: cookie, Path: "/", Secure: true}})
		if to, _ := b.back(url.Values{"state": {state}, "code": {"c"}}); to != "/mailboxes#connect_error=providers_closed" {
			t.Fatal(to)
		}
	})
}

const pvGmail = contracts.MailboxGmail

type refusingAdapter struct{ gmailAdapter }

func (*refusingAdapter) Open(context.Context, pv.Credential, pv.Budget) (pv.Source, error) {
	return nil, pv.ErrUnavailable
}

type zeroBaseline struct{ gmailAdapter }

func (*zeroBaseline) Open(context.Context, pv.Credential, pv.Budget) (pv.Source, error) {
	return zeroSource{}, nil
}

type zeroSource struct{ pv.Source }

func (zeroSource) Baseline(context.Context, pv.Scope) (pv.Position, error) { return pv.Position{}, nil }
func (zeroSource) Close() error                                            { return nil }

func TestConnectIMAPFailures(t *testing.T) {
	w := newConnectWorld(t)
	b := w.browser(w.signIn("acc_1", "ses_1"))
	post := func(path, body string) (int, string) {
		resp := b.do(http.MethodPost, path, body, true)
		return resp.StatusCode, connectCode(t, resp)
	}
	if _, code := post("/api/v1/mailboxes/connect/imap", `not json`); code != "invalid_body" {
		t.Fatal(code)
	}
	w.svc.Accounts.Set("acc_1", mailboxes.Standing{Closing: true, TermsAgreed: true})
	if _, code := post("/api/v1/mailboxes/connect/imap", imapBody); code != "account_closing" {
		t.Fatal(code)
	}
	w.svc.Accounts.Set("acc_1", mailboxes.Standing{TermsAgreed: true})
	w.rebuild(func(c *httpapi.ConnectConfig) { c.IMAP = invalidLogin{w.imap} }, nil)
	if _, code := post("/api/v1/mailboxes/connect/imap", imapBody); code != "imap_host_unknown" {
		t.Fatal(code)
	}
	w.rebuild(func(c *httpapi.ConnectConfig) {
		c.IMAP = w.imap
		c.Provisioner = failingProvisioner{contracts.ErrProviderAccountInUse}
	}, nil)
	if _, code := post("/api/v1/mailboxes/connect/imap", imapBody); code != "provider_account_in_use" {
		t.Fatal(code)
	}
	w.rebuild(func(c *httpapi.ConnectConfig) { c.Provisioner = w.prov }, &downService{MailboxesService: w.svc, list: errDown})
	if status, _ := post("/api/v1/mailboxes/connect/imap", imapBody); status != http.StatusInternalServerError {
		t.Fatal(status)
	}
	w.rebuild(func(*httpapi.ConnectConfig) {}, w.svc)
	for range mailboxes.MaxMailboxes {
		w.svc.Add("acc_1", "")
	}
	if _, code := post("/api/v1/mailboxes/connect/imap", imapBody); code != "too_many_mailboxes" {
		t.Fatal(code)
	}

	// The reconnect.
	w = newConnectWorld(t)
	b = w.browser(w.signIn("acc_1", "ses_1"))
	m := decodeBody[contracts.Mailbox](t, b.do(http.MethodPost, "/api/v1/mailboxes/connect/imap", imapBody, true))
	reconnect := `{"app_password":"app-password-1"}`
	if _, code := post("/api/v1/mailboxes/"+m.ID+"/reconnect/imap", reconnect); code != "providers_closed" {
		t.Fatal("without IMAPAccounts:", code)
	}
	subject := pv.Subject{Kind: contracts.MailboxIMAP, Host: "fastmail", ID: "ada@fastmail.com"}
	imp := &fakeImporter{boxes: map[string]mailboxes.ProviderBox{m.ID: {Account: "acc_1", Kind: contracts.MailboxIMAP, Subject: subject}}}
	w.rebuild(func(c *httpapi.ConnectConfig) {
		c.IMAPAccounts = httpapi.GrantIMAPAccounts{Importer: imp, Grants: fakeGrants{w.prov}}
	}, nil)
	if _, code := post("/api/v1/mailboxes/"+m.ID+"/reconnect/imap", `not json`); code != "invalid_body" {
		t.Fatal(code)
	}
	w.svc.Accounts.Set("acc_1", mailboxes.Standing{})
	if _, code := post("/api/v1/mailboxes/"+m.ID+"/reconnect/imap", reconnect); code != contracts.ErrTermsChanged.Code {
		t.Fatal(code)
	}
	w.svc.Accounts.Set("acc_1", mailboxes.Standing{TermsAgreed: true})
	imp.err = errDown
	if status, _ := post("/api/v1/mailboxes/"+m.ID+"/reconnect/imap", reconnect); status != http.StatusInternalServerError {
		t.Fatal(status)
	}
	imp.err = nil
	// The host left the closed list: refused.
	imp.boxes[m.ID] = mailboxes.ProviderBox{Account: "acc_1", Kind: contracts.MailboxIMAP, Subject: pv.Subject{Kind: contracts.MailboxIMAP, Host: "gone", ID: "ada@fastmail.com"}}
	if _, code := post("/api/v1/mailboxes/"+m.ID+"/reconnect/imap", reconnect); code != "imap_host_unknown" {
		t.Fatal(code)
	}
	imp.boxes[m.ID] = mailboxes.ProviderBox{Account: "acc_1", Kind: contracts.MailboxIMAP, Subject: subject}
	w.rebuild(func(c *httpapi.ConnectConfig) { c.Provisioner = failingProvisioner{contracts.ErrTooManyReconnects} }, nil)
	if _, code := post("/api/v1/mailboxes/"+m.ID+"/reconnect/imap", reconnect); code != "too_many_reconnects" {
		t.Fatal(code)
	}
	w.quiet("mbx_secret", "app-password")
}

// TestGrantIMAPAccountsRefusals covers the reconnect's reader past its
// happy paths.
func TestGrantIMAPAccountsRefusals(t *testing.T) {
	ctx := context.Background()
	subject := pv.Subject{Kind: contracts.MailboxIMAP, Host: "fastmail", ID: "ada@fastmail.com"}
	gmail := pv.Subject{Kind: contracts.MailboxGmail, ID: "1001"}
	imp := &fakeImporter{boxes: map[string]mailboxes.ProviderBox{
		"mbx_imap":  {Account: "acc_1", Kind: contracts.MailboxIMAP, Subject: subject},
		"mbx_gmail": {Account: "acc_1", Kind: contracts.MailboxGmail, Subject: gmail},
	}}
	c := mailboxes.Caller{Account: "acc_1"}
	for _, tc := range []struct {
		grants mailboxes.GrantStore
		id     string
		want   error
	}{
		{grantsAnswer{err: errDown}, "mbx_imap", errDown},
		{grantsAnswer{g: &mailboxes.Grant{}}, "mbx_imap", contracts.ErrNotFound},
		{grantsAnswer{g: &mailboxes.Grant{IMAP: &pv.IMAPAccount{Host: "zoho"}}}, "mbx_imap", contracts.ErrNotFound},
		{grantsAnswer{}, "mbx_gmail", contracts.ErrNotFound},
		{grantsAnswer{}, "mbx_none", contracts.ErrNotFound},
	} {
		_, _, err := httpapi.GrantIMAPAccounts{Importer: imp, Grants: tc.grants}.IMAPAccount(ctx, c, tc.id)
		if !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", tc.id, err, tc.want)
		}
	}
}

type grantsAnswer struct {
	g   *mailboxes.Grant
	err error
}

func (a grantsAnswer) Grant(context.Context, mailboxes.ProviderBox) (*mailboxes.Grant, error) {
	return a.g, a.err
}

func (grantsAnswer) PutGrant(context.Context, mailboxes.ProviderBox, *mailboxes.Grant) error {
	return errDown
}

func TestMailAppsRouteFailures(t *testing.T) {
	cfg := pv.Closed()
	cfg.GoogleClientID = "mail"
	h := httpapi.MailApps(failingMailApps{}, cfg, discardLog())
	for _, m := range []string{"GET", "DELETE"} {
		rec := doOn(h, m, "/v1/admin/providers/google-mail", "")
		if rec.Code != http.StatusInternalServerError || strings.Contains(rec.Body.String(), "secret") {
			t.Fatal(m, rec.Code, rec.Body.String())
		}
	}
	if rec := doOn(h, "PUT", "/v1/admin/providers/google-mail", `{"client_id":"mail","client_secret":"s"}`); rec.Code != http.StatusInternalServerError {
		t.Fatal(rec.Code)
	}
}

type failingMailApps struct{}

func (failingMailApps) MailAppInfo(context.Context, string) (*contracts.ProviderApp, error) {
	return nil, errDown
}

func (failingMailApps) SetMailApp(context.Context, string, contracts.ProviderAppSet) (*contracts.ProviderApp, error) {
	return nil, errDown
}
func (failingMailApps) RemoveMailApp(context.Context, string) error { return errDown }

func discardLog() *slog.Logger { return slog.New(slog.DiscardHandler) }

func doOn(h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "https://api.permaily.test"+path, strings.NewReader(body))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec
}
