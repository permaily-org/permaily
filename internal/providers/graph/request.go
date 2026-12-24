package graph

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/permaily-org/permaily/internal/providers"
)

// The preferences Graph's requests carry (ADR 0042, "Per provider"): every
// request that names or returns a message asks for immutable ids, and a delta
// for pages of GraphPageSize.
const (
	preferImmutable = `IdType="ImmutableId"`
	preferPageSize  = "odata.maxpagesize=100"
)

// errorBodyBytes bounds an error answer read for its code; a message's
// metadata answer is bounded the same.
const errorBodyBytes = 64 << 10

// Graph's error codes the adapter reads, compared exactly against the error
// body's code and never against its message (graphtest's error-shape).
const (
	codeItemNotFound     = "ErrorItemNotFound"
	codeSyncStateMissing = "syncStateNotFound"
	codeResyncRequired   = "resyncRequired"
	codeQuotaExceeded    = "ErrorQuotaExceeded"
)

// maxRetryAfter caps a Retry-After so it fits a Duration; the engine waits at
// most seven days whatever it says (long_retry).
const maxRetryAfter = 366 * 24 * time.Hour

// answer is a request's outcome other than a 200: its status, Graph's error
// code (bounded, never shown) and its Retry-After.
type answer struct {
	status     int
	code       string
	retryAfter time.Duration
}

// request is one typed operation's URL and preferences.
type request struct {
	// rawPath is the escaped path under https://graph.microsoft.com, built
	// from typed parts; rawQuery its query, built likewise.
	rawPath, rawQuery string
	prefer            []string
	// json: the answer is Graph's JSON (Accept: application/json); a $value
	// is not.
	json bool
}

// url is r's URL: the one origin, the path as built (every segment escaped
// by url.PathEscape, so it always decodes), its decoded form for the
// transport's checks.
func (r request) url() *url.URL {
	p, _ := url.PathUnescape(r.rawPath)
	return &url.URL{Scheme: "https", Host: Host, Path: p, RawPath: r.rawPath, RawQuery: r.rawQuery}
}

// send charges one request, then sends r under a context bounded by the
// session and callTimeout. A 200 is answered with its response (the caller
// reads and closes its body, under the returned cancel); anything else with
// its answer, its body read for the code and closed. Nothing is sent when the
// charge fails or a context has ended.
func (s *source) send(ctx context.Context, r request) (*http.Response, context.CancelFunc, *answer, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, nil, err
	}
	u := r.url()
	if err := s.budget.Charge(ctx, 1); err != nil {
		return nil, nil, nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, nil, err
	}
	cctx, cancel := context.WithTimeout(ctx, callTimeout)
	stop := context.AfterFunc(s.life, cancel)
	cancelAll := func() { stop(); cancel() }
	req, _ := http.NewRequestWithContext(cctx, http.MethodGet, "https://"+Host+"/", nil) // a constant URL: never fails
	req.URL = u
	if r.json {
		req.Header.Set("Accept", "application/json")
	}
	for _, p := range r.prefer {
		req.Header.Add("Prefer", p)
	}
	resp, err := s.rt.RoundTrip(req)
	if err != nil {
		e := s.transportErr(ctx, cctx, err)
		cancelAll()
		return nil, nil, nil, e
	}
	if resp.StatusCode == http.StatusOK {
		return resp, cancelAll, nil, nil
	}
	a := &answer{status: resp.StatusCode, retryAfter: retryAfter(resp.Header.Get("Retry-After"))}
	if body, err := readBounded(resp.Body, errorBodyBytes); err == nil {
		a.code = errorCode(body)
	}
	_ = resp.Body.Close()
	cancelAll()
	return nil, nil, a, nil
}

// transportErr is what a request that got no answer ends with: the step's
// context's error when it ended, ErrPageTooLarge for an answer the
// transport found past its route's bound (each operation reads it as its
// own bound), another Failure the transport gave (the egress's refusal), a
// timeout when the call's own bound passed, and otherwise unavailable. The
// transport's own error is dropped: it names the URL.
func (s *source) transportErr(ctx, cctx context.Context, err error) error {
	if e := ctx.Err(); e != nil {
		return e
	}
	if s.life.Err() != nil {
		return providers.ErrClosed
	}
	if overBound(err) {
		return providers.ErrPageTooLarge
	}
	var f *providers.Failure
	if errors.As(err, &f) {
		return &providers.Failure{Outcome: f.Outcome, Why: f.Why, RetryAfter: f.RetryAfter}
	}
	if cctx.Err() != nil {
		return providers.ErrTimeout
	}
	return providers.ErrUnavailable
}

