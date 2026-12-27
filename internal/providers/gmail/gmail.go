// Package gmail is the Gmail API's adapter (ADR 0042, pull request 4): it
// translates Gmail's answers into the facts of internal/providers and
// decides nothing. It reaches Google only through the round tripper it is
// given, the provider egress's Bearer (internal/providers/egress, which
// pull request 9 composes it with): every request is one of the egress's
// Gmail routes, a bodiless GET whose only header of its own is Accept, its
// token attached by the egress after the request passed the policy. It keeps nothing
// between calls but its session, writes nothing at the provider, and logs
// nothing.
//
// What it reads (each "as documented" on the page named):
//
//   - Baseline: users.getProfile's historyId (reference/rest/v1/users/getProfile).
//   - Live: users.history.list with startHistoryId, the four historyTypes and
//     maxResults (reference/rest/v1/users.history/list), one Unit a record,
//     its ID the record's id; ErrReset on a 404 ("Supplying an invalid or out
//     of date startHistoryId typically returns an HTTP 404").
//   - Enumerate: users.messages.list with q=after:<seconds>
//     (guides/filtering: "pass the value in seconds") and
//     includeSpamTrash=false, sent because the method's page states no
//     default (reference/rest/v1/users.messages/list).
//   - Evidence: users.messages.get?format=metadata&metadataHeaders= (ADR
//     0042, "Per provider"), its labelIds, or its 404.
//   - Raw: users.messages.get?format=raw, its base64url raw decoded as it
//     streams into the caller's buffer, never an encoded copy
//     (reference/rest/v1/users.messages: "raw: The entire email message in
//     an RFC 2822 formatted and base64url encoded string").
//   - Failures (guides/handle-errors): 401 ErrUnauthorized; 403
//     dailyLimitExceeded ErrDailyLimit, rateLimitExceeded and
//     userRateLimitExceeded throttled, any other 403 ErrForbidden; 429
//     throttled; 5xx ErrUnavailable; 400 ErrInvalid. Units by method
//     (reference/quota): getProfile 1, history.list 2, messages.list 5,
//     messages.get 20, 60 with format=raw, each charged before it is sent.
//
// # What the real check must confirm before Gmail opens
//
// No Gmail account existed when this was built (the spike's items 1 to 3
// had not run), so every answer gmailtest plays is either as documented or
// an assumption, and each assumption fails safe here until the real check
// confirms it. Each row names the spike's item that checks it, and what
// this package does until then.
//
//	#   What is assumed                                     Item  Until confirmed (fail-safe here)
//	C1  format=raw also answers labelIds, historyId and     3     no labelIds: ClassUnknown (absentLabelsAreNone);
//	    internalDate (the Message resource documents the          no historyId: Fetched.HistoryID 0, which the engine
//	    fields, not which format answers which)                   must leave to the live stream; no internalDate: a
//	                                                              zero Date, never admitted from a listing
//	C2  format=metadata with metadataHeaders= empty answers 3     every member but id, labelIds, historyId and
//	    labelIds and no headers ("When given ... only               internalDate is read and dropped, never held; the
//	    include headers specified")                                answer bounded at MaxPageBytes
//	C3  an archived message with no label answers no        2, 3  absentLabelsAreNone false: a message whose answer
//	    labelIds member, or "labelIds": [] (proto3 JSON           has no labelIds is ClassUnknown, neither stored nor
//	    omits empty lists; not documented)                         evidence; set true once seen, or archived mail with
//	                                                              no label at all is never copied
//	C4  history entries' messages carry labelIds, as of     2     documented "typically only id and threadId": without
//	    their record                                              them a change is ClassUnknown (the engine reads the
//	                                                              message), or ClassExcluded when the entry added SPAM,
//	                                                              TRASH, DRAFT or CHAT
//	C5  a history record read twice from the same start     2     none needed here: a unit read again with other
//	    lists the same messages; a page token keeps its           changes has another Canonical, and the engine's
//	    snapshot while records are added                          proof starts again (costs work, never skips)
//	C6  an expired startHistoryId answers 404               2     any other answer (400) is ErrInvalid, not a reset:
//	    ("typically"); records arrive in increasing id            nothing resyncs on an unknown answer; records out of
//	                                                              order or at or below the start refuse the page
//	C7  a message deleted for good answers 404 to           3     the 404's status is the evidence (the ADR's "a 404
//	    messages.get (the page documents only "The                for its id"); its body is not read for it
//	    requested resource couldn't be found")
//	C8  a 429 or a throttling 403 carries Retry-After       2     Retry-After honoured when present (seconds or a
//	    (documented only as "a retry time")                       date); none: zero, the engine's own backoff
//	C9  message ids are of the base64url alphabet and        3     a page naming another id is ErrInvalid: nothing
//	    label ids printable ASCII of at most 256 bytes            imported or deleted from it
//	C10 raw's base64url is padded or not, and escapes no     3     both forms taken; an escape only as \u of a
//	    character                                                 base64url character or '='; anything else ErrInvalid
//	C11 one history record of thousands of messages fits     2     past MaxUnitChanges or MaxPageBytes a page is
//	    a page at maxResults=1                                    ErrPageTooLarge; at 1 the engine resets the scope
//	C12 reading format=raw leaves the message unread         3     gmail.readonly is the grant's only Gmail scope (the
//	                                                              trip's check); nothing here writes
//	C13 gmail.googleapis.com negotiates h2                   8     the egress's (measured 2026-12-24)
//	C14 a 200 answers Content-Type application/json, an      2, 3  a 200 of another type is ErrInvalid; an error body of
//	    error the same with errors[].reason                       another type, or none, gives no reason: a 403 without
//	                                                              one is ErrForbidden, never throttling or the daily limit
//	C15 a history entry's labelIds are the message's labels  2     a record that says the message has an excluding
//	    at its record (or now), and one record never both         label (labelIds, a label added) and removes an
//	    adds and removes an excluding label of one message        excluding label from it, in any order, is
//	                                                              ClassUnknown for every entry of that message: the
//	                                                              engine reads it (the owner's decision, 2026-12-24)
package gmail

