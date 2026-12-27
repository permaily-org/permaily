package httpapi_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/httpapi"
	pv "github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/oauth"
	"github.com/permaily-org/permaily/internal/providers/oauth/oauthtest"
	"github.com/permaily-org/permaily/internal/providers/providerstest"
	"github.com/permaily-org/permaily/internal/services/accounts"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/services/mailboxes/mailboxestest"
	"github.com/permaily-org/permaily/internal/store"
)

const (
	connectHost = "app.permaily.test"
	msTenant    = "72f988bf-86f1-41af-91ab-2d7cd011db47"
	msObject    = "00000000-0000-0000-66f3-3332eca7ea81"
)

var (
	gmailAda   = oauthtest.Person{Sub: "1001", Email: "ada@gmail.com", Name: "Ada Lovelace"}
	gmailBob   = oauthtest.Person{Sub: "2002", Email: "bob@gmail.com"}
	outlookAda = oauthtest.Person{Sub: "pairwise", Tenant: msTenant, Object: msObject, PreferredUsername: "ada@contoso.com", Name: "Ada Lovelace"}
)

// ---- the fakes ----

// connectSessions is accounts as the connect routes see it: a cookie's
// session, and whether a session is still open.
type connectSessions struct {
	mu     sync.Mutex
	who    map[string]*accounts.Authenticated // by cookie
	closed map[string]bool                    // by session
}

func (s *connectSessions) Authenticate(_ context.Context, cookie string) (*accounts.Authenticated, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if who, ok := s.who[cookie]; ok && !s.closed[who.Session.ID] {
		return who, nil
	}
	return nil, contracts.ErrUnauthorized
}

func (s *connectSessions) SessionOpen(_ context.Context, account, id string, signOuts int) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, who := range s.who {
		if who.AccountID == account && who.Session.ID == id && who.SignOuts() == signOuts {
			return !s.closed[id], nil
		}
	}
	return false, nil
}

func (s *connectSessions) signOut(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed[id] = true
}

// provisioner is a strict fake of mailboxes.Provisioner over
// mailboxestest.Fake: it holds the connect routes to the seam's contract
// (a well-formed request, Baseline for Gmail alone and before Standing,
// Standing last) and plays the service's answers (the account's standing,
// the five, a provider account in use, a mismatch, ten reconnects).
type provisioner struct {
	t   *testing.T
	svc *mailboxestest.Fake

	mu       sync.Mutex
	subjects map[string]string // mailbox → canonical subject
	grants   map[string]*mailboxes.Grant
	made     []mailboxes.NewProvider
	order    []string
	// beforeStanding runs immediately before Standing: a test's barrier.
	beforeStanding func()
}

func (p *provisioner) note(s string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.order = append(p.order, s)
}

func (p *provisioner) refuse(ctx context.Context, account string) error {
	s, err := p.svc.Accounts.Standing(ctx, account)
	switch {
	case err != nil:
		return err
	case s.Closing:
		return contracts.ErrAccountClosing
	case !s.TermsAgreed:
		return contracts.ErrTermsChanged
	}
	return nil
}

func (p *provisioner) ConnectProvider(ctx context.Context, c mailboxes.Caller, n mailboxes.NewProvider) (contracts.Mailbox, error) {
	g := n.Grant
	switch {
	case !n.Kind.FromProvider() || n.Subject.Kind != n.Kind || n.Subject.Check() != nil || n.Standing == nil:
		p.t.Errorf("a request outside the seam: %v", n.Kind)
	case g.Kind != n.Kind || g.Subject.Canonical() != n.Subject.Canonical() || g.State != mailboxes.GrantOK || g.Check() != nil:
		p.t.Errorf("a grant outside the seam")
	case (n.Kind == contracts.MailboxGmail) != (n.Baseline != nil):
		p.t.Errorf("Baseline for Gmail alone")
	}
	if err := p.refuse(ctx, c.Account); err != nil {
		return contracts.Mailbox{}, err
	}
	list, _ := p.svc.List(ctx, c)
	if len(list.Mailboxes) >= mailboxes.MaxMailboxes {
		return contracts.Mailbox{}, contracts.ErrTooManyMailboxes
	}
	p.mu.Lock()
	for _, m := range list.Mailboxes {
		if p.subjects[m.ID] == n.Subject.Canonical() {
			p.mu.Unlock()
			return contracts.Mailbox{}, contracts.ErrProviderAccountInUse
		}
	}
	p.mu.Unlock()
	if n.Baseline != nil {
		p.note("baseline")
		if _, err := n.Baseline(ctx); err != nil {
			return contracts.Mailbox{}, contracts.ErrConnectFailed
		}
	}
	if p.beforeStanding != nil {
		p.beforeStanding()
	}
	p.note("standing")
	if err := n.Standing(ctx); err != nil {
		return contracts.Mailbox{}, err
	}
	m := p.svc.Add(c.Account, n.Label)
	p.svc.Change(m.ID, func(b *contracts.Mailbox) {
		b.Kind, b.Address, b.State = n.Kind, "", contracts.MailboxImporting
		b.Sync = &contracts.MailboxSync{Display: n.Display, HistoryDays: n.HistoryDays, ConnectedAt: time.Now()}
	})
	p.mu.Lock()
	defer p.mu.Unlock()
	p.subjects[m.ID] = n.Subject.Canonical()
	p.grants[m.ID] = &g
	p.made = append(p.made, n)
	got, _ := p.svc.Get(ctx, c, m.ID)
	return *got, nil
}

func (p *provisioner) ReconnectProvider(ctx context.Context, c mailboxes.Caller, id string, r mailboxes.Reconnection) (contracts.Mailbox, error) {
	if r.Standing == nil || r.Subject.Check() != nil || (r.Subject.Kind == contracts.MailboxIMAP) == r.AppPassword.IsZero() ||
		(r.Subject.Kind == contracts.MailboxIMAP) != r.RefreshToken.IsZero() {
		p.t.Errorf("a reconnection outside the seam")
	}
	if err := p.refuse(ctx, c.Account); err != nil {
		return contracts.Mailbox{}, err
	}
	m, err := p.svc.Get(ctx, c, id)
	if err != nil {
		return contracts.Mailbox{}, err
	}
	p.mu.Lock()
	g := p.grants[id]
	same := p.subjects[id] == r.Subject.Canonical()
	p.mu.Unlock()
	if !same {
		return contracts.Mailbox{}, contracts.ErrProviderAccountMismatch
	}
	if len(g.Reconnects) >= contracts.MaxReconnects {
		return contracts.Mailbox{}, contracts.ErrTooManyReconnects
	}
	if err := r.Standing(ctx); err != nil {
		return contracts.Mailbox{}, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	next := *g
	if g.IMAP != nil {
		a := *g.IMAP
		a.AppPassword = r.AppPassword
		next.IMAP = &a
	} else {
		next.RefreshToken, next.Scopes = r.RefreshToken, r.Scopes
	}
	next.Reconnects = append(slices.Clone(g.Reconnects), time.Now())
	next.Version++
	p.grants[id] = &next
	return *m, nil
}

func (p *provisioner) madeCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.made)
}

// gmailAdapter plays Gmail's adapter for the trip's baseline: Open with the
// exchange's access token, then Baseline.
type gmailAdapter struct {
	mu     sync.Mutex
	tokens []string
	err    error
}

func (a *gmailAdapter) Kind() contracts.MailboxKind   { return contracts.MailboxGmail }
func (a *gmailAdapter) Capabilities() pv.Capabilities { return pv.Capabilities{} }
func (a *gmailAdapter) Open(ctx context.Context, c pv.Credential, b pv.Budget) (pv.Source, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.tokens = append(a.tokens, c.AccessToken.Reveal())
	return &gmailSource{a: a}, nil
}

func (a *gmailAdapter) opened() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.tokens)
}

type gmailSource struct {
	pv.Source
	a *gmailAdapter
}

func (s *gmailSource) Baseline(context.Context, pv.Scope) (pv.Position, error) {
	if s.a.err != nil {
		return pv.Position{}, s.a.err
	}
	return pv.Position{HistoryID: 4242}, nil
}
func (s *gmailSource) Close() error { return nil }

type mailApps struct {
	mu   sync.Mutex
	apps map[string][2]string
}

func (a *mailApps) MailApp(_ context.Context, name string) (string, string, bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	v, ok := a.apps[name]
	return v[0], v[1], ok, nil
}

