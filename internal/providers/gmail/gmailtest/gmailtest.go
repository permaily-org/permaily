// Package gmailtest is the played Gmail API (ADR 0042, pull request 4): one
// mailbox served over HTTPS (HTTP/2) with a certificate for
// gmail.googleapis.com under a test CA, and a Transport that reaches it as
// the provider egress reaches Google, with the egress's rules: only its
// Gmail routes, a bodiless GET, no header of the caller's but Accept,
// Content-Type and Prefer, the token attached by Bearer after the checks,
// each route's body bound.
//
// Every answer it plays is marked with what it rests on: "as documented"
// with the page of developers.google.com/workspace/gmail/api it follows, or
// "not documented (spike item N)" with the assumption the adapter keeps
// behind a fail-safe (the table in package gmail's documentation). Options
// play the other answer of each assumption.
//
// Tests only (depguard no-fakes-in-production).
package gmailtest

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
)

// Host is the name the played server's certificate is for.
const Host = "gmail.googleapis.com"

// AccessToken is the token the played mailbox accepts.
const AccessToken = "ya29.gmailtest-access-token" //nolint:gosec // G101: the played provider's token, for tests

// Address is the played mailbox's address, which getProfile answers and
// nothing may keep.
const Address = "owner.gmailtest@gmail.example"

// Answer is a scripted answer: a status, headers and a body.
type Answer struct {
	Status int
	Header http.Header
	Body   []byte
}

// ErrorAnswer is Google's error body (guides/handle-errors, as documented:
// {"error": {"code", "message", "errors": [{"domain", "reason",
// "message"}]}}) with a status and a reason, and a message that holds a
// marker no error of the adapter may carry.
func ErrorAnswer(status int, domain, reason string) Answer {
	body, _ := json.Marshal(map[string]any{"error": map[string]any{
		"code":    status,
		"message": "gmailtest provider text " + Address,
		"errors":  []any{map[string]any{"domain": domain, "reason": reason, "message": "gmailtest provider text " + Address}},
	}})
	return Answer{Status: status, Header: http.Header{"Content-Type": {"application/json; charset=UTF-8"}}, Body: body}
}

type message struct {
	raw       []byte
	date      time.Time
	labels    []string
	historyID uint64
	deleted   bool
}

// change is one entry of a played history record.
type change struct {
	kind   string // "messagesAdded", "labelsAdded", "labelsRemoved", "messagesDeleted"
	id     string
	labels []string // labelsAdded and labelsRemoved: the labels added or removed
}

type record struct {
	id      uint64
	changes []change
}

// snapshot is a listing a page token was issued for.
type snapshot struct {
	kind  string // "history" or "list"
	start uint64
	items []json.RawMessage
	head  uint64
}

// Options choose the other answer of each assumption the played server
// makes, and script answers.
type Options struct {
	// HistoryLabels makes history entries' messages carry their labelIds
	// now. Not documented (spike item 2): "Any messages contained in the
	// response will typically only have id and threadId fields populated"
	// (users.history.list, as documented) is the default.
	HistoryLabels bool
	// EmptyLabels makes a message with no label answer "labelIds": [];
	// by default the member is left out, as proto3 JSON leaves out an empty
	// list. Not documented (spike items 2 and 3, C3).
	EmptyLabels bool
	// Unpadded makes raw base64url without padding; by default it is
	// padded. Not documented (spike item 3, C10).
	Unpadded bool
	// OmitInternalDate, OmitSizeEstimate and OmitHistoryID leave a message
	// answer's member out (T94; spike item 3, C1).
	OmitInternalDate, OmitSizeEstimate, OmitHistoryID bool
	// TokenBytes, when larger than a page token would be, pads every
	// nextPageToken to that many bytes: Google documents no length, and the
	// seam takes up to MaxTokenBytes (review of #304, finding 6).
	TokenBytes int
	// Hook, when set, is called for every request before it is answered,
	// outside the server's lock; an Answer it returns is the request's.
	Hook func(r *http.Request) *Answer
}

