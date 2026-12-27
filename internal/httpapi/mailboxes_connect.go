package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/domain"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/oauth"
	"github.com/permaily-org/permaily/internal/services/accounts"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
)

// Connecting a mailbox to a provider (ADR 0042, "Connecting with Google and
// Microsoft", "IMAP", "Launch: one barrier"): the providers offered, the
// trip's start and its callback for Gmail and Outlook, and the IMAP connect
// and reconnect. Every route answers providers_closed first, before any
// pending entry, cookie or provider address is made, unless the image is
// open, the kind is switched on (Outlook's own switch) and joint readiness
// holds now: Google's mail secret set for the image's client identifier,
// the closed IMAP list not empty, and for Outlook Microsoft's secret too
// (choice 35). The adapter decides what is offered and checks the trip; the
// mailbox and its grant are made by mailboxes.Provisioner (pull request 1),
// which reads the account's standing and calls Standing immediately before
// its commit.

// MailConnectCookie ties a trip to connect a mailbox to the browser that
// started it (ADR 0042, "The trip", step 1): set exactly as the sign-in
// trip's cookie is, for the trip's ten minutes, and never set or cleared by
// a callback (H13, choice 47).
const MailConnectCookie = "__Host-permaily-mailconnect"

// MailConnectCallback is where Google and Microsoft send the browser back
// from connecting a mailbox, registered with each mail application to the
// letter.
const MailConnectCallback = "/api/v1/mailboxes/connect/callback"

// maxConnectBody bounds a connect request's body: an IMAP username and app
// password, a label and room.
const maxConnectBody = 4 << 10

// decodeStrict reads exactly one JSON value of the request's body into v,
// within limit: no field v does not know, and nothing after the value but
// white space, read through the same bounded reader, so trailing data or a
// body past limit is invalid_body before anything is done with the value.
// decodeUpTo, which the older routes use, stops after the first value.
func decodeStrict(w http.ResponseWriter, r *http.Request, v any, limit int64) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		writeInvalidBody(w)
		return false
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		writeInvalidBody(w)
		return false
	}
	return true
}

// ConnectSessions is what the connect routes ask of accounts beyond the
// session behind a cookie: whether the session that started a connection
// is still open, of the same sign-out generation (*accounts.Service).
type ConnectSessions interface {
	Sessions
	SessionOpen(ctx context.Context, accountID, id string, signOuts int) (bool, error)
}

// IMAPAccounts reads the host and username of one of the caller's IMAP
// mailboxes, for its reconnect: they are sealed in its grant, which the
// routes do not open. GrantIMAPAccounts implements it on pull request 1's
// seams.
type IMAPAccounts interface {
	IMAPAccount(ctx context.Context, c mailboxes.Caller, mailbox string) (host, username string, err error)
}

// ConnectConfig is what the connect routes are made of. Without one (a
// dormant image, which composes none) every connect route answers
// providers_closed and nothing is offered.
type ConnectConfig struct {
	// Providers is the image's providers configuration: the barrier, Outlook's
	// switch, the client identifiers and staging's test subjects.
	Providers providers.Config
	// Staging says the image is a staging image: a connection whose identity
	// is not one of Providers.TestSubjects is refused after the exchange (or
	// the login) and before any mail is read (choice 33). Test subjects are
	// enforced whenever there are any, staging or not.
	Staging bool
	// OAuth is the OAuth client, through the provider egress; Trips keeps the
	// trips.
	OAuth *oauth.Client
	Trips *oauth.Trips
	// Provisioner makes the mailbox and writes its grant.
	Provisioner mailboxes.Provisioner
	// IMAP is the closed list and its one login (pull request 6's adapter).
	IMAP providers.IMAPLogin
	// IMAPAccounts reads an IMAP mailbox's login for its reconnect.
	IMAPAccounts IMAPAccounts
	// Gmail is Gmail's adapter, whose Baseline reads users.getProfile's
	// historyId with the exchange's access token (ADR 0042, "Provisioning",
	// step 3).
	Gmail providers.Adapter
	// Budget is the bucket a connection's provider calls are charged to.
	Budget func(kind contracts.MailboxKind) providers.Budget
	// Sessions are the session checks.
	Sessions ConnectSessions
	// Reserve takes one of the enclave's connect-time reservations (ADR
	// 0042, "Memory": a token exchange, the ID token's keys, an IMAP trial
	// login and users.getProfile, 1.5 MiB each, four at once, outside the
	// poller's slots) before a callback exchanges its code and before an
	// IMAP login; its release is called when the request's work ends. An
	// error answers provider_failed before anything of the provider is
	// read. Nil reserves nothing (the routes' own tests).
	Reserve func(ctx context.Context) (release func(), err error)
	// IMAPTrial takes one of a failure domain's sessions for an IMAP trial
	// login (ADR 0042, G16: providersync's IMAPTrial), by the host's
	// identifier, before the login dials; its release is called once the
	// login ends. An error answers provider_failed. Nil takes none.
	IMAPTrial func(ctx context.Context, host string) (release func(), err error)
	// Now is the clock (time.Now).
	Now func() time.Time
}

