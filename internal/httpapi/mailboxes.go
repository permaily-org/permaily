package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/domain"
	"github.com/permaily-org/permaily/internal/inbox"
	"github.com/permaily-org/permaily/internal/query"
	"github.com/permaily-org/permaily/internal/services/accounts"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
)

// MailboxesService is what the person's routes under /api/v1/mailboxes ask of
// the service (ADR 0026, "The API"); *mailboxes.Service implements it (pull
// request 1), and pull request 2 writes the routes on it and on an
// inbox.Reader. The adapter authenticates the session, fills a
// mailboxes.Caller from it and decides nothing else: who owns a mailbox,
// what its state allows and what the account's standing allows are decided
// here, by the service.
//
// Every method checks in this order and answers the first failure
// (ADR 0026, "The API"), so a stranger learns nothing a missing mailbox
// would not tell them:
//
//  1. contracts.ErrUnauthorized: the account is blocked or gone.
//  2. contracts.ErrNotFound: the mailbox is not the caller's account's, was
//     never made, or is leaving (disconnecting, cancelled, gone), except
//     for Disconnect, below.
//  3. The account's standing: contracts.ErrAccountClosing, then
//     contracts.ErrTermsChanged (mailboxes.Access).
//  4. contracts.ErrConfirmationNeeded (Disconnect only).
//  5. The mailbox's record: contracts.ErrMailboxUnreadable (lost or
//     forked), contracts.ErrMailboxForked (Disconnect of a forked one).
//  6. The request's own input: contracts.ErrInvalidLabel,
//     contracts.ErrInvalidRetention.
//  7. Limits: contracts.ErrTooManyRequests, then
//     contracts.ErrTooManyMailboxes.
//
// mailboxestest.Contract runs these cases against mailboxestest.Fake and,
// from pull request 1, against *mailboxes.Service.
type MailboxesService interface {
	// List is the account's mailboxes, the oldest first, without the ones
	// being disconnected; one whose record cannot be read is listed with
	// state "unreadable" so it can be disconnected. Allowed in every standing.
	// Reading the list finishes what a disconnect or a creation left undone
	// (ADR 0026, "State machines").
	List(ctx context.Context, c mailboxes.Caller) (*contracts.MailboxList, error)
	// Catalogue is the identifiers of the mailboxes List shows, in its
	// order, and with names the label and address of each readable one,
	// which a formula may name and its sentence calls them (ADR 0027, "The
	// routes"). It reads only the account's list and each mailbox's record
	// (and, with names, its key and settings): no confirmations, and it
	// changes nothing, so one mailbox's confirmations that cannot be read
	// fail no formula of another. Allowed in every standing.
	Catalogue(ctx context.Context, c mailboxes.Caller, names bool) ([]mailboxes.Named, error)
	// Create makes a mailbox. contracts.ErrAccountClosing while the account
	// is closing, contracts.ErrTermsChanged while the terms in force are not
	// agreed, contracts.ErrTooManyMailboxes at mailboxes.MaxMailboxes,
	// contracts.ErrTooManyRequests past mailboxes.MaxMadePerPeriod,
	// contracts.ErrInvalidLabel.
	Create(ctx context.Context, c mailboxes.Caller, in contracts.MailboxCreate) (*contracts.Mailbox, error)
	// Get is one mailbox. Allowed in every standing.
	Get(ctx context.Context, c mailboxes.Caller, id string) (*contracts.Mailbox, error)
	// Update changes the label or the retention: contracts.ErrAccountClosing,
	// contracts.ErrTermsChanged, contracts.ErrInvalidLabel,
	// contracts.ErrInvalidRetention, contracts.ErrMailboxUnreadable.
	Update(ctx context.Context, c mailboxes.Caller, id string, in contracts.MailboxUpdate) (*contracts.Mailbox, error)
	// CheckChange answers, and changes nothing, what Create (id "") or
	// Update (id the mailbox's) would answer before it reads its input:
	// contracts.ErrUnauthorized; for Update contracts.ErrNotFound; the
	// standing (contracts.ErrAccountClosing, then contracts.ErrTermsChanged);
	// for Update contracts.ErrMailboxUnreadable; nil when the change may go
	// on to its input. The adapter asks it before it reads a request's body,
	// so a body that is not one is answered after all of these.
	CheckChange(ctx context.Context, c mailboxes.Caller, id string) error
	// Disconnect stops the mailbox and deletes its mail (ADR 0026,
	// "Disconnecting"). Allowed in every standing (leaving never needs the
	// terms); contracts.ErrConfirmationNeeded once c.ConfirmedUntil has
	// passed. It always ends in a terminal commit of the mailbox's record
	// before the slot is freed and before it answers: a readable record goes
	// through disconnecting; a lost one is removed directly. A mailbox of the
	// caller's that is disconnected already, by this request or another, is
	// nil, the same answer, until the sweep's last pass has removed it
	// (mailboxes.SweepGrace after the disconnect, or later): from then it
	// cannot be told from a mailbox never made, and is contracts.ErrNotFound
	// to everyone, its owner included. No permanent receipt is kept. One
	// whose record is forked takes no commit: contracts.ErrMailboxForked,
	// and it stays listed and counted. One that is not the caller's, or
	// never existed, is contracts.ErrNotFound, the same for both.
	Disconnect(ctx context.Context, c mailboxes.Caller, id string) error
	// Open checks that the mailbox is the caller's, that its record can be
	// read and that the account's standing allows a, and returns it opened
	// for one request (mailboxes.Access says which standing allows what):
	// contracts.ErrAccountClosing, contracts.ErrTermsChanged,
	// contracts.ErrMailboxUnreadable. A paused mailbox opens: pausing stops
	// new mail only.
	Open(ctx context.Context, c mailboxes.Caller, id string, a mailboxes.Access) (inbox.Box, error)
}

