package graph

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/graph/graphtest"
	"github.com/permaily-org/permaily/internal/providers/providerstest"
)

// allocated is the least f allocates on the heap in three runs, every
// goroutine counted: runtime.MemStats counts the whole process (the
// played server's goroutines, the runtime's own work), so noise only adds,
// and a decoder that allocates past the bound does so every run.
func allocated(f func()) uint64 {
	least := ^uint64(0)
	for range 3 {
		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		f()
		runtime.ReadMemStats(&after)
		least = min(least, after.TotalAlloc-before.TotalAlloc)
	}
	return least
}

// hostilePages are answers inside the 4 MiB wire bound that once made the
// decoder allocate far past what a page's reservation holds: many empty
// items, many members, long strings, deep nesting.
func hostilePages(link string) map[string][]byte {
	many := func(item string, n int) []byte {
		return []byte(`{"value":[` + strings.TrimSuffix(strings.Repeat(item+",", n), ",") + `],"@odata.deltaLink":"` + link + `"}`)
	}
	return map[string][]byte{
		"300 KB of {}":           many(`{}`, 100_000),
		"3 MB of {}":             many(`{}`, 1_000_000),
		"empty arrays":           many(`[]`, 1_000_000),
		"nulls":                  many(`null`, 700_000),
		"members of one item":    []byte(`{"value":[{` + strings.TrimSuffix(strings.Repeat(`"a":0,`, 600_000), ",") + `}],"@odata.deltaLink":"` + link + `"}`),
		"a long unknown string":  []byte(`{"value":[],"x":"` + strings.Repeat("x", 3<<20) + `","@odata.deltaLink":"` + link + `"}`),
		"a long id":              []byte(`{"value":[{"id":"` + strings.Repeat("A", 3<<20) + `"}],"@odata.deltaLink":"` + link + `"}`),
		"escaped strings":        many(`{"x":"`+strings.Repeat(`\u0041`, 1000)+`"}`, 500),
		"deep nesting":           []byte(`{"value":[` + strings.Repeat("[", 1<<20) + `],"@odata.deltaLink":"` + link + `"}`),
		"deep nesting skipped":   []byte(`{"x":` + strings.Repeat(`[{"a":`, 1<<19) + `,"value":[],"@odata.deltaLink":"` + link + `"}`),
		"wide arrays skipped":    []byte(`{"x":[` + strings.TrimSuffix(strings.Repeat(`[],{},"",0,`, 300_000), ",") + `],"value":[],"@odata.deltaLink":"` + link + `"}`),
		"101 items":              many(`{"id":"AAMk1="}`, 101),
		"long removed objects":   many(`{"id":"AAMk1=","@removed":{"reason":"`+strings.Repeat("d", 30_000)+`"}}`, 100),
		"many removed members":   many(`{"id":"AAMk1=","@removed":{`+strings.TrimSuffix(strings.Repeat(`"r":1,`, 5000), ",")+`}}`, 100),
		"a hundred items at max": many(`{"id":"`+strings.Repeat("A", providers.MaxIDBytes)+`","parentFolderId":"`+strings.Repeat("B", providers.MaxFolderBytes)+`","receivedDateTime":"2026-12-24T10:00:00Z"}`, 100),
	}
}