// trial takes the IMAP trial login's session of host's failure domain, or
// answers provider_failed.
func (k *connector) trial(ctx context.Context, host string) (func(), error) {
	if k.cfg.IMAPTrial == nil {
		return func() {}, nil
	}
	release, err := k.cfg.IMAPTrial(ctx, host)
	if err != nil {
		return nil, contracts.ErrConnectFailed
	}
	return release, nil
}

// reserve takes a connect-time reservation, or answers why not: the
// failure is provider_failed, the generic one.
func (k *connector) reserve(ctx context.Context) (func(), error) {
	if k.cfg == nil || k.cfg.Reserve == nil {
		return func() {}, nil
	}
	release, err := k.cfg.Reserve(ctx)
	if err != nil {
		return nil, contracts.ErrConnectFailed
	}
	return release, nil
}

// connector is the connect routes over one mailboxes API.
type connector struct {
	cfg *ConnectConfig
	svc MailboxesService
	log *slog.Logger
}

func (k *connector) now() time.Time {
	if k.cfg.Now != nil {
		return k.cfg.Now()
	}
	return time.Now()
}

// mountConnect adds the connect routes to the mailboxes API's mux.
func mountConnect(mux *AppMux, base string, k *connector, in func(func(http.ResponseWriter, *http.Request, mailboxes.Caller)) http.HandlerFunc,
	signedIn func(func(http.ResponseWriter, *http.Request, *accounts.Authenticated)) http.HandlerFunc) {
	mux.HandleFunc("GET "+base+"/providers", in(k.offered))
	// Each other method by name: a path without one would conflict with
	// GET /api/v1/mailboxes/{id}.
	for _, m := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		mux.HandleFunc(m+" "+base+"/providers", refuse(http.MethodGet))
	}
	mux.HandleFunc("POST "+base+"/connect/start", signedIn(k.start))
	mux.HandleFunc(base+"/connect/start", refuse(http.MethodPost))
	mux.HandleFunc("GET "+MailConnectCallback, k.callback)
	mux.HandleFunc(MailConnectCallback, refuse(http.MethodGet))
	mux.HandleFunc("POST "+base+"/connect/imap", signedIn(k.connectIMAP))
	mux.HandleFunc(base+"/connect/imap", refuse(http.MethodPost))
	mux.HandleFunc("POST "+base+"/{id}/reconnect/imap", signedIn(k.reconnectIMAP))
	mux.HandleFunc(base+"/{id}/reconnect/imap", refuse(http.MethodPost))
}

// open is the image's barrier (providers.open): every connect route checks
// it before it reads anything of the request but the session.
func (k *connector) open() bool { return k.cfg != nil && k.cfg.Providers.Open }