// Server is one played Gmail mailbox. Its methods change the mailbox as its
// owner would. Safe for concurrent use.
type Server struct {
	opts Options

	tb    testing.TB
	srv   *httptest.Server
	roots *x509.CertPool
	cert  tls.Certificate

	mu       sync.Mutex
	seq      uint64
	minStart uint64
	next     int
	msgs     map[string]*message
	history  []record
	snaps    map[string]*snapshot
	requests int
	byPath   map[string]int
	queries  []url.Values
}

// New starts a played mailbox, empty, closed when tb ends.
func New(tb testing.TB) *Server {
	tb.Helper()
	s := &Server{tb: tb, seq: 10_000, msgs: map[string]*message{}, snaps: map[string]*snapshot{}, byPath: map[string]int{}}
	s.roots, s.cert = authority(tb, Host)
	s.srv = httptest.NewUnstartedServer(http.HandlerFunc(s.serve))
	s.srv.EnableHTTP2 = true
	s.srv.TLS = &tls.Config{Certificates: []tls.Certificate{s.cert}, NextProtos: []string{"h2"}, MinVersion: tls.VersionTLS12}
	s.srv.StartTLS()
	tb.Cleanup(s.srv.Close)
	return s
}

// Roots are the test CA's: the pool a client verifies Host's certificate
// against.
func (s *Server) Roots() *x509.CertPool { return s.roots.Clone() }

// Addr is the loopback address the played server listens on, which a
// played CONNECT proxy tunnels Host:443 to.
func (s *Server) Addr() string { return s.srv.Listener.Addr().String() }

// Configure changes the server's options.
func (s *Server) Configure(f func(*Options)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f(&s.opts)
}

// authority makes a test CA and a certificate under it for name.
func authority(tb testing.TB, name string) (*x509.CertPool, tls.Certificate) {
	tb.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		tb.Fatal(err)
	}
	now := time.Now()
	ca := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "gmailtest CA"}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	if err != nil {
		tb.Fatal(err)
	}
	caCert, _ := x509.ParseCertificate(caDER)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		tb.Fatal(err)
	}
	leaf := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: name}, DNSNames: []string{name}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, leaf, caCert, &key.PublicKey, caKey)
	if err != nil {
		tb.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(caCert)
	return pool, tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// ---- The transport ----

// ErrRefused is a request the played egress refuses before connecting.
var ErrRefused = errors.New("gmailtest: refused by the played egress")

// routes are the egress's Gmail rows (ADR 0042, "Egress"; egress.Policy's
// google()) with their body bounds.
var routes = []struct {
	path    string
	id      bool
	maxBody int64
}{
	{"/gmail/v1/users/me/profile", false, 64 << 10},
	{"/gmail/v1/users/me/history", false, 4 << 20},
	{"/gmail/v1/users/me/messages", false, 4 << 20},
	{"/gmail/v1/users/me/messages/", true, 34 << 20},
}

// Transport reaches the played server as the egress reaches Google.
type Transport struct {
	s  *Server
	ht *http.Transport

	mu   sync.Mutex
	sent int
}

// Transport is a transport to the played server.
func (s *Server) Transport() *Transport {
	addr := s.srv.Listener.Addr().String()
	protocols := new(http.Protocols)
	protocols.SetHTTP2(true)
	ht := &http.Transport{
		Protocols:          protocols,
		ForceAttemptHTTP2:  true,
		DisableCompression: true,
		DialTLSContext: func(ctx context.Context, network, a string) (net.Conn, error) {
			if a != Host+":443" {
				return nil, ErrRefused
			}
			var d net.Dialer
			c, err := d.DialContext(ctx, "tcp", addr)
			if err != nil {
				return nil, err
			}
			tc := tls.Client(c, &tls.Config{ServerName: Host, RootCAs: s.roots, NextProtos: []string{"h2"}, MinVersion: tls.VersionTLS12})
			if err := tc.HandshakeContext(ctx); err != nil {
				_ = c.Close()
				return nil, err
			}
			return tc, nil
		},
		MaxResponseHeaderBytes: 16 << 10,
	}
	t := &Transport{s: s, ht: ht}
	s.tb.Cleanup(ht.CloseIdleConnections)
	return t
}

// Sent counts the requests the transport let through.
func (t *Transport) Sent() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.sent
}

