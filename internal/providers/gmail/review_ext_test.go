package gmail_test

import (
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/gmail"
	"github.com/permaily-org/permaily/internal/providers/gmail/gmailtest"
	"github.com/permaily-org/permaily/internal/providers/providerstest"
)

// Review of #304, finding 1, through the adapter: a message restored from
// trash (TRASH removed, Google's entries carrying no labels) is unknown, so
// the engine reads it; it is never skipped as excluded.
func TestAMessageRestoredFromTrashIsUnknown(t *testing.T) {
	w := newWorld(t)
	o := w.s.AddLabelled(providerstest.Message(1), at, "TRASH")
	base := w.baseline(t)
	w.s.Relabel(o, []string{"INBOX"}, []string{"TRASH"})
	units, _ := w.live(t, base, providers.GmailHistoryMax)
	cs := changesOf(units)
	if len(cs) != 2 {
		t.Fatalf("changes: %+v", cs)
	}
	for _, c := range cs {
		if c.Class == providers.ClassExcluded {
			t.Fatalf("a restored message read as excluded: %+v", cs)
		}
	}
	w.s.Relabel(o, nil, []string{"INBOX"})
	base2 := w.baseline(t)
	w.s.Relabel(o, []string{"SPAM"}, []string{"SPAM"})
	units, _ = w.live(t, base2, providers.GmailHistoryMax)
	for _, c := range changesOf(units) {
		if c.Class == providers.ClassExcluded {
			t.Fatalf("SPAM added and removed in one record read as excluded: %+v", c)
		}
	}
}

// Review of #304, finding 6, through the adapter: a nextPageToken of up to
// MaxTokenBytes pages on, on history and on the list; one past it is
// refused.
func TestLongPageTokensPageOn(t *testing.T) {
	for _, n := range []int{256, 257, 1024, 1025} {
		w := newWorld(t, func(o *gmailtest.Options) { o.TokenBytes = n })
		base := w.baseline(t)
		for i := range 3 {
			w.s.Add(t, providerstest.Message(i), at)
		}
		page, err := w.src.Live(ctx, providers.LiveRequest{Scope: scope, From: base, Limit: 1})
		if n > providers.MaxTokenBytes {
			if err == nil {
				t.Errorf("history: a token of %d bytes taken", n)
			}
		} else if err != nil || page.Done || len(page.Next.PageToken) != n {
			t.Errorf("history: a token of %d bytes: %+v %v", n, page.Next, err)
		} else if _, err := w.src.Live(ctx, providers.LiveRequest{Scope: scope, From: page.Next, Limit: 1}); err != nil {
			t.Errorf("history: following a token of %d bytes: %v", n, err)
		}
		page, err = w.src.Enumerate(ctx, providers.EnumerateRequest{Scope: scope, Limit: 1})
		if n > providers.MaxTokenBytes {
			if err == nil {
				t.Errorf("list: a token of %d bytes taken", n)
			}
		} else if err != nil || page.Done || len(page.Next.PageToken) != n {
			t.Errorf("list: a token of %d bytes: %+v %v", n, page.Next, err)
		} else if _, err := w.src.Enumerate(ctx, providers.EnumerateRequest{Scope: scope, From: page.Next, Limit: 1}); err != nil {
			t.Errorf("list: following a token of %d bytes: %v", n, err)
		}
	}
}

// bigFailure is an answer that is not a success, announcing a body past
// every bound, with a Retry-After.
func bigFailure(status int) *gmailtest.Answer {
	a := gmailtest.ErrorAnswer(status, "global", "backendError")
	a.Header.Set("Retry-After", "120")
	a.Header.Set("Content-Length", strconv.Itoa(40000000))
	return &a
}

// Review of #304, finding 2, through the real egress: a 503 announcing
// 40,000,000 bytes with Retry-After 120 is unavailable after 120 seconds on
// every operation, never a message, a page or a profile too large, nor
// metadata that says nothing; a 429 the same, throttled; a 404 to a raw
// read the message's absence.
func TestAFailureWithABigBodyKeepsItsStatus(t *testing.T) {
	s := gmailtest.New(t)
	o := s.Add(t, providerstest.Message(1), at)
	a, _ := throughTheEgress(t, s, &refusals{})
	src, err := a.Open(ctx, credential(gmailtest.AccessToken), &providerstest.Budget{})
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	var status atomic.Int64
	s.Configure(func(opts *gmailtest.Options) {
		opts.Hook = func(*http.Request) *gmailtest.Answer { return bigFailure(int(status.Load())) }
	})
	calls := map[string]func() error{
		"baseline": func() error { _, err := src.Baseline(ctx, scope); return err },
		"live": func() error {
			_, err := src.Live(ctx, providers.LiveRequest{Scope: scope, From: providers.Position{HistoryID: 1}, Limit: 1})
			return err
		},
		"enumerate": func() error {
			_, err := src.Enumerate(ctx, providers.EnumerateRequest{Scope: scope, Limit: 1})
			return err
		},
		"evidence": func() error { _, err := src.Evidence(ctx, scope, []providers.Occurrence{o}); return err },
		"raw":      func() error { _, err := src.Raw(ctx, o, buffer()); return err },
	}
	for _, c := range []struct {
		status int
		want   error
	}{
		{http.StatusServiceUnavailable, providers.ErrUnavailable},
		{http.StatusTooManyRequests, providers.ErrThrottled},
	} {
		status.Store(int64(c.status))
		for name, call := range calls {
			err := call()
			var f *providers.Failure
			if !errors.Is(err, c.want) || !errors.As(err, &f) || f.RetryAfter != 120*time.Second {
				t.Errorf("%d to %s: %v", c.status, name, err)
			}
		}
	}
	status.Store(http.StatusNotFound)
	if _, err := src.Raw(ctx, o, buffer()); !errors.Is(err, providers.ErrNotFound) {
		t.Errorf("a 404 with a big body to a raw read: %v", err)
	}
	if ev, err := src.Evidence(ctx, scope, []providers.Occurrence{o}); err != nil || ev[0].Fact != providers.FactNotFound {
		t.Errorf("a 404 with a big body to a check: %+v %v", ev, err)
	}
}