// ready says whether kind can be connected now (ADR 0042, "Launch: one
// barrier"): the image open, Outlook's switch on for Outlook, and joint
// readiness at this very request: Google's mail secret set for the image's
// identifier and the closed IMAP list not empty, for every kind, and
// Microsoft's secret for Outlook. Nothing is stored about an earlier
// opening.
func (k *connector) ready(ctx context.Context, kind contracts.MailboxKind) bool {
	c := k.cfg
	if c == nil || !c.Providers.Open || !kind.FromProvider() {
		return false
	}
	if kind == contracts.MailboxOutlook && !c.Providers.OutlookOpen {
		return false
	}
	if c.OAuth == nil || c.Trips == nil || c.Provisioner == nil || c.IMAP == nil || c.Budget == nil || c.Sessions == nil {
		return false
	}
	if len(c.IMAP.Hosts()) == 0 || !c.OAuth.Ready(ctx, contracts.MailboxGmail) {
		return false
	}
	return kind != contracts.MailboxOutlook || c.OAuth.Ready(ctx, contracts.MailboxOutlook)
}

// offered is GET /api/v1/mailboxes/providers: the kinds that can be
// connected now, in the app's order, and nothing while none can (T16,
// T197).
func (k *connector) offered(w http.ResponseWriter, r *http.Request, _ mailboxes.Caller) {
	out := contracts.MailboxProviders{
		Kinds: []contracts.MailboxKind{}, IMAP: []contracts.IMAPProvider{},
		HistoryDays: contracts.ProviderHistoryDays, HistoryDefault: contracts.ProviderHistoryDefault,
	}
	for _, kind := range contracts.MailboxProviderKinds {
		if k.ready(r.Context(), kind) {
			out.Kinds = append(out.Kinds, kind)
		}
	}
	if slices.Contains(out.Kinds, contracts.MailboxIMAP) {
		for _, h := range k.cfg.IMAP.Hosts() {
			out.IMAP = append(out.IMAP, contracts.IMAPProvider{ID: h.ID, Brand: h.Brand, Host: h.Host, AppPasswords: h.AppPasswords})
		}
	}
	// Google's testing mode holds until its verification, which no release
	// says yet: a Gmail mailbox is connected again every seven days
	// (decision 6, choice 6).
	out.GmailWeekly = slices.Contains(out.Kinds, contracts.MailboxGmail)
	writeJSON(w, out)
}

// historyAndLabel checks a new mailbox's history and label.
func historyAndLabel(days int, label string) error {
	if !slices.Contains(contracts.ProviderHistoryDays, days) || days > contracts.MailboxRetentionDefault {
		return contracts.ErrInvalidHistory
	}
	if !domain.MailboxLabel(label) {
		return contracts.ErrInvalidLabel
	}
	return nil
}

// slotFree answers contracts.ErrTooManyMailboxes when the account has no
// free slot now; the creation's strict read checks it again.
func (k *connector) slotFree(ctx context.Context, c mailboxes.Caller) error {
	list, err := k.svc.List(ctx, c)
	if err != nil {
		return err
	}
	if len(list.Mailboxes) >= list.Limit {
		return contracts.ErrTooManyMailboxes
	}
	return nil
}

// toConnectAgain is the caller's mailbox of kind, for connecting it again:
// the service's answer for one that is not the caller's, the record's for
// one that cannot be read, and provider_account_mismatch for one of
// another kind, whose provider account is another by its kind.
func (k *connector) toConnectAgain(ctx context.Context, c mailboxes.Caller, id string, kind contracts.MailboxKind) error {
	m, err := k.svc.Get(ctx, c, id)
	switch {
	case err != nil:
		return err
	case m.State == contracts.MailboxUnreadable:
		return contracts.ErrMailboxUnreadable
	case m.Kind != kind:
		return contracts.ErrProviderAccountMismatch
	}
	return nil
}