// RoundTrip sends a request with no credential.
func (t *Transport) RoundTrip(req *http.Request) (*http.Response, error) { return t.send(req, "") }

// Bearer is a round tripper that attaches token once a request passed the
// checks.
func (t *Transport) Bearer(token string) http.RoundTripper {
	return roundTripper(func(req *http.Request) (*http.Response, error) {
		if token == "" {
			return nil, ErrRefused
		}
		return t.send(req, token)
	})
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

var callerHeaders = map[string]bool{"Accept": true, "Content-Type": true, "Prefer": true}

func (t *Transport) send(req *http.Request, token string) (*http.Response, error) {
	u := req.URL
	if req.Method != http.MethodGet || u.Scheme != "https" || u.Host != Host || u.User != nil || req.Host != "" && req.Host != Host ||
		u.Fragment != "" || req.Body != nil && req.Body != http.NoBody || req.ContentLength != 0 {
		return nil, ErrRefused
	}
	for k := range req.Header {
		if !callerHeaders[http.CanonicalHeaderKey(k)] {
			return nil, ErrRefused
		}
	}
	var bound int64 = -1
	path := u.EscapedPath()
	for _, r := range routes {
		if r.id && strings.HasPrefix(path, r.path) && idSegment(path[len(r.path):]) || !r.id && path == r.path {
			bound = r.maxBody
		}
	}
	if bound < 0 {
		return nil, ErrRefused
	}
	out := req.Clone(req.Context())
	out.Header.Set("Accept-Encoding", "identity")
	if token != "" {
		out.Header.Set("Authorization", "Bearer "+token)
	}
	t.mu.Lock()
	t.sent++
	t.mu.Unlock()
	resp, err := t.ht.RoundTrip(out)
	if err != nil {
		return nil, err
	}
	// As the egress (review of #304, finding 2): a success is bounded by its
	// route and refused when it announces more; any other answer keeps its
	// status and headers whatever its body announces, its body read only to
	// errorBody.
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		bound = min(bound, errorBody)
	} else if resp.ContentLength > bound {
		_ = resp.Body.Close()
		return nil, ErrTooLarge
	}
	resp.Body = &bounded{rc: resp.Body, left: bound}
	return resp, nil
}

// errorBody is the egress's ErrorBody: what is read of an answer that is
// not a success.
const errorBody = 64 << 10

// idSegment is one path segment of the egress's {id}: letters, digits and
// -_~=. with no escape of a slash, a dot or a backslash.
func idSegment(v string) bool {
	if v == "" || v == "." || v == ".." || strings.Contains(v, "/") {
		return false
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && strings.IndexByte("-_~=.%", c) < 0 {
			return false
		}
	}
	low := strings.ToLower(v)
	return !strings.Contains(low, "%2f") && !strings.Contains(low, "%2e") && !strings.Contains(low, "%5c")
}

// ErrTooLarge is a body past its route's bound, as the egress answers it
// once composed (pull request 9): a Failure of OutcomeBounds.
var ErrTooLarge error = &providers.Failure{Outcome: providers.OutcomeBounds}

type bounded struct {
	rc   io.ReadCloser
	left int64
}

func (b *bounded) Read(p []byte) (int, error) {
	if int64(len(p)) > b.left+1 {
		p = p[:b.left+1]
	}
	n, err := b.rc.Read(p)
	if int64(n) > b.left {
		return int(b.left), ErrTooLarge
	}
	b.left -= int64(n)
	return n, err
}

func (b *bounded) Close() error { return b.rc.Close() }

// ---- What the server was sent ----

// Requests counts the requests the server received.
func (s *Server) Requests() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requests
}

