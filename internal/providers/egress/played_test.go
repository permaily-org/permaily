package egress

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"io"
	"log"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// closedList is the nine hosts of ADR 0042's "The closed list", written out:
// internal/providers/imap owns the list, and this package takes it as input.
var closedList = []string{
	"imap.mail.yahoo.com", "imap.aol.com", "imap.mail.me.com", "imap.fastmail.com",
	"imap.gmx.com", "imap.gmx.net", "imap.zoho.com", "imap.zoho.eu", "imappro.zoho.com",
}

// testCA issues certificates for any names, trusted by its pool alone.
type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pool *x509.CertPool
}

func newCA(t *testing.T) *testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "egress test CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return &testCA{cert: cert, key: key, pool: pool}
}

// leaf is a certificate for names signed by the CA.
func (ca *testCA) leaf(t *testing.T, names ...string) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: names[0]},
		DNSNames:     names,
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// seen is a request a played site received.
type seen struct {
	Host, URI string
	Proto     int
	Header    http.Header
}

// site is a played destination: a TLS server with a certificate and its
// ALPN protocols, serving HTTP or, when raw is set, handing each
// connection to raw once its handshake has ended.
type site struct {
	cert    tls.Certificate
	protos  []string
	handler http.HandlerFunc
	raw     func(net.Conn)

	mu         sync.Mutex
	handshakes int
	sni        []string
	after      atomic.Int64
	requests   []seen
	srv        *http.Server
	conns      chan net.Conn
}

func (s *site) serve(t *testing.T) {
	s.conns = make(chan net.Conn, 16)
	s.srv = &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			s.mu.Lock()
			s.requests = append(s.requests, seen{Host: r.Host, URI: r.RequestURI, Proto: r.ProtoMajor, Header: r.Header.Clone()})
			handler := s.handler
			s.mu.Unlock()
			if handler != nil {
				handler(w, r)
				return
			}
			_, _ = io.WriteString(w, "{}")
		}),
		ErrorLog:          slogDiscard(),
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() { _ = s.srv.Serve(&chanListener{conns: s.conns}) }()
	t.Cleanup(func() { _ = s.srv.Close() })
}

// accept takes a tunnelled connection: the handshake, then HTTP or raw.
func (s *site) accept(conn net.Conn) {
	s.mu.Lock()
	protos, raw := s.protos, s.raw
	s.mu.Unlock()
	counted := &countingConn{Conn: conn, after: &s.after}
	tc := tls.Server(counted, &tls.Config{
		Certificates: []tls.Certificate{s.cert},
		NextProtos:   protos,
		GetConfigForClient: func(h *tls.ClientHelloInfo) (*tls.Config, error) {
			s.mu.Lock()
			s.sni = append(s.sni, h.ServerName)
			s.mu.Unlock()
			return nil, nil
		},
	})
	_ = tc.SetDeadline(time.Now().Add(5 * time.Second))
	if err := tc.Handshake(); err != nil {
		_ = tc.Close()
		return
	}
	_ = tc.SetDeadline(time.Time{})
	s.mu.Lock()
	s.handshakes++
	s.mu.Unlock()
	counted.armed.Store(true)
	if raw != nil {
		raw(tc)
		return
	}
	s.conns <- tc
}

// lock runs f holding the site's lock: a test changes the site with it.
func (s *site) lock(f func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f()
}

func (s *site) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.handshakes
}

func (s *site) got() []seen {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]seen(nil), s.requests...)
}

// countingConn counts what it reads once armed: after the handshake.
type countingConn struct {
	net.Conn
	armed atomic.Bool
	after *atomic.Int64
}

func (c *countingConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if c.armed.Load() {
		c.after.Add(int64(n))
	}
	return n, err
}

type chanListener struct {
	conns chan net.Conn
	once  sync.Once
	done  chan struct{}
}

func (l *chanListener) Accept() (net.Conn, error) {
	l.once.Do(func() { l.done = make(chan struct{}) })
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *chanListener) Close() error {
	l.once.Do(func() { l.done = make(chan struct{}) })
	select {
	case <-l.done:
	default:
		close(l.done)
	}
	return nil
}

func (l *chanListener) Addr() net.Addr { return &net.TCPAddr{} }

// proxy is a permissive CONNECT proxy on loopback: it tunnels any
// authority to the site the test routes it to, and records what it was
// asked.
type proxy struct {
	ln       net.Listener
	mu       sync.Mutex
	accepted int
	connects []string
	early    bool
	// reply is the proxy's answer; nil is 200.
	reply func(authority string) string
	// route is the site of an authority; nil drops the connection.
	route func(authority string) *site
	// wait delays the answer, to see whether anything comes before it.
	wait time.Duration
	// raw, when set, takes the tunnel in place of a site: a peer that
	// speaks no TLS.
	raw func(net.Conn)
}