func (a *mailApps) set(name, id, secret string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if id == "" {
		delete(a.apps, name)
		return
	}
	a.apps[name] = [2]string{id, secret}
}

type seedKeys string

func (k seedKeys) Derive(_ context.Context, purpose string) ([]byte, error) {
	sum := sha256.Sum256([]byte(string(k) + purpose))
	return sum[:], nil
}

// ---- the world ----

type connectWorld struct {
	t        *testing.T
	svc      *mailboxestest.Fake
	prov     *provisioner
	sessions *connectSessions
	played   *oauthtest.Server
	apps     *mailApps
	imap     *providerstest.IMAPLogin
	gmail    *gmailAdapter
	mem      *store.Memory
	logs     *bytes.Buffer
	cfg      *httpapi.ConnectConfig
	h        http.Handler
	now      time.Time
}

type worldOption func(*pv.Config, *httpapi.ConnectConfig)

func outlookOpen(p *pv.Config, _ *httpapi.ConnectConfig) {
	p.OutlookOpen = true
}

func newConnectWorld(t *testing.T, opts ...worldOption) *connectWorld {
	t.Helper()
	w := &connectWorld{
		t: t, svc: mailboxestest.New(), played: oauthtest.New(), mem: store.NewMemory(), logs: &bytes.Buffer{},
		sessions: &connectSessions{who: map[string]*accounts.Authenticated{}, closed: map[string]bool{}},
		apps:     &mailApps{apps: map[string][2]string{}}, gmail: &gmailAdapter{}, now: time.Now(),
		imap: &providerstest.IMAPLogin{
			List:     []pv.IMAPHost{{ID: "fastmail", Brand: "Fastmail", Host: "imap.fastmail.com", FailureDomain: "fastmail", AppPasswords: "https://www.fastmail.help/"}},
			Accounts: map[string]string{"fastmail\x00Ada@fastmail.com": "app-password-1"},
			Disabled: map[string]bool{"fastmail\x00off@fastmail.com": true},
		},
	}
	w.prov = &provisioner{t: t, svc: w.svc, subjects: map[string]string{}, grants: map[string]*mailboxes.Grant{}}
	w.played.Redirect = "https://" + connectHost + httpapi.MailConnectCallback
	pc := pv.Closed()
	pc.Open = true
	pc.GoogleClientID = w.played.GoogleClient
	pc.Determination = []pv.Determination{{Date: "2026-12-24", SHA256: strings.Repeat("a", 64)}}
	cfg := &httpapi.ConnectConfig{Provisioner: w.prov, IMAP: w.imap, Gmail: w.gmail, Sessions: w.sessions,
		Budget: func(contracts.MailboxKind) pv.Budget { return &providerstest.Budget{} }}
	for _, o := range opts {
		o(&pc, cfg)
	}
	if pc.OutlookOpen || pc.MicrosoftClientID == "set" {
		pc.MicrosoftClientID = w.played.MicrosoftClient
	}
	cfg.Providers = pc
	w.apps.set(oauth.AppGoogle, w.played.GoogleClient, w.played.Secret)
	w.apps.set(oauth.AppMicrosoft, w.played.MicrosoftClient, w.played.Secret)
	cfg.OAuth = oauth.New(oauth.Config{HTTP: w.played.Transport(), Providers: pc, Apps: w.apps, RedirectURL: w.played.Redirect})
	cfg.Trips = &oauth.Trips{Entries: w.mem, Keys: seedKeys("deployment"), Now: func() time.Time { return w.now }}
	w.cfg = cfg
	w.h = w.handler(cfg)
	return w
}