// Calls counts the requests the server received for one method: "profile",
// "history", "list", "get" (metadata) or "raw".
func (s *Server) Calls(method string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.byPath[method]
}

// Queries are the queries of every request received, in order.
func (s *Server) Queries() []url.Values {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.queries)
}

// ---- Changing the mailbox ----

// record appends a history record of changes; each message it names takes
// its id as its historyId. History ids grow with gaps, as documented ("IDs
// rise over time but have random gaps between them").
func (s *Server) record(changes ...change) uint64 {
	s.seq += 3
	for _, c := range changes {
		if m := s.msgs[c.id]; m != nil {
			m.historyID = s.seq
		}
	}
	s.history = append(s.history, record{id: s.seq, changes: changes})
	return s.seq
}

// AddLabelled adds a message with labels: a messagesAdded record.
func (s *Server) AddLabelled(raw []byte, date time.Time, labels ...string) providers.Occurrence {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.next++
	id := fmt.Sprintf("19%014x", 0xa1b2c3d4+s.next)
	s.msgs[id] = &message{raw: slices.Clone(raw), date: date, labels: slices.Clone(labels)}
	s.record(change{kind: "messagesAdded", id: id})
	return providers.Occurrence{Kind: contracts.MailboxGmail, ID: id}
}

// Relabel adds and removes labels of a message in one record: a
// labelsAdded entry for what it adds and a labelsRemoved one for what it
// removes.
func (s *Server) Relabel(o providers.Occurrence, add, remove []string) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.msgs[o.ID]
	var cs []change
	if len(add) > 0 {
		cs = append(cs, change{kind: "labelsAdded", id: o.ID, labels: slices.Clone(add)})
	}
	if len(remove) > 0 {
		cs = append(cs, change{kind: "labelsRemoved", id: o.ID, labels: slices.Clone(remove)})
	}
	labels := slices.DeleteFunc(slices.Clone(m.labels), func(l string) bool { return slices.Contains(remove, l) || slices.Contains(add, l) })
	m.labels = append(labels, add...)
	return s.record(cs...)
}

// LabelMany adds label to every message of os in one record, as one label
// applied to many messages at once.
func (s *Server) LabelMany(os []providers.Occurrence, label string) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	cs := make([]change, 0, len(os))
	for _, o := range os {
		m := s.msgs[o.ID]
		if !slices.Contains(m.labels, label) {
			m.labels = append(m.labels, label)
		}
		cs = append(cs, change{kind: "labelsAdded", id: o.ID, labels: []string{label}})
	}
	return s.record(cs...)
}

// Bulk adds n messages in one messagesAdded record.
func (s *Server) Bulk(n int, date time.Time) []providers.Occurrence {
	s.mu.Lock()
	defer s.mu.Unlock()
	os := make([]providers.Occurrence, 0, n)
	cs := make([]change, 0, n)
	for i := range n {
		s.next++
		id := fmt.Sprintf("19%014x", 0xa1b2c3d4+s.next)
		s.msgs[id] = &message{raw: []byte(fmt.Sprintf("Subject: bulk %d\r\n\r\nbulk %d\r\n", i, i)), date: date, labels: []string{"INBOX"}}
		cs = append(cs, change{kind: "messagesAdded", id: id})
		os = append(os, providers.Occurrence{Kind: contracts.MailboxGmail, ID: id})
	}
	s.record(cs...)
	return os
}

// Head is the mailbox's current history id, as getProfile answers it.
func (s *Server) Head() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.seq
}

// HistoryIDOf is a message's historyId: the last record that changed it.
func (s *Server) HistoryIDOf(o providers.Occurrence) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.msgs[o.ID].historyID
}

// ---- providerstest.Mailbox ----

// Scope is Gmail's whole mailbox.
func (s *Server) Scope() providers.Scope { return providers.Scope{Kind: contracts.MailboxGmail} }

// Add adds new mail to the inbox.
func (s *Server) Add(_ testing.TB, raw []byte, date time.Time) providers.Occurrence {
	return s.AddLabelled(raw, date, "INBOX", "UNREAD")
}

