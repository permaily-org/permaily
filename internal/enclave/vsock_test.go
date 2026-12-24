package enclave

import (
	"bufio"
	"context"
	"crypto/x509"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/mdlayher/vsock"
)

// The tests in this file run the enclave's side of vsock for real, over the
// loopback context ID (1) where the kernel offers it, with the parent's
// context ID replaced by the loopback one: the enclave's listener, and every
// client that dials the parent (the egress proxies, the credentials and the
// log sink). Where the kernel has no vsock loopback they are skipped, and
// the tests below them, over TCP, still check which port each one dials.

// loopbackVsock returns a vsock listener of the enclave (Listen) that the
// loopback context ID reaches, or skips the test when the kernel has none.
func loopbackVsock(t *testing.T) net.Listener {
	t.Helper()
	ln, err := Listen(0)
	if err != nil {
		t.Skipf("no vsock here: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	// The probe dials with the library itself, so that a broken dialVsock
	// fails the tests instead of skipping them.
	probe, err := vsock.Dial(vsock.Local, vsockPort(t, ln), nil)
	if err != nil {
		t.Skipf("no vsock loopback here: %v", err)
	}
	_ = probe.Close()
	_ = accept(t, ln).Close()
	return ln
}

// accept is ln.Accept, failing the test after five seconds.
func accept(t *testing.T, ln net.Listener) net.Conn {
	t.Helper()
	type accepted struct {
		c   net.Conn
		err error
	}
	ch := make(chan accepted, 1)
	go func() {
		c, err := ln.Accept()
		ch <- accepted{c, err}
	}()
	select {
	case a := <-ch:
		if a.err != nil {
			t.Fatal(a.err)
		}
		return a.c
	case <-time.After(5 * time.Second):
		_ = ln.Close()
		t.Fatal("nothing connected in five seconds")
		return nil
	}
}

func vsockPort(t *testing.T, ln net.Listener) uint32 {
	t.Helper()
	a, ok := ln.Addr().(*vsock.Addr)
	if !ok {
		t.Fatalf("listener on %T %v, want vsock", ln.Addr(), ln.Addr())
	}
	return a.Port
}

// parentOnLoopback makes the parent instance the loopback context ID for
// the length of the test.
func parentOnLoopback(t *testing.T) {
	t.Helper()
	old := dialHost
	dialHost = dialVsock(vsock.Local)
	t.Cleanup(func() { dialHost = old })
}

func TestListenAcceptsOverVsock(t *testing.T) {
	// A port the loopback offers, listened on again by number.
	free := loopbackVsock(t)
	port := vsockPort(t, free)
	_ = free.Close()
	ln, err := Listen(port)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if got := vsockPort(t, ln); got != port {
		t.Fatalf("listening on port %d, want %d", got, port)
	}
	errc := make(chan error, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			errc <- err
			return
		}
		defer c.Close()
		line, err := bufio.NewReader(c).ReadString('\n')
		if err == nil {
			_, err = io.WriteString(c, "pong "+line)
		}
		errc <- err
	}()
	c, err := dialVsock(vsock.Local)(context.Background(), vsockPort(t, ln))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, ok := c.RemoteAddr().(*vsock.Addr); !ok {
		t.Fatalf("connection over %T", c.RemoteAddr())
	}
	_, _ = io.WriteString(c, "ping\n")
	got, err := bufio.NewReader(c).ReadString('\n')
	if err != nil || got != "pong ping\n" {
		t.Fatalf("read %q, %v", got, err)
	}
	if err := <-errc; err != nil {
		t.Fatal(err)
	}
}

// serveOnVsock serves h on a vsock listener of the loopback and returns its port.
func serveOnVsock(t *testing.T, h http.Handler) uint32 {
	t.Helper()
	ln := loopbackVsock(t)
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return vsockPort(t, ln)
}

// connectTunnel is a CONNECT proxy that tunnels every target to addr and
// records the targets it was asked for.
type connectTunnel struct {
	addr    string
	mu      sync.Mutex
	targets []string
}

func (p *connectTunnel) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodConnect {
		http.Error(w, "CONNECT only", http.StatusMethodNotAllowed)
		return
	}
	p.mu.Lock()
	p.targets = append(p.targets, r.Host)
	p.mu.Unlock()
	up, err := net.Dial("tcp", p.addr)
	if err != nil {
		http.Error(w, "unreachable", http.StatusBadGateway)
		return
	}
	client, _, err := w.(http.Hijacker).Hijack()
	if err != nil {
		_ = up.Close()
		return
	}
	_, _ = io.WriteString(client, "HTTP/1.1 200 Connection established\r\n\r\n")
	go func() { _, _ = io.Copy(up, client); _ = up.Close() }()
	_, _ = io.Copy(client, up)
	_ = client.Close()
}

func (p *connectTunnel) asked() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.targets...)
}