// start is POST /api/v1/mailboxes/connect/start (ADR 0042, "The trip",
// step 1).
func (k *connector) start(w http.ResponseWriter, r *http.Request, who *accounts.Authenticated) {
	ctx := r.Context()
	// The image's barrier before anything of the request is read (T71).
	if !k.open() {
		failed(w, r, k.log, contracts.ErrProvidersClosed)
		return
	}
	var in contracts.ConnectStart
	if !decodeStrict(w, r, &in, maxConnectBody) {
		return
	}
	if in.Provider != contracts.MailboxGmail && in.Provider != contracts.MailboxOutlook {
		writeInvalidBody(w)
		return
	}
	// Before anything is made: no entry, no cookie, no provider address.
	if !k.ready(ctx, in.Provider) {
		failed(w, r, k.log, contracts.ErrProvidersClosed)
		return
	}
	c := mailboxes.Caller{Account: who.AccountID, ConfirmedUntil: who.Session.ConfirmedUntil}
	if err := k.svc.CheckChange(ctx, c, ""); err != nil {
		failed(w, r, k.log, err)
		return
	}
	trip := oauth.Trip{Account: who.AccountID, Session: who.Session.ID, SignOuts: who.SignOuts(), Provider: in.Provider, Purpose: oauth.PurposeConnect}
	if in.Mailbox != "" {
		if err := k.toConnectAgain(ctx, c, in.Mailbox, in.Provider); err != nil {
			failed(w, r, k.log, err)
			return
		}
		trip.Purpose, trip.Mailbox = oauth.PurposeReconnect, in.Mailbox
	} else {
		if err := historyAndLabel(in.HistoryDays, in.Label); err != nil {
			failed(w, r, k.log, err)
			return
		}
		if err := k.slotFree(ctx, c); err != nil {
			failed(w, r, k.log, err)
			return
		}
		trip.HistoryDays, trip.Label = in.HistoryDays, in.Label
	}
	state := oauth.NewState()
	started, err := k.cfg.OAuth.Begin(in.Provider, state)
	if err != nil {
		failed(w, r, k.log, contracts.ErrProvidersClosed)
		return
	}
	trip.Verifier, trip.Nonce = started.Verifier, started.Nonce
	cookie, err := k.cfg.Trips.Put(ctx, state, trip)
	if err != nil {
		failed(w, r, k.log, err)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: MailConnectCookie, Value: cookie, Path: "/", MaxAge: int(oauth.TripLife / time.Second),
		Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode,
	})
	writeJSON(w, contracts.ConnectStarted{URL: started.URL, ExpiresIn: int(oauth.TripLife / time.Second)})
}

// callbackQuery reads the provider's answer at the redirect (ADR 0042, "The
// trip", step 3): every parameter at most once; a state of 43 base64url
// characters; a code and no error, or an error and no code. Anything else
// is malformed and refused before any read. Parameters it does not read
// (Google adds scope, authuser and prompt) are left.
func callbackQuery(raw string) (q url.Values, ok bool) {
	q, err := url.ParseQuery(raw)
	if err != nil {
		return nil, false
	}
	for _, v := range q {
		if len(v) != 1 {
			return nil, false
		}
	}
	if !oauth.ValidState(q.Get("state")) || q.Has("code") == q.Has("error") || q.Has("code") && q.Get("code") == "" {
		return nil, false
	}
	return q, true
}