import (
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/jsonscan"
)

// absentLabelsAreNone says that a message answer without a labelIds member
// is a message with no label (archived, included). Not documented (C3,
// spike items 2 and 3): while false such an answer is ClassUnknown, which
// stores nothing and proves nothing.
const absentLabelsAreNone = false

// Base is the Gmail API's root for the signed-in user (the methods' pages:
// "GET https://gmail.googleapis.com/gmail/v1/users/{userId}/...", userId
// "me" for the authenticated user).
const Base = "https://gmail.googleapis.com/gmail/v1/users/me"

// The units of each method (reference/quota, as documented), charged to the
// Budget before each request.
const (
	UnitsProfile = 1
	UnitsHistory = 2
	UnitsList    = 5
	UnitsGet     = 20
	UnitsRaw     = 60
)

// CallTimeout bounds one call, its whole answer read: providers'
// CallTimeout, on the step's clock (R3); the egress bounds it too.
const CallTimeout = providers.CallTimeout

// The bounds of an answer the adapter reads, beside the seam's: a profile
// (the egress's SmallBody), a raw message as base64url inside its JSON (the
// egress's GmailRawBody), the members of a raw answer other than raw (ADR
// 0042, "Memory": "its other fields bounded at 64 KiB in all"), and an
// error's body, read for its reason only.
const (
	smallBody  = 64 << 10
	rawBody    = 34 << 20
	otherBytes = 64 << 10
	errorBody  = 16 << 10
)

// Bearer is the egress the adapter sends through: what it returns for a
// token sends each request as the egress does, attaching the token only
// after the request passed its policy (egress.Transport's Bearer, pull
// request 2). The egress refuses a request that carries an Authorization
// or Accept-Encoding header of its caller, so the adapter sets neither.
type Bearer func(token string) http.RoundTripper