// Review of #304, finding 3: a delta page and a folder page are decoded as
// they stream, every element and string capped before more is allocated:
// no answer inside the wire bound makes the decoder allocate more than a
// fraction of the page's reservation (ADR 0042, "Memory": 4 MiB decoded a
// page), where encoding/json allocated 40 MB for 300 KB of {} and over
// 500 MB for 3 MB of []. The decoders are measured alone, the bytes they
// allocate in all (what they hold at once is less); the adapter is run on
// each answer too, for what it answers.
func TestHostilePagesAllocateWithinTheirReservation(t *testing.T) {
	const most = 1 << 20
	r := newRig(t)
	sc := r.scope("inbox")
	head := r.head(sc)
	link := head.Link
	var worst uint64
	for name, body := range hostilePages(link) {
		folders := []byte(strings.Replace(string(body), `"@odata.deltaLink":"`+link+`"`, `"x":0`, 1))
		var derr, ferr error
		nd := allocated(func() { _, derr = decodeDelta(bytes.NewReader(body), link, true) })
		nf := allocated(func() { _, ferr = decodeFolders(bytes.NewReader(folders)) })
		t.Logf("%s (%d bytes): delta %d bytes allocated (%v), folders %d (%v)", name, len(body), nd, derr, nf, ferr)
		if nd > most || nf > most {
			t.Errorf("%s: delta %d bytes allocated, folders %d", name, nd, nf)
		}
		worst = max(worst, nd, nf)
		r.srv.Respond(graphtest.OpDelta, 1, graphtest.Answer{Status: http.StatusOK, Body: body})
		if _, err := r.s.Live(bg, providers.LiveRequest{Scope: sc, From: head}); err != nil && !errors.Is(err, providers.ErrBounds) && !errors.Is(err, providers.ErrInvalid) {
			t.Errorf("delta, %s: %v", name, err)
		}
		r.srv.Respond(graphtest.OpFolders, 1, graphtest.Answer{Status: http.StatusOK, Body: folders})
		if _, err := r.s.Folders(bg); err != nil {
			t.Errorf("folders, %s: %v", name, err)
		}
	}
	t.Logf("the worst answer allocated %d bytes in all", worst)
}

