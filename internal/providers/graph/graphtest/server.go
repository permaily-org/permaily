package graphtest

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
)

// Host is the real name the played server answers for.
const Host = "graph.microsoft.com"

// AccessToken is the token the played server accepts until SetAccessToken.
const AccessToken = "graphtest-access-token" //nolint:gosec // G101: the played server's token, for tests

// The operations a request is counted and recorded by.
const (
	OpFolders      = "folders"      // GET /me/mailFolders
	OpChildFolders = "childFolders" // GET /me/mailFolders/{id}/childFolders
	OpFolder       = "folder"       // GET /me/mailFolders/{id or well-known name}
	OpDelta        = "delta"        // GET /me/mailFolders/{id}/messages/delta, either form
	OpMessage      = "message"      // GET /me/messages/{id}
	OpValue        = "value"        // GET /me/messages/{id}/$value
	OpOther        = "other"        // anything else (answered 400)
)

// Request is one request the played server received, as a test reads it
// back.
type Request struct {
	Op string
	// Folder is the folder the path names (an id or a well-known name);
	// Message the message id it names.
	Folder, Message string
	// Path is the decoded path, RawQuery the query as sent.
	Path, RawQuery string
	// Prefer are the Prefer header's values; ImmutableID says one of them
	// asks for immutable ids.
	Prefer      []string
	ImmutableID bool
	// Authorized says the request carried the access token.
	Authorized bool
}

// Answer is a scripted answer a test queues in place of the played
// mailbox's (Respond).
type Answer struct {
	Status int
	// Code is the error body's code, when Body is not set.
	Code string
	// RetryAfter is the Retry-After header, as sent.
	RetryAfter string
	// Body, when set, is the whole body, sent as given.
	Body []byte
	// Header holds extra headers (a WWW-Authenticate challenge).
	Header http.Header
}

type queued struct {
	op    string
	times int
	a     Answer
}

// Form is the form of the delta links the server issues (delta-link-forms).
type Form int

const (
	// FormQuoted: https://graph.microsoft.com/v1.0/me/mailfolders('{id}')/messages/delta?…,
	// the first example's form.
	FormQuoted Form = iota
	// FormPlain: https://graph.microsoft.com/v1.0/me/mailFolders/{id}/messages/delta?…,
	// the change-type example's form.
	FormPlain
)

// Server is the played Graph mail API with one mailbox. Its methods change
// the mailbox as its owner would in Outlook; the adapter reads it through
// Transport. Safe for concurrent use.
type Server struct {
	tb   testing.TB
	ts   *httptest.Server
	pool *x509.CertPool

	mu         sync.Mutex
	box        *mailbox
	token      string
	requests   int
	log        []Request
	queue      []queued
	seq        int
	onRequest  func(Request)
	form       Form
	rewrite    func(string) string
	folderPage int
	chunked    bool
	transports []*http.Transport
}

// New starts a played server with an English mailbox; NewLocalised one whose
// well-known folders carry a locale's display names.
func New(tb testing.TB) *Server { return NewLocalised(tb, "en") }

// NewLocalised starts a played server whose mailbox's well-known folders
// carry the display names of locale ("en" or "es").
func NewLocalised(tb testing.TB, locale string) *Server {
	tb.Helper()
	cert, pool, err := testCertificate(Host)
	if err != nil {
		tb.Fatalf("graphtest: certificate: %v", err)
	}
	s := &Server{tb: tb, pool: pool, box: newMailbox(locale), token: AccessToken}
	s.ts = httptest.NewUnstartedServer(http.HandlerFunc(s.serve))
	s.ts.EnableHTTP2 = true
	s.ts.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
	s.ts.Config.ReadHeaderTimeout = 5 * time.Second
	s.ts.StartTLS()
	tb.Cleanup(s.close)
	return s
}

func (s *Server) close() {
	s.mu.Lock()
	ts := s.transports
	s.mu.Unlock()
	for _, t := range ts {
		t.CloseIdleConnections()
	}
	s.ts.Close()
}