// Adapter is Gmail's providers.Adapter. It holds nothing of any mailbox and
// is safe for concurrent use.
type Adapter struct {
	bearer  Bearer
	now     func() time.Time
	timeout time.Duration
}

var _ providers.Adapter = (*Adapter)(nil)

// New is Gmail's adapter over the egress's bearer.
func New(bearer Bearer) (*Adapter, error) {
	if bearer == nil {
		return nil, errors.New("gmail: no egress")
	}
	return &Adapter{bearer: bearer, now: time.Now, timeout: CallTimeout}, nil
}

// Kind is Gmail.
func (*Adapter) Kind() contracts.MailboxKind { return contracts.MailboxGmail }

// Capabilities are Gmail's (ADR 0042, "Deletions"): its 404 proves a
// message gone.
func (*Adapter) Capabilities() providers.Capabilities {
	return providers.Capabilities{NotFoundIsEvidence: true}
}

// Open starts a step's session. It sends nothing.
func (a *Adapter) Open(ctx context.Context, c providers.Credential, b providers.Budget) (providers.Source, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if c.Kind != contracts.MailboxGmail || b == nil {
		return nil, providers.ErrInvalid
	}
	if c.AccessToken.IsZero() {
		return nil, providers.ErrUnauthorized
	}
	sctx, cancel := context.WithCancel(ctx)
	return &source{a: a, rt: a.bearer(c.AccessToken.Reveal()), budget: b, ctx: sctx, cancel: cancel}, nil
}

// source is one step's reading of one Gmail mailbox.
type source struct {
	a      *Adapter
	rt     http.RoundTripper
	budget providers.Budget
	ctx    context.Context
	cancel context.CancelFunc

	// mu holds one call at a time; closed is read under closeMu.
	mu      sync.Mutex
	closeMu sync.Mutex
	closed  bool
}

func (s *source) isClosed() bool {
	s.closeMu.Lock()
	defer s.closeMu.Unlock()
	return s.closed
}

// Close ends the session, cutting a call under way.
func (s *source) Close() error {
	s.closeMu.Lock()
	s.closed = true
	s.closeMu.Unlock()
	s.cancel()
	return nil
}

// call is one call's context: the caller's, cut by the session's end.
func (s *source) call(ctx context.Context) (context.Context, func(), error) {
	if s.isClosed() {
		return nil, nil, providers.ErrClosed
	}
	if err := s.ctx.Err(); err != nil {
		return nil, nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	cctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(s.ctx, cancel)
	return cctx, func() { stop(); cancel() }, nil
}

// settle is what a call answers once its work is done: err, or ErrClosed
// when the session closed under it, so a call never returns what it read
// after Close (review of #304, finding 5).
func (s *source) settle(err error) error {
	if s.isClosed() {
		return providers.ErrClosed
	}
	return err
}

// ended is the error of a call cut by its context or the session's end.
func (s *source) ended(ctx context.Context) error {
	if s.isClosed() {
		return providers.ErrClosed
	}
	if err := s.ctx.Err(); err != nil {
		return err
	}
	return ctx.Err()
}

// op names what a request asks, for what its 404 means.
type op int

const (
	opProfile op = iota
	opHistory
	opList
	opMessage
)

// errMissing is a messages.get answered 404: ErrNotFound to Raw,
// FactNotFound to Evidence.
var errMissing = errors.New("gmail: the message does not exist")

// get charges cost, sends one GET of path and q, and answers a 200's body
// with its call's end, or the failure the answer says.
func (s *source) get(ctx context.Context, o op, cost int, path string, q url.Values) (io.Reader, func(), error) {
	if err := s.budget.Charge(ctx, cost); err != nil {
		return nil, nil, err
	}
	// The session may have closed during the charge: Close cancels the
	// call's context only through an AfterFunc, which may not have run yet,
	// so its flag is read here, before anything is sent (review of #304,
	// finding 5).
	if s.isClosed() || ctx.Err() != nil {
		return nil, nil, s.ended(ctx)
	}
	u := Base + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	tctx, cancel := providers.CallContext(ctx, s.a.timeout)
	req, err := http.NewRequestWithContext(tctx, http.MethodGet, u, http.NoBody)
	if err != nil {
		cancel()
		return nil, nil, providers.ErrInvalid
	}
	req.Header.Set("Accept", "application/json")
	resp, err := s.rt.RoundTrip(req) //nolint:bodyclose // closed by the caller through done, or below
	if err != nil {
		err = s.transportFailure(ctx, tctx, err)
		cancel()
		return nil, nil, err
	}
	done := func() { _ = resp.Body.Close(); cancel() }
	if resp.StatusCode == http.StatusOK {
		if mt, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type")); err != nil || mt != "application/json" {
			done()
			return nil, nil, providers.ErrInvalid
		}
		return &callBody{s: s, ctx: ctx, tctx: tctx, rc: resp.Body}, done, nil
	}
	reason := errorReason(resp)
	done()
	return nil, nil, s.statusFailure(o, resp.StatusCode, reason, resp.Header.Get("Retry-After"))
}