// Review of #304, finding 4: a member that carries meaning, named twice or
// in another case, is never read as a fact: Go's decoder let the last
// duplicate win and matched names in any case.
func TestDuplicateMembersAreNoFact(t *testing.T) {
	r := newRig(t)
	o := r.deliver("inbox", 1)
	for _, a := range []graphtest.Answer{
		graphtest.DuplicateCode(http.StatusNotFound, "ErrorAccessDenied", "code", codeItemNotFound),
		graphtest.DuplicateCode(http.StatusNotFound, "ErrorAccessDenied", "Code", codeItemNotFound),
		graphtest.DuplicateCode(http.StatusNotFound, "ErrorAccessDenied", `\u0063ode`, codeItemNotFound),
	} {
		r.srv.Respond(graphtest.OpMessage, 1, a)
		if ev := r.evidence(r.s, o); ev[0].Fact != providers.FactNone {
			t.Errorf("a 404 of %s: %+v", a.Body, ev[0])
		}
	}
	for _, body := range []string{
		`{"error":{"code":"ErrorAccessDenied","code":"ErrorItemNotFound"}}`,
		`{"error":{"code":"ErrorAccessDenied","Code":"ErrorItemNotFound"}}`,
		`{"error":{"CODE":"ErrorAccessDenied","code":"ErrorItemNotFound"}}`,
		`{"error":{"code":"ErrorAccessDenied"},"error":{"code":"ErrorItemNotFound"}}`,
		`{"Error":{"code":"ErrorAccessDenied"},"error":{"code":"ErrorItemNotFound"}}`,
		`{"error":{"code":"ErrorItemNotFound"}}x`,
	} {
		r.srv.Respond(graphtest.OpMessage, 1, graphtest.Answer{Status: http.StatusNotFound, Body: []byte(body)})
		if ev := r.evidence(r.s, o); ev[0].Fact != providers.FactNone {
			t.Errorf("a 404 of %s: %+v", body, ev[0])
		}
		r.srv.Respond(graphtest.OpValue, 1, graphtest.Answer{Status: http.StatusNotFound, Body: []byte(body)})
		if _, err := r.s.Raw(bg, o, make([]byte, 1<<16)); errors.Is(err, providers.ErrNotFound) {
			t.Errorf("a raw read's 404 of %s: %v", body, err)
		}
		r.srv.Respond(graphtest.OpDelta, 1, graphtest.Answer{Status: http.StatusNotFound, Body: []byte(body)})
		if _, err := r.s.Live(bg, providers.LiveRequest{Scope: r.scope("inbox")}); errors.Is(err, providers.ErrNotFound) {
			t.Errorf("a delta's 404 of %s: %v", body, err)
		}
	}
	junk := r.srv.WellKnownID("junkemail")
	for _, body := range []string{
		`{"id":"` + o.ID + `","parentFolderId":"` + junk + `","parentFolderId":"` + r.srv.WellKnownID("inbox") + `"}`,
		`{"id":"` + o.ID + `","ParentFolderId":"` + junk + `","parentFolderId":"` + r.srv.WellKnownID("inbox") + `"}`,
		`{"id":"AAMkOther=","ID":"` + o.ID + `","parentFolderId":"` + junk + `"}`,
		`{"id":"` + o.ID + `","id":"` + o.ID + `","parentFolderId":"` + junk + `"}`,
	} {
		r.srv.Respond(graphtest.OpMessage, 1, graphtest.Answer{Status: http.StatusOK, Body: []byte(body)})
		if ev := r.evidence(r.s, o); ev[0].Fact != providers.FactNone {
			t.Errorf("a parent of %s: %+v", body, ev[0])
		}
	}
	head := r.head(r.scope("inbox"))
	for _, body := range []string{
		`{"value":[{"id":"AAMk1=","Id":"AAMk2="}],"@odata.deltaLink":"` + head.Link + `"}`,
		`{"value":[{"id":"AAMk1=","parentFolderId":"A","parentfolderid":"B"}],"@odata.deltaLink":"` + head.Link + `"}`,
		`{"value":[{"id":"AAMk1=","@removed":null,"@Removed":{}}],"@odata.deltaLink":"` + head.Link + `"}`,
		`{"value":[],"Value":[{"id":"AAMk1="}],"@odata.deltaLink":"` + head.Link + `"}`,
		`{"value":[],"@odata.deltaLink":"` + head.Link + `","@odata.deltaLink":"` + head.Link + `"}`,
		`{"value":[],"@odata.deltaLink":"` + head.Link + `","@odata.DeltaLink":"` + head.Link + `"}`,
	} {
		r.srv.Respond(graphtest.OpDelta, 1, graphtest.Answer{Status: http.StatusOK, Body: []byte(body)})
		if _, err := r.s.Live(bg, providers.LiveRequest{Scope: r.scope("inbox"), From: head}); err == nil {
			t.Errorf("a delta page of %s taken", body)
		}
	}
	for _, body := range []string{
		`{"id":"AQMkA=","id":"AQMkB="}`,
		`{"id":"AQMkA=","ID":"AQMkB="}`,
		`{"id":"AQMkA=","parentFolderId":"AQMkP=","PARENTFOLDERID":"AQMkQ="}`,
	} {
		r.srv.Respond(graphtest.OpFolder, 1, graphtest.Answer{Status: http.StatusOK, Body: []byte(body)})
		if _, err := r.s.Folders(bg); err == nil {
			t.Errorf("a well-known lookup of %s taken", body)
		}
	}
	for _, body := range []string{
		`{"value":[{"id":"AQMkA=","parentFolderId":"AQMkP=","childFolderCount":0,"childFolderCount":3}]}`,
		`{"value":[{"id":"AQMkA=","parentFolderId":"AQMkP=","childFolderCount":0,"ChildFolderCount":3}]}`,
		`{"value":[{"id":"AQMkA=","parentFolderId":"AQMkP=","childFolderCount":0,"@odata.type":"#microsoft.graph.mailFolder","@odata.Type":"#microsoft.graph.mailSearchFolder"}]}`,
		`{"value":[],"@odata.nextLink":"x","@odata.NextLink":"y"}`,
	} {
		r.srv.Respond(graphtest.OpFolders, 1, graphtest.Answer{Status: http.StatusOK, Body: []byte(body)})
		if l, err := r.s.Folders(bg); err != nil || l.Complete {
			t.Errorf("a folder page of %s: complete %v, %v", body, l.Complete, err)
		}
	}
}