// The egress client reaches an HTTPS host through the parent's CONNECT
// proxy over vsock, with TLS from end to end.
func TestEgressClientOverVsock(t *testing.T) {
	parentOnLoopback(t)
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "hello from "+r.Host)
	}))
	defer upstream.Close()
	proxy := &connectTunnel{addr: upstream.Listener.Addr().String()}
	port := serveOnVsock(t, proxy)

	c := EgressClient(port)
	pool := x509.NewCertPool()
	pool.AddCert(upstream.Certificate())
	c.Transport.(*http.Transport).TLSClientConfig.RootCAs = pool
	resp, err := c.Get("https://example.com/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || string(body) != "hello from example.com" || resp.TLS == nil {
		t.Fatalf("%d %q", resp.StatusCode, body)
	}
	if got := proxy.asked(); len(got) != 1 || got[0] != "example.com:443" {
		t.Fatalf("the proxy was asked for %v", got)
	}
}

// The webhooks' dial opens a tunnel through the parent's vendor egress over
// vsock, and hands back the stream past the proxy's answer.
func TestWebhookEgressDialerOverVsock(t *testing.T) {
	parentOnLoopback(t)
	echo, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer echo.Close()
	go func() {
		for {
			c, err := echo.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); _, _ = io.Copy(c, c) }()
		}
	}()
	proxy := &connectTunnel{addr: echo.Addr().String()}
	port := serveOnVsock(t, proxy)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := WebhookEgressDialer(port)(ctx, "hooks.example.com")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_, _ = io.WriteString(conn, "through the tunnel\n")
	got, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil || got != "through the tunnel\n" {
		t.Fatalf("read %q, %v", got, err)
	}
	if a := proxy.asked(); len(a) != 1 || a[0] != "hooks.example.com:443" {
		t.Fatalf("the proxy was asked for %v", a)
	}
}

func credentialsHandler(t *testing.T) http.Handler {
	t.Helper()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/credentials" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(HostCredentialsResponse{AccessKeyID: "AKIDVSOCK", SecretAccessKey: "secret", Token: "token"})
	})
}

// The credentials come from the parent's endpoint over vsock when no dial
// is given.
func TestHostCredentialsOverVsock(t *testing.T) {
	parentOnLoopback(t)
	port := serveOnVsock(t, credentialsHandler(t))
	c, err := HostCredentials{Port: port}.Retrieve(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if c.AccessKeyID != "AKIDVSOCK" || c.SessionToken != "token" || c.Source != "permaily-host" {
		t.Fatalf("%+v", c)
	}
}

// The log sink writes its lines to the parent's port over vsock.
func TestNewLogSinkOverVsock(t *testing.T) {
	parentOnLoopback(t)
	ln := loopbackVsock(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sink := NewLogSink(ctx, vsockPort(t, ln))
	_, _ = sink.Write([]byte(`{"msg":"over vsock"}` + "\n"))
	c := accept(t, ln)
	defer c.Close()
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	got, err := bufio.NewReader(c).ReadString('\n')
	if err != nil || got != `{"msg":"over vsock"}`+"\n" {
		t.Fatalf("read %q, %v", got, err)
	}
}

// dialsOverTCP replaces dialHost with a dial of a TCP listener that records
// the port asked for, for the length of the test.
func dialsOverTCP(t *testing.T, addr string) func() []uint32 {
	t.Helper()
	var mu sync.Mutex
	var ports []uint32
	old := dialHost
	dialHost = func(ctx context.Context, port uint32) (net.Conn, error) {
		mu.Lock()
		ports = append(ports, port)
		mu.Unlock()
		return (&net.Dialer{}).DialContext(ctx, "tcp", addr)
	}
	t.Cleanup(func() { dialHost = old })
	return func() []uint32 {
		mu.Lock()
		defer mu.Unlock()
		return append([]uint32(nil), ports...)
	}
}

// Without a dial of its own, HostCredentials dials the parent on its port.
func TestHostCredentialsDialsTheParentOnItsPort(t *testing.T) {
	srv := httptest.NewServer(credentialsHandler(t))
	defer srv.Close()
	ports := dialsOverTCP(t, srv.Listener.Addr().String())
	c, err := HostCredentials{Port: 8002}.Retrieve(context.Background())
	if err != nil || c.AccessKeyID != "AKIDVSOCK" {
		t.Fatalf("%+v %v", c, err)
	}
	if got := ports(); len(got) != 1 || got[0] != 8002 {
		t.Fatalf("dialed %v, want [8002]", got)
	}
}

// NewLogSink dials the parent on the port it is given.
func TestNewLogSinkDialsTheParentOnItsPort(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	ports := dialsOverTCP(t, ln.Addr().String())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sink := NewLogSink(ctx, 8003)
	_, _ = sink.Write([]byte("a line\n"))
	c := accept(t, ln)
	defer c.Close()
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if got, err := bufio.NewReader(c).ReadString('\n'); err != nil || got != "a line\n" {
		t.Fatalf("read %q, %v", got, err)
	}
	if got := ports(); len(got) == 0 || slices.ContainsFunc(got, func(p uint32) bool { return p != 8003 }) {
		t.Fatalf("dialed %v, want only 8003", got)
	}
}
