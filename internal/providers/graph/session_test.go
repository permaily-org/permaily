package graph

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/providerstest"
)

// rt is a RoundTripper from a function.
type rt func(*http.Request) (*http.Response, error)

func (f rt) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func okBody(body io.Reader, length int64) *http.Response {
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(body), ContentLength: length, Header: http.Header{}}
}

func openOn(t *testing.T, f rt) providers.Source {
	t.Helper()
	s, err := New(func(string) http.RoundTripper { return f }).Open(bg, providers.Credential{Kind: contracts.MailboxOutlook, AccessToken: providers.NewSecret("tok")}, &providerstest.Budget{})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

var inboxScope = providers.Scope{Kind: contracts.MailboxOutlook, Folder: "AQMk-inbox=="}

func TestOpen(t *testing.T) {
	good := providers.Credential{Kind: contracts.MailboxOutlook, AccessToken: providers.NewSecret("tok")}
	a := New(func(string) http.RoundTripper {
		return rt(func(*http.Request) (*http.Response, error) { t.Fatal("Open sent a request"); return nil, nil })
	})
	if a.Kind() != contracts.MailboxOutlook {
		t.Fatal(a.Kind())
	}
	ended, cancel := context.WithCancel(bg)
	cancel()
	cases := []struct {
		name string
		a    *Adapter
		ctx  context.Context
		c    providers.Credential
		b    providers.Budget
		want error
	}{
		{"an ended context", a, ended, good, &providerstest.Budget{}, context.Canceled},
		{"no transport", New(nil), bg, good, &providerstest.Budget{}, providers.ErrInvalid},
		{"no round tripper for the token", New(func(string) http.RoundTripper { return nil }), bg, good, &providerstest.Budget{}, providers.ErrInvalid},
		{"no budget", a, bg, good, nil, providers.ErrInvalid},
		{"another kind", a, bg, providers.Credential{Kind: contracts.MailboxGmail, AccessToken: providers.NewSecret("tok")}, &providerstest.Budget{}, providers.ErrInvalid},
		{"no token", a, bg, providers.Credential{Kind: contracts.MailboxOutlook}, &providerstest.Budget{}, providers.ErrInvalid},
		{"a token with a space", a, bg, providers.Credential{Kind: contracts.MailboxOutlook, AccessToken: providers.NewSecret("a b")}, &providerstest.Budget{}, providers.ErrInvalid},
		{"a token too long", a, bg, providers.Credential{Kind: contracts.MailboxOutlook, AccessToken: providers.NewSecret(strings.Repeat("a", maxBearerBytes+1))}, &providerstest.Budget{}, providers.ErrInvalid},
	}
	for _, c := range cases {
		if _, err := c.a.Open(c.ctx, c.c, c.b); !errors.Is(err, c.want) {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}

// One call at a time; nothing after Close or the end of Open's context.
func TestSessionLife(t *testing.T) {
	release := make(chan struct{})
	entered := make(chan struct{})
	s := openOn(t, func(r *http.Request) (*http.Response, error) {
		close(entered)
		<-release
		return okBody(strings.NewReader("x"), 1), nil
	})
	var wg sync.WaitGroup
	wg.Go(func() { _, _ = s.Raw(bg, providers.Occurrence{Kind: "outlook", ID: "m"}, make([]byte, 8)) })
	<-entered
	if _, err := s.Baseline(bg, inboxScope); !errors.Is(err, providers.ErrInvalid) {
		t.Fatalf("a second call at once: %v", err)
	}
	close(release)
	wg.Wait()
	if p, err := s.Baseline(bg, inboxScope); err != nil || p != (providers.Position{}) {
		t.Fatalf("baseline: %+v %v", p, err)
	}
	if _, err := s.Baseline(bg, providers.Scope{Kind: contracts.MailboxGmail}); !errors.Is(err, providers.ErrInvalid) {
		t.Fatalf("a Gmail scope: %v", err)
	}
	_ = s.Close()
	_ = s.Close()
	if _, err := s.Folders(bg); !errors.Is(err, providers.ErrClosed) {
		t.Fatalf("after close: %v", err)
	}

	life, end := context.WithCancel(bg)
	s2, _ := New(func(string) http.RoundTripper {
		return rt(func(*http.Request) (*http.Response, error) { return nil, errors.New("unreached") })
	}).Open(life, providers.Credential{Kind: contracts.MailboxOutlook, AccessToken: providers.NewSecret("tok")}, &providerstest.Budget{})
	end()
	for name, call := range map[string]func() error{
		"live":      func() error { _, err := s2.Live(bg, providers.LiveRequest{Scope: inboxScope}); return err },
		"enumerate": func() error { _, err := s2.Enumerate(bg, providers.EnumerateRequest{Scope: inboxScope}); return err },
		"evidence":  func() error { _, err := s2.Evidence(bg, inboxScope, nil); return err },
		"raw": func() error {
			_, err := s2.Raw(bg, providers.Occurrence{Kind: "outlook", ID: "m"}, make([]byte, 1))
			return err
		},
		"baseline": func() error { _, err := s2.Baseline(bg, inboxScope); return err },
	} {
		if err := call(); !errors.Is(err, providers.ErrClosed) {
			t.Fatalf("%s after Open's context ended: %v", name, err)
		}
	}
}

// What a request that got no answer ends with: never the transport's own
// error, which names the URL.
func TestTransportErrors(t *testing.T) {
	refused := &providers.Failure{Outcome: providers.OutcomeEgressRefused}
	cases := []struct {
		name string
		err  error
		want error
	}{
		{"the egress refused", refused, providers.ErrEgressRefused},
		{"a reset", &url.Error{Op: "Get", URL: "https://graph.microsoft.com/v1.0/me/messages/AAMkSecret", Err: errors.New("connection reset")}, providers.ErrUnavailable},
	}
	for _, c := range cases {
		s := openOn(t, func(*http.Request) (*http.Response, error) { return nil, c.err })
		_, err := s.Raw(bg, providers.Occurrence{Kind: "outlook", ID: "AAMkSecret"}, make([]byte, 8))
		if !errors.Is(err, c.want) {
			t.Fatalf("%s: %v", c.name, err)
		}
		noSecrets(t, err, "AAMkSecret", "reset")
	}

	// The step's context ending while the request is out.
	ctx, cancel := context.WithCancel(bg)
	s := openOn(t, func(r *http.Request) (*http.Response, error) {
		cancel()
		<-r.Context().Done()
		return nil, r.Context().Err()
	})
	if _, err := s.Raw(ctx, providers.Occurrence{Kind: "outlook", ID: "m"}, make([]byte, 8)); !errors.Is(err, context.Canceled) {
		t.Fatalf("the step's context: %v", err)
	}
	// The call's own bound passing: a timeout.
	src := &source{life: bg}
	cctx, ccancel := context.WithTimeout(bg, time.Nanosecond)
	defer ccancel()
	<-cctx.Done()
	if err := src.transportErr(bg, cctx, errors.New("deadline")); !errors.Is(err, providers.ErrTimeout) {
		t.Fatalf("the call's bound: %v", err)
	}
	// The session ending while the request is out.
	life, end := context.WithCancel(bg)
	end()
	src = &source{life: life}
	if err := src.transportErr(bg, bg, errors.New("x")); !errors.Is(err, providers.ErrClosed) {
		t.Fatalf("the session ended: %v", err)
	}
	if err := src.readErr(bg, errors.New("cut")); !errors.Is(err, providers.ErrClosed) {
		t.Fatalf("the session ended while reading: %v", err)
	}
	ctx, cancel = context.WithCancel(bg)
	cancel()
	if err := src.readErr(ctx, errors.New("cut")); !errors.Is(err, context.Canceled) {
		t.Fatalf("the step ended while reading: %v", err)
	}
	// A refused charge sends nothing.
	b := &providerstest.Budget{}
	b.Refuse(errors.New("no budget"))
	sent := false
	s3, _ := New(func(string) http.RoundTripper {
		return rt(func(*http.Request) (*http.Response, error) { sent = true; return nil, nil })
	}).Open(bg, providers.Credential{Kind: contracts.MailboxOutlook, AccessToken: providers.NewSecret("tok")}, b)
	if _, err := s3.Folders(bg); err == nil || sent {
		t.Fatalf("a refused charge: %v, sent %v", err, sent)
	}
}

// errReader fails after its content.
type errReader struct {
	s   string
	err error
}

func (e *errReader) Read(p []byte) (int, error) {
	if e.s == "" {
		return 0, e.err
	}
	n := copy(p, e.s)
	e.s = e.s[n:]
	return n, nil
}

// A body cut short is not a message or a page; a page announced past its
// bound is refused before it is read.
func TestBodiesCutShort(t *testing.T) {
	cut := func(*http.Request) (*http.Response, error) {
		return okBody(&errReader{s: "partial", err: io.ErrUnexpectedEOF}, -1), nil
	}
	s := openOn(t, cut)
	buf := make([]byte, 64)
	if _, err := s.Raw(bg, providers.Occurrence{Kind: "outlook", ID: "m"}, buf); !errors.Is(err, providers.ErrUnavailable) {
		t.Fatalf("raw cut: %v", err)
	}
	if strings.Contains(string(buf), "partial") {
		t.Fatal("what was read of a cut body was kept")
	}
	// Full, then cut where the next byte would be.
	s = openOn(t, func(*http.Request) (*http.Response, error) {
		return okBody(&errReader{s: "12345678", err: io.ErrUnexpectedEOF}, -1), nil
	})
	if _, err := s.Raw(bg, providers.Occurrence{Kind: "outlook", ID: "m"}, make([]byte, 8)); !errors.Is(err, providers.ErrUnavailable) {
		t.Fatalf("raw cut at its end: %v", err)
	}
	// A page is read as it streams: one cut inside its JSON is unavailable;
	// one whose bytes before the cut are not JSON is of another shape.
	s = openOn(t, func(*http.Request) (*http.Response, error) {
		return okBody(&errReader{s: `{"value":[{"id":"AAMk1="`, err: io.ErrUnexpectedEOF}, -1), nil
	})
	if _, err := s.Live(bg, providers.LiveRequest{Scope: inboxScope}); !errors.Is(err, providers.ErrUnavailable) {
		t.Fatalf("a page cut: %v", err)
	}
	s = openOn(t, cut)
	if _, err := s.Live(bg, providers.LiveRequest{Scope: inboxScope}); !errors.Is(err, providers.ErrInvalid) {
		t.Fatalf("a page of another shape, cut: %v", err)
	}
	s = openOn(t, func(*http.Request) (*http.Response, error) {
		return okBody(strings.NewReader("{}"), providers.MaxPageBytes+1), nil
	})
	if _, err := s.Live(bg, providers.LiveRequest{Scope: inboxScope}); !errors.Is(err, providers.ErrPageTooLarge) {
		t.Fatalf("a page announced too large: %v", err)
	}
	// A lookup answer cut: the discovery fails.
	calls := 0
	s = openOn(t, func(r *http.Request) (*http.Response, error) {
		calls++
		if strings.HasSuffix(r.URL.Path, "/mailFolders") {
			return okBody(strings.NewReader(`{"value":[]}`), -1), nil
		}
		return okBody(&errReader{s: "{", err: io.ErrUnexpectedEOF}, -1), nil
	})
	if _, err := s.Folders(bg); !errors.Is(err, providers.ErrUnavailable) || calls != 2 {
		t.Fatalf("a lookup cut: %v after %d", err, calls)
	}
}

func TestRetryAfter(t *testing.T) {
	cases := map[string]time.Duration{
		"":                              0,
		"7":                             7 * time.Second,
		" 30 ":                          30 * time.Second,
		"-1":                            0,
		"soon":                          0,
		"999999999999":                  maxRetryAfter,
		"Wed, 21 Oct 2015 07:28:00 GMT": 0,
	}
	for v, want := range cases {
		if got := retryAfter(v); got != want {
			t.Errorf("%q: %v, want %v", v, got, want)
		}
	}
	if got := retryAfter(time.Now().Add(time.Hour).UTC().Format(http.TimeFormat)); got < 59*time.Minute || got > time.Hour {
		t.Errorf("an hour from now: %v", got)
	}
	if got := retryAfter(time.Now().AddDate(5, 0, 0).UTC().Format(http.TimeFormat)); got != maxRetryAfter {
		t.Errorf("five years from now: %v", got)
	}
}

func TestErrorCode(t *testing.T) {
	cases := map[string]string{
		`{"error":{"code":"ErrorItemNotFound","message":"x"}}`: "ErrorItemNotFound",
		`{"error":{"message":"ErrorItemNotFound"}}`:            "",
		`nonsense`: "",
		`{"error":{"code":"` + strings.Repeat("a", 129) + `"}}`:                                          "",
		`{"error":{"code":"ErrorItemNotFound"}}  `:                                                       "ErrorItemNotFound",
		`{"error":{"code":"ErrorItemNotFound"}}x`:                                                        "",
		`{"error":{"code":"ErrorItemNotFound"}`:                                                          "",
		`{"error":{"code":null}}`:                                                                        "",
		`{"error":{"code":1}}`:                                                                           "",
		`{"error":{"code":"a","code":"ErrorItemNotFound"}}`:                                              "",
		`{"error":{"Code":"a","code":"ErrorItemNotFound"}}`:                                              "",
		`{"error":{"code":"ErrorItemNotFound","\u0063ode":"a"}}`:                                         "",
		`{"error":{"\u212Aode":"a","code":"ErrorItemNotFound"}}`:                                         "ErrorItemNotFound",
		`{"error":{"code":"ErrorItemNotFound"},"\u0065rror":{}}`:                                         "",
		`{"error":{"code":"ErrorItemNotFound"},"ERROR":{}}`:                                              "",
		`{"error":{"code":"ErrorItemNotFound","innerError":{"code":"x","date":"y"}},"x":[1,{"code":2}]}`: "ErrorItemNotFound",
		`{"error":{"code":"ErrorItemNotFound","pad":"` + strings.Repeat("p", errorBodyBytes) + `"}}`:     "",
	}
	for body, want := range cases {
		if got := errorCode(strings.NewReader(body), errorBodyBytes); got != want {
			t.Errorf("%s: %q", body, got)
		}
	}
}

func TestSegment(t *testing.T) {
	for _, v := range []string{"AQMk-x==", "AAMkADk0MGFkODE3LWE4MmYtNDRhOS0Dh_6qB-pB2Sa2pUum19a6YAAKnLuxoAAA=", "a_b-c.d~"} {
		if !segment(v, 512) {
			t.Errorf("refused %q", v)
		}
	}
	for _, v := range []string{"", ".", "..", "a+b", "a/b", `a\b`, "a%2F", "a?b", "a#b", "a'b", "a(b)", "a b", "a\x00", "é", strings.Repeat("a", 65)} {
		if segment(v, 64) {
			t.Errorf("accepted %q", v)
		}
	}
}

// untouchable fails the test when it is read.
type untouchable struct{ t *testing.T }

func (u untouchable) Read([]byte) (int, error) {
	u.t.Error("a body announced past its bound was read")
	return 0, io.EOF
}

// A body announced past its bound is refused before a byte of it is read.
func TestAnnouncedPastTheBound(t *testing.T) {
	s := openOn(t, func(*http.Request) (*http.Response, error) { return okBody(untouchable{t}, 9), nil })
	if _, err := s.Raw(bg, providers.Occurrence{Kind: "outlook", ID: "m"}, make([]byte, 8)); !errors.Is(err, providers.ErrTooLarge) {
		t.Fatalf("raw: %v", err)
	}
	s = openOn(t, func(*http.Request) (*http.Response, error) {
		return okBody(untouchable{t}, providers.MaxPageBytes+1), nil
	})
	if _, err := s.Live(bg, providers.LiveRequest{Scope: inboxScope}); !errors.Is(err, providers.ErrPageTooLarge) {
		t.Fatalf("a page: %v", err)
	}
}

// Baseline sends nothing, and fails once its context has ended.
func TestBaselineEndedContext(t *testing.T) {
	s := openOn(t, func(*http.Request) (*http.Response, error) { t.Fatal("baseline sent a request"); return nil, nil })
	ended, cancel := context.WithCancel(bg)
	cancel()
	if _, err := s.Baseline(ended, inboxScope); !errors.Is(err, context.Canceled) {
		t.Fatalf("an ended context: %v", err)
	}
}

// A date is kept as read, its offset included, so a unit read again with
// the same answer gives the same bytes.
func TestReceivedAsRead(t *testing.T) {
	d := received("2026-12-24T10:00:00+02:00")
	if _, off := d.Zone(); off != 7200 || !d.Equal(time.Date(2026, 12, 24, 8, 0, 0, 0, time.UTC)) {
		t.Fatalf("%v", d)
	}
}

// The adapter sets no header but Accept and Prefer: the credential is the
// round tripper's to attach (the egress refuses any other header a caller
// sets), and so is the encoding.
func TestOnlyAcceptAndPrefer(t *testing.T) {
	var got []http.Header
	page := `{"value":[],"@odata.deltaLink":"https://graph.microsoft.com/v1.0/me/mailFolders/AQMk-inbox==/messages/delta?$deltatoken=x"}`
	gave := ""
	a := New(func(token string) http.RoundTripper {
		gave = token
		return rt(func(r *http.Request) (*http.Response, error) {
			got = append(got, r.Header.Clone())
			body := page
			switch {
			case strings.HasSuffix(r.URL.Path, "$value"):
				body = "mime"
			case strings.HasSuffix(r.URL.Path, "/delta"):
			case strings.Contains(r.URL.Path, "/messages/"):
				body = `{"id":"m","parentFolderId":"AQMk-inbox=="}`
			case r.URL.Path != "/v1.0/me/mailFolders":
				body = `{"id":"AQMk-x==","parentFolderId":"AQMk-root=="}`
			case r.URL.Path == "/v1.0/me/mailFolders":
				body = `{"value":[]}`
			}
			return okBody(strings.NewReader(body), int64(len(body))), nil
		})
	})
	s, err := a.Open(bg, providers.Credential{Kind: contracts.MailboxOutlook, AccessToken: providers.NewSecret("the-token")}, &providerstest.Budget{})
	if err != nil || gave != "the-token" {
		t.Fatalf("open: %v, token %q", err, gave)
	}
	o := providers.Occurrence{Kind: "outlook", ID: "m"}
	if _, err := s.Folders(bg); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Live(bg, providers.LiveRequest{Scope: inboxScope}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Evidence(bg, inboxScope, []providers.Occurrence{o}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Raw(bg, o, make([]byte, 64)); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1+len(providers.GraphExcludedWellKnown)+3 {
		t.Fatalf("%d requests", len(got))
	}
	for _, h := range got {
		for k := range h {
			if k != "Accept" && k != "Prefer" {
				t.Fatalf("the adapter set %s", k)
			}
		}
	}
}

// What the transport refuses as past a route's bound (a Failure of
// OutcomeBounds, as the composition gives the egress's ErrTooLarge), before
// the answer or while it is read, is each operation's own bound.
func TestTransportBounds(t *testing.T) {
	over := &providers.Failure{Outcome: providers.OutcomeBounds}
	refused := func(*http.Request) (*http.Response, error) { return nil, over }
	cut := func(*http.Request) (*http.Response, error) {
		return okBody(&errReader{s: "{", err: over}, -1), nil
	}
	o := providers.Occurrence{Kind: "outlook", ID: "m"}
	for name, f := range map[string]rt{"refused": refused, "cut": cut} {
		s := openOn(t, f)
		if _, err := s.Raw(bg, o, make([]byte, 64)); !errors.Is(err, providers.ErrTooLarge) {
			t.Fatalf("%s raw: %v", name, err)
		}
		if _, err := s.Live(bg, providers.LiveRequest{Scope: inboxScope}); !errors.Is(err, providers.ErrPageTooLarge) {
			t.Fatalf("%s page: %v", name, err)
		}
		if ev, err := s.Evidence(bg, inboxScope, []providers.Occurrence{o}); err != nil || ev[0].Fact != providers.FactNone {
			t.Fatalf("%s evidence: %+v %v", name, ev, err)
		}
		if l, err := s.Folders(bg); err != nil || l.Complete {
			// The root listing is cut or refused: incomplete, and the
			// lookups that follow are refused the same way.
			if !errors.Is(err, providers.ErrPageTooLarge) {
				t.Fatalf("%s folders: %+v %v", name, l, err)
			}
		}
	}
}