// What the person's routes hold the enclave to (ADR 0026, "Admission" and
// "Limits"); each enclave its own.
const (
	// MailReadBudget is how many bytes of mail are open for reading at once:
	// a raw message's bound is taken from it before the message is read
	// from the bucket, and held until the response is written.
	MailReadBudget = 128 << 20
	// AdmissionWait is how long a request waits for room in a budget before
	// it is answered contracts.ErrTooManyRequests.
	AdmissionWait = 10 * time.Second
	// SearchesAtOnce is how many search pages run at once.
	SearchesAtOnce = 4
	// SearchPagesPerMinute is how many search pages one account asks for in
	// a minute.
	SearchPagesPerMinute = 30
	// MaxQueryRunes bounds a search.
	MaxQueryRunes = 200
	// DefaultMessagesLimit is the page size without a limit; MaxMessagesLimit
	// the largest one.
	DefaultMessagesLimit = 50
	MaxMessagesLimit     = 100
	// maxDeleteBody bounds the body of POST .../messages/delete: a hundred
	// identifiers of 32 characters and some room.
	maxDeleteBody = 8 << 10
)

// MailboxesConfig is what the person's mailbox routes are made of. The zero
// values of the limits are the ones above; tests set smaller ones.
type MailboxesConfig struct {
	Service MailboxesService
	Reader  inbox.Reader
	// Matcher answers POST .../matches (ADR 0027, "The routes"): inbox's
	// matcher on the same store, evaluating with query.Eval. Without one, the
	// route is not there.
	Matcher inbox.Matcher
	// Asker is what a page of matches asks the model through when its
	// request asks for it (contracts.MatchRequest.AskModel, ADR 0028):
	// internal/services/decisions in the image. Without one the model is
	// off: a page that asks for it asks nothing, says MatchModelOff and
	// lists what needs the model in needs_model.
	Asker inbox.Asker
	// ModelNotices says whether an account agreed to the model's notice in
	// force (*accounts.Service). Without one no agreement can be read, and
	// every request that asks for the model is refused
	// (contracts.ErrModelNoticeNeeded).
	ModelNotices ModelNotices
	Sessions     Sessions
	Log          *slog.Logger
	// Deadline bounds every request from its start (mailboxes.RequestDeadline).
	Deadline time.Duration
	// ReadBudget is MailReadBudget; Wait is AdmissionWait.
	ReadBudget int64
	Wait       time.Duration
	// Now is the clock of the search pages' rate (time.Now).
	Now func() time.Time
	// AppOrigin is the app's origin, the only one that may frame a
	// message's HTML (frame-ancestors): https://app.<domain>, with its port
	// when it is not 443. Without one, the request's own host.
	AppOrigin string
	// Renders, RenderQueue and RenderWait are the render slots
	// (contracts.MessageHTMLRenders, MessageHTMLRenderQueue,
	// MessageHTMLRenderWait); tests set smaller ones.
	Renders     int
	RenderQueue int
	RenderWait  time.Duration
	// Connect is connecting mailboxes to providers (ADR 0042,
	// mailboxes_connect.go). Without one every connect route answers
	// providers_closed and nothing is offered: a dormant image's.
	Connect *ConnectConfig
}