// Transport is an HTTP transport that sends requests for graph.microsoft.com
// to the played server and trusts only its test CA: what the adapter is
// given in place of the egress.
func (s *Server) Transport() http.RoundTripper {
	addr := s.ts.Listener.Addr().String()
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	t := &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, network, addr)
		},
		TLSClientConfig:    &tls.Config{RootCAs: s.pool, MinVersion: tls.VersionTLS12},
		ForceAttemptHTTP2:  true,
		DisableCompression: true,
	}
	s.mu.Lock()
	s.transports = append(s.transports, t)
	s.mu.Unlock()
	return t
}

// Bearer is what the adapter is given in place of the egress's Bearer: a
// round tripper that sends to the played server with token attached as
// Authorization, as the egress attaches it once a request passed its policy.
func (s *Server) Bearer(token string) http.RoundTripper {
	return bearer{rt: s.Transport(), token: token}
}

type bearer struct {
	rt    http.RoundTripper
	token string
}

func (b bearer) RoundTrip(req *http.Request) (*http.Response, error) {
	out := req.Clone(req.Context())
	out.Header.Set("Authorization", "Bearer "+b.token)
	return b.rt.RoundTrip(out)
}

// Addr is the played server's address, which a test's CONNECT proxy tunnels
// graph.microsoft.com:443 to; Roots its test CA, which verifies its name.
func (s *Server) Addr() string { return s.ts.Listener.Addr().String() }

// Roots is the test CA that verifies the played server's name.
func (s *Server) Roots() *x509.CertPool { return s.pool }

// Credential is the credential that opens the mailbox.
func (s *Server) Credential() providers.Credential {
	s.mu.Lock()
	defer s.mu.Unlock()
	return providers.Credential{Kind: contracts.MailboxOutlook, AccessToken: providers.NewSecret(s.token)}
}

// SetAccessToken changes the token the server accepts.
func (s *Server) SetAccessToken(tok string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.token = tok
}

// OnRequest sets f, called for every request received after it is recorded
// and before it is answered, outside the server's lock: a test acts there,
// at that instant (a barrier). Nil removes it.
func (s *Server) OnRequest(f func(Request)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onRequest = f
}

// Respond queues a for the next times requests of op ("" for any), in place
// of the mailbox's answer.
func (s *Server) Respond(op string, times int, a Answer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queue = append(s.queue, queued{op: op, times: times, a: a})
}

// SetLinkForm sets the form of the delta links issued from now on.
func (s *Server) SetLinkForm(f Form) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.form = f
}

// RewriteLinks sets f, applied to every @odata.nextLink and @odata.deltaLink
// before it is sent: a hostile or broken continuation. Nil removes it.
func (s *Server) RewriteLinks(f func(string) string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rewrite = f
}

// SetFolderPage caps a folder listing's page at n folders whatever $top asks
// (0: $top, or 10 by default), so listings page.
func (s *Server) SetFolderPage(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.folderPage = n
}

// SetChunkedValue makes $value answers go without a Content-Length, in
// pieces.
func (s *Server) SetChunkedValue(on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.chunked = on
}

// Requests counts every request received.
func (s *Server) Requests() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requests
}

// Count counts the requests received of op.
func (s *Server) Count(op string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, r := range s.log {
		if r.Op == op {
			n++
		}
	}
	return n
}

// Log is every request received, in order.
func (s *Server) Log() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.log)
}

// testCertificate makes a throwaway CA and a leaf for names.
func testCertificate(names ...string) (tls.Certificate, *x509.CertPool, error) {
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	now := time.Now()
	ca := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "graphtest CA"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(24 * time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	leaf := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: names[0]},
		DNSNames:     names,
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leaf, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	pool := x509.NewCertPool()
	pool.AddCert(caCert)
	return tls.Certificate{Certificate: [][]byte{leafDER}, PrivateKey: leafKey}, pool, nil
}