// Review of #304, finding 5: Close during a call of several requests sends
// none after it, and the call answers ErrClosed, never the facts it read.
func TestCloseDuringEvidenceSendsNoMore(t *testing.T) {
	r := newRig(t)
	os := []providers.Occurrence{r.deliver("inbox", 1), r.deliver("inbox", 2), r.deliver("inbox", 3)}
	for _, at := range []int{1, 2, 3} {
		s := r.open()
		var n atomic.Int64
		r.srv.OnRequest(func(graphtest.Request) {
			if n.Add(1) == int64(at) {
				_ = s.Close()
			}
		})
		before := r.srv.Requests()
		if ev, err := s.Evidence(bg, r.scope("inbox"), os); !errors.Is(err, providers.ErrClosed) || ev != nil {
			t.Errorf("closed at request %d: %+v %v", at, ev, err)
		}
		if sent := r.srv.Requests() - before; sent != at {
			t.Errorf("closed at request %d: %d sent", at, sent)
		}
		r.srv.OnRequest(nil)
		s = r.open()
		charges := r.b.Count()
		r.b.OnCharge(func(n int) {
			if n == charges+at {
				_ = s.Close()
			}
		})
		before = r.srv.Requests()
		if ev, err := s.Evidence(bg, r.scope("inbox"), os); !errors.Is(err, providers.ErrClosed) || ev != nil {
			t.Errorf("closed at charge %d: %+v %v", at, ev, err)
		}
		if sent := r.srv.Requests() - before; sent != at-1 {
			t.Errorf("closed at charge %d: %d sent", at, sent)
		}
		r.b.OnCharge(nil)
	}
	// Folders, the same: closed during its listings, it sends no lookup.
	s := r.open()
	r.srv.OnRequest(func(q graphtest.Request) {
		if q.Op == graphtest.OpFolders {
			_ = s.Close()
		}
	})
	before := r.srv.Requests()
	if _, err := s.Folders(bg); !errors.Is(err, providers.ErrClosed) {
		t.Errorf("folders closed during its listing: %v", err)
	}
	if sent := r.srv.Requests() - before; sent != 1 {
		t.Errorf("folders closed during its listing: %d sent", sent)
	}
	r.srv.OnRequest(nil)
}

func bigFailure(status int, code string) graphtest.Answer {
	return graphtest.BigFailure(status, code, "120")
}

// Review of #304, finding 2, through the real egress: a 503 announcing
// 40,000,000 bytes with Retry-After 120 is throttled for 120 seconds on
// every operation, never a message or a page too large; a 404
// ErrorItemNotFound whose body is cut is no evidence, never a deletion.
func TestAFailureWithABigBodyKeepsItsStatusThroughTheEgress(t *testing.T) {
	srv := graphtest.New(t)
	a, _ := throughEgress(t, srv)
	r := &rig{t: t, srv: srv, a: a, b: &providerstest.Budget{}}
	r.s = r.open()
	o := r.deliver("inbox", 1)
	head := r.head(r.scope("inbox"))
	calls := map[string]func() error{
		"delta": func() error {
			_, err := r.s.Live(bg, providers.LiveRequest{Scope: r.scope("inbox"), From: head})
			return err
		},
		"folders":  func() error { _, err := r.s.Folders(bg); return err },
		"evidence": func() error { _, err := r.s.Evidence(bg, r.scope("inbox"), []providers.Occurrence{o}); return err },
		"raw":      func() error { _, err := r.s.Raw(bg, o, make([]byte, providers.MaxMessageBytes+1)); return err },
	}
	for name, call := range calls {
		srv.Respond("", 1, bigFailure(http.StatusServiceUnavailable, "ServiceUnavailable"))
		err := call()
		var f *providers.Failure
		if !errors.Is(err, providers.ErrThrottled) || !errors.As(err, &f) || f.RetryAfter != 120*time.Second {
			t.Errorf("a 503 to %s: %v", name, err)
		}
	}
	srv.Respond(graphtest.OpValue, 1, bigFailure(http.StatusNotFound, codeItemNotFound))
	if _, err := r.s.Raw(bg, o, make([]byte, providers.MaxMessageBytes+1)); errors.Is(err, providers.ErrTooLarge) || errors.Is(err, providers.ErrNotFound) {
		t.Errorf("a cut 404 to a raw read: %v", err)
	}
	srv.Respond(graphtest.OpMessage, 1, bigFailure(http.StatusNotFound, codeItemNotFound))
	if ev, err := r.s.Evidence(bg, r.scope("inbox"), []providers.Occurrence{o}); err != nil || ev[0].Fact != providers.FactNone {
		t.Errorf("a cut 404 to a check: %+v %v", ev, err)
	}
}