// MailboxesAPI returns every route of the person's table under
// /api/v1/mailboxes (ADR 0026, "The API"), on the app's host, answering only
// to the app (the session cookie, same origin for changes). Each request runs
// under a context that ends Deadline after it started, set before anything
// else and given to the service, the reader and the response. A mailbox is
// opened (its owner, its record and the account's standing checked) before
// anything of its mail is read. Every answer is JSON or, for the raw message
// and attachments, a download that no browser renders; nothing of a message
// is in an error or a log.
func MailboxesAPI(cfg MailboxesConfig) http.Handler {
	_, h := newMailboxesAPI(cfg)
	return h
}

func newMailboxesAPI(cfg MailboxesConfig) (*mailboxesAPI, http.Handler) {
	if cfg.Deadline <= 0 {
		cfg.Deadline = mailboxes.RequestDeadline
	}
	if cfg.ReadBudget <= 0 {
		cfg.ReadBudget = MailReadBudget
	}
	if cfg.Wait <= 0 {
		cfg.Wait = AdmissionWait
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Renders <= 0 {
		cfg.Renders = contracts.MessageHTMLRenders
	}
	if cfg.RenderQueue <= 0 {
		cfg.RenderQueue = contracts.MessageHTMLRenderQueue
	}
	if cfg.RenderWait <= 0 {
		cfg.RenderWait = contracts.MessageHTMLRenderWait
	}
	a := &mailboxesAPI{
		cfg: cfg, budget: newByteBudget(cfg.ReadBudget), searches: make(chan struct{}, SearchesAtOnce),
		pages: map[string][]time.Time{}, waiting: map[string]int{}, slots: newRenderSlots(cfg.Renders, cfg.RenderQueue),
	}
	mux := NewAppMux()
	const base = "/api/v1/mailboxes"
	in := func(next func(http.ResponseWriter, *http.Request, mailboxes.Caller)) http.HandlerFunc {
		return withSession(cfg.Sessions, cfg.Log, func(w http.ResponseWriter, r *http.Request, who *accounts.Authenticated) {
			next(w, r, mailboxes.Caller{Account: who.AccountID, ConfirmedUntil: who.Session.ConfirmedUntil})
		})
	}
	signedIn := func(next func(http.ResponseWriter, *http.Request, *accounts.Authenticated)) http.HandlerFunc {
		return withSession(cfg.Sessions, cfg.Log, next)
	}
	mux.HandleFunc("GET "+base, in(a.list))
	mux.HandleFunc("POST "+base, in(a.create))
	mux.HandleFunc(base, refuse("GET, POST"))
	mux.HandleFunc("GET "+base+"/{id}", in(a.get))
	mux.HandleFunc("PATCH "+base+"/{id}", in(a.update))
	mux.HandleFunc("DELETE "+base+"/{id}", in(a.disconnect))
	mux.HandleFunc(base+"/{id}", refuse("GET, PATCH, DELETE"))
	mux.HandleFunc("GET "+base+"/{id}/messages", in(a.messages))
	mux.HandleFunc(base+"/{id}/messages", refuse(http.MethodGet))
	mux.HandleFunc("POST "+base+"/{id}/messages/delete", in(a.deleteMany))
	mux.HandleFunc("GET "+base+"/{id}/messages/{message}", in(a.message))
	mux.HandleFunc("DELETE "+base+"/{id}/messages/{message}", in(a.deleteOne))
	mux.HandleFunc(base+"/{id}/messages/{message}", refuse("GET, DELETE"))
	mux.HandleFunc("GET "+base+"/{id}/messages/{message}/raw", in(a.raw))
	mux.HandleFunc(base+"/{id}/messages/{message}/raw", refuse(http.MethodGet))
	mux.HandleFunc("GET "+base+"/{id}/messages/{message}/attachments/{index}", in(a.attachment))
	mux.HandleFunc(base+"/{id}/messages/{message}/attachments/{index}", refuse(http.MethodGet))
	if cfg.Matcher != nil {
		mux.HandleFunc("POST "+base+"/{id}/matches", signedIn(a.matches))
		mux.HandleFunc(base+"/{id}/matches", refuse(http.MethodPost))
	}
	// Connecting to providers (ADR 0042): mounted always, closed while the
	// image is dormant or not ready.
	mountConnect(mux, base, &connector{cfg: cfg.Connect, svc: cfg.Service, log: cfg.Log}, in, signedIn)
	mux.HandleFunc("GET "+base+"/{id}/messages/{message}/html", a.frame)            // mailboxes_html.go
	mux.HandleFunc("GET "+base+"/{id}/messages/{message}/links/{link}", in(a.link)) // mailboxes_html.go
	mux.HandleFunc(base+"/", noSuchEndpoint)
	app := fromTheApp(mux)
	// The same decision about a path as the app's host makes first (a path
	// not canonical names nothing here), so this API holds it when mounted
	// on its own too.
	return a, RequireCanonicalPath(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The deadline runs from the request's start, before anything else.
		ctx, cancel := context.WithTimeout(r.Context(), cfg.Deadline)
		defer cancel()
		w.Header().Set("X-Content-Type-Options", "nosniff")
		// The frame's path is answered as the frame's whatever refuses it.
		if framePathGuard(w, r, a.appOrigin(r)) {
			return
		}
		app.ServeHTTP(w, r.WithContext(ctx))
	}))
}