// AddExcluded adds mail to spam.
func (s *Server) AddExcluded(_ testing.TB, raw []byte, date time.Time) providers.Occurrence {
	return s.AddLabelled(raw, date, "SPAM")
}

// Delete deletes a message for good: a messagesDeleted record ("Messages
// deleted (not Trashed)", as documented); messages.get answers 404 from
// then on.
func (s *Server) Delete(_ testing.TB, o providers.Occurrence) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.msgs[o.ID].deleted = true
	s.record(change{kind: "messagesDeleted", id: o.ID})
}

// Exclude moves a message to spam: SPAM added and INBOX removed in one
// record (not documented, spike item 2: what one move to spam records).
func (s *Server) Exclude(_ testing.TB, o providers.Occurrence) providers.Occurrence {
	s.Relabel(o, []string{"SPAM"}, []string{"INBOX"})
	return o
}

// LosePosition makes every history id before now answer 404 to
// history.list (as documented: "an invalid or out of date startHistoryId
// typically returns an HTTP 404").
func (s *Server) LosePosition(testing.TB) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seq += 3
	s.minStart = s.seq
}

// ---- Serving ----

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.requests++
	s.queries = append(s.queries, r.URL.Query())
	hook := s.opts.Hook
	s.mu.Unlock()
	if hook != nil {
		if a := hook(r); a != nil {
			write(w, *a)
			return
		}
	}
	if r.Header.Get("Authorization") != "Bearer "+AccessToken {
		// guides/handle-errors, as documented: 401 authError.
		write(w, ErrorAnswer(http.StatusUnauthorized, "global", "authError"))
		return
	}
	if r.Header.Get("Accept-Encoding") != "identity" {
		s.tb.Errorf("gmailtest: a request that asked for an encoding")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p := r.URL.Path
	switch {
	case p == "/gmail/v1/users/me/profile":
		s.byPath["profile"]++
		s.profile(w)
	case p == "/gmail/v1/users/me/history":
		s.byPath["history"]++
		s.historyList(w, r.URL.Query())
	case p == "/gmail/v1/users/me/messages":
		s.byPath["list"]++
		s.list(w, r.URL.Query())
	case strings.HasPrefix(p, "/gmail/v1/users/me/messages/"):
		q := r.URL.Query()
		if q.Get("format") == "raw" {
			s.byPath["raw"]++
		} else {
			s.byPath["get"]++
		}
		s.get(w, strings.TrimPrefix(p, "/gmail/v1/users/me/messages/"), q)
	default:
		write(w, ErrorAnswer(http.StatusNotFound, "global", "notFound"))
	}
}

func write(w http.ResponseWriter, a Answer) {
	for k, v := range a.Header {
		w.Header()[k] = v
	}
	if w.Header().Get("Content-Type") == "" {
		w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	}
	w.WriteHeader(a.Status)
	_, _ = w.Write(a.Body)
}

func writeJSON(w http.ResponseWriter, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	write(w, Answer{Status: http.StatusOK, Body: b})
}

// profile is users.getProfile (as documented: emailAddress, messagesTotal,
// threadsTotal, historyId as a string).
func (s *Server) profile(w http.ResponseWriter) {
	n := 0
	for _, m := range s.msgs {
		if !m.deleted {
			n++
		}
	}
	writeJSON(w, map[string]any{"emailAddress": Address, "messagesTotal": n, "threadsTotal": n, "historyId": strconv.FormatUint(s.seq, 10)})
}

// maxResults reads maxResults: 100 by default, at most 500 (as documented);
// anything else is a 400 (not documented).
func maxResults(q url.Values) (int, bool) {
	v := q.Get("maxResults")
	if v == "" {
		return 100, true
	}
	n, err := strconv.Atoi(v)
	return n, err == nil && n >= 1 && n <= 500
}

func badRequest(w http.ResponseWriter) {
	write(w, ErrorAnswer(http.StatusBadRequest, "global", "badRequest"))
}