// Review of #304, finding 5: Close during a call of several requests
// sends none after it, and the call answers ErrClosed, never the facts it
// read before.
func TestCloseDuringACallSendsNoMore(t *testing.T) {
	s := gmailtest.New(t)
	a, err := gmail.New(s.Transport().Bearer)
	if err != nil {
		t.Fatal(err)
	}
	os := []providers.Occurrence{s.Add(t, providerstest.Message(1), at), s.Add(t, providerstest.Message(2), at), s.Add(t, providerstest.Message(3), at)}
	for _, at := range []int{1, 2, 3} {
		b := &providerstest.Budget{}
		src, err := a.Open(ctx, credential(gmailtest.AccessToken), b)
		if err != nil {
			t.Fatal(err)
		}
		before := s.Requests()
		// Closed as the at-th request is answered: the next is never sent.
		var n atomic.Int64
		s.Configure(func(o *gmailtest.Options) {
			o.Hook = func(*http.Request) *gmailtest.Answer {
				if n.Add(1) == int64(at) {
					_ = src.Close()
				}
				return nil
			}
		})
		ev, err := src.Evidence(ctx, scope, os)
		if !errors.Is(err, providers.ErrClosed) || ev != nil {
			t.Errorf("closed at request %d: %+v %v", at, ev, err)
		}
		if sent := s.Requests() - before; sent != at {
			t.Errorf("closed at request %d: %d sent", at, sent)
		}
		// Closed at a charge, before its request: nothing is sent.
		s.Configure(func(o *gmailtest.Options) { o.Hook = nil })
		src2, err := a.Open(ctx, credential(gmailtest.AccessToken), b)
		if err != nil {
			t.Fatal(err)
		}
		charges := b.Count()
		b.OnCharge(func(n int) {
			if n == charges+at {
				_ = src2.Close()
			}
		})
		before = s.Requests()
		if ev, err := src2.Evidence(ctx, scope, os); !errors.Is(err, providers.ErrClosed) || ev != nil {
			t.Errorf("closed at charge %d: %+v %v", at, ev, err)
		}
		if sent := s.Requests() - before; sent != at-1 {
			t.Errorf("closed at charge %d: %d sent", at, sent)
		}
		b.OnCharge(nil)
	}
}

// Closed during its charge, to a transport that would send whatever the
// request's context says: nothing is sent, deterministically.
func TestCloseAtAChargeSendsNothing(t *testing.T) {
	sent := 0
	a, err := gmail.New(func(string) http.RoundTripper {
		return roundTripper(func(*http.Request) (*http.Response, error) {
			sent++
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"historyId":"5"}`))}, nil
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	b := &providerstest.Budget{}
	src, err := a.Open(ctx, credential(gmailtest.AccessToken), b)
	if err != nil {
		t.Fatal(err)
	}
	b.OnCharge(func(int) { _ = src.Close() })
	if _, err := src.Baseline(ctx, scope); !errors.Is(err, providers.ErrClosed) || sent != 0 {
		t.Fatalf("closed at the charge: %v after %d requests", err, sent)
	}
	// Closed by the transport, which still answers whole: the answer is not
	// returned.
	b2 := &providerstest.Budget{}
	var src2 providers.Source
	a2, _ := gmail.New(func(string) http.RoundTripper {
		return roundTripper(func(*http.Request) (*http.Response, error) {
			_ = src2.Close()
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"historyId":"5"}`))}, nil
		})
	})
	src2, _ = a2.Open(ctx, credential(gmailtest.AccessToken), b2)
	if p, err := src2.Baseline(ctx, scope); !errors.Is(err, providers.ErrClosed) || p.HistoryID != 0 {
		t.Fatalf("closed by the transport: %+v %v", p, err)
	}
}