type mailboxesAPI struct {
	cfg      MailboxesConfig
	budget   *byteBudget
	searches chan struct{}
	slots    *renderSlots

	mu      sync.Mutex
	pages   map[string][]time.Time // search pages asked in the last minute, by account
	waiting map[string]int         // finished frame documents waiting for their readers, by account
}

// fail answers an error of the service or the reader. One a caller can act
// on goes out with its code and fixed words; any other is logged without
// identifiers and answered with nothing of its own. A request its client
// left is not the service's failure (clientLeft) and is not logged.
func (a *mailboxesAPI) fail(w http.ResponseWriter, r *http.Request, err error) {
	if _, ok := errors.AsType[*contracts.Error](err); ok {
		failed(w, r, a.cfg.Log, err) // a refused formula's details included
		return
	}
	if clientLeft(r, err) {
		writeError(w, http.StatusInternalServerError, "internal", "internal error")
		return
	}
	var msg string
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		msg = "past the request's deadline"
	} else {
		msg = domain.Redacted(err)
	}
	a.cfg.Log.Error("mailboxes: internal error", "err", msg)
	writeError(w, http.StatusInternalServerError, "internal", "internal error")
}

func writeJSONStatus(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (a *mailboxesAPI) list(w http.ResponseWriter, r *http.Request, c mailboxes.Caller) {
	out, err := a.cfg.Service.List(r.Context(), c)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	writeJSON(w, out)
}

func (a *mailboxesAPI) create(w http.ResponseWriter, r *http.Request, c mailboxes.Caller) {
	// Who the caller is and what their standing allows come before the
	// body (ADR 0026, "The API").
	if err := a.cfg.Service.CheckChange(r.Context(), c, ""); err != nil {
		a.fail(w, r, err)
		return
	}
	var in contracts.MailboxCreate
	if !decode(w, r, &in) {
		return
	}
	out, err := a.cfg.Service.Create(r.Context(), c, in)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	writeJSONStatus(w, http.StatusCreated, out)
}

func (a *mailboxesAPI) get(w http.ResponseWriter, r *http.Request, c mailboxes.Caller) {
	out, err := a.cfg.Service.Get(r.Context(), c, r.PathValue("id"))
	if err != nil {
		a.fail(w, r, err)
		return
	}
	writeJSON(w, out)
}

func (a *mailboxesAPI) update(w http.ResponseWriter, r *http.Request, c mailboxes.Caller) {
	// A body that is not one is the request's own input, answered after
	// what comes first (ADR 0026, "The API"): a mailbox that is not the
	// caller's is not_found, and the standing and the record are answered,
	// whatever the body.
	if err := a.cfg.Service.CheckChange(r.Context(), c, r.PathValue("id")); err != nil {
		a.fail(w, r, err)
		return
	}
	var in contracts.MailboxUpdate
	if !decode(w, r, &in) {
		return
	}
	out, err := a.cfg.Service.Update(r.Context(), c, r.PathValue("id"), in)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	writeJSON(w, out)
}

func (a *mailboxesAPI) disconnect(w http.ResponseWriter, r *http.Request, c mailboxes.Caller) {
	if err := a.cfg.Service.Disconnect(r.Context(), c, r.PathValue("id")); err != nil {
		a.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// open opens the request's mailbox for what it does, and gives the request
// its share of the read budget, released by the returned function once the
// response is written. Nothing of the mailbox's mail is read before it.
func (a *mailboxesAPI) open(w http.ResponseWriter, r *http.Request, c mailboxes.Caller, access mailboxes.Access) (inbox.Box, context.Context, func(), bool) {
	b, err := a.cfg.Service.Open(r.Context(), c, r.PathValue("id"), access)
	if err != nil {
		a.fail(w, r, err)
		return inbox.Box{}, nil, nil, false
	}
	held := &heldBudget{budget: a.budget, wait: a.cfg.Wait}
	ctx := inbox.WithRenderAdmission(inbox.WithReadBudget(r.Context(), held), summaryAdmission{a, c.Account})
	return b, ctx, held.release, true
}

func (a *mailboxesAPI) messages(w http.ResponseWriter, r *http.Request, c mailboxes.Caller) {
	query := r.URL.Query()
	_, searching := query["q"]
	access := mailboxes.AccessListMessages
	if searching {
		access = mailboxes.AccessSearch
	}
	b, ctx, release, ok := a.open(w, r, c, access)
	if !ok {
		return
	}
	defer release()
	limit := DefaultMessagesLimit
	if s, ok := query["limit"]; ok {
		n, err := strconv.Atoi(s[0])
		if err != nil || n < 1 || n > MaxMessagesLimit || len(s) > 1 {
			failed(w, r, a.cfg.Log, contracts.ErrInvalidLimit)
			return
		}
		limit = n
	}
	after := query.Get("after")
	if _, ok := query["after"]; ok && !inbox.IsMessageID(after) {
		failed(w, r, a.cfg.Log, contracts.ErrInvalidCursor)
		return
	}
	if !searching {
		page, err := a.cfg.Reader.List(ctx, b, after, limit)
		if err != nil {
			a.fail(w, r, err)
			return
		}
		writeJSON(w, page)
		return
	}
	q := query.Get("q")
	if n := utf8.RuneCountInString(q); n < 1 || n > MaxQueryRunes || !utf8.ValidString(q) || strings.TrimSpace(q) == "" || len(query["q"]) > 1 {
		failed(w, r, a.cfg.Log, contracts.ErrInvalidQuery)
		return
	}
	done, ok := a.searchSlot(ctx, w, r, c.Account)
	if !ok {
		return
	}
	defer done()
	page, err := a.cfg.Reader.Search(ctx, b, q, after, limit)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	writeJSON(w, page)
}

// searchSlot admits a search page or a page of matches, which share both
// bounds (ADR 0027, "Budgets of a page"): the account's SearchPagesPerMinute,
// counted first, then one of the enclave's SearchesAtOnce slots, waited for
// at most Wait. Either refusal is contracts.ErrTooManyRequests. done gives
// the slot back.
func (a *mailboxesAPI) searchSlot(ctx context.Context, w http.ResponseWriter, r *http.Request, account string) (done func(), ok bool) {
	if !a.searchAllowed(account) {
		failed(w, r, a.cfg.Log, contracts.ErrTooManyRequests)
		return nil, false
	}
	timer := time.NewTimer(a.cfg.Wait)
	defer timer.Stop()
	select {
	case a.searches <- struct{}{}:
		return func() { <-a.searches }, true
	case <-timer.C:
		failed(w, r, a.cfg.Log, contracts.ErrTooManyRequests)
	case <-ctx.Done():
		a.fail(w, r, ctx.Err())
	}
	return nil, false
}

// matches is a page of what a formula matches in one of the person's
// mailboxes, newest first: the owner's own preview (contracts.MatchPage),
// never a vendor's result (ADR 0027, "The routes"). In ADR 0026's order:
// 401 (the session); 404 for a mailbox that is not the account's, before
// anything of it is read; the standing of a search (terms_needed to an
// account that has not agreed); mailbox_unreadable; then the request's own
// input: the body (invalid_body), the formula (invalid_formula with where and
// why, its mailboxes held to the account's), the limit (invalid_limit, 1 to
// 100, 50 when absent or 0) and the cursor (invalid_cursor); then the limits
// it shares with the inbox's search, the account's thirty pages a minute and
// a search slot (429). Each raw message the page reads takes its grant of
// the read budget and gives it back before the next (heldBudget.Grant).
//
// With ask_model (ADR 0028, "Matching asks the model"), the account's
// agreement to the model's notice in force is read once the body is read,
// after the standing and before the formula and anything of the mailbox's
// mail: without it, 400 model_notice_needed. With it, the page asks the
// model through Asker, counted in the account's share, and says what became
// of it (model). Without ask_model, nothing is asked and the page has no
// model, as before ADR 0028; ask_model is a JSON boolean, anything else is
// invalid_body.
func (a *mailboxesAPI) matches(w http.ResponseWriter, r *http.Request, who *accounts.Authenticated) {
	c := mailboxes.Caller{Account: who.AccountID, ConfirmedUntil: who.Session.ConfirmedUntil}
	// A page of matches may ask the model (about, mentions): AccessModel,
	// which a provider mailbox whose model use the image closes refuses
	// source_closed before anything of it is read (ADR 0042, T84).
	b, ctx, release, ok := a.open(w, r, c, mailboxes.AccessModel)
	if !ok {
		return
	}
	defer release()
	mine, err := a.cfg.Service.Catalogue(ctx, c, false)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	members, ok := readObject(w, r, "formula", "after", "limit", "ask_model")
	if !ok {
		return
	}
	raw, ok := members["formula"]
	if !ok {
		writeInvalidBody(w)
		return
	}
	askModel := false
	if v, ok := members["ask_model"]; ok {
		if s := string(v); s != "true" && s != "false" {
			writeInvalidBody(w)
			return
		}
		askModel = string(v) == "true"
	}
	if askModel {
		if !a.noticeAgreed(w, r, who) {
			return
		}
		ctx = inbox.WithAsker(ctx, inbox.Asking{Asker: a.asker(), Account: c.Account})
	}
	f, err := query.Parse(raw, mailboxIDs(mine))
	if err != nil {
		a.fail(w, r, err)
		return
	}
	limit := DefaultMessagesLimit
	if v, ok := members["limit"]; ok {
		n, err := strconv.Atoi(string(v))
		if err != nil || n < 0 || n > MaxMessagesLimit {
			failed(w, r, a.cfg.Log, contracts.ErrInvalidLimit)
			return
		}
		if n > 0 {
			limit = n
		}
	}
	after := ""
	if v, ok := members["after"]; ok {
		if json.Unmarshal(v, &after) != nil || string(v) == "null" || (after != "" && !inbox.IsMessageID(after)) {
			failed(w, r, a.cfg.Log, contracts.ErrInvalidCursor)
			return
		}
	}
	done, ok := a.searchSlot(ctx, w, r, c.Account)
	if !ok {
		return
	}
	defer done()
	page, err := a.cfg.Matcher.Match(ctx, b, []*query.Canonical{f}, after, limit)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	writeJSON(w, page)
}

// searchAllowed counts a search page of an account, and says whether it is
// within SearchPagesPerMinute.
func (a *mailboxesAPI) searchAllowed(account string) bool {
	now := a.cfg.Now()
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.pages) > 10_000 {
		for k, v := range a.pages {
			if len(v) == 0 || now.Sub(v[len(v)-1]) >= time.Minute {
				delete(a.pages, k)
			}
		}
	}
	recent := a.pages[account][:0:0]
	for _, t := range a.pages[account] {
		if now.Sub(t) < time.Minute {
			recent = append(recent, t)
		}
	}
	if len(recent) >= SearchPagesPerMinute {
		a.pages[account] = recent
		return false
	}
	a.pages[account] = append(recent, now)
	return true
}

func (a *mailboxesAPI) message(w http.ResponseWriter, r *http.Request, c mailboxes.Caller) {
	b, ctx, release, ok := a.open(w, r, c, mailboxes.AccessReadMessage)
	if !ok {
		return
	}
	defer release()
	m, err := a.cfg.Reader.Get(ctx, b, r.PathValue("message"))
	if err != nil {
		a.fail(w, r, err)
		return
	}
	writeJSON(w, m)
}

// download answers a file that a browser saves and never shows: a type no
// browser renders, as an attachment, sandboxed should one show it anyway.
func download(w http.ResponseWriter, contentType, name string, data []byte) {
	h := w.Header()
	h.Set("Content-Type", contentType)
	h.Set("Content-Disposition", contentDisposition(name))
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "sandbox; default-src 'none'")
	h.Set("Cross-Origin-Resource-Policy", "same-origin")
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Length", strconv.Itoa(len(data)))
	_, _ = w.Write(data) //nolint:gosec // a download: octet-stream or message/rfc822, attachment, sandboxed, never rendered
}

func (a *mailboxesAPI) raw(w http.ResponseWriter, r *http.Request, c mailboxes.Caller) {
	b, ctx, release, ok := a.open(w, r, c, mailboxes.AccessDownload)
	if !ok {
		return
	}
	defer release()
	id := r.PathValue("message")
	data, err := a.cfg.Reader.Raw(ctx, b, id)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	download(w, "message/rfc822", id+".eml", data) // the reader read it, so id is 32 hexadecimal characters
}

func (a *mailboxesAPI) attachment(w http.ResponseWriter, r *http.Request, c mailboxes.Caller) {
	b, ctx, release, ok := a.open(w, r, c, mailboxes.AccessDownload)
	if !ok {
		return
	}
	defer release()
	s := r.PathValue("index")
	index, err := strconv.Atoi(s)
	if err != nil || index < 0 || index >= inbox.MaxAttachmentsListed || strconv.Itoa(index) != s {
		failed(w, r, a.cfg.Log, contracts.ErrNotFound)
		return
	}
	name, data, err := a.cfg.Reader.Attachment(ctx, b, r.PathValue("message"), index)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	download(w, "application/octet-stream", domain.AttachmentFilename(name, index), data)
}

func (a *mailboxesAPI) deleteOne(w http.ResponseWriter, r *http.Request, c mailboxes.Caller) {
	b, ctx, release, ok := a.open(w, r, c, mailboxes.AccessDeleteMessages)
	if !ok {
		return
	}
	defer release()
	n, err := a.cfg.Reader.Delete(ctx, b, []string{r.PathValue("message")})
	if err != nil {
		a.fail(w, r, err)
		return
	}
	if n == 0 {
		failed(w, r, a.cfg.Log, contracts.ErrNotFound)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *mailboxesAPI) deleteMany(w http.ResponseWriter, r *http.Request, c mailboxes.Caller) {
	b, ctx, release, ok := a.open(w, r, c, mailboxes.AccessDeleteMessages)
	if !ok {
		return
	}
	defer release()
	var in contracts.MessagesDelete
	if !decodeUpTo(w, r, &in, maxDeleteBody) {
		return
	}
	if len(in.IDs) > inbox.MaxDelete {
		failed(w, r, a.cfg.Log, contracts.ErrTooManyMessages)
		return
	}
	n, err := a.cfg.Reader.Delete(ctx, b, in.IDs)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	writeJSON(w, contracts.MessagesDeleted{Deleted: n})
}

// contentDisposition is an attachment's header: an ASCII filename, in which
// every other character is "_", for old browsers, and filename* with the
// name in UTF-8, percent-encoded (RFC 6266, RFC 8187). Neither can end the
// header or start another: name holds no control character, and both are
// written from a fixed set of bytes.
func contentDisposition(name string) string {
	var ascii, enc strings.Builder
	for _, r := range name {
		if r < 0x20 || r >= 0x7f || r == '"' || r == '\\' || r == '%' || r == ';' {
			ascii.WriteByte('_')
		} else {
			ascii.WriteRune(r)
		}
	}
	const attrChar = "!#$&+-.^_`|~"
	for _, c := range []byte(name) {
		if c < 0x80 && (c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte(attrChar, c) >= 0) {
			enc.WriteByte(c)
		} else {
			enc.WriteString("%" + strings.ToUpper(strconv.FormatUint(uint64(c)>>4, 16)+strconv.FormatUint(uint64(c)&15, 16)))
		}
	}
	return `attachment; filename="` + ascii.String() + `"; filename*=UTF-8''` + enc.String()
}

// byteBudget is a count of bytes taken and given back, shared by the
// requests of one enclave.
type byteBudget struct {
	mu      sync.Mutex
	total   int64
	free    int64
	waiting int           // takes waiting for room
	changed chan struct{} // closed, and replaced, whenever bytes are given back
}

func newByteBudget(total int64) *byteBudget {
	return &byteBudget{total: total, free: total, changed: make(chan struct{})}
}

// take takes n bytes (the whole budget at most), waiting until wait has
// passed: contracts.ErrTooManyRequests then, or ctx's error when it ends.
func (b *byteBudget) take(ctx context.Context, n int64, wait time.Duration) (int64, error) {
	n = min(max(n, 0), b.total)
	b.mu.Lock()
	if b.free >= n {
		b.free -= n
		b.mu.Unlock()
		return n, nil
	}
	b.waiting++
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		b.waiting--
		b.mu.Unlock()
	}()
	timer := time.NewTimer(wait)
	defer timer.Stop()
	for {
		b.mu.Lock()
		if b.free >= n {
			b.free -= n
			b.mu.Unlock()
			return n, nil
		}
		ch := b.changed
		b.mu.Unlock()
		select {
		case <-ch:
		case <-timer.C:
			return 0, contracts.ErrTooManyRequests
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
}

func (b *byteBudget) give(n int64) {
	if n == 0 {
		return
	}
	b.mu.Lock()
	b.free += n
	close(b.changed)
	b.changed = make(chan struct{})
	b.mu.Unlock()
}

// heldBudget is what one request took from the budget, given back once:
// what Take took is held until the response is written (release); what a
// Grant took goes back as soon as its own release is called, and with the
// response at the latest.
type heldBudget struct {
	budget  *byteBudget
	wait    time.Duration
	mu      sync.Mutex
	held    int64 // taken by Take and Resize, given back by release
	granted int64 // taken by grants not released yet
	done    bool  // release ran: a grant released after it gives nothing back
}

// Grant implements inbox.ReadGrants: n bytes, waiting at most the request's
// wait for room, then contracts.ErrTooManyRequests. More than the whole
// budget is contracts.ErrTooManyRequests at once, before anything is taken:
// a grant holds exactly what it admits, never less (Take's clamp is for
// the other readers). Its release gives exactly those bytes back, once; a
// second call does nothing, and one after the response's release does
// nothing either, since that gave them back.
func (h *heldBudget) Grant(ctx context.Context, n int64) (func(), error) {
	if n > h.budget.total {
		return nil, contracts.ErrTooManyRequests
	}
	got, err := h.budget.take(ctx, n, h.wait)
	if err != nil {
		return nil, err
	}
	h.mu.Lock()
	if h.done {
		// The response was released while this grant waited: nothing would
		// give it back.
		h.mu.Unlock()
		h.budget.give(got)
		return nil, context.Canceled
	}
	h.granted += got
	h.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			h.mu.Lock()
			if h.done {
				h.mu.Unlock()
				return
			}
			h.granted -= got
			h.mu.Unlock()
			h.budget.give(got)
		})
	}, nil
}

// Take implements inbox.ReadBudget.
func (h *heldBudget) Take(ctx context.Context, n int64) error {
	got, err := h.budget.take(ctx, n, h.wait)
	if err != nil {
		return err
	}
	h.mu.Lock()
	h.held += got
	h.mu.Unlock()
	return nil
}

// Resize makes what the request holds exactly n bytes: what it holds past n
// goes back, what it lacks is taken, waiting as Take does.
func (h *heldBudget) Resize(ctx context.Context, n int64) error {
	h.mu.Lock()
	held := h.held
	h.mu.Unlock()
	if n <= held {
		h.mu.Lock()
		h.held = n
		h.mu.Unlock()
		h.budget.give(held - n)
		return nil
	}
	return h.Take(ctx, n-held)
}

func (h *heldBudget) release() {
	h.mu.Lock()
	n := h.held + h.granted
	h.held, h.granted, h.done = 0, 0, true
	h.mu.Unlock()
	h.budget.give(n)
}