// historyList is users.history.list (as documented: records after
// startHistoryId, in increasing id, maxResults of them, nextPageToken while
// more follow, historyId the mailbox's current one; a start before what is
// kept answers 404). A page token keeps its first page's snapshot (not
// documented, spike item 2, C5).
func (s *Server) historyList(w http.ResponseWriter, q url.Values) {
	limit, ok := maxResults(q)
	start, err := strconv.ParseUint(q.Get("startHistoryId"), 10, 64)
	if !ok || err != nil {
		badRequest(w)
		return
	}
	if start < s.minStart {
		// Not documented (spike item 2): the 404's body; Google's error shape.
		write(w, ErrorAnswer(http.StatusNotFound, "global", "notFound"))
		return
	}
	types := q["historyTypes"]
	snap, offset, ok := s.snapshot(q.Get("pageToken"), "history", start)
	if !ok {
		badRequest(w)
		return
	}
	if snap == nil {
		snap = &snapshot{kind: "history", start: start, head: s.seq}
		for _, rec := range s.history {
			if rec.id > start {
				if item := s.recordJSON(rec, types); item != nil {
					snap.items = append(snap.items, item)
				}
			}
		}
	}
	s.page(w, snap, offset, limit, "history", map[string]any{"historyId": strconv.FormatUint(snap.head, 10)})
}

func (s *Server) recordJSON(rec record, types []string) json.RawMessage {
	want := map[string]string{"messagesAdded": "messageAdded", "messagesDeleted": "messageDeleted", "labelsAdded": "labelAdded", "labelsRemoved": "labelRemoved"}
	out := map[string]any{"id": strconv.FormatUint(rec.id, 10)}
	var all []any
	for _, c := range rec.changes {
		if len(types) > 0 && !slices.Contains(types, want[c.kind]) {
			continue
		}
		ref := map[string]any{"id": c.id, "threadId": "t" + c.id}
		if s.opts.HistoryLabels {
			if labels := s.labels(s.msgs[c.id]); labels != nil {
				ref["labelIds"] = labels
			}
		}
		entry := map[string]any{"message": ref}
		if c.kind == "labelsAdded" || c.kind == "labelsRemoved" {
			entry["labelIds"] = c.labels
		}
		list, _ := out[c.kind].([]any)
		out[c.kind] = append(list, entry)
		all = append(all, map[string]any{"id": c.id, "threadId": "t" + c.id})
	}
	if len(all) == 0 {
		return nil
	}
	out["messages"] = all
	b, _ := json.Marshal(out)
	return b
}

// labels is a message's labelIds as answered: nil when it has none and
// EmptyLabels is off (C3).
func (s *Server) labels(m *message) []string {
	if len(m.labels) == 0 && !s.opts.EmptyLabels {
		return nil
	}
	return append([]string{}, m.labels...)
}

// snapshot reads a page token: nil for none, false for one this server did
// not issue for that listing.
func (s *Server) snapshot(tok, kind string, start uint64) (*snapshot, int, bool) {
	if tok == "" {
		return nil, 0, true
	}
	key, off, ok := strings.Cut(tok, "-")
	n, err := strconv.Atoi(off)
	snap := s.snaps[key]
	if !ok || err != nil || snap == nil || snap.kind != kind || snap.start != start || n < 0 || n > len(snap.items) {
		return nil, 0, false
	}
	return snap, n, true
}

func (s *Server) page(w http.ResponseWriter, snap *snapshot, offset, limit int, member string, extra map[string]any) {
	end := min(offset+limit, len(snap.items))
	out := extra
	if end > offset {
		out[member] = snap.items[offset:end]
	}
	if end < len(snap.items) {
		s.next++
		key := strconv.Itoa(s.next)
		if pad := s.opts.TokenBytes - len(key) - 1 - len(strconv.Itoa(end)); pad > 0 {
			key = strings.Repeat("k", pad) + key
		}
		s.snaps[key] = snap
		out["nextPageToken"] = key + "-" + strconv.Itoa(end)
	}
	writeJSON(w, out)
}

