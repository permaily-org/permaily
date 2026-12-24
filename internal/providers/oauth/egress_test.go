package oauth_test

import (
	"bufio"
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
	"math/big"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/egress"
	"github.com/permaily-org/permaily/internal/providers/oauth"
	"github.com/permaily-org/permaily/internal/providers/oauth/oauthtest"
)

// connectProxy plays the host's CONNECT proxy and every provider behind
// it: each tunnel is answered by a TLS server with a certificate for the
// real name under a test CA, serving the played providers.
type connectProxy struct {
	conns  chan net.Conn
	done   chan struct{}
	once   sync.Once
	srv    *http.Server
	mu     sync.Mutex
	hosts  []string
	served sync.WaitGroup
}

func (l *connectProxy) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *connectProxy) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}
func (l *connectProxy) Addr() net.Addr { return &net.TCPAddr{} }

// dial is egress.Config.Dial: one end of a pipe whose other end reads the
// CONNECT, says 200, and hands the tunnel to the TLS server.
func (l *connectProxy) dial(context.Context) (net.Conn, error) {
	client, server := net.Pipe()
	l.served.Go(func() {
		br := bufio.NewReader(server)
		req, err := http.ReadRequest(br)
		if err != nil || req.Method != http.MethodConnect {
			_ = server.Close()
			return
		}
		l.mu.Lock()
		l.hosts = append(l.hosts, req.Host)
		l.mu.Unlock()
		_, _ = io.WriteString(server, "HTTP/1.1 200 Connection established\r\n\r\n")
		select {
		case l.conns <- server:
		case <-l.done:
			_ = server.Close()
		}
	})
	return client, nil
}

func newCA(t *testing.T) (*x509.CertPool, tls.Certificate) {
	t.Helper()
	caKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	ca := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "oauth test CA"}, NotBefore: time.Now().Add(-time.Hour),
		NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, _ := x509.ParseCertificate(der)
	pool := x509.NewCertPool()
	pool.AddCert(caCert)
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	leaf := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: oauthtest.GoogleTokenHost},
		DNSNames:  []string{oauthtest.GoogleTokenHost, oauthtest.GoogleKeysHost, oauthtest.MicrosoftHost},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err = x509.CreateCertificate(rand.Reader, leaf, caCert, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	return pool, tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// TestThroughTheProviderEgress runs a Google trip's exchange and a
// Microsoft refresh through the real egress transport and its policy
// (Outlook switched on in the policy, as in Outlook's release): every
// request this package sends fits a route of the policy, carries only the
// headers it allows, and goes to the policy's host by its verified name.
func TestThroughTheProviderEgress(t *testing.T) {
	pool, cert := newCA(t)
	p := oauthtest.New()
	proxy := &connectProxy{conns: make(chan net.Conn), done: make(chan struct{})}
	proxy.srv = &http.Server{
		Handler: p, TLSConfig: &tls.Config{Certificates: []tls.Certificate{cert}, NextProtos: []string{"h2", "http/1.1"}, MinVersion: tls.VersionTLS12},
		ErrorLog: log.New(io.Discard, "", 0), ReadHeaderTimeout: 5 * time.Second,
	}
	go func() { _ = proxy.srv.ServeTLS(proxy, "", "") }()
	t.Cleanup(func() { _ = proxy.srv.Close() })
	policy, err := egress.New(nil, true)
	if err != nil {
		t.Fatal(err)
	}
	transport := policy.Transport(egress.Config{Dial: proxy.dial, Roots: pool})
	defer transport.CloseIdleConnections()
	cfg := providers.Closed()
	cfg.Open, cfg.OutlookOpen, cfg.GoogleClientID, cfg.MicrosoftClientID = true, true, p.GoogleClient, p.MicrosoftClient
	c := oauth.New(oauth.Config{
		HTTP: transport, Providers: cfg, RedirectURL: p.Redirect,
		Apps: apps{oauth.AppGoogle: {p.GoogleClient, p.Secret}, oauth.AppMicrosoft: {p.MicrosoftClient, p.Secret}},
	})

	code, s := trip(t, c, p, contracts.MailboxGmail, ada, nil)
	g, err := c.Exchange(context.Background(), contracts.MailboxGmail, code, s, budget())
	if err != nil || g.Subject.Canonical() != "gmail:1001" {
		t.Fatalf("exchange through the egress: %v", err)
	}
	rt := p.RefreshToken(contracts.MailboxOutlook, adaMS, oauth.MicrosoftScopes)
	got, err := c.Refresh(context.Background(), providers.Refresh{
		Kind: contracts.MailboxOutlook, RefreshToken: providers.NewSecret(rt), Scopes: []string{"mail.read"}, Tenant: tid, Object: oid,
	}, budget())
	if err != nil || got.AccessToken.IsZero() {
		t.Fatalf("refresh through the egress: %v", err)
	}
	proxy.mu.Lock()
	hosts := strings.Join(proxy.hosts, " ")
	proxy.mu.Unlock()
	for _, h := range []string{"oauth2.googleapis.com:443", "www.googleapis.com:443", "login.microsoftonline.com:443"} {
		if !strings.Contains(hosts, h) {
			t.Fatalf("no tunnel to %s: %s", h, hosts)
		}
	}
	// With Outlook off in the policy, nothing reaches Microsoft: the egress
	// refuses before it connects (T197's egress half is pull request 2's).
	closed, err := egress.New(nil, false)
	if err != nil {
		t.Fatal(err)
	}
	off := oauth.New(oauth.Config{
		HTTP: closed.Transport(egress.Config{Dial: proxy.dial, Roots: pool}), Providers: cfg, RedirectURL: p.Redirect,
		Apps: apps{oauth.AppMicrosoft: {p.MicrosoftClient, p.Secret}},
	})
	if _, err := off.Refresh(context.Background(), providers.Refresh{
		Kind: contracts.MailboxOutlook, RefreshToken: providers.NewSecret(rt), Scopes: []string{"mail.read"}, Tenant: tid, Object: oid,
	}, budget()); !errors.Is(err, providers.ErrUnavailable) {
		t.Fatalf("Microsoft reached with Outlook off: %v", err)
	}
}
