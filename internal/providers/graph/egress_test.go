package graph

import (
	"bytes"
	"context"
	"errors"
	"fmt"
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
	"github.com/permaily-org/permaily/internal/providers/graph/graphtest"
	"github.com/permaily-org/permaily/internal/providers/providerstest"
)

// The adapter composed as the enclave composes it (pull request 9): the
// real egress transport with Outlook's rows, its Bearer giving each step's
// round tripper, through a played CONNECT proxy to graphtest. Every path,
// header, query and continuation the adapter makes must be one the policy
// accepts: a refusal is logged by the egress, and fails the test.

// lockedBuffer is the egress's refusal log.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// played is one composition: the egress, its refusals, and what the proxy
// was asked to CONNECT to.
type played struct {
	policy   *egress.Policy
	refusals lockedBuffer
	mu       sync.Mutex
	connects []string
}

func (p *played) authorities() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.connects...)
}

// throughEgress is the adapter over the real egress to srv; the test fails
// at its end if the egress refused anything or tunnelled anywhere but
// graph.microsoft.com:443.
func throughEgress(tb testing.TB, srv *graphtest.Server) (*Adapter, *played) {
	tb.Helper()
	pol, err := egress.New(nil, true)
	if err != nil {
		tb.Fatal(err)
	}
	p := &played{policy: pol}
	tr := pol.Transport(egress.Config{Dial: p.proxy(srv.Addr()), Roots: srv.Roots(), Log: slog.New(slog.NewTextHandler(&p.refusals, nil))})
	tb.Cleanup(func() {
		tr.CloseIdleConnections()
		if r := p.refusals.String(); r != "" {
			tb.Errorf("the egress refused: %s", r)
		}
		for _, a := range p.authorities() {
			if a != "graph.microsoft.com:443" {
				tb.Errorf("a CONNECT to %q", a)
			}
		}
	})
	return New(func(token string) http.RoundTripper { return composed{tr.Bearer(token)} }), p
}