// list is users.messages.list (as documented: messages of id and threadId,
// nextPageToken, resultSizeEstimate; spam and trash only with
// includeSpamTrash). Of q it reads only after:<seconds> (guides/filtering,
// as documented); newest first (not documented).
func (s *Server) list(w http.ResponseWriter, q url.Values) {
	limit, ok := maxResults(q)
	if !ok {
		badRequest(w)
		return
	}
	var after int64 = -1
	if v := q.Get("q"); v != "" {
		n, err := strconv.ParseInt(strings.TrimPrefix(v, "after:"), 10, 64)
		if !strings.HasPrefix(v, "after:") || err != nil {
			badRequest(w)
			return
		}
		after = n
	}
	spamTrash := q.Get("includeSpamTrash") == "true"
	snap, offset, ok := s.snapshot(q.Get("pageToken"), "list", 0)
	if !ok {
		badRequest(w)
		return
	}
	if snap == nil {
		snap = &snapshot{kind: "list"}
		ids := make([]string, 0, len(s.msgs))
		for id := range s.msgs {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		slices.Reverse(ids)
		for _, id := range ids {
			m := s.msgs[id]
			if m.deleted || !spamTrash && (slices.Contains(m.labels, "SPAM") || slices.Contains(m.labels, "TRASH")) || after >= 0 && m.date.Unix() <= after {
				continue
			}
			b, _ := json.Marshal(map[string]string{"id": id, "threadId": "t" + id})
			snap.items = append(snap.items, b)
		}
	}
	s.page(w, snap, offset, limit, "messages", map[string]any{"resultSizeEstimate": len(snap.items)})
}

// get is users.messages.get in metadata or raw form (the Message resource,
// as documented; which members each form answers is not documented, spike
// item 3, C1 and C2: here both answer id, threadId, labelIds, snippet,
// sizeEstimate, historyId and internalDate, metadata a payload of no
// headers and raw its base64url raw). A message deleted, or unknown,
// answers 404 (guides/handle-errors, as documented; its body not
// documented).
func (s *Server) get(w http.ResponseWriter, id string, q url.Values) {
	m := s.msgs[id]
	if m == nil || m.deleted {
		write(w, ErrorAnswer(http.StatusNotFound, "global", "notFound"))
		return
	}
	format := q.Get("format")
	if format != "raw" && format != "metadata" {
		badRequest(w)
		return
	}
	var b bytes.Buffer
	b.WriteString(`{"id":` + quote(id) + `,"threadId":` + quote("t"+id))
	if labels := s.labels(m); labels != nil {
		lb, _ := json.Marshal(labels)
		b.WriteString(`,"labelIds":` + string(lb))
	}
	// A snippet is the message's text: the adapter must drop it unread.
	b.WriteString(`,"snippet":` + quote("gmailtest snippet "+Address))
	if !s.opts.OmitSizeEstimate {
		b.WriteString(`,"sizeEstimate":` + strconv.Itoa(len(m.raw)+512))
	}
	if !s.opts.OmitHistoryID {
		b.WriteString(`,"historyId":` + quote(strconv.FormatUint(m.historyID, 10)))
	}
	if !s.opts.OmitInternalDate {
		b.WriteString(`,"internalDate":` + quote(strconv.FormatInt(m.date.UnixMilli(), 10)))
	}
	if format == "metadata" {
		b.WriteString(`,"payload":{"partId":"","mimeType":"text/plain","filename":"","headers":[],"body":{"size":0}}`)
	} else {
		enc := base64.URLEncoding
		if s.opts.Unpadded {
			enc = base64.RawURLEncoding
		}
		b.WriteString(`,"raw":"` + enc.EncodeToString(m.raw) + `"`)
	}
	b.WriteString("}")
	write(w, Answer{Status: http.StatusOK, Body: b.Bytes()})
}

func quote(v string) string {
	b, _ := json.Marshal(v)
	return string(b)
}