// transportFailure is a failed round trip as the seam says it: the call's
// context's end, the call's own timeout, the egress's refusal (when the
// egress says so through errors.Is), any other failure unavailable. Nothing
// of err is kept.
func (s *source) transportFailure(ctx, tctx context.Context, err error) error {
	switch {
	case overBound(err):
		return errOverBound
	case ctx.Err() != nil || s.ctx.Err() != nil:
		return s.ended(ctx)
	case tctx.Err() != nil:
		return providers.ErrTimeout
	case errors.Is(err, providers.ErrEgressRefused):
		return providers.ErrEgressRefused
	case errors.Is(err, context.DeadlineExceeded) && providers.OwnBound(ctx, tctx):
		// The transport met the call's own deadline, earlier than its
		// caller's: decided by the deadlines, not by which timer has run.
		return providers.ErrTimeout
	case errors.Is(err, context.DeadlineExceeded):
		// The caller's deadline, met by the transport an instant before
		// its timer: the caller's end, not the provider's timeout.
		return context.DeadlineExceeded
	}
	return providers.ErrUnavailable
}

// errOverBound is an answer the transport, or this codec reading a
// message's metadata, cut at its bound: each operation reads it as its own
// bound (bound).
var errOverBound = errors.New("gmail: an answer past the transport's bound")

// overBound says whether err is the transport's answer past a bound: a
// Failure of OutcomeBounds, which pull request 9's composition gives for
// the egress's own (egress.ErrTooLarge), at the call or in its body.
func overBound(err error) bool {
	var f *providers.Failure
	return errors.As(err, &f) && f.Outcome == providers.OutcomeBounds
}

// bound is err, an answer past a bound read as the operation's own: as.
func bound(err, as error) error {
	if errors.Is(err, errOverBound) {
		return as
	}
	return err
}

// callBody is a 200's body: a read that fails reads as the call's failure.
type callBody struct {
	s         *source
	ctx, tctx context.Context
	rc        io.Reader
}

func (b *callBody) Read(p []byte) (int, error) {
	n, err := b.rc.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		return n, b.s.transportFailure(b.ctx, b.tctx, err)
	}
	return n, err
}

// statusFailure is what an answer other than 200 says (guides/handle-errors).
func (s *source) statusFailure(o op, status int, reason, retryAfter string) error {
	switch {
	case status == http.StatusNotFound && o == opHistory:
		return providers.ErrReset
	case status == http.StatusNotFound && o == opMessage:
		return errMissing
	case status == http.StatusBadRequest:
		return providers.ErrInvalid
	case status == http.StatusUnauthorized:
		return providers.ErrUnauthorized
	case status == http.StatusForbidden && reason == "dailyLimitExceeded":
		return providers.ErrDailyLimit
	case status == http.StatusForbidden && (reason == "rateLimitExceeded" || reason == "userRateLimitExceeded"),
		status == http.StatusTooManyRequests:
		return providers.Throttled(s.retryAfter(retryAfter))
	case status == http.StatusForbidden:
		return providers.ErrForbidden
	}
	// A 5xx or any other answer: unavailable, with its Retry-After when it
	// gives one (guides/handle-errors: 5xx, a backoff), whatever its body.
	if d := s.retryAfter(retryAfter); d > 0 {
		return &providers.Failure{Outcome: providers.OutcomeUnavailable, RetryAfter: d}
	}
	return providers.ErrUnavailable
}