func newProxy(t *testing.T, route func(string) *site) *proxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &proxy{ln: ln, route: route}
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

// lock runs f holding the proxy's lock: a test changes the proxy with it.
func (p *proxy) lock(f func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	f()
}

func (p *proxy) handle(c net.Conn) {
	p.mu.Lock()
	p.accepted++
	wait, reply, raw, route := p.wait, p.reply, p.raw, p.route
	p.mu.Unlock()
	var head []byte
	b := make([]byte, 1)
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	for !bytes.HasSuffix(head, []byte("\r\n\r\n")) {
		if _, err := c.Read(b); err != nil {
			_ = c.Close()
			return
		}
		head = append(head, b[0])
	}
	line, _, _ := strings.Cut(string(head), "\r\n")
	authority := strings.TrimSuffix(strings.TrimPrefix(line, "CONNECT "), " HTTP/1.1")
	p.mu.Lock()
	p.connects = append(p.connects, authority)
	p.mu.Unlock()
	if wait > 0 {
		_ = c.SetReadDeadline(time.Now().Add(wait))
		if n, _ := c.Read(b); n > 0 {
			p.mu.Lock()
			p.early = true
			p.mu.Unlock()
		}
	}
	_ = c.SetReadDeadline(time.Time{})
	answer := "HTTP/1.1 200 Connection established\r\n\r\n"
	if reply != nil {
		answer = reply(authority)
	}
	if _, err := io.WriteString(c, answer); err != nil || !strings.HasPrefix(answer, "HTTP/1.1 200 ") || !strings.HasSuffix(answer, "\r\n\r\n") {
		_ = c.Close()
		return
	}
	if raw != nil {
		raw(c)
		return
	}
	s := route(authority)
	if s == nil {
		_ = c.Close()
		return
	}
	s.accept(c)
}

func (p *proxy) dial(ctx context.Context) (net.Conn, error) {
	return (&net.Dialer{}).DialContext(ctx, "tcp", p.ln.Addr().String())
}

func (p *proxy) seen() (accepted int, connects []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.accepted, append([]string(nil), p.connects...)
}

// world is a policy's destinations each played by a site with the right
// certificate and both protocols, behind one permissive proxy.
type world struct {
	mu    sync.Mutex
	ca    *testCA
	sites map[string]*site
	proxy *proxy
	logs  *bytes.Buffer
	logw  *lockedWriter
	cfg   Config
}

func newWorld(t *testing.T, p *Policy) *world {
	t.Helper()
	w := &world{ca: newCA(t), sites: map[string]*site{}, logs: &bytes.Buffer{}}
	for _, d := range p.Destinations() {
		s := &site{cert: w.ca.leaf(t, d.Host), protos: []string{"h2", "http/1.1"}}
		s.serve(t)
		w.sites[d.Host] = s
	}
	w.proxy = newProxy(t, func(authority string) *site {
		host, _, _ := net.SplitHostPort(authority)
		w.mu.Lock()
		defer w.mu.Unlock()
		return w.sites[host]
	})
	w.logw = &lockedWriter{w: w.logs}
	w.cfg = Config{Dial: w.proxy.dial, Roots: w.ca.pool, Log: slog.New(slog.NewTextHandler(w.logw, nil))}
	return w
}

func (w *world) logString() string {
	w.logw.mu.Lock()
	defer w.logw.mu.Unlock()
	return w.logs.String()
}

// site is the site of host.
func (w *world) site(host string) *site {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.sites[host]
}

// play makes s the site of host.
func (w *world) play(host string, s *site) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.sites[host] = s
}

type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

func slogDiscard() *log.Logger { return log.New(io.Discard, "", 0) }

func policy(t *testing.T, outlook bool) *Policy {
	t.Helper()
	p, err := New(closedList, outlook)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// get sends a GET through rt and reads its whole answer.
func get(t *testing.T, rt http.RoundTripper, rawURL string, header http.Header) ([]byte, *http.Response, error) {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, rawURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range header {
		req.Header[k] = v
	}
	return roundTrip(rt, req)
}

func roundTrip(rt http.RoundTripper, req *http.Request) ([]byte, *http.Response, error) {
	resp, err := rt.RoundTrip(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	return b, resp, err
}

// sample is a URL of each HTTPS route, its placeholders filled.
func sample(d Destination, r Route) string {
	path := strings.NewReplacer("{id}", "AAMkAGI2-_x=", "{tenant}", "9188040d-6c67-4c5b-b112-36a304b66dad").Replace(r.Path)
	return "https://" + d.Host + path
}

func isRefused(err error) bool { return errors.Is(err, ErrRefused) }