func (w *connectWorld) handlerLog() *slog.Logger {
	return slog.New(slog.NewTextHandler(w.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

func (w *connectWorld) handler(cfg *httpapi.ConnectConfig) http.Handler {
	return httpapi.RefuseCrossSite(httpapi.MailboxesAPI(httpapi.MailboxesConfig{
		Service: w.svc, Sessions: w.sessions, Log: w.handlerLog(), Connect: cfg,
	}))
}

// signIn makes a session of an account and its cookie's value.
func (w *connectWorld) signIn(account, session string) string {
	w.sessions.mu.Lock()
	defer w.sessions.mu.Unlock()
	cookie := "cookie-of-" + session
	w.sessions.who[cookie] = &accounts.Authenticated{AccountID: account, Session: contracts.Session{ID: session}}
	return cookie
}

// browser is a browser with a cookie jar that keeps a __Host- cookie only as
// RFC 6265bis allows it, and the session cookie it would send to the app.
type browser struct {
	w       *connectWorld
	jar     *prefixJar
	session string
}

func (w *connectWorld) browser(session string) *browser {
	jar, _ := cookiejar.New(nil)
	return &browser{w: w, jar: &prefixJar{Jar: jar}, session: session}
}

// prefixJar refuses a cookie whose name starts with __Host- unless it is
// Secure, from a secure origin, has no Domain and has Path=/ (RFC 6265bis,
// section 4.1.3.2).
type prefixJar struct {
	*cookiejar.Jar
	refused []string
}

func (j *prefixJar) SetCookies(u *url.URL, cookies []*http.Cookie) {
	var kept []*http.Cookie
	for _, c := range cookies {
		if strings.HasPrefix(c.Name, "__Host-") && (!c.Secure || u.Scheme != "https" || c.Domain != "" || c.Path != "/") {
			j.refused = append(j.refused, c.Name)
			continue
		}
		kept = append(kept, c)
	}
	j.Jar.SetCookies(u, kept)
}

// do sends one request as the browser does: its jar's cookies, the
// session's when sameSite (a request of the app; a navigation from another
// site does not carry a SameSite=Strict cookie), and what Fetch Metadata
// says.
func (b *browser) do(method, path, body string, sameSite bool) *http.Response {
	u, _ := url.Parse("https://" + connectHost + path)
	r := httptest.NewRequest(method, u.String(), strings.NewReader(body))
	for _, c := range b.jar.Cookies(u) {
		r.AddCookie(c)
	}
	if sameSite {
		r.Header.Set("Sec-Fetch-Site", "same-origin")
		if b.session != "" {
			r.AddCookie(&http.Cookie{Name: httpapi.SessionCookie, Value: b.session})
		}
	} else {
		r.Header.Set("Sec-Fetch-Site", "cross-site")
	}
	if method != http.MethodGet {
		r.Header.Set("Origin", "https://"+connectHost)
		r.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	b.w.h.ServeHTTP(rec, r)
	resp := rec.Result()
	b.jar.SetCookies(u, resp.Cookies())
	return resp
}

func (b *browser) mailCookie() string {
	u, _ := url.Parse("https://" + connectHost + "/")
	for _, c := range b.jar.Cookies(u) {
		if c.Name == httpapi.MailConnectCookie {
			return c.Value
		}
	}
	return ""
}

func decodeBody[T any](t *testing.T, resp *http.Response) T {
	t.Helper()
	var v T
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

func connectCode(t *testing.T, resp *http.Response) string {
	t.Helper()
	var e struct {
		Error struct{ Code string } `json:"error"`
		Code  string                `json:"code"`
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = json.Unmarshal(raw, &e)
	if e.Error.Code != "" {
		return e.Error.Code
	}
	return e.Code
}

// start starts a trip; the provider's address.
func (b *browser) start(in contracts.ConnectStart) string {
	b.w.t.Helper()
	body, _ := json.Marshal(in)
	resp := b.do(http.MethodPost, "/api/v1/mailboxes/connect/start", string(body), true)
	if resp.StatusCode != http.StatusOK {
		b.w.t.Fatalf("start: %d %s", resp.StatusCode, connectCode(b.w.t, resp))
	}
	return decodeBody[contracts.ConnectStarted](b.w.t, resp).URL
}

// back is the browser coming back with the provider's answer: where it is
// sent.
func (b *browser) back(answer url.Values) (string, *http.Response) {
	b.w.t.Helper()
	resp := b.do(http.MethodGet, httpapi.MailConnectCallback+"?"+answer.Encode(), "", false)
	if resp.StatusCode != http.StatusSeeOther {
		b.w.t.Fatalf("callback: %d", resp.StatusCode)
	}
	return resp.Header.Get("Location"), resp
}

// connect is a whole trip: start, the person at the provider, back.
func (b *browser) connect(kind contracts.MailboxKind, who oauthtest.Person, in contracts.ConnectStart) string {
	b.w.t.Helper()
	in.Provider = kind
	answer, err := b.w.played.Authorize(kind, b.start(in), who)
	if err != nil {
		b.w.t.Fatal(err)
	}
	to, _ := b.back(answer)
	return to
}

func (w *connectWorld) trips() int {
	n := 0
	for _, e := range w.mem.AllEntries() {
		if strings.HasPrefix(e.Partition, "pending#mailconnect#") {
			n++
		}
	}
	return n
}

// quiet checks no log line holds any of words.
func (w *connectWorld) quiet(words ...string) {
	w.t.Helper()
	for _, s := range words {
		if s != "" && strings.Contains(w.logs.String(), s) {
			w.t.Fatalf("logged %q:\n%s", s, w.logs.String())
		}
	}
}

const newGmail = `{"provider":"gmail","history_days":30,"label":"Work"}`

// ---- the tests ----

func TestConnectGmail(t *testing.T) {
	w := newConnectWorld(t)
	b := w.browser(w.signIn("acc_1", "ses_1"))
	to := b.connect(contracts.MailboxGmail, gmailAda, contracts.ConnectStart{HistoryDays: 30, Label: "Work"})
	if !strings.HasPrefix(to, "/mailboxes/mbx_") || w.prov.madeCount() != 1 {
		t.Fatalf("sent to %s, made %d", to, w.prov.madeCount())
	}
	n := w.prov.made[0]
	if n.Subject.Canonical() != "gmail:1001" || n.Display != "ada@gmail.com" || n.HistoryDays != 30 || n.Label != "Work" ||
		!slices.Equal(n.Grant.Scopes, []string{"email", oauth.GmailReadonly, "openid"}) || n.Grant.RefreshToken.IsZero() {
		t.Fatalf("%+v", n)
	}
	// T160's trip half: the profile read with the exchange's access token,
	// then the standing, in that order.
	if w.gmail.opened() != 1 || !strings.HasPrefix(w.gmail.tokens[0], "played-access-") || !slices.Equal(w.prov.order, []string{"baseline", "standing"}) {
		t.Fatalf("%v %v", w.gmail.tokens, w.prov.order)
	}
	if w.trips() != 0 {
		t.Fatal("the trip was not consumed")
	}
	w.quiet("ada@gmail.com", "1001", "played-", "Ada", b.mailCookie())
}

// TestConnectTripCookieAndRefusals is T7.
func TestConnectTripCookieAndRefusals(t *testing.T) {
	w := newConnectWorld(t)
	b := w.browser(w.signIn("acc_1", "ses_1"))
	resp := b.do(http.MethodPost, "/api/v1/mailboxes/connect/start", newGmail, true)
	if resp.StatusCode != http.StatusOK {
		t.Fatal(resp.StatusCode)
	}
	set := resp.Header.Values("Set-Cookie")
	if len(set) != 1 || len(b.jar.refused) != 0 {
		t.Fatalf("%v refused %v", set, b.jar.refused)
	}
	c := resp.Cookies()[0]
	if c.Name != "__Host-permaily-mailconnect" || c.Path != "/" || c.Domain != "" || !c.Secure || !c.HttpOnly ||
		c.SameSite != http.SameSiteLaxMode || c.MaxAge != 600 || len(c.Value) != 43 {
		t.Fatalf("%+v", c)
	}
	started := decodeBody[contracts.ConnectStarted](t, resp)
	if started.ExpiresIn != 600 || w.trips() != 1 {
		t.Fatal(started, w.trips())
	}
	answer, err := w.played.Authorize(contracts.MailboxGmail, started.URL, gmailAda)
	if err != nil {
		t.Fatal(err)
	}
	failedTo := "/mailboxes#connect_error=provider_failed"

	// Without the cookie, with another browser's: nothing made, nothing
	// consumed, no cookie set or cleared.
	other := w.browser(w.signIn("acc_1", "ses_2"))
	other.start(contracts.ConnectStart{Provider: contracts.MailboxGmail, HistoryDays: 30})
	for _, from := range []*browser{w.browser(""), other} {
		to, resp := from.back(answer)
		if to != failedTo || len(resp.Header.Values("Set-Cookie")) != 0 || w.prov.madeCount() != 0 || w.trips() != 2 {
			t.Fatalf("%s %v %d %d", to, resp.Header.Values("Set-Cookie"), w.prov.madeCount(), w.trips())
		}
	}
	// Malformed: refused before any read.
	state := answer.Get("state")
	for _, raw := range []string{
		"", "code=c", "state=" + state, "state=short&code=c", "state=" + state + "&state=" + state + "&code=c",
		"state=" + state + "&code=c&code=d", "state=" + state + "&code=c&error=access_denied", "state=" + state + "&code=",
		"state=" + state + "&code=c&scope=a&scope=b", "state=%zz&code=c",
	} {
		resp := b.do(http.MethodGet, httpapi.MailConnectCallback+"?"+raw, "", false)
		if resp.Header.Get("Location") != failedTo || w.trips() != 2 {
			t.Fatalf("%q: %s", raw, resp.Header.Get("Location"))
		}
	}
	// A state never made.
	never := url.Values{"state": {oauth.NewState()}, "code": {answer.Get("code")}}
	if to, _ := b.back(never); to != failedTo {
		t.Fatal(to)
	}
	// The matched callback consumes the entry, sets no cookie, and the cookie
	// stays in the browser until its ten minutes.
	to, resp := b.back(answer)
	if !strings.HasPrefix(to, "/mailboxes/mbx_") || len(resp.Header.Values("Set-Cookie")) != 0 || b.mailCookie() == "" || w.trips() != 1 {
		t.Fatalf("%s %v", to, resp.Header.Values("Set-Cookie"))
	}
	if resp.Header.Get("Cache-Control") != "no-store" || resp.Header.Get("Referrer-Policy") != "no-referrer" {
		t.Fatal(resp.Header)
	}
	// A used state: nothing.
	if to, _ := b.back(answer); to != failedTo || w.prov.madeCount() != 1 {
		t.Fatal(to)
	}
	// After ten minutes: nothing, and the other browser's entry expired
	// unconsumed.
	w.now = w.now.Add(10 * time.Minute)
	if to := other.connectLate(t); to != failedTo || w.prov.madeCount() != 1 {
		t.Fatal(to)
	}
	w.quiet(state, answer.Get("code"), b.mailCookie())
}

// connectLate plays a person who comes back after the trip ended.
func (b *browser) connectLate(t *testing.T) string {
	t.Helper()
	to, _ := b.back(url.Values{"state": {oauth.NewState()}, "code": {"late"}})
	return to
}

// TestTwoTripsInOneBrowser is T113 and T150's first half, through a real
// cookie jar.
func TestTwoTripsInOneBrowser(t *testing.T) {
	w := newConnectWorld(t)
	b := w.browser(w.signIn("acc_1", "ses_1"))
	urlA := b.start(contracts.ConnectStart{Provider: contracts.MailboxGmail, HistoryDays: 30})
	cookieA := b.mailCookie()
	urlB := b.start(contracts.ConnectStart{Provider: contracts.MailboxGmail, HistoryDays: 0})
	cookieB := b.mailCookie()
	if cookieA == cookieB || cookieB == "" {
		t.Fatal("the second start did not replace the cookie")
	}
	answerA, _ := w.played.Authorize(contracts.MailboxGmail, urlA, gmailAda)
	answerB, _ := w.played.Authorize(contracts.MailboxGmail, urlB, gmailAda)
	to, resp := b.back(answerA)
	if to != "/mailboxes#connect_error=provider_failed" || len(resp.Header.Values("Set-Cookie")) != 0 || b.mailCookie() != cookieB || w.trips() != 2 {
		t.Fatalf("A: %s, cookie kept %v, trips %d", to, b.mailCookie() == cookieB, w.trips())
	}
	if to, _ := b.back(answerB); !strings.HasPrefix(to, "/mailboxes/mbx_") || w.prov.made[0].HistoryDays != 0 {
		t.Fatalf("B: %s", to)
	}
	// A's entry is left to expire: still there, unconsumed.
	if w.trips() != 1 {
		t.Fatal(w.trips())
	}
}

// TestOverlappingTrips is T167: A matches and stalls in its exchange; B
// starts; then A's answer before B's callback, and in the other order.
func TestOverlappingTrips(t *testing.T) {
	for _, aFirst := range []bool{true, false} {
		t.Run(fmt.Sprint("A answers first: ", aFirst), func(t *testing.T) {
			w := newConnectWorld(t)
			b := w.browser(w.signIn("acc_1", "ses_1"))
			urlA := b.start(contracts.ConnectStart{Provider: contracts.MailboxGmail, HistoryDays: 30, Label: "A"})
			answerA, _ := w.played.Authorize(contracts.MailboxGmail, urlA, gmailAda)
			arrived, release := make(chan struct{}), make(chan struct{})
			var first atomic.Bool
			w.played.Stall = func(contracts.MailboxKind, string) {
				// A's exchange alone waits; B's goes through.
				if first.CompareAndSwap(false, true) {
					close(arrived)
					<-release
				}
			}
			doneA := make(chan *http.Response)
			go func() { doneA <- b.do(http.MethodGet, httpapi.MailConnectCallback+"?"+answerA.Encode(), "", false) }()
			<-arrived
			urlB := b.start(contracts.ConnectStart{Provider: contracts.MailboxGmail, HistoryDays: 30, Label: "B"})
			cookieB := b.mailCookie()
			answerB, _ := w.played.Authorize(contracts.MailboxGmail, urlB, gmailBob)
			var respA, respB *http.Response
			if aFirst {
				close(release)
				respA = <-doneA
				respB = b.do(http.MethodGet, httpapi.MailConnectCallback+"?"+answerB.Encode(), "", false)
			} else {
				respB = b.do(http.MethodGet, httpapi.MailConnectCallback+"?"+answerB.Encode(), "", false)
				close(release)
				respA = <-doneA
			}
			for _, r := range []*http.Response{respA, respB} {
				if len(r.Header.Values("Set-Cookie")) != 0 {
					t.Fatal("a callback set or cleared a cookie")
				}
			}
			if !strings.HasPrefix(respA.Header.Get("Location"), "/mailboxes/mbx_") || !strings.HasPrefix(respB.Header.Get("Location"), "/mailboxes/mbx_") {
				t.Fatalf("A %s, B %s", respA.Header.Get("Location"), respB.Header.Get("Location"))
			}
			if b.mailCookie() != cookieB || w.prov.madeCount() != 2 {
				t.Fatal("B's cookie touched, or not both made")
			}
			// A replay of A's callback makes nothing.
			if to, _ := b.back(answerA); to != "/mailboxes#connect_error=provider_failed" || w.prov.madeCount() != 2 {
				t.Fatal(to)
			}
		})
	}
}

// TestCallbackSessions is T12.
func TestCallbackSessions(t *testing.T) {
	w := newConnectWorld(t)
	b := w.browser(w.signIn("acc_1", "ses_1"))
	// Without the session's cookie (it is SameSite=Strict): the trip's
	// sealed session is checked and used.
	if to := b.connect(contracts.MailboxGmail, gmailAda, contracts.ConnectStart{HistoryDays: 30}); !strings.HasPrefix(to, "/mailboxes/mbx_") {
		t.Fatal(to)
	}
	// Signed in to another account in that browser meanwhile: refused.
	answer, _ := w.played.Authorize(contracts.MailboxGmail, b.start(contracts.ConnectStart{Provider: contracts.MailboxGmail, HistoryDays: 30}), gmailBob)
	b.jar.SetCookies(&url.URL{Scheme: "https", Host: connectHost}, []*http.Cookie{{Name: httpapi.SessionCookie, Value: w.signIn("acc_2", "ses_9"), Path: "/", Secure: true}})
	if to, _ := b.back(answer); to != "/mailboxes#connect_error=provider_failed" || w.prov.madeCount() != 1 {
		t.Fatal(to)
	}
	// With the same account's session: taken.
	b2 := w.browser(w.signIn("acc_3", "ses_3"))
	answer, _ = w.played.Authorize(contracts.MailboxGmail, b2.start(contracts.ConnectStart{Provider: contracts.MailboxGmail, HistoryDays: 30}), gmailBob)
	b2.jar.SetCookies(&url.URL{Scheme: "https", Host: connectHost}, []*http.Cookie{{Name: httpapi.SessionCookie, Value: b2.session, Path: "/", Secure: true}})
	if to, _ := b2.back(answer); !strings.HasPrefix(to, "/mailboxes/mbx_") {
		t.Fatal(to)
	}
}

// TestConnectStartStanding is T55's start half.
func TestConnectStartStanding(t *testing.T) {
	w := newConnectWorld(t)
	cookie := w.signIn("acc_1", "ses_1")
	b := w.browser(cookie)
	code := func(body string) string {
		resp := b.do(http.MethodPost, "/api/v1/mailboxes/connect/start", body, true)
		if resp.StatusCode == http.StatusOK {
			return "ok"
		}
		return connectCode(t, resp)
	}
	for body, want := range map[string]string{
		`{"provider":"gmail","history_days":7}`:                      "invalid_history",
		`{"provider":"gmail","history_days":30,"label":"a\u0000b"}`:  "invalid_label",
		`{"provider":"imap","history_days":30}`:                      "invalid_body",
		`{"provider":"forwarding","history_days":30}`:                "invalid_body",
		`{"provider":"gmail","history_days":30,"extra":1}`:           "invalid_body",
		`{"provider":"gmail","mailbox":"mbx_nope","history_days":0}`: "not_found",
	} {
		if got := code(body); got != want {
			t.Errorf("%s: %s, want %s", body, got, want)
		}
	}
	w.svc.Accounts.Set("acc_1", mailboxes.Standing{Closing: true, TermsAgreed: true})
	if got := code(newGmail); got != "account_closing" {
		t.Fatal(got)
	}
	w.svc.Accounts.Set("acc_1", mailboxes.Standing{})
	if got := code(newGmail); got != "terms_needed" && got != contracts.ErrTermsChanged.Code {
		t.Fatal(got)
	}
	w.svc.Accounts.Set("acc_1", mailboxes.Standing{TermsAgreed: true})
	for range mailboxes.MaxMailboxes {
		w.svc.Add("acc_1", "")
	}
	if got := code(newGmail); got != "too_many_mailboxes" || w.trips() != 0 {
		t.Fatal(got, w.trips())
	}
	// Without a session: 401, and nothing.
	anon := w.browser("")
	if resp := anon.do(http.MethodPost, "/api/v1/mailboxes/connect/start", newGmail, true); resp.StatusCode != http.StatusUnauthorized || w.trips() != 0 {
		t.Fatal(resp.StatusCode)
	}
	// From another site: refused before anything.
	if resp := b.do(http.MethodPost, "/api/v1/mailboxes/connect/start", newGmail, false); resp.StatusCode != http.StatusForbidden {
		t.Fatal(resp.StatusCode)
	}
}

// TestFinalStandingCheck is T114 and T55's second half.
func TestFinalStandingCheck(t *testing.T) {
	cases := []struct {
		name string
		land func(w *connectWorld)
		want string
	}{
		{"a sign-out", func(w *connectWorld) { w.sessions.signOut("ses_1") }, "signed_out"},
		{"a terms change", func(w *connectWorld) { w.svc.Accounts.Set("acc_1", mailboxes.Standing{}) }, "provider_failed"},
		{"a full account", func(w *connectWorld) {
			for range mailboxes.MaxMailboxes {
				w.svc.Add("acc_1", "")
			}
		}, "too_many_mailboxes"},
	}
	for _, tc := range cases {
		t.Run(tc.name+" before the read makes nothing", func(t *testing.T) {
			w := newConnectWorld(t)
			b := w.browser(w.signIn("acc_1", "ses_1"))
			answer, _ := w.played.Authorize(contracts.MailboxGmail, b.start(contracts.ConnectStart{Provider: contracts.MailboxGmail, HistoryDays: 30}), gmailAda)
			tc.land(w)
			if to, _ := b.back(answer); to != "/mailboxes#connect_error="+tc.want || w.prov.madeCount() != 0 {
				t.Fatalf("%s, made %d", to, w.prov.madeCount())
			}
		})
	}
	t.Run("a sign-out landing in the last moment, before the standing read", func(t *testing.T) {
		w := newConnectWorld(t)
		b := w.browser(w.signIn("acc_1", "ses_1"))
		answer, _ := w.played.Authorize(contracts.MailboxGmail, b.start(contracts.ConnectStart{Provider: contracts.MailboxGmail, HistoryDays: 30}), gmailAda)
		w.prov.beforeStanding = func() { w.sessions.signOut("ses_1") }
		if to, _ := b.back(answer); to != "/mailboxes#connect_error=signed_out" || w.prov.madeCount() != 0 {
			t.Fatal(to)
		}
	})
	t.Run("one landing after it leaves the mailbox made and disconnectable", func(t *testing.T) {
		w := newConnectWorld(t)
		b := w.browser(w.signIn("acc_1", "ses_1"))
		to := b.connect(contracts.MailboxGmail, gmailAda, contracts.ConnectStart{HistoryDays: 30})
		w.sessions.signOut("ses_1")
		id := strings.TrimPrefix(to, "/mailboxes/")
		if err := w.svc.Disconnect(context.Background(), mailboxes.Caller{Account: "acc_1", ConfirmedUntil: time.Now().Add(time.Hour)}, id); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("connecting again needs no free slot", func(t *testing.T) {
		w := newConnectWorld(t)
		b := w.browser(w.signIn("acc_1", "ses_1"))
		id := strings.TrimPrefix(b.connect(contracts.MailboxGmail, gmailAda, contracts.ConnectStart{HistoryDays: 30}), "/mailboxes/")
		for range mailboxes.MaxMailboxes - 1 {
			w.svc.Add("acc_1", "")
		}
		if to := b.connect(contracts.MailboxGmail, gmailAda, contracts.ConnectStart{Mailbox: id}); to != "/mailboxes/"+id {
			t.Fatal(to)
		}
		if g := w.prov.grants[id]; g.Version != 1 || len(g.Reconnects) != 1 {
			t.Fatalf("%+v", g)
		}
	})
}

// TestConnectAgainWithAnotherAccount is T11.
func TestConnectAgainWithAnotherAccount(t *testing.T) {
	w := newConnectWorld(t)
	b := w.browser(w.signIn("acc_1", "ses_1"))
	id := strings.TrimPrefix(b.connect(contracts.MailboxGmail, gmailAda, contracts.ConnectStart{HistoryDays: 30}), "/mailboxes/")
	before := *w.prov.grants[id]
	if to := b.connect(contracts.MailboxGmail, gmailBob, contracts.ConnectStart{Mailbox: id}); to != "/mailboxes#connect_error=provider_account_mismatch" {
		t.Fatal(to)
	}
	if g := w.prov.grants[id]; g.Version != before.Version || g.RefreshToken.Reveal() != before.RefreshToken.Reveal() {
		t.Fatal("the grant changed")
	}
	// Connecting again as another kind is another account by its kind; a
	// second mailbox of the same provider account is in use.
	resp := b.do(http.MethodPost, "/api/v1/mailboxes/connect/start", `{"provider":"gmail","mailbox":"`+w.svc.Add("acc_1", "").ID+`"}`, true)
	if connectCode(t, resp) != "provider_account_mismatch" {
		t.Fatal(resp.StatusCode)
	}
	if to := b.connect(contracts.MailboxGmail, gmailAda, contracts.ConnectStart{HistoryDays: 30}); to != "/mailboxes#connect_error=provider_account_in_use" {
		t.Fatal(to)
	}
	// Past ten reconnects in thirty days.
	w.prov.grants[id].Reconnects = make([]time.Time, contracts.MaxReconnects)
	if to := b.connect(contracts.MailboxGmail, gmailAda, contracts.ConnectStart{Mailbox: id}); to != "/mailboxes#connect_error=too_many_reconnects" {
		t.Fatal(to)
	}
}

// TestProviderErrorsAtTheRedirect is T10 and the cancelled and scope
// reasons through the route.
func TestProviderErrorsAtTheRedirect(t *testing.T) {
	w := newConnectWorld(t, outlookOpen)
	b := w.browser(w.signIn("acc_1", "ses_1"))
	admin := outlookAda
	admin.AdminApprovalNeeded = true
	if to := b.connect(contracts.MailboxOutlook, admin, contracts.ConnectStart{HistoryDays: 30}); to != "/mailboxes#connect_error=admin_approval_needed" {
		t.Fatal(to)
	}
	declined := outlookAda
	declined.Decline = true
	if to := b.connect(contracts.MailboxOutlook, declined, contracts.ConnectStart{HistoryDays: 30}); to != "/mailboxes#connect_error=provider_failed" {
		t.Fatal(to)
	}
	g := gmailAda
	g.Decline = true
	if to := b.connect(contracts.MailboxGmail, g, contracts.ConnectStart{HistoryDays: 30}); to != "/mailboxes#connect_error=cancelled" {
		t.Fatal(to)
	}
	// error_codes in the query, which the redirect does not carry, is read
	// by nothing.
	answer, _ := w.played.Authorize(contracts.MailboxOutlook, b.start(contracts.ConnectStart{Provider: contracts.MailboxOutlook, HistoryDays: 30}), declined)
	answer.Set("error_codes", "[65001]")
	if to, _ := b.back(answer); to != "/mailboxes#connect_error=provider_failed" {
		t.Fatal(to)
	}
	w.played.GoogleScope = func(string, []string) (string, bool) { return "openid email", false }
	if to := b.connect(contracts.MailboxGmail, gmailAda, contracts.ConnectStart{HistoryDays: 30}); to != "/mailboxes#connect_error=scope_not_granted" {
		t.Fatal(to)
	}
	w.played.GoogleScope = nil
	w.played.EditClaims = func(_ contracts.MailboxKind, _ string, c map[string]any) { c["aud"] = "another" }
	if to := b.connect(contracts.MailboxGmail, gmailAda, contracts.ConnectStart{HistoryDays: 30}); to != "/mailboxes#connect_error=provider_failed" {
		t.Fatal(to)
	}
	if w.prov.madeCount() != 0 {
		t.Fatal("made")
	}
	w.quiet("AADSTS", "Administrator", "consent")
}

// TestConnectOutlook is T202 through the route: the names profile adds
// reach neither the record, the grant, an answer nor a log line.
func TestConnectOutlook(t *testing.T) {
	w := newConnectWorld(t, outlookOpen)
	b := w.browser(w.signIn("acc_1", "ses_1"))
	to := b.connect(contracts.MailboxOutlook, outlookAda, contracts.ConnectStart{HistoryDays: 90})
	if !strings.HasPrefix(to, "/mailboxes/mbx_") {
		t.Fatal(to)
	}
	n := w.prov.made[0]
	if n.Subject.Canonical() != "outlook:"+msTenant+":"+msObject || n.Display != "ada@contoso.com" || !slices.Equal(n.Grant.Scopes, []string{"mail.read"}) {
		t.Fatalf("%+v", n)
	}
	if out := fmt.Sprintf("%+v %#v", n, n); strings.Contains(out, "Ada") || strings.Contains(out, "Lovelace") {
		t.Fatal(out)
	}
	resp := b.do(http.MethodGet, "/api/v1/mailboxes/"+strings.TrimPrefix(to, "/mailboxes/"), "", true)
	if raw, _ := io.ReadAll(resp.Body); bytes.Contains(raw, []byte("Lovelace")) {
		t.Fatal(string(raw))
	}
	w.quiet("Lovelace", "Ada", msObject, msTenant, "contoso")
}

// TestOutlookOff is T197's route half.
func TestOutlookOff(t *testing.T) {
	w := newConnectWorld(t) // outlook_open false; Microsoft's secret installed all the same
	b := w.browser(w.signIn("acc_1", "ses_1"))
	before := len(w.played.Seen())
	for _, body := range []string{`{"provider":"outlook","history_days":30}`, `{"provider":"outlook","mailbox":"mbx_x"}`} {
		resp := b.do(http.MethodPost, "/api/v1/mailboxes/connect/start", body, true)
		if connectCode(t, resp) != "providers_closed" || len(resp.Header.Values("Set-Cookie")) != 0 || w.trips() != 0 || b.mailCookie() != "" {
			t.Fatalf("%s: %d", body, resp.StatusCode)
		}
	}
	offered := decodeBody[contracts.MailboxProviders](t, b.do(http.MethodGet, "/api/v1/mailboxes/providers", "", true))
	if slices.Contains(offered.Kinds, contracts.MailboxOutlook) || !slices.Equal(offered.Kinds, []contracts.MailboxKind{contracts.MailboxGmail, contracts.MailboxIMAP}) {
		t.Fatal(offered.Kinds)
	}
	// A forged Outlook trip entry, sealed as the image would: nothing made,
	// nothing sent to Microsoft.
	state := oauth.NewState()
	cookie, err := w.cfg.Trips.Put(context.Background(), state, oauth.Trip{
		Account: "acc_1", Session: "ses_1", Provider: contracts.MailboxOutlook, Purpose: oauth.PurposeConnect, Verifier: "v", Nonce: "n",
	})
	if err != nil {
		t.Fatal(err)
	}
	b.jar.SetCookies(&url.URL{Scheme: "https", Host: connectHost}, []*http.Cookie{{Name: httpapi.MailConnectCookie, Value: cookie, Path: "/", Secure: true}})
	if to, _ := b.back(url.Values{"state": {state}, "code": {"c"}}); to != "/mailboxes#connect_error=providers_closed" || w.prov.madeCount() != 0 || len(w.played.Seen()) != before {
		t.Fatal(to)
	}
}

// TestOutlookSwitchAlone holds Outlook's switch on its own: in a
// configuration Check refuses (Microsoft's identifier while Outlook is off),
// with Microsoft's secret set for it, Outlook is still never connectable.
func TestOutlookSwitchAlone(t *testing.T) {
	w := newConnectWorld(t, func(p *pv.Config, _ *httpapi.ConnectConfig) { p.MicrosoftClientID = "set" })
	if w.cfg.Providers.OutlookOpen || w.cfg.Providers.MicrosoftClientID == "" || !w.cfg.OAuth.Ready(context.Background(), contracts.MailboxOutlook) {
		t.Fatal("the world is not the one this test needs")
	}
	b := w.browser(w.signIn("acc_1", "ses_1"))
	if got := connectCode(t, b.do(http.MethodPost, "/api/v1/mailboxes/connect/start", `{"provider":"outlook","history_days":30}`, true)); got != "providers_closed" || w.trips() != 0 {
		t.Fatal(got)
	}
	if k := decodeBody[contracts.MailboxProviders](t, b.do(http.MethodGet, "/api/v1/mailboxes/providers", "", true)).Kinds; slices.Contains(k, contracts.MailboxOutlook) {
		t.Fatal(k)
	}
}

// TestDormantAndNotReady is "Launch: one barrier" at the routes, and T16's
// readiness half: every connect route closed, nothing offered.
func TestDormantAndNotReady(t *testing.T) {
	check := func(t *testing.T, w *connectWorld, wantKinds []contracts.MailboxKind) {
		t.Helper()
		b := w.browser(w.signIn("acc_1", "ses_1"))
		offered := decodeBody[contracts.MailboxProviders](t, b.do(http.MethodGet, "/api/v1/mailboxes/providers", "", true))
		if !slices.Equal(offered.Kinds, wantKinds) {
			t.Fatalf("offered %v, want %v", offered.Kinds, wantKinds)
		}
		if len(wantKinds) != 0 {
			return
		}
		if len(offered.IMAP) != 0 || offered.GmailWeekly || offered.Kinds == nil {
			t.Fatalf("%+v", offered)
		}
		for path, body := range map[string]string{
			"/api/v1/mailboxes/connect/start":        newGmail,
			"/api/v1/mailboxes/connect/imap":         `{"host":"fastmail","username":"Ada@fastmail.com","app_password":"app-password-1","history_days":30}`,
			"/api/v1/mailboxes/mbx_x/reconnect/imap": `{"app_password":"app-password-1"}`,
		} {
			resp := b.do(http.MethodPost, path, body, true)
			if connectCode(t, resp) != "providers_closed" || len(resp.Header.Values("Set-Cookie")) != 0 {
				t.Fatalf("%s: %d", path, resp.StatusCode)
			}
		}
		if to, _ := b.back(url.Values{"state": {oauth.NewState()}, "code": {"c"}}); !strings.HasPrefix(to, "/mailboxes#connect_error=") {
			t.Fatal(to)
		}
		if w.trips() != 0 || w.imap.Tries() != 0 || w.prov.madeCount() != 0 {
			t.Fatal("something was made")
		}
	}
	t.Run("no connect configuration: the dormant image", func(t *testing.T) {
		w := newConnectWorld(t)
		w.h = w.handler(nil)
		check(t, w, nil)
	})
	t.Run("providers.open false", func(t *testing.T) {
		w := newConnectWorld(t, func(p *pv.Config, _ *httpapi.ConnectConfig) { p.Open = false })
		check(t, w, nil)
	})
	t.Run("Google's mail secret missing: no kind", func(t *testing.T) {
		w := newConnectWorld(t, outlookOpen)
		w.apps.set(oauth.AppGoogle, "", "")
		check(t, w, nil)
	})
	t.Run("Google's secret for another client identifier: no kind", func(t *testing.T) {
		w := newConnectWorld(t)
		w.apps.set(oauth.AppGoogle, "another.apps.googleusercontent.com", "s")
		check(t, w, nil)
	})
	t.Run("the closed list empty: no kind", func(t *testing.T) {
		w := newConnectWorld(t)
		w.imap.List = nil
		check(t, w, nil)
	})
	t.Run("Microsoft's secret missing leaves Gmail and IMAP", func(t *testing.T) {
		w := newConnectWorld(t, outlookOpen)
		w.apps.set(oauth.AppMicrosoft, "", "")
		check(t, w, []contracts.MailboxKind{contracts.MailboxGmail, contracts.MailboxIMAP})
	})
	t.Run("all three", func(t *testing.T) {
		w := newConnectWorld(t, outlookOpen)
		check(t, w, []contracts.MailboxKind{contracts.MailboxGmail, contracts.MailboxOutlook, contracts.MailboxIMAP})
		offered := decodeBody[contracts.MailboxProviders](t, w.browser(w.signIn("acc_1", "ses_1")).do(http.MethodGet, "/api/v1/mailboxes/providers", "", true))
		if len(offered.IMAP) != 1 || offered.IMAP[0].ID != "fastmail" || !offered.GmailWeekly || offered.HistoryDefault != 30 {
			t.Fatalf("%+v", offered)
		}
	})
}

// TestConnectIMAP is T60.
func TestConnectIMAP(t *testing.T) {
	w := newConnectWorld(t)
	b := w.browser(w.signIn("acc_1", "ses_1"))
	post := func(body string) *http.Response {
		return b.do(http.MethodPost, "/api/v1/mailboxes/connect/imap", body, true)
	}
	for body, want := range map[string]string{
		`{"host":"gmail","username":"a","app_password":"p","history_days":30}`:                                   "imap_host_unknown",
		`{"host":"imap.fastmail.com","username":"a","app_password":"p","history_days":30}`:                       "imap_host_unknown",
		`{"host":"fastmail","username":" a","app_password":"p","history_days":30}`:                               "invalid_body",
		`{"host":"fastmail","username":"a","app_password":"","history_days":30}`:                                 "invalid_body",
		`{"host":"fastmail","username":"a","app_password":"` + strings.Repeat("p", 129) + `","history_days":30}`: "invalid_body",
		`{"host":"fastmail","username":"a:b","app_password":"p","history_days":30}`:                              "invalid_body",
		`{"host":"fastmail","username":"a","app_password":"p","history_days":1}`:                                 "invalid_history",
		`{"host":"fastmail","username":"Ada@fastmail.com","app_password":"wrong-password","history_days":30}`:    "imap_login_failed",
		`{"host":"fastmail","username":"off@fastmail.com","app_password":"x","history_days":30}`:                 "imap_disabled",
	} {
		if got := connectCode(t, post(body)); got != want {
			t.Errorf("%s: %s, want %s", body, got, want)
		}
	}
	if w.prov.madeCount() != 0 || w.imap.Tries() != 2 {
		t.Fatalf("made %d, tried %d", w.prov.madeCount(), w.imap.Tries())
	}
	resp := post(`{"host":"fastmail","username":"Ada@fastmail.com","app_password":"app-password-1","history_days":30,"label":"Mine"}`)
	if resp.StatusCode != http.StatusCreated {
		t.Fatal(resp.StatusCode, connectCode(t, resp))
	}
	raw, _ := io.ReadAll(resp.Body)
	n := w.prov.made[0]
	if n.Subject.Canonical() != "imap:fastmail:ada@fastmail.com" || n.Grant.IMAP.Username != "Ada@fastmail.com" ||
		n.Grant.IMAP.AppPassword.Reveal() != "app-password-1" || w.imap.Tries() != 3 || n.Baseline != nil {
		t.Fatalf("%+v", n)
	}
	if bytes.Contains(raw, []byte("app-password")) || w.trips() != 0 {
		t.Fatal("the password answered, or a trip made")
	}
	// Unreachable host: provider_failed, nothing made.
	w.imap.Err = pv.ErrUnavailable
	if got := connectCode(t, post(`{"host":"fastmail","username":"x@fastmail.com","app_password":"p","history_days":30}`)); got != "provider_failed" {
		t.Fatal(got)
	}
	w.quiet("app-password", "wrong-password", "Ada@fastmail.com", "ada@fastmail.com")
}

// fakeImporter and fakeGrants are pull request 1's seams for the
// reconnect's login: OpenProvider and Grant.
type fakeImporter struct {
	mailboxes.Importer
	boxes map[string]mailboxes.ProviderBox
	err   error
}

func (f *fakeImporter) OpenProvider(_ context.Context, id string) (mailboxes.ProviderBox, error) {
	if f.err != nil {
		return mailboxes.ProviderBox{}, f.err
	}
	b, ok := f.boxes[id]
	if !ok {
		return mailboxes.ProviderBox{}, mailboxes.ErrProviderEnded
	}
	return b, nil
}

type fakeGrants struct {
	p *provisioner
}

func (g fakeGrants) Grant(_ context.Context, b mailboxes.ProviderBox) (*mailboxes.Grant, error) {
	g.p.mu.Lock()
	defer g.p.mu.Unlock()
	for id, gr := range g.p.grants {
		if g.p.subjects[id] == b.Subject.Canonical() {
			c := *gr
			return &c, nil
		}
	}
	return nil, mailboxes.ErrNoGrant
}

func (fakeGrants) PutGrant(context.Context, mailboxes.ProviderBox, *mailboxes.Grant) error {
	return errors.New("the routes write no grant")
}

// TestReconnectIMAP is T103.
func TestReconnectIMAP(t *testing.T) {
	w := newConnectWorld(t)
	b := w.browser(w.signIn("acc_1", "ses_1"))
	resp := b.do(http.MethodPost, "/api/v1/mailboxes/connect/imap", `{"host":"fastmail","username":"Ada@fastmail.com","app_password":"app-password-1","history_days":30}`, true)
	m := decodeBody[contracts.Mailbox](t, resp)
	subject := pv.Subject{Kind: contracts.MailboxIMAP, Host: "fastmail", ID: "ada@fastmail.com"}
	imp := &fakeImporter{boxes: map[string]mailboxes.ProviderBox{m.ID: {Account: "acc_1", Kind: contracts.MailboxIMAP, Subject: subject}}}
	w.cfg.IMAPAccounts = httpapi.GrantIMAPAccounts{Importer: imp, Grants: fakeGrants{w.prov}}
	reconnect := func(id, body string) *http.Response {
		return b.do(http.MethodPost, "/api/v1/mailboxes/"+id+"/reconnect/imap", body, true)
	}
	// The host refuses the new password: nothing written.
	if got := connectCode(t, reconnect(m.ID, `{"app_password":"not-it"}`)); got != "imap_login_failed" || w.prov.grants[m.ID].Version != 0 {
		t.Fatal(got)
	}
	w.imap.Accounts["fastmail\x00Ada@fastmail.com"] = "app-password-2"
	resp = reconnect(m.ID, `{"app_password":"app-password-2"}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatal(resp.StatusCode, connectCode(t, resp))
	}
	g := w.prov.grants[m.ID]
	if g.Version != 1 || g.IMAP.AppPassword.Reveal() != "app-password-2" || g.IMAP.Username != "Ada@fastmail.com" || g.IMAP.Host != "fastmail" {
		t.Fatalf("%+v", g)
	}
	// Without a grant, the record's subject; another account's or a
	// forwarding mailbox: refused.
	delete(w.prov.grants, m.ID)
	w.prov.grants[m.ID] = &mailboxes.Grant{Kind: contracts.MailboxIMAP, Subject: subject, IMAP: &pv.IMAPAccount{Host: "fastmail", Username: "ada@fastmail.com", AppPassword: pv.NewSecret("x")}}
	w.imap.Accounts["fastmail\x00ada@fastmail.com"] = "app-password-3"
	imp.boxes["mbx_nogrant"] = mailboxes.ProviderBox{Account: "acc_1", Kind: contracts.MailboxIMAP, Subject: pv.Subject{Kind: contracts.MailboxIMAP, Host: "fastmail", ID: "nogrant@fastmail.com"}}
	host, user, err := w.cfg.IMAPAccounts.IMAPAccount(context.Background(), mailboxes.Caller{Account: "acc_1"}, "mbx_nogrant")
	if err != nil || host != "fastmail" || user != "nogrant@fastmail.com" {
		t.Fatal(host, user, err)
	}
	if _, _, err := w.cfg.IMAPAccounts.IMAPAccount(context.Background(), mailboxes.Caller{Account: "acc_2"}, m.ID); !errors.Is(err, contracts.ErrNotFound) {
		t.Fatal(err)
	}
	imp.err = mailboxes.ErrProviderPaused
	if _, _, err := w.cfg.IMAPAccounts.IMAPAccount(context.Background(), mailboxes.Caller{Account: "acc_1"}, m.ID); !errors.Is(err, contracts.ErrNotFound) {
		t.Fatal(err)
	}
	imp.err = nil
	fwd := w.svc.Add("acc_1", "")
	if got := connectCode(t, reconnect(fwd.ID, `{"app_password":"p"}`)); got != "provider_account_mismatch" {
		t.Fatal(got)
	}
	if got := connectCode(t, reconnect("mbx_nope", `{"app_password":"p"}`)); got != "not_found" {
		t.Fatal(got)
	}
	if got := connectCode(t, reconnect(m.ID, `{"app_password":""}`)); got != "invalid_body" {
		t.Fatal(got)
	}
	w.quiet("app-password", "not-it")
}

// TestStagingTestSubjects is T117.
func TestStagingTestSubjects(t *testing.T) {
	staging := func(subjects ...string) worldOption {
		return func(p *pv.Config, c *httpapi.ConnectConfig) {
			c.Staging = true
			for _, s := range subjects {
				sub, err := pv.ParseSubject(s)
				if err != nil {
					panic(err)
				}
				p.TestSubjects = append(p.TestSubjects, sub)
			}
		}
	}
	w := newConnectWorld(t, staging("gmail:1001", "imap:fastmail:ada@fastmail.com"))
	b := w.browser(w.signIn("acc_1", "ses_1"))
	// Not listed: refused after the exchange and before any mail request.
	if to := b.connect(contracts.MailboxGmail, gmailBob, contracts.ConnectStart{HistoryDays: 30}); to != "/mailboxes#connect_error=provider_failed" ||
		w.gmail.opened() != 0 || w.prov.madeCount() != 0 {
		t.Fatal(to, w.gmail.opened())
	}
	if to := b.connect(contracts.MailboxGmail, gmailAda, contracts.ConnectStart{HistoryDays: 30}); !strings.HasPrefix(to, "/mailboxes/mbx_") {
		t.Fatal(to)
	}
	w.imap.Accounts["fastmail\x00other@fastmail.com"] = "p1"
	resp := b.do(http.MethodPost, "/api/v1/mailboxes/connect/imap", `{"host":"fastmail","username":"other@fastmail.com","app_password":"p1","history_days":30}`, true)
	if connectCode(t, resp) != "provider_failed" || w.imap.Tries() != 1 || w.prov.madeCount() != 1 {
		t.Fatal("an unlisted IMAP account")
	}
	resp = b.do(http.MethodPost, "/api/v1/mailboxes/connect/imap", `{"host":"fastmail","username":"Ada@fastmail.com","app_password":"app-password-1","history_days":30}`, true)
	if resp.StatusCode != http.StatusCreated {
		t.Fatal(resp.StatusCode)
	}
	// Microsoft's tid:oid, in a test build with Outlook switched on.
	w = newConnectWorld(t, outlookOpen, staging("outlook:"+msTenant+":"+msObject))
	b = w.browser(w.signIn("acc_1", "ses_1"))
	other := outlookAda
	other.Object = "11111111-0000-0000-0000-000000000000"
	if to := b.connect(contracts.MailboxOutlook, other, contracts.ConnectStart{HistoryDays: 30}); to != "/mailboxes#connect_error=provider_failed" {
		t.Fatal(to)
	}
	if to := b.connect(contracts.MailboxOutlook, outlookAda, contracts.ConnectStart{HistoryDays: 30}); !strings.HasPrefix(to, "/mailboxes/mbx_") {
		t.Fatal(to)
	}
	// Staging with the switch off refuses Outlook as T197 says.
	w = newConnectWorld(t, staging())
	b = w.browser(w.signIn("acc_1", "ses_1"))
	if got := connectCode(t, b.do(http.MethodPost, "/api/v1/mailboxes/connect/start", `{"provider":"outlook","history_days":30}`, true)); got != "providers_closed" {
		t.Fatal(got)
	}
	// Staging with no subject listed connects nobody.
	if to := b.connect(contracts.MailboxGmail, gmailAda, contracts.ConnectStart{HistoryDays: 30}); to != "/mailboxes#connect_error=provider_failed" {
		t.Fatal(to)
	}
}

// TestGmailBaselineFails is T160's trip half: a profile read that fails
// makes nothing.
func TestGmailBaselineFails(t *testing.T) {
	w := newConnectWorld(t)
	w.gmail.err = pv.ErrUnavailable
	b := w.browser(w.signIn("acc_1", "ses_1"))
	if to := b.connect(contracts.MailboxGmail, gmailAda, contracts.ConnectStart{HistoryDays: 30}); to != "/mailboxes#connect_error=provider_failed" || w.prov.madeCount() != 0 {
		t.Fatal(to)
	}
	if slices.Contains(w.prov.order, "standing") {
		t.Fatal("standing read after a failed baseline")
	}
	// No adapter composed: the same.
	w.cfg.Gmail = nil
	if to := b.connect(contracts.MailboxGmail, gmailAda, contracts.ConnectStart{HistoryDays: 30}); to != "/mailboxes#connect_error=provider_failed" {
		t.Fatal(to)
	}
}

// TestConsumedTripAcrossEnclaves is T72 at the routes: a replay after a
// restart through the other enclave, and two enclaves' callbacks for one
// state at once, with one consumer and one mailbox.
func TestConsumedTripAcrossEnclaves(t *testing.T) {
	w := newConnectWorld(t)
	b := w.browser(w.signIn("acc_1", "ses_1"))
	answer, _ := w.played.Authorize(contracts.MailboxGmail, b.start(contracts.ConnectStart{Provider: contracts.MailboxGmail, HistoryDays: 30}), gmailAda)
	// Enclave B: its own client and trips, the same storage and root.
	second := *w.cfg
	second.Trips = &oauth.Trips{Entries: w.mem, Keys: seedKeys("deployment")}
	enclaveA, enclaveB := w.h, w.handler(&second)
	var wg sync.WaitGroup
	locations := make([]string, 2)
	start := make(chan struct{})
	for i, h := range []http.Handler{enclaveA, enclaveB} {
		wg.Go(func() {
			<-start
			u := "https://" + connectHost + httpapi.MailConnectCallback + "?" + answer.Encode()
			r := httptest.NewRequest(http.MethodGet, u, nil)
			r.AddCookie(&http.Cookie{Name: httpapi.MailConnectCookie, Value: b.mailCookie()})
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, r)
			locations[i] = rec.Header().Get("Location")
		})
	}
	close(start)
	wg.Wait()
	ok := 0
	for _, l := range locations {
		if strings.HasPrefix(l, "/mailboxes/mbx_") {
			ok++
		} else if l != "/mailboxes#connect_error=provider_failed" {
			t.Fatal(l)
		}
	}
	if ok != 1 || w.prov.madeCount() != 1 {
		t.Fatalf("%v, made %d", locations, w.prov.madeCount())
	}
	// Restarted, through either: nothing.
	w.h = w.handler(&second)
	if to, _ := b.back(answer); to != "/mailboxes#connect_error=provider_failed" || w.prov.madeCount() != 1 {
		t.Fatal(to)
	}
}

// TestMailAppsRoute is T16's operator half.
func TestMailAppsRoute(t *testing.T) {
	svc := &fakeMailAppService{apps: map[string]contracts.ProviderApp{}}
	cfg := pv.Closed()
	cfg.GoogleClientID = "mail.apps.googleusercontent.com"
	h := httpapi.MailApps(svc, cfg, slog.New(slog.DiscardHandler))
	do := func(method, path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "https://api.permaily.test"+path, strings.NewReader(body))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec
	}
	const secret = "GOCSPX-mail-secret"
	if rec := do("PUT", "/v1/admin/providers/google-mail", `{"client_id":"another","client_secret":"`+secret+`"}`); rec.Code != 400 || len(svc.apps) != 0 ||
		strings.Contains(rec.Body.String(), secret) {
		t.Fatal(rec.Code, rec.Body.String())
	}
	if rec := do("PUT", "/v1/admin/providers/microsoft-mail", `{"client_id":"x","client_secret":"`+secret+`"}`); rec.Code != 400 {
		t.Fatal("Microsoft's set before Outlook's release:", rec.Code)
	}
	if rec := do("PUT", "/v1/admin/providers/google-mail", `{"client_id":"mail.apps.googleusercontent.com","client_secret":"`+secret+`"}`); rec.Code != 200 ||
		strings.Contains(rec.Body.String(), secret) {
		t.Fatal(rec.Code, rec.Body.String())
	}
	if rec := do("GET", "/v1/admin/providers/google-mail", ""); rec.Code != 200 || !strings.Contains(rec.Body.String(), "mail.apps") || strings.Contains(rec.Body.String(), secret) {
		t.Fatal(rec.Code, rec.Body.String())
	}
	if rec := do("DELETE", "/v1/admin/providers/google-mail", ""); rec.Code != 204 || len(svc.apps) != 0 {
		t.Fatal(rec.Code)
	}
	if rec := do("GET", "/v1/admin/providers/google-mail", ""); rec.Code != 404 {
		t.Fatal(rec.Code)
	}
	if rec := do("POST", "/v1/admin/providers/google-mail", ""); rec.Code != 405 {
		t.Fatal(rec.Code)
	}
	if rec := do("PUT", "/v1/admin/providers/outlook-mail", `{}`); rec.Code != 404 {
		t.Fatal(rec.Code)
	}
	if rec := do("PUT", "/v1/admin/providers/google-mail", `not json`); rec.Code != 400 {
		t.Fatal(rec.Code)
	}
	// Set, the kinds are offered; removed, none is (joint readiness).
	w := newConnectWorld(t)
	w.apps.set(oauth.AppGoogle, "", "")
	b := w.browser(w.signIn("acc_1", "ses_1"))
	if k := decodeBody[contracts.MailboxProviders](t, b.do(http.MethodGet, "/api/v1/mailboxes/providers", "", true)).Kinds; len(k) != 0 {
		t.Fatal(k)
	}
	w.apps.set(oauth.AppGoogle, w.played.GoogleClient, w.played.Secret)
	if k := decodeBody[contracts.MailboxProviders](t, b.do(http.MethodGet, "/api/v1/mailboxes/providers", "", true)).Kinds; len(k) != 2 {
		t.Fatal(k)
	}
}

type fakeMailAppService struct {
	apps map[string]contracts.ProviderApp
}

func (f *fakeMailAppService) MailAppInfo(_ context.Context, name string) (*contracts.ProviderApp, error) {
	a, ok := f.apps[name]
	if !ok {
		return nil, contracts.ErrNotFound
	}
	return &a, nil
}

func (f *fakeMailAppService) SetMailApp(_ context.Context, name string, in contracts.ProviderAppSet) (*contracts.ProviderApp, error) {
	a := contracts.ProviderApp{Provider: name, ClientID: in.ClientID}
	f.apps[name] = a
	return &a, nil
}

func (f *fakeMailAppService) RemoveMailApp(_ context.Context, name string) error {
	delete(f.apps, name)
	return nil
}

func TestTheMailCallbackIsTheOnlyCrossSiteConnectRoute(t *testing.T) {
	w := newConnectWorld(t)
	b := w.browser(w.signIn("acc_1", "ses_1"))
	for _, path := range []string{"/api/v1/mailboxes/providers", "/api/v1/mailboxes/connect/start"} {
		if resp := b.do(http.MethodGet, path, "", false); resp.StatusCode != http.StatusForbidden {
			t.Fatalf("%s: %d", path, resp.StatusCode)
		}
	}
	if resp := b.do(http.MethodPost, httpapi.MailConnectCallback, "", false); resp.StatusCode != http.StatusForbidden {
		t.Fatal(resp.StatusCode)
	}
	if resp := b.do(http.MethodPost, httpapi.MailConnectCallback, "", true); resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatal(resp.StatusCode)
	}
	if resp := b.do(http.MethodDelete, "/api/v1/mailboxes/providers", "", true); resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatal(resp.StatusCode)
	}
}