// proxy is the host's CONNECT proxy, played: it reads the CONNECT, records
// its authority, answers 200 and tunnels to the played server.
func (p *played) proxy(addr string) egress.Dial {
	return func(ctx context.Context) (net.Conn, error) {
		client, server := net.Pipe()
		go func() {
			defer server.Close()
			var head []byte
			b := make([]byte, 1)
			for !bytes.HasSuffix(head, []byte("\r\n\r\n")) {
				if _, err := server.Read(b); err != nil {
					return
				}
				head = append(head, b[0])
			}
			line, _, _ := strings.Cut(string(head), "\r\n")
			authority := strings.TrimSuffix(strings.TrimPrefix(line, "CONNECT "), " HTTP/1.1")
			p.mu.Lock()
			p.connects = append(p.connects, authority)
			p.mu.Unlock()
			up, err := (&net.Dialer{Timeout: 5 * time.Second}).Dial("tcp", addr)
			if err != nil {
				return
			}
			defer up.Close()
			if _, err := io.WriteString(server, "HTTP/1.1 200 Connection established\r\n\r\n"); err != nil {
				return
			}
			done := make(chan struct{}, 2)
			go func() { _, _ = io.Copy(up, server); done <- struct{}{} }()
			go func() { _, _ = io.Copy(server, up); done <- struct{}{} }()
			<-done
		}()
		return client, nil
	}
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

// TestContractThroughTheEgress keeps the contract with every request
// through the real egress.
func TestContractThroughTheEgress(t *testing.T) {
	providerstest.Contract(t, providerstest.Harness{
		Kind: contracts.MailboxOutlook,
		New: func(tb testing.TB) (providers.Adapter, providers.Credential, providerstest.Mailbox) {
			srv := graphtest.New(tb)
			a, _ := throughEgress(tb, srv)
			return a, srv.Credential(), srv
		},
	})
}

// TestEveryRequestThroughTheEgress runs each kind of request the adapter
// makes through the real egress: paged root and childFolders listings, the
// nine lookups, a round's pages and its deltaLink in both of Graph's link
// forms (the lowercase quoted one included, rebuilt canonical), Enumerate,
// evidence found and not found, $value; the bearer token reaches Graph on
// every request, and each continuation the adapter returns is one the
// egress itself binds to the same URL.
func TestEveryRequestThroughTheEgress(t *testing.T) {
	for _, form := range []graphtest.Form{graphtest.FormQuoted, graphtest.FormPlain} {
		t.Run(fmt.Sprint(form), func(t *testing.T) {
			srv := graphtest.New(t)
			a, p := throughEgress(t, srv)
			r := &rig{t: t, srv: srv, a: a, b: &providerstest.Budget{}}
			r.s = r.open()
			srv.SetLinkForm(form)
			srv.SetFolderPage(2)
			sub := srv.CreateFolder("inbox", "Projects")
			srv.CreateFolder(sub, "2026")
			srv.CreateFolder("archive", "Old")
			for i := range 150 {
				r.deliver("inbox", i)
			}
			l := r.folders(r.s)
			if !l.Complete || l.ClassOf(sub) != providers.ClassIncluded {
				t.Fatalf("folders: %+v", l)
			}
			inbox := r.scope("inbox")
			cs, head := r.drain(r.s, inbox, providers.Position{})
			if len(cs) != 150 {
				t.Fatalf("the round: %d", len(cs))
			}
			bind := func(link string) {
				u, err := p.policy.Continuation(link, egress.Cursor{Listing: egress.MessagesDelta, Folder: inbox.Folder, Select: deltaSelect})
				if err != nil || u.String() != link {
					t.Fatalf("the egress binds %q as %v: %v", link, u, err)
				}
			}
			bind(head.Link)
			first, err := r.s.Enumerate(bg, providers.EnumerateRequest{Scope: inbox})
			if err != nil || first.Done {
				t.Fatalf("enumerate: %v", err)
			}
			bind(first.Next.Link)
			if _, err := r.s.Enumerate(bg, providers.EnumerateRequest{Scope: inbox, From: first.Next}); err != nil {
				t.Fatal(err)
			}
			o := r.deliver("inbox", 999)
			gone := r.deliver("inbox", 1000)
			r.srv.Purge(gone.ID)
			live, _ := r.drain(r.s, inbox, head)
			if len(find(live, o)) != 1 {
				t.Fatalf("live: %+v", live)
			}
			ev := r.evidence(r.s, o, gone)
			if ev[0].Parent != inbox.Folder || ev[1].Fact != providers.FactNotFound {
				t.Fatalf("evidence: %+v", ev)
			}
			got, err := r.s.Raw(bg, o, make([]byte, 1<<16))
			if err != nil || !bytes.Equal(got.Body, providerstest.Message(999)) {
				t.Fatalf("raw: %v", err)
			}
			if _, err := r.s.Raw(bg, gone, make([]byte, 1<<16)); !errors.Is(err, providers.ErrNotFound) {
				t.Fatalf("raw of a message gone: %v", err)
			}
			for _, q := range srv.Log() {
				if !q.Authorized || q.Op == graphtest.OpOther {
					t.Fatalf("a request: %+v", q)
				}
			}
			if srv.Count(graphtest.OpChildFolders) < 3 || srv.Count(graphtest.OpFolders) < 3 || srv.Count(graphtest.OpFolder) != len(providers.GraphExcludedWellKnown) {
				t.Fatalf("listings: %d root, %d childFolders, %d lookups", srv.Count(graphtest.OpFolders), srv.Count(graphtest.OpChildFolders), srv.Count(graphtest.OpFolder))
			}
		})
	}
}

// Through the egress, an answer past its route's bound is each operation's
// own bound, and a continuation bent off its origin is refused by the
// adapter before the egress sees it.
func TestBoundsThroughTheEgress(t *testing.T) {
	srv := graphtest.New(t)
	a, _ := throughEgress(t, srv)
	r := &rig{t: t, srv: srv, a: a, b: &providerstest.Budget{}}
	r.s = r.open()
	big := r.occ(srv.Deliver("inbox", at, make([]byte, providers.MaxMessageBytes+1)))
	if _, err := r.s.Raw(bg, big, make([]byte, providers.MaxMessageBytes+1)); !errors.Is(err, providers.ErrTooLarge) {
		t.Fatalf("a message past its bound: %v", err)
	}
	srv.Respond(graphtest.OpDelta, 1, graphtest.Answer{Status: http.StatusOK, Body: []byte(`{"value":[],"pad":"` + strings.Repeat("x", providers.MaxPageBytes) + `"}`)})
	if _, err := r.s.Live(bg, providers.LiveRequest{Scope: r.scope("inbox")}); !errors.Is(err, providers.ErrPageTooLarge) {
		t.Fatalf("a page past its bound: %v", err)
	}
	o := r.deliver("inbox", 1)
	srv.Respond(graphtest.OpMessage, 1, graphtest.Answer{Status: http.StatusOK, Body: []byte(`{"id":"` + o.ID + `","pad":"` + strings.Repeat("x", egress.SmallBody) + `"}`)})
	if ev := r.evidence(r.s, o); ev[0].Fact != providers.FactNone {
		t.Fatalf("evidence past its bound: %+v", ev[0])
	}
	srv.RewriteLinks(func(v string) string { return strings.Replace(v, "graph.microsoft.com", "graph.example", 1) })
	before := srv.Requests()
	if _, err := r.s.Live(bg, providers.LiveRequest{Scope: r.scope("inbox")}); !errors.Is(err, providers.ErrContinuationRefused) || srv.Requests() != before+1 {
		t.Fatalf("a deltaLink off its origin: %v", err)
	}
}