// A transport that closes the session and still answers whole (it ignores
// its request's context): what the adapter read after Close is never
// answered, and no request follows it.
func TestAnAnswerAfterCloseIsNotAnswered(t *testing.T) {
	var s providers.Source
	sent := 0
	answer := func(r *http.Request) *http.Response {
		switch {
		case strings.HasSuffix(r.URL.Path, "/$value"):
			return okBody(strings.NewReader("Subject: x\r\n\r\nx"), -1)
		case strings.Contains(r.URL.Path, "/messages/"):
			id := strings.TrimPrefix(r.URL.Path, "/v1.0/me/messages/")
			return okBody(strings.NewReader(`{"id":"`+id+`","parentFolderId":"AQMk-inbox=="}`), -1)
		}
		return okBody(strings.NewReader(`{"value":[],"@odata.deltaLink":"https://graph.microsoft.com/v1.0/me/mailFolders/AQMk-inbox==/messages/delta?$deltatoken=x"}`), -1)
	}
	open := func() {
		s = openOn(t, func(r *http.Request) (*http.Response, error) {
			sent++
			_ = s.Close()
			return answer(r), nil
		})
	}
	o := providers.Occurrence{Kind: contracts.MailboxOutlook, ID: "AAMk1="}
	for name, call := range map[string]func() error{
		"evidence": func() error { _, err := s.Evidence(bg, inboxScope, []providers.Occurrence{o, o}); return err },
		"raw":      func() error { _, err := s.Raw(bg, o, make([]byte, 64)); return err },
		"delta":    func() error { _, err := s.Live(bg, providers.LiveRequest{Scope: inboxScope}); return err },
		"folders":  func() error { _, err := s.Folders(bg); return err },
	} {
		open()
		sent = 0
		if err := call(); !errors.Is(err, providers.ErrClosed) || sent != 1 {
			t.Errorf("%s: %v after %d requests", name, err, sent)
		}
	}
	// Closed during its charge, to a transport that would send whatever
	// the request's context says: nothing is sent.
	cb := &providerstest.Budget{}
	sent = 0
	closing, err := New(func(string) http.RoundTripper {
		return rt(func(r *http.Request) (*http.Response, error) { sent++; return answer(r), nil })
	}).Open(bg, providers.Credential{Kind: contracts.MailboxOutlook, AccessToken: providers.NewSecret("tok")}, cb)
	if err != nil {
		t.Fatal(err)
	}
	cb.OnCharge(func(int) { _ = closing.Close() })
	if _, err := closing.Evidence(bg, inboxScope, []providers.Occurrence{o}); !errors.Is(err, providers.ErrClosed) || sent != 0 {
		t.Errorf("closed at the charge: %v after %d requests", err, sent)
	}
	// The call's own context ended during its charge: nothing is sent.
	b := &providerstest.Budget{}
	ctx, cancel := context.WithCancel(bg)
	b.OnCharge(func(int) { cancel() })
	sent = 0
	src, err := New(func(string) http.RoundTripper {
		return rt(func(r *http.Request) (*http.Response, error) { sent++; return answer(r), nil })
	}).Open(bg, providers.Credential{Kind: contracts.MailboxOutlook, AccessToken: providers.NewSecret("tok")}, b)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := src.Evidence(ctx, inboxScope, []providers.Occurrence{o}); !errors.Is(err, context.Canceled) || sent != 0 {
		t.Errorf("a context ended at the charge: %v after %d requests", err, sent)
	}
}

