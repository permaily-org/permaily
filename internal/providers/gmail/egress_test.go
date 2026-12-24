package gmail_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/egress"
	"github.com/permaily-org/permaily/internal/providers/gmail"
	"github.com/permaily-org/permaily/internal/providers/gmail/gmailtest"
	"github.com/permaily-org/permaily/internal/providers/providerstest"
)

// connectProxy is a played host's CONNECT proxy on loopback: it records each
// CONNECT's authority and tunnels it to the played Gmail server, whatever
// it names (the egress, not the proxy, decides what may leave).
type connectProxy struct {
	ln   net.Listener
	to   string
	mu   sync.Mutex
	seen []string
}

func newConnectProxy(t testing.TB, to string) *connectProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &connectProxy{ln: ln, to: to}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go p.handle(c)
		}
	}()
	return p
}

func (p *connectProxy) handle(c net.Conn) {
	defer c.Close()
	var head []byte
	b := make([]byte, 1)
	for !bytes.HasSuffix(head, []byte("\r\n\r\n")) {
		if _, err := c.Read(b); err != nil || len(head) > 4096 {
			return
		}
		head = append(head, b[0])
	}
	line, _, _ := strings.Cut(string(head), "\r\n")
	p.mu.Lock()
	p.seen = append(p.seen, line)
	p.mu.Unlock()
	up, err := net.Dial("tcp", p.to)
	if err != nil {
		return
	}
	defer up.Close()
	if _, err := io.WriteString(c, "HTTP/1.1 200 Connection established\r\n\r\n"); err != nil {
		return
	}
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(up, c); done <- struct{}{} }()
	go func() { _, _ = io.Copy(c, up); done <- struct{}{} }()
	<-done
}

func (p *connectProxy) dial(ctx context.Context) (net.Conn, error) {
	return (&net.Dialer{}).DialContext(ctx, "tcp", p.ln.Addr().String())
}

func (p *connectProxy) connects() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.seen...)
}

// refusals counts the egress's refusals as it logs them.
type refusals struct {
	mu sync.Mutex
	n  int
}

func (r *refusals) Enabled(context.Context, slog.Level) bool { return true }
func (r *refusals) Handle(context.Context, slog.Record) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.n++
	return nil
}
func (r *refusals) WithAttrs([]slog.Attr) slog.Handler { return r }
func (r *refusals) WithGroup(string) slog.Handler      { return r }

func (r *refusals) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.n
}

// throughTheEgress is the adapter over the real egress.Transport (Google's
// rows, as the image compiles them), its proxy a played host's that
// tunnels to s.
func throughTheEgress(t testing.TB, s *gmailtest.Server, log *refusals) (*gmail.Adapter, *connectProxy) {
	policy, err := egress.New(nil, false)
	if err != nil {
		t.Fatal(err)
	}
	p := newConnectProxy(t, s.Addr())
	tr := policy.Transport(egress.Config{Dial: p.dial, Roots: s.Roots(), Log: slog.New(log)})
	t.Cleanup(tr.CloseIdleConnections)
	a, err := gmail.New(func(token string) http.RoundTripper { return composed{tr.Bearer(token)} })
	if err != nil {
		t.Fatal(err)
	}
	return a, p
}

// composed is what pull request 9 composes the egress's Bearer with: the
// egress links the standard library alone, so its refusal and its answer
// past a bound are given to the adapter as the providers' failures.
type composed struct{ rt http.RoundTripper }

func (c composed) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := c.rt.RoundTrip(req)
	if err != nil {
		return nil, translate(err)
	}
	resp.Body = translatedBody{resp.Body}
	return resp, nil
}

type translatedBody struct{ io.ReadCloser }

func (b translatedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		err = translate(err)
	}
	return n, err
}

func translate(err error) error {
	switch {
	case errors.Is(err, egress.ErrRefused):
		return providers.ErrEgressRefused
	case errors.Is(err, egress.ErrTooLarge):
		return &providers.Failure{Outcome: providers.OutcomeBounds}
	}
	return err
}