// overBound says whether err is the transport's answer past a bound: a
// Failure of OutcomeBounds.
func overBound(err error) bool {
	var f *providers.Failure
	return errors.As(err, &f) && f.Outcome == providers.OutcomeBounds
}

// readErr is what a body that could not be read whole ends with:
// ErrPageTooLarge when the transport cut it at its bound.
func (s *source) readErr(ctx context.Context, err error) error {
	if overBound(err) {
		return providers.ErrPageTooLarge
	}
	if e := ctx.Err(); e != nil {
		return e
	}
	if s.life.Err() != nil {
		return providers.ErrClosed
	}
	return providers.ErrUnavailable
}

// failure maps an answer that is not a 200 to the step's failure (ADR 0042,
// "Quotas and backoff"): 401 unauthorized; 403 forbidden (a conditional-access
// challenge included), but a mailbox over its quota unavailable, since it
// says nothing of the grant; 429, 503 and 504 throttled with the Retry-After
// as given; anything else unavailable. Operations read their own codes first.
func failure(a *answer) error {
	switch {
	case a.status == http.StatusUnauthorized:
		return providers.ErrUnauthorized
	case a.status == http.StatusForbidden && a.code != codeQuotaExceeded:
		return providers.ErrForbidden
	case a.status == http.StatusTooManyRequests, a.status == http.StatusServiceUnavailable, a.status == http.StatusGatewayTimeout:
		return providers.Throttled(a.retryAfter)
	}
	return providers.ErrUnavailable
}

// readBounded reads a body of at most limit bytes, refusing a longer one
// (announced or read) with ErrPageTooLarge before it is held.
func readBounded(body io.Reader, limit int) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(body, int64(limit)+1))
	if err != nil {
		return nil, err
	}
	if len(b) > limit {
		return nil, providers.ErrPageTooLarge
	}
	return b, nil
}

// readJSON reads a 200's body within limit, closing it: ErrPageTooLarge past
// the bound, its announced length included; a body cut short is the
// context's error or unavailable.
func (s *source) readJSON(ctx context.Context, resp *http.Response, cancel context.CancelFunc, limit int) ([]byte, error) {
	defer cancel()
	defer resp.Body.Close()
	if resp.ContentLength > int64(limit) {
		return nil, providers.ErrPageTooLarge
	}
	b, err := readBounded(resp.Body, limit)
	if errors.Is(err, providers.ErrPageTooLarge) {
		return nil, err
	}
	if err != nil {
		return nil, s.readErr(ctx, err)
	}
	return b, nil
}

// errorCode is Graph's error code from its documented error body
// ({"error": {"code", "message", "innerError"}}), or "" when there is none
// of a sane shape. The message is never read.
func errorCode(body []byte) string {
	var e struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &e) != nil || len(e.Error.Code) > 128 {
		return ""
	}
	return e.Error.Code
}

// retryAfter reads Retry-After as given: delay-seconds, or an HTTP date from
// now; zero when absent or malformed.
func retryAfter(v string) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if n, err := strconv.ParseUint(v, 10, 64); err == nil {
		if n > uint64(maxRetryAfter/time.Second) {
			return maxRetryAfter
		}
		return time.Duration(n) * time.Second //nolint:gosec // G115: bounded just above
	}
	if t, err := http.ParseTime(v); err == nil {
		return min(max(time.Until(t), 0), maxRetryAfter)
	}
	return 0
}

// segment says whether v may be one path segment of a request: 1 to max
// bytes of letters, digits, '-', '_', '~', '=' and '.', but not "." or "..",
// which is what the egress lets an {id} be unescaped (Graph's ids are
// URL-safe base64), so no escape, slash or dot segment ever reaches a path
// (G18) and nothing is read that could not be sent.
func segment(v string, max int) bool {
	if v == "" || len(v) > max || v == "." || v == ".." {
		return false
	}
	for i := 0; i < len(v); i++ {
		switch c := v[i]; {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', strings.IndexByte("-_~=.", c) >= 0:
		default:
			return false
		}
	}
	return true
}