// callback is GET /api/v1/mailboxes/connect/callback (ADR 0042, "The
// trip", steps 3 to 7): a navigation from the provider's site, which the
// session cookie (SameSite=Strict) does not come with. It answers only with
// where the browser goes in the app: the mailbox, or
// /mailboxes#connect_error=<one of contracts.ConnectReasons>; never a word
// of the provider's. It sets and clears no cookie.
func (k *connector) callback(w http.ResponseWriter, r *http.Request) {
	path, err := k.arrive(r)
	if err != nil {
		var known *contracts.Error
		if !errors.As(err, &known) {
			internal(r, k.log, err)
		}
		path = "/mailboxes#connect_error=" + connectReason(err)
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	http.Redirect(w, r, path, http.StatusSeeOther)
}

// connectReason is the fixed reason a connection ended with: one of
// contracts.ConnectReasons, provider_failed for anything else.
func connectReason(err error) string {
	var known *contracts.Error
	if errors.As(err, &known) && slices.Contains(contracts.ConnectReasons, known.Code) {
		return known.Code
	}
	return contracts.ErrConnectFailed.Code
}

// arrive ends a trip and answers the path of the mailbox made or connected
// again.
func (k *connector) arrive(r *http.Request) (string, error) {
	ctx := r.Context()
	// A dormant image (providers.open false) ends no trip: before anything
	// of the answer is read it consumes nothing and answers
	// providers_closed, as every other connect route (T71).
	if !k.open() || k.cfg.Trips == nil {
		return "", contracts.ErrProvidersClosed
	}
	q, ok := callbackQuery(r.URL.RawQuery)
	if !ok {
		return "", contracts.ErrConnectFailed
	}
	cookie := ""
	if c, err := r.Cookie(MailConnectCookie); err == nil {
		cookie = c.Value
	}
	// The cookie first, then the entry consumed at the version read: a
	// callback without this trip's cookie consumes nothing.
	trip, err := k.cfg.Trips.Consume(ctx, q.Get("state"), cookie)
	switch {
	case errors.Is(err, oauth.ErrTripUnknown), errors.Is(err, oauth.ErrTripNotThisBrowser):
		k.log.Info("mailboxes: a connection's callback matched no trip of this browser")
		return "", contracts.ErrConnectFailed
	case err != nil:
		return "", err
	}
	// A trip entry of a kind this image does not connect, or not now (one
	// forged in the storage, or begun before a secret was removed), makes
	// nothing (T197).
	if !k.ready(ctx, trip.Provider) || trip.Provider != contracts.MailboxGmail && trip.Provider != contracts.MailboxOutlook {
		return "", contracts.ErrProvidersClosed
	}
	// A browser that is signed in to another account meanwhile: refused
	// (T12). Without a session cookie, the trip's sealed session is used.
	if c, err := r.Cookie(SessionCookie); err == nil {
		if who, err := k.cfg.Sessions.Authenticate(ctx, c.Value); err == nil && who.AccountID != trip.Account {
			return "", contracts.ErrConnectFailed
		}
	}
	if q.Has("error") {
		return "", oauth.RedirectError(trip.Provider, q.Get("error"), q.Get("error_description"))
	}
	release, err := k.reserve(ctx)
	if err != nil {
		return "", err
	}
	defer release()
	b := k.cfg.Budget(trip.Provider)
	g, err := k.cfg.OAuth.Exchange(ctx, trip.Provider, q.Get("code"), trip.Started(), b)
	if err != nil {
		k.log.Info("mailboxes: a connection's answer was refused", "provider", string(trip.Provider), "why", domain.Redacted(err))
		return "", err
	}
	if !k.testSubject(g.Subject) {
		return "", contracts.ErrConnectFailed
	}
	c := mailboxes.Caller{Account: trip.Account}
	standing := k.standing(trip.Account, trip.Session, trip.SignOuts)
	if trip.Purpose == oauth.PurposeReconnect {
		m, err := k.cfg.Provisioner.ReconnectProvider(ctx, c, trip.Mailbox, mailboxes.Reconnection{
			Subject: g.Subject, RefreshToken: g.RefreshToken, Scopes: g.Scopes, Standing: standing,
		})
		if err != nil {
			return "", err
		}
		return "/mailboxes/" + url.PathEscape(m.ID), nil
	}
	n := mailboxes.NewProvider{
		Kind: trip.Provider, Subject: g.Subject, Display: g.Display, HistoryDays: trip.HistoryDays, Label: trip.Label,
		Grant: mailboxes.Grant{
			Kind: trip.Provider, Subject: g.Subject, RefreshToken: g.RefreshToken, Scopes: g.Scopes, GrantedAt: k.now(), State: mailboxes.GrantOK,
		},
		Standing: standing,
	}
	if trip.Provider == contracts.MailboxGmail {
		n.Baseline = k.gmailBaseline(g.AccessToken, b)
	}
	m, err := k.cfg.Provisioner.ConnectProvider(ctx, c, n)
	if err != nil {
		return "", err
	}
	return "/mailboxes/" + url.PathEscape(m.ID), nil
}

// gmailBaseline reads users.getProfile's historyId with the exchange's
// access token, through Gmail's adapter: the baseline sealed in the record
// (ADR 0042, "Provisioning", step 3, H6). Its failure makes nothing.
func (k *connector) gmailBaseline(access providers.Secret, b providers.Budget) func(context.Context) (uint64, error) {
	return func(ctx context.Context) (uint64, error) {
		if k.cfg.Gmail == nil {
			return 0, contracts.ErrConnectFailed
		}
		src, err := k.cfg.Gmail.Open(ctx, providers.Credential{Kind: contracts.MailboxGmail, AccessToken: access}, b)
		if err != nil {
			return 0, err
		}
		defer src.Close()
		p, err := src.Baseline(ctx, providers.Scope{Kind: contracts.MailboxGmail})
		if err != nil {
			return 0, err
		}
		if p.HistoryID == 0 {
			return 0, contracts.ErrConnectFailed
		}
		return p.HistoryID, nil
	}
}

// standing is the trip's final check (ADR 0042, "The trip", step 6), which
// the Provisioner calls immediately before its commit: the session that
// started it still open, of the same sign-out generation.
func (k *connector) standing(account, session string, signOuts int) func(context.Context) error {
	return func(ctx context.Context) error {
		open, err := k.cfg.Sessions.SessionOpen(ctx, account, session, signOuts)
		if err != nil {
			return err
		}
		if !open {
			return contracts.ErrSignedOut
		}
		return nil
	}
}

// testSubject says whether s may be connected: on staging, or wherever test
// subjects are compiled, only one of them (choice 33, T117).
func (k *connector) testSubject(s providers.Subject) bool {
	if !k.cfg.Staging && len(k.cfg.Providers.TestSubjects) == 0 {
		return true
	}
	return slices.ContainsFunc(k.cfg.Providers.TestSubjects, func(t providers.Subject) bool { return t.Canonical() == s.Canonical() })
}

// imapCredential is printable ASCII without a space at either end, 1 to
// limit bytes: an IMAP username or app password.
func imapCredential(v string, limit int) bool {
	if v == "" || len(v) > limit || v[0] == ' ' || v[len(v)-1] == ' ' {
		return false
	}
	for i := 0; i < len(v); i++ {
		if v[i] < 0x20 || v[i] > 0x7e {
			return false
		}
	}
	return true
}

// listed is the closed list's host with id.
func (k *connector) listed(id string) bool {
	return slices.ContainsFunc(k.cfg.IMAP.Hosts(), func(h providers.IMAPHost) bool { return h.ID == id })
}

// loginFailure is the answer to a login the host refused: never the
// host's words.
func loginFailure(err error) error {
	switch {
	case errors.Is(err, providers.ErrAuthenticationFailed):
		return contracts.ErrIMAPLoginFailed
	case errors.Is(err, providers.ErrLoginDisabled):
		return contracts.ErrIMAPDisabled
	case errors.Is(err, providers.ErrInvalid):
		return contracts.ErrIMAPHostUnknown
	}
	return contracts.ErrConnectFailed
}

// connectIMAP is POST /api/v1/mailboxes/connect/imap (ADR 0042, "The
// connection"): one login tried before anything is made; the app password
// is never answered, logged or kept outside the sealed grant.
func (k *connector) connectIMAP(w http.ResponseWriter, r *http.Request, who *accounts.Authenticated) {
	ctx := r.Context()
	if !k.ready(ctx, contracts.MailboxIMAP) {
		failed(w, r, k.log, contracts.ErrProvidersClosed)
		return
	}
	c := mailboxes.Caller{Account: who.AccountID, ConfirmedUntil: who.Session.ConfirmedUntil}
	if err := k.svc.CheckChange(ctx, c, ""); err != nil {
		failed(w, r, k.log, err)
		return
	}
	var in contracts.ConnectIMAP
	if !decodeStrict(w, r, &in, maxConnectBody) {
		return
	}
	account := providers.IMAPAccount{Host: in.Host, Username: in.Username, AppPassword: providers.NewSecret(in.AppPassword)}
	in.AppPassword = ""
	if !k.listed(in.Host) {
		failed(w, r, k.log, contracts.ErrIMAPHostUnknown)
		return
	}
	subject := providers.Subject{Kind: contracts.MailboxIMAP, Host: in.Host, ID: strings.ToLower(in.Username)}
	if !imapCredential(account.Username, contracts.MaxIMAPUsername) || !imapCredential(account.AppPassword.Reveal(), contracts.MaxIMAPAppPassword) ||
		subject.Check() != nil {
		writeInvalidBody(w)
		return
	}
	if err := historyAndLabel(in.HistoryDays, in.Label); err != nil {
		failed(w, r, k.log, err)
		return
	}
	if err := k.slotFree(ctx, c); err != nil {
		failed(w, r, k.log, err)
		return
	}
	release, err := k.reserve(ctx)
	if err != nil {
		failed(w, r, k.log, err)
		return
	}
	defer release()
	session, err := k.trial(ctx, account.Host)
	if err != nil {
		failed(w, r, k.log, err)
		return
	}
	defer session()
	if err := k.cfg.IMAP.Login(ctx, account, k.cfg.Budget(contracts.MailboxIMAP)); err != nil {
		failed(w, r, k.log, loginFailure(err))
		return
	}
	if !k.testSubject(subject) {
		failed(w, r, k.log, contracts.ErrConnectFailed)
		return
	}
	acc := account
	m, err := k.cfg.Provisioner.ConnectProvider(ctx, c, mailboxes.NewProvider{
		Kind: contracts.MailboxIMAP, Subject: subject, HistoryDays: in.HistoryDays, Label: in.Label,
		Grant:    mailboxes.Grant{Kind: contracts.MailboxIMAP, Subject: subject, IMAP: &acc, GrantedAt: k.now(), State: mailboxes.GrantOK},
		Standing: k.standing(who.AccountID, who.Session.ID, who.SignOuts()),
	})
	if err != nil {
		failed(w, r, k.log, err)
		return
	}
	writeJSONStatus(w, http.StatusCreated, m)
}

// reconnectIMAP is POST /api/v1/mailboxes/{id}/reconnect/imap: the same
// host and username, a new app password tried once, the grant written at
// the version read, the cursors kept (T103).
func (k *connector) reconnectIMAP(w http.ResponseWriter, r *http.Request, who *accounts.Authenticated) {
	ctx := r.Context()
	if !k.ready(ctx, contracts.MailboxIMAP) || k.cfg.IMAPAccounts == nil {
		failed(w, r, k.log, contracts.ErrProvidersClosed)
		return
	}
	c := mailboxes.Caller{Account: who.AccountID, ConfirmedUntil: who.Session.ConfirmedUntil}
	id := r.PathValue("id")
	if err := k.svc.CheckChange(ctx, c, id); err != nil {
		failed(w, r, k.log, err)
		return
	}
	var in contracts.ReconnectIMAP
	if !decodeStrict(w, r, &in, maxConnectBody) {
		return
	}
	password := providers.NewSecret(in.AppPassword)
	in.AppPassword = ""
	if !imapCredential(password.Reveal(), contracts.MaxIMAPAppPassword) {
		writeInvalidBody(w)
		return
	}
	if err := k.toConnectAgain(ctx, c, id, contracts.MailboxIMAP); err != nil {
		failed(w, r, k.log, err)
		return
	}
	host, username, err := k.cfg.IMAPAccounts.IMAPAccount(ctx, c, id)
	if err != nil {
		failed(w, r, k.log, err)
		return
	}
	if !k.listed(host) {
		failed(w, r, k.log, contracts.ErrIMAPHostUnknown)
		return
	}
	account := providers.IMAPAccount{Host: host, Username: username, AppPassword: password}
	subject := providers.Subject{Kind: contracts.MailboxIMAP, Host: host, ID: strings.ToLower(username)}
	release, err := k.reserve(ctx)
	if err != nil {
		failed(w, r, k.log, err)
		return
	}
	defer release()
	session, err := k.trial(ctx, account.Host)
	if err != nil {
		failed(w, r, k.log, err)
		return
	}
	defer session()
	if err := k.cfg.IMAP.Login(ctx, account, k.cfg.Budget(contracts.MailboxIMAP)); err != nil {
		failed(w, r, k.log, loginFailure(err))
		return
	}
	// After the login and before anything is written, as the first
	// connection (choice 33, T117).
	if !k.testSubject(subject) {
		failed(w, r, k.log, contracts.ErrConnectFailed)
		return
	}
	m, err := k.cfg.Provisioner.ReconnectProvider(ctx, c, id, mailboxes.Reconnection{
		Subject: subject, AppPassword: password, Standing: k.standing(who.AccountID, who.Session.ID, who.SignOuts()),
	})
	if err != nil {
		failed(w, r, k.log, err)
		return
	}
	writeJSON(w, m)
}

// GrantIMAPAccounts reads an IMAP mailbox's host and username through pull
// request 1's seams: the record opened for a step (Importer.OpenProvider),
// then its grant; a mailbox without a grant (its connection did not finish)
// falls back to its record's subject, whose username is lowercased. A
// mailbox that is not the caller's, not IMAP, not active or paused is
// contracts.ErrNotFound.
type GrantIMAPAccounts struct {
	Importer mailboxes.Importer
	Grants   mailboxes.GrantStore
}

// IMAPAccount implements IMAPAccounts.
func (g GrantIMAPAccounts) IMAPAccount(ctx context.Context, c mailboxes.Caller, mailbox string) (string, string, error) {
	b, err := g.Importer.OpenProvider(ctx, mailbox)
	switch {
	case errors.Is(err, mailboxes.ErrProviderEnded), errors.Is(err, mailboxes.ErrProviderPaused):
		return "", "", contracts.ErrNotFound
	case err != nil:
		return "", "", err
	case b.Account != c.Account || b.Kind != contracts.MailboxIMAP:
		return "", "", contracts.ErrNotFound
	}
	grant, err := g.Grants.Grant(ctx, b)
	switch {
	case errors.Is(err, mailboxes.ErrNoGrant):
		return b.Subject.Host, b.Subject.ID, nil
	case err != nil:
		return "", "", err
	case grant.IMAP == nil || grant.IMAP.Host != b.Subject.Host:
		return "", "", contracts.ErrNotFound
	}
	return grant.IMAP.Host, grant.IMAP.Username, nil
}

// MailAppService is what the operator's route for the mail applications
// asks of accounts (*accounts.Service).
type MailAppService interface {
	MailAppInfo(ctx context.Context, name string) (*contracts.ProviderApp, error)
	SetMailApp(ctx context.Context, name string, in contracts.ProviderAppSet) (*contracts.ProviderApp, error)
	RemoveMailApp(ctx context.Context, name string) error
}

// errMailAppNotTheImages refuses a mail application whose client identifier
// is not the image's (ADR 0042, "The applications"), or one the image has
// none for (Microsoft's before Outlook's release).
var errMailAppNotTheImages = &contracts.Error{
	Code: contracts.ErrInvalidProviderApp.Code, Message: "client_id is not this image's client identifier for that mail application",
}

// MailApps returns the operator's route of the mail applications (ADR
// 0042, "The applications"): GET, PUT and DELETE
// /v1/admin/providers/{google-mail|microsoft-mail}. PUT takes the client
// identifier and secret, refused unless the identifier is the image's
// (cfg's); GET answers the identifier and when it was set, never the
// secret. Put it behind TokenAuth with the operator's token, on the
// connection scripts/provider.sh verified (ADR 0029). Secrets may be set
// while providers are dormant.
func MailApps(svc MailAppService, cfg providers.Config, log *slog.Logger) http.Handler {
	mux := NewHostMux("api")
	images := map[string]string{oauth.AppGoogle: cfg.GoogleClientID, oauth.AppMicrosoft: cfg.MicrosoftClientID}
	for name, image := range images {
		path := "/v1/admin/providers/" + name
		mux.HandleFunc("GET "+path, func(w http.ResponseWriter, r *http.Request) {
			out, err := svc.MailAppInfo(r.Context(), name)
			answerWith(w, r, log, out, err)
		})
		mux.HandleFunc("PUT "+path, func(w http.ResponseWriter, r *http.Request) {
			var in contracts.ProviderAppSet
			if !decodeStrict(w, r, &in, maxConnectBody) {
				return
			}
			if image == "" || in.ClientID != image {
				failed(w, r, log, errMailAppNotTheImages)
				return
			}
			out, err := svc.SetMailApp(r.Context(), name, in)
			answerWith(w, r, log, out, err)
		})
		mux.HandleFunc("DELETE "+path, func(w http.ResponseWriter, r *http.Request) {
			if err := svc.RemoveMailApp(r.Context(), name); err != nil {
				failed(w, r, log, err)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		})
		mux.HandleFunc(path, refuse("GET, PUT, DELETE"))
	}
	mux.HandleFunc("/", noSuchEndpoint)
	return mux
}