// retryAfter reads a Retry-After as RFC 9110 writes it, in seconds or as a
// date; zero when absent or malformed.
func (s *source) retryAfter(v string) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if n, err := strconv.ParseUint(v, 10, 32); err == nil {
		return time.Duration(n) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := t.Sub(s.a.now()); d > 0 {
			return d.Truncate(time.Second)
		}
	}
	return 0
}

// errorReason is the first errors[].reason of a Google error body
// ({"error": {"code", "message", "errors": [{"domain", "reason",
// "message"}]}}, guides/handle-errors), when it is one of the reasons the
// adapter acts on; never anything else of the body, which may hold the
// provider's text. A body that names error, errors or a reason twice, or
// in another case, gives none (review of #304, finding 4), nor does one cut
// at its bound or by a failed read.
func errorReason(resp *http.Response) string {
	if mt, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		return ""
	}
	s := newScanner(resp.Body, errorBody, errBound)
	reason := ""
	err := s.Object(jsonscan.Names("error"), func(known string) error {
		if known == "" {
			return s.Skip()
		}
		return s.Object(jsonscan.Names("errors"), func(known string) error {
			if known == "" {
				return s.Skip()
			}
			return s.Array(func() error {
				return s.Object(jsonscan.Names("reason"), func(known string) error {
					if known == "" || reason != "" {
						return s.Skip()
					}
					v, _, err := s.Str(64)
					switch v {
					case "dailyLimitExceeded", "rateLimitExceeded", "userRateLimitExceeded":
						reason = v
					}
					return err
				})
			})
		})
	})
	if err == nil {
		err = s.End()
	}
	if err != nil {
		return ""
	}
	return reason
}

// answer is what a decoder's error is at the seam: a page past its bound
// ErrPageTooLarge, any other bound ErrBounds, a shape ErrInvalid, a failed
// read as the read failed (errOverBound left for the operation, bound).
func answer(err error) error {
	switch {
	case errors.Is(err, errPage):
		return providers.ErrPageTooLarge
	case errors.Is(err, errBound):
		return providers.ErrBounds
	case errors.Is(err, errFull):
		return providers.ErrTooLarge
	case errors.Is(err, errShape):
		return providers.ErrInvalid
	}
	return err
}

// gmailScope refuses a scope that is not Gmail's whole mailbox.
func gmailScope(sc providers.Scope) error {
	if sc.Kind != contracts.MailboxGmail || sc.Folder != "" {
		return providers.ErrInvalid
	}
	return nil
}

// Folders is empty and complete: Gmail has labels, not folders. Nothing is
// sent.
func (s *source) Folders(ctx context.Context) (providers.FolderList, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, done, err := s.call(ctx)
	if err != nil {
		return providers.FolderList{}, err
	}
	done()
	return providers.FolderList{Complete: true}, nil
}