// Each answer's own edges as it streams: a continuation past MaxLinkBytes,
// an item of another shape, an answer announced past its bound or cut
// while it is read.
func TestStreamedAnswersEdges(t *testing.T) {
	long := "https://graph.microsoft.com/v1.0/me/" + strings.Repeat("a", providers.MaxLinkBytes)
	body := func(s string) rt {
		return func(*http.Request) (*http.Response, error) { return okBody(strings.NewReader(s), -1), nil }
	}
	for in, want := range map[string]error{
		`{"value":[],"@odata.deltaLink":"` + long + `"}`: providers.ErrContinuationRefused,
		`{"value":[],"@odata.deltaLink":1}`:              providers.ErrInvalid,
		`{"value":[1]}`:                                  providers.ErrInvalid,
		`{"value":[{"@removed":[}]}`:                     providers.ErrInvalid,
	} {
		if _, err := openOn(t, body(in)).Live(bg, providers.LiveRequest{Scope: inboxScope}); !errors.Is(err, want) {
			t.Errorf("delta %s: %v", in, err)
		}
	}
	// Folder pages: an item of another shape or a link past its bound stop
	// the listing short; one announced past its bound, or cut, too; the
	// lookups then read on.
	o := providers.Occurrence{Kind: contracts.MailboxOutlook, ID: "AAMk1="}
	for name, page := range map[string]func() *http.Response{
		"an item of another shape": func() *http.Response { return okBody(strings.NewReader(`{"value":[[]]}`), -1) },
		"a link past its bound": func() *http.Response {
			return okBody(strings.NewReader(`{"value":[],"@odata.nextLink":"`+long+`"}`), -1)
		},
		"announced past its bound": func() *http.Response { return okBody(strings.NewReader(`{}`), providers.MaxPageBytes+1) },
		"cut":                      func() *http.Response { return okBody(&errReader{s: `{"value":[`, err: io.ErrUnexpectedEOF}, -1) },
	} {
		s := openOn(t, func(r *http.Request) (*http.Response, error) {
			if strings.HasSuffix(r.URL.Path, "/mailFolders") {
				return page(), nil
			}
			return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader(`{"error":{"code":"ErrorItemNotFound"}}`)), Header: http.Header{}}, nil
		})
		if l, err := s.Folders(bg); err != nil || l.Complete {
			t.Errorf("folders, %s: %+v %v", name, l, err)
		}
	}
	// A lookup announced past its bound fails the discovery; a check's
	// answer announced past its bound is no evidence, and one cut fails the
	// call.
	s := openOn(t, func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/mailFolders") {
			return okBody(strings.NewReader(`{"value":[]}`), -1), nil
		}
		return okBody(strings.NewReader(`{}`), errorBodyBytes+1), nil
	})
	if _, err := s.Folders(bg); !errors.Is(err, providers.ErrPageTooLarge) {
		t.Errorf("a lookup announced past its bound: %v", err)
	}
	s = openOn(t, func(*http.Request) (*http.Response, error) {
		return okBody(strings.NewReader(`{}`), errorBodyBytes+1), nil
	})
	if ev, err := s.Evidence(bg, inboxScope, []providers.Occurrence{o}); err != nil || ev[0].Fact != providers.FactNone {
		t.Errorf("a check announced past its bound: %+v %v", ev, err)
	}
	s = openOn(t, func(*http.Request) (*http.Response, error) {
		return okBody(&errReader{s: `{"id":"AAMk1=",`, err: io.ErrUnexpectedEOF}, -1), nil
	})
	if _, err := s.Evidence(bg, inboxScope, []providers.Occurrence{o}); !errors.Is(err, providers.ErrUnavailable) {
		t.Errorf("a check cut: %v", err)
	}
	// What a page holds is charged: past its budget, too large.
	b := budget(10)
	if b.charge(10) != nil || !errors.Is(b.charge(1), errPage) {
		t.Error("the budget")
	}
}

// A sibling of review of #304: a $value answered 200 with no byte is not a
// message (it would be stored as one, and never asked again).
func TestAnEmptyValueIsNoMessage(t *testing.T) {
	o := providers.Occurrence{Kind: contracts.MailboxOutlook, ID: "AAMk1="}
	for _, length := range []int64{0, -1} {
		s := openOn(t, func(*http.Request) (*http.Response, error) { return okBody(strings.NewReader(""), length), nil })
		if _, err := s.Raw(bg, o, make([]byte, 64)); !errors.Is(err, providers.ErrInvalid) {
			t.Errorf("an empty $value (length %d): %v", length, err)
		}
	}
}