// Through the real egress, an answer past the egress's own bound is the
// operation's: a profile past 64 KiB ErrBounds, a history page past 4 MiB
// ErrPageTooLarge.
func TestTheEgresssBoundsAreTheOperations(t *testing.T) {
	s := gmailtest.New(t)
	a, _ := throughTheEgress(t, s, &refusals{})
	src, err := a.Open(ctx, credential(gmailtest.AccessToken), &providerstest.Budget{})
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	s.Configure(func(o *gmailtest.Options) {
		o.Hook = func(r *http.Request) *gmailtest.Answer {
			pad := strings.Repeat(" ", 5<<20)
			return &gmailtest.Answer{Status: http.StatusOK, Body: []byte(`{"history":[],` + pad + `"historyId":"9"}`)}
		}
	})
	if _, err := src.Baseline(ctx, scope); !errors.Is(err, providers.ErrBounds) {
		t.Fatalf("a profile past the egress's bound: %v", err)
	}
	if _, err := src.Live(ctx, providers.LiveRequest{Scope: scope, From: providers.Position{HistoryID: 1}, Limit: 1}); !errors.Is(err, providers.ErrPageTooLarge) {
		t.Fatalf("a page past the egress's bound: %v", err)
	}
}

// Every request the adapter makes is one the egress's policy accepts: the
// contract, paging, a backfill's query, a check's metadata and a raw read
// run through the real transport, which refuses nothing, and the proxy is
// asked for gmail.googleapis.com:443 alone.
func TestEveryRequestPassesTheRealEgress(t *testing.T) {
	var proxies []*connectProxy
	log := &refusals{}
	providerstest.Contract(t, providerstest.Harness{Kind: contracts.MailboxGmail, New: func(tb testing.TB) (providers.Adapter, providers.Credential, providerstest.Mailbox) {
		s := gmailtest.New(tb)
		a, p := throughTheEgress(tb, s, log)
		proxies = append(proxies, p)
		return a, credential(gmailtest.AccessToken), s
	}})

	s := gmailtest.New(t)
	a, p := throughTheEgress(t, s, log)
	proxies = append(proxies, p)
	src, err := a.Open(ctx, credential(gmailtest.AccessToken), &providerstest.Budget{})
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	base, err := src.Baseline(ctx, scope)
	if err != nil {
		t.Fatal(err)
	}
	var os []providers.Occurrence
	for i := range 3 {
		os = append(os, s.Add(t, providerstest.Message(i), at))
	}
	s.Exclude(t, os[1])
	from := base
	for {
		page, err := src.Live(ctx, providers.LiveRequest{Scope: scope, From: from, Limit: 1})
		if err != nil {
			t.Fatalf("live through the egress: %v", err)
		}
		if page.Done {
			break
		}
		from = page.Next
	}
	enum := providers.Position{}
	for {
		page, err := src.Enumerate(ctx, providers.EnumerateRequest{Scope: scope, From: enum, After: at.Add(-time.Hour), Limit: 1})
		if err != nil {
			t.Fatalf("enumerate through the egress: %v", err)
		}
		if page.Done {
			break
		}
		enum = page.Next
	}
	if ev, err := src.Evidence(ctx, scope, os); err != nil || ev[1].Class != providers.ClassExcluded {
		t.Fatalf("evidence through the egress: %+v %v", ev, err)
	}
	big := s.Add(t, bytes.Repeat([]byte("c"), providers.MaxMessageBytes), at)
	if got, err := src.Raw(ctx, big, buffer()); err != nil || len(got.Body) != providers.MaxMessageBytes {
		t.Fatalf("25 MiB through the egress: %d %v", len(got.Body), err)
	}
	if n := log.count(); n != 0 {
		t.Fatalf("the egress refused %d requests", n)
	}
	for _, p := range proxies {
		for _, c := range p.connects() {
			if c != "CONNECT gmail.googleapis.com:443 HTTP/1.1" {
				t.Fatalf("the proxy was asked %q", c)
			}
		}
	}
}