// Baseline is getProfile's historyId.
func (s *source) Baseline(ctx context.Context, sc providers.Scope) (providers.Position, error) {
	if err := gmailScope(sc); err != nil {
		return providers.Position{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cctx, end, err := s.call(ctx)
	if err != nil {
		return providers.Position{}, err
	}
	defer end()
	body, done, err := s.get(cctx, opProfile, UnitsProfile, "/profile", nil)
	if err != nil {
		return providers.Position{}, s.or(cctx, bound(err, providers.ErrBounds))
	}
	defer done()
	id, err := decodeProfile(body)
	if err != nil {
		return providers.Position{}, s.or(cctx, bound(answer(err), providers.ErrBounds))
	}
	if err := s.settle(nil); err != nil {
		return providers.Position{}, err
	}
	return providers.Position{HistoryID: id}, nil
}

// or is err unless the call ended under it, whose end is the answer.
func (s *source) or(ctx context.Context, err error) error {
	if ctx.Err() != nil && !errors.Is(err, providers.ErrTimeout) {
		return s.ended(ctx)
	}
	return err
}

// historyTypes are the four Live asks (ADR 0042, "Per provider").
var historyTypes = []string{"messageAdded", "messageDeleted", "labelAdded", "labelRemoved"}

// Live reads one page of history.list from r.From: one Unit a record; Done
// with the response's historyId as Head when the page has no
// nextPageToken.
func (s *source) Live(ctx context.Context, r providers.LiveRequest) (providers.Page, error) {
	if err := gmailScope(r.Scope); err != nil {
		return providers.Page{}, err
	}
	if r.From.Check(contracts.MailboxGmail) != nil || r.From.HistoryID == 0 || r.Limit < 1 || r.Limit > providers.GmailHistoryMax {
		return providers.Page{}, providers.ErrInvalid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cctx, end, err := s.call(ctx)
	if err != nil {
		return providers.Page{}, err
	}
	defer end()
	q := url.Values{
		"startHistoryId": {strconv.FormatUint(r.From.HistoryID, 10)},
		"historyTypes":   historyTypes,
		"maxResults":     {strconv.Itoa(r.Limit)},
	}
	if r.From.PageToken != "" {
		q.Set("pageToken", r.From.PageToken)
	}
	body, done, err := s.get(cctx, opHistory, UnitsHistory, "/history", q)
	if err != nil {
		return providers.Page{}, s.or(cctx, bound(err, providers.ErrPageTooLarge))
	}
	defer done()
	h, err := decodeHistory(body, r.From.HistoryID, r.Limit)
	if err != nil {
		return providers.Page{}, s.or(cctx, bound(answer(err), providers.ErrPageTooLarge))
	}
	p := providers.Page{Units: h.units}
	if h.next != "" {
		p.Next = providers.Position{HistoryID: r.From.HistoryID, PageToken: h.next}
	} else {
		p.Done, p.Head = true, providers.Position{HistoryID: h.historyID}
	}
	if err := s.settle(nil); err != nil {
		return providers.Page{}, err
	}
	return p, nil
}

// Enumerate reads one page of messages.list: spam and trash left out, after
// r.After when it is set. One Unit a page, its ID the token it was read
// from; each message ChangeAdded, its class and size unknown (the listing
// gives only id and threadId).
func (s *source) Enumerate(ctx context.Context, r providers.EnumerateRequest) (providers.Page, error) {
	if err := gmailScope(r.Scope); err != nil {
		return providers.Page{}, err
	}
	if r.From.Check(contracts.MailboxGmail) != nil || r.From.HistoryID != 0 || r.Below != 0 || r.Limit < 1 || r.Limit > providers.GmailHistoryMax {
		return providers.Page{}, providers.ErrInvalid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cctx, end, err := s.call(ctx)
	if err != nil {
		return providers.Page{}, err
	}
	defer end()
	q := url.Values{"maxResults": {strconv.Itoa(r.Limit)}, "includeSpamTrash": {"false"}}
	if !r.After.IsZero() {
		after := r.After.Unix()
		if after < 0 {
			after = 0
		}
		q.Set("q", "after:"+strconv.FormatInt(after, 10))
	}
	if r.From.PageToken != "" {
		q.Set("pageToken", r.From.PageToken)
	}
	body, done, err := s.get(cctx, opList, UnitsList, "/messages", q)
	if err != nil {
		return providers.Page{}, s.or(cctx, bound(err, providers.ErrPageTooLarge))
	}
	defer done()
	l, err := decodeList(body, r.Limit)
	if err != nil {
		return providers.Page{}, s.or(cctx, bound(answer(err), providers.ErrPageTooLarge))
	}
	u := providers.Unit{ID: r.From.PageToken, Changes: make([]providers.Change, 0, len(l.ids))}
	for _, id := range l.ids {
		u.Changes = append(u.Changes, providers.Change{
			Occurrence: providers.Occurrence{Kind: contracts.MailboxGmail, ID: id},
			Kind:       providers.ChangeAdded,
			Size:       providers.UnknownSize,
		})
	}
	p := providers.Page{Units: []providers.Unit{u}}
	if l.next != "" {
		p.Next = providers.Position{PageToken: l.next}
	} else {
		p.Done = true
	}
	if err := s.settle(nil); err != nil {
		return providers.Page{}, err
	}
	return p, nil
}

// Evidence reads each occurrence's labels now with messages.get in
// metadata form, one request each in order: FactPresent with its labels
// and their class, or FactNotFound on a 404. A failure of any request fails
// the call.
func (s *source) Evidence(ctx context.Context, sc providers.Scope, occurrences []providers.Occurrence) ([]providers.Evidence, error) {
	if err := gmailScope(sc); err != nil {
		return nil, err
	}
	for _, o := range occurrences {
		if err := checkOccurrence(o); err != nil {
			return nil, err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cctx, end, err := s.call(ctx)
	if err != nil {
		return nil, err
	}
	defer end()
	out := make([]providers.Evidence, 0, len(occurrences))
	q := url.Values{"format": {"metadata"}, "metadataHeaders": {""}}
	for _, o := range occurrences {
		e := providers.Evidence{Occurrence: o}
		m, err := s.message(cctx, o.ID, UnitsGet, q, nil)
		switch {
		case errors.Is(err, errMissing):
			e.Fact, e.Proof = providers.FactNotFound, providers.ProofNotFound
		case errors.Is(err, errOverBound):
			// Metadata past its bound says nothing: no evidence either way.
		case err != nil:
			return nil, err
		default:
			e.Fact, e.Labels, e.Class = providers.FactPresent, m.labels, classOf(m.labels, m.given)
		}
		out = append(out, e)
	}
	if err := s.settle(nil); err != nil {
		return nil, err
	}
	return out, nil
}

// Raw reads one message in raw form into buf.
func (s *source) Raw(ctx context.Context, o providers.Occurrence, buf []byte) (providers.Fetched, error) {
	if err := checkOccurrence(o); err != nil {
		return providers.Fetched{}, err
	}
	if len(buf) == 0 {
		return providers.Fetched{}, providers.ErrInvalid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cctx, end, err := s.call(ctx)
	if err != nil {
		return providers.Fetched{}, err
	}
	defer end()
	m, err := s.message(cctx, o.ID, UnitsRaw, url.Values{"format": {"raw"}}, buf)
	if errors.Is(err, errMissing) {
		return providers.Fetched{}, providers.ErrNotFound
	}
	if err != nil {
		return providers.Fetched{}, bound(err, providers.ErrTooLarge)
	}
	if err := s.settle(nil); err != nil {
		clear(m.body)
		return providers.Fetched{}, err
	}
	return providers.Fetched{Body: m.body, Labels: m.labels, Class: classOf(m.labels, m.given), Date: m.date, HistoryID: m.historyID}, nil
}

// message reads one messages.get answer.
func (s *source) message(ctx context.Context, id string, cost int, q url.Values, buf []byte) (message, error) {
	body, done, err := s.get(ctx, opMessage, cost, "/messages/"+id, q)
	if err != nil {
		return message{}, s.or(ctx, err)
	}
	defer done()
	m, err := decodeMessage(body, id, buf)
	if err != nil {
		return message{}, s.or(ctx, answer(err))
	}
	return m, nil
}

// checkOccurrence refuses an occurrence that is not a Gmail message's.
func checkOccurrence(o providers.Occurrence) error {
	if o.Kind != contracts.MailboxGmail || o.Check() != nil || !messageID(o.ID) {
		return providers.ErrInvalid
	}
	return nil
}
