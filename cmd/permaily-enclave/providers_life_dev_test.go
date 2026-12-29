//go:build dev

package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/httpapi"
	"github.com/permaily-org/permaily/internal/inbox"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/gmail/gmailtest"
	"github.com/permaily-org/permaily/internal/providers/graph/graphtest"
	pimap "github.com/permaily-org/permaily/internal/providers/imap"
	"github.com/permaily-org/permaily/internal/providers/imap/imaptest"
	"github.com/permaily-org/permaily/internal/providers/oauth"
	"github.com/permaily-org/permaily/internal/providers/oauth/oauthtest"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/services/notices"
	"github.com/permaily-org/permaily/internal/services/providersync"
)

// The played providers of the composed service's life tests (ADR 0042,
// T54): Google's and Microsoft's sign-in, the Gmail API, Microsoft Graph
// and an IMAP host, each the package's own played server, reached by the
// image's real egress (its policy, transport and IMAP dialer) through a
// played CONNECT proxy. The proxy ends TLS with one test CA for every name
// the egress asks, which the enclave is given as its roots, and opens TLS
// again to the played server under that server's own CA: the egress checks
// what it checks in the image, and each played server keeps its own.

// upstream is where the proxy tunnels one authority: the played server's
// address, its roots and name, and the ALPN both sides speak.
type upstream struct {
	addr       string
	roots      *x509.CertPool
	serverName string
	alpn       []string
}

// playedProxy is the host's CONNECT proxy, played.
type playedProxy struct {
	t         *testing.T
	ca        *x509.Certificate
	caKey     *ecdsa.PrivateKey
	roots     *x509.CertPool
	upstreams map[string]upstream
	down      atomic.Bool

	mu       sync.Mutex
	connects []string
	leaves   map[string]tls.Certificate
}

func newPlayedProxy(t *testing.T) *playedProxy {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "played providers"}, IsCA: true, BasicConstraintsValid: true,
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(400 * 24 * time.Hour), KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	ca, _ := x509.ParseCertificate(der)
	pool := x509.NewCertPool()
	pool.AddCert(ca)
	return &playedProxy{t: t, ca: ca, caKey: key, roots: pool, upstreams: map[string]upstream{}, leaves: map[string]tls.Certificate{}}
}

// leaf is the proxy's certificate for name, under its CA.
func (p *playedProxy) leaf(name string) (tls.Certificate, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if c, ok := p.leaves[name]; ok {
		return c, nil
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: name}, DNSNames: []string{name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(400 * 24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, p.ca, &key.PublicKey, p.caKey)
	if err != nil {
		return tls.Certificate{}, err
	}
	c := tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
	p.leaves[name] = c
	return c, nil
}

// authorities are the CONNECTs asked, in order.
func (p *playedProxy) authorities() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.connects...)
}

// dial is dev mode's provider egress: a CONNECT, read and answered, then
// TLS ended here and opened again to the played server.
func (p *playedProxy) dial(context.Context) (net.Conn, error) {
	if p.down.Load() {
		return nil, errors.New("played proxy: unreachable")
	}
	client, server := net.Pipe()
	go p.serve(server)
	return client, nil
}

func (p *playedProxy) serve(conn net.Conn) {
	defer conn.Close()
	var head []byte
	b := make([]byte, 1)
	for !bytes.HasSuffix(head, []byte("\r\n\r\n")) {
		if _, err := conn.Read(b); err != nil || len(head) > 4096 {
			return
		}
		head = append(head, b[0])
	}
	line, _, _ := strings.Cut(string(head), "\r\n")
	authority := strings.TrimSuffix(strings.TrimPrefix(line, "CONNECT "), " HTTP/1.1")
	p.mu.Lock()
	p.connects = append(p.connects, authority)
	p.mu.Unlock()
	up, ok := p.upstreams[authority]
	if !ok {
		_, _ = io.WriteString(conn, "HTTP/1.1 403 Forbidden\r\n\r\n")
		return
	}
	host, _, _ := net.SplitHostPort(authority)
	cert, err := p.leaf(host)
	if err != nil {
		return
	}
	if _, err := io.WriteString(conn, "HTTP/1.1 200 Connection established\r\n\r\n"); err != nil {
		return
	}
	in := tls.Server(conn, &tls.Config{Certificates: []tls.Certificate{cert}, NextProtos: up.alpn, MinVersion: tls.VersionTLS12})
	if err := in.Handshake(); err != nil {
		return
	}
	defer in.Close()
	out, err := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", up.addr, &tls.Config{
		RootCAs: up.roots, ServerName: up.serverName, NextProtos: up.alpn, MinVersion: tls.VersionTLS12,
	})
	if err != nil {
		return
	}
	defer out.Close()
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(out, in); done <- struct{}{} }()
	go func() { _, _ = io.Copy(in, out); done <- struct{}{} }()
	<-done
}

// forwardClock is the engine's clock in the life tests: dev mode's time,
// whose waits (a bucket's, a backoff's) move dev mode's clock instead of
// the test waiting for them; deadlines run on the machine's timers.
type forwardClock struct{}

func (forwardClock) Now() time.Time { return devClock() }

func (forwardClock) AfterFunc(d time.Duration, f func()) func() bool {
	return providersync.SystemClock{}.AfterFunc(d, f)
}

func (forwardClock) Sleep(ctx context.Context, d time.Duration) error {
	if d > 0 {
		devAhead.Add(int64(d))
	}
	return ctx.Err()
}

// playedWorld is the played providers, and the person at each.
type playedWorld struct {
	proxy *playedProxy
	auth  *oauthtest.Server
	gm    *gmailtest.Server
	gr    *graphtest.Server
	im    *imaptest.Server
	// imapHost is the played IMAP host under a name of the closed list
	// (imap.fastmail.com), verified as a release would verify it.
	imapHost pimap.Host
	google   oauthtest.Person
	msft     oauthtest.Person
}

func newPlayedWorld(t *testing.T) *playedWorld {
	t.Helper()
	w := &playedWorld{proxy: newPlayedProxy(t), auth: oauthtest.New(), gm: gmailtest.New(t), gr: graphtest.New(t),
		im: imaptest.New(t, imaptest.Options{SpecialUse: true, CondStore: true})}
	w.auth.Now = devClock
	w.google = oauthtest.Person{Sub: "110248495921238986420", Email: "osprey@gmail.example"}
	w.msft = oauthtest.Person{Sub: "pairwise-1", Tenant: "9188040d-6c67-4c5b-b112-36a304b66dad", Object: "00000000-0000-0000-66f3-3332eca7ea81", PreferredUsername: "osprey@outlook.example"}
	// Every access token the played sign-in gives opens the played Gmail
	// and Graph mailboxes.
	w.auth.Edit = func(kind contracts.MailboxKind, _ string, m map[string]any) {
		if _, ok := m["access_token"]; !ok {
			return
		}
		if kind == contracts.MailboxOutlook {
			m["access_token"] = graphtest.AccessToken
		} else {
			m["access_token"] = gmailtest.AccessToken
		}
	}
	auth := httptest.NewUnstartedServer(w.auth)
	auth.EnableHTTP2 = true
	auth.StartTLS()
	t.Cleanup(auth.Close)
	authRoots := x509.NewCertPool()
	authRoots.AddCert(auth.Certificate())
	h2, h1 := []string{"h2"}, []string{"http/1.1"}
	w.proxy.upstreams = map[string]upstream{
		oauthtest.GoogleTokenHost + ":443": {addr: auth.Listener.Addr().String(), roots: authRoots, serverName: "example.com", alpn: h2},
		oauthtest.GoogleKeysHost + ":443":  {addr: auth.Listener.Addr().String(), roots: authRoots, serverName: "example.com", alpn: h2},
		oauthtest.MicrosoftHost + ":443":   {addr: auth.Listener.Addr().String(), roots: authRoots, serverName: "example.com", alpn: h1},
		gmailtest.Host + ":443":            {addr: w.gm.Addr(), roots: w.gm.Roots(), serverName: gmailtest.Host, alpn: h2},
		graphtest.Host + ":443":            {addr: w.gr.Addr(), roots: w.gr.Roots(), serverName: graphtest.Host, alpn: h2},
		"imap.fastmail.com:993":            {addr: w.im.Addr(), roots: w.im.Roots, serverName: imaptest.HostName},
	}
	w.imapHost = w.im.Host()
	w.imapHost.ID, w.imapHost.Name = "fastmail", "imap.fastmail.com"
	return w
}

// lifeProviders is a test build's providers: Gmail, IMAP and Outlook open
// with every use closed, the played sign-in's client identifiers, a
// determination for the test.
func (w *playedWorld) lifeProviders() providers.Config {
	c := openProviders()
	c.OutlookOpen, c.GoogleClientID, c.MicrosoftClientID = true, w.auth.GoogleClient, w.auth.MicrosoftClient
	return c
}

// start runs a dev enclave over the played providers, with the mail
// applications' secrets set by the operator, as scripts/provider.sh sets
// them.
func (w *playedWorld) start(t *testing.T, shared *devStorage, pc providers.Config) *provWorld {
	t.Helper()
	lifeMailProvider = &devMailProvider{dial: w.proxy.dial, roots: w.proxy.roots, imapHosts: []pimap.Host{w.imapHost}, clock: forwardClock{}}
	defer func() { lifeMailProvider = nil }()
	return startProvidersLookup(t, shared, pc, func(context.Context, string) ([]string, error) { return nil, errors.New("no record") })
}

// setSecrets gives the enclave the mail applications' secrets over the
// operator's route.
func (w *playedWorld) setSecrets(t *testing.T, pw *provWorld, outlook bool) {
	t.Helper()
	apps := map[string]string{oauth.AppGoogle: w.auth.GoogleClient}
	if outlook {
		apps[oauth.AppMicrosoft] = w.auth.MicrosoftClient
	}
	for app, id := range apps {
		body, _ := json.Marshal(contracts.ProviderAppSet{ClientID: id, ClientSecret: w.auth.Secret})
		if a := pw.call(pw.browser(), "PUT", "https://api.permaily.test/v1/admin/providers/"+app, string(body)); a.code != 200 {
			t.Fatalf("the %s secret: %d %s", app, a.code, a.body)
		}
	}
}

// engine is the image's engine.
func (pw *provWorld) engine(t *testing.T) *providersync.Engine {
	t.Helper()
	e, ok := pw.p.providers.sync.(*providersync.Engine)
	if !ok {
		t.Fatalf("the engine is %T", pw.p.providers.sync)
	}
	return e
}

// poll moves dev mode's clock past a poll's interval and runs a deep pass
// of the engine, waiting for its polls: what every enclave's Run does, a
// pass every fifteen seconds and a deep one every hour (the clock moves
// past both here).
func (pw *provWorld) poll(t *testing.T) {
	t.Helper()
	devAhead.Add(int64(providersync.PollEvery + providersync.PollJitter + time.Second))
	e := pw.engine(t)
	e.Pass(context.Background(), true)
	e.Wait()
}

// until polls until cond holds, at most n times.
func (pw *provWorld) until(t *testing.T, n int, what string, cond func() bool) {
	t.Helper()
	start := time.Now()
	defer func() { t.Logf("%s: %s", what, time.Since(start).Round(time.Millisecond)) }()
	for range n {
		if cond() {
			return
		}
		pw.poll(t)
	}
	if !cond() {
		t.Fatalf("after %d polls: %s", n, what)
	}
}

// connectOAuth connects a Gmail or Outlook mailbox through the routes, as
// the web app and the person at the provider do: the start, the provider's
// screen, the callback. It answers the mailbox, or where the browser was
// sent when none was made.
func (pw *provWorld) connectOAuth(t *testing.T, w *playedWorld, b provBrowser, kind contracts.MailboxKind, who oauthtest.Person, again string) string {
	t.Helper()
	body := `{"provider":"` + string(kind) + `","history_days":30,"label":"` + string(kind) + `"}`
	if again != "" {
		body = `{"provider":"` + string(kind) + `","mailbox":"` + again + `"}`
	}
	var started contracts.ConnectStarted
	pw.decode(pw.call(b, "POST", "/api/v1/mailboxes/connect/start", body), 200, &started)
	answer, err := w.auth.Authorize(kind, started.URL, who)
	if err != nil {
		t.Fatal(err)
	}
	back := pw.call(b, "GET", "/api/v1/mailboxes/connect/callback?"+answer.Encode(), "")
	to := back.header.Get("Location")
	if back.code != 303 {
		t.Fatalf("the callback: %d %s", back.code, back.body)
	}
	return strings.TrimPrefix(to, "/mailboxes/")
}

// messages are the subjects of a mailbox's messages, as the person lists
// them.
func (pw *provWorld) messages(b provBrowser, mailbox string) map[string]string {
	var page contracts.MessagePage
	pw.decode(pw.call(b, "GET", "/api/v1/mailboxes/"+mailbox+"/messages?limit=100", ""), 200, &page)
	out := map[string]string{}
	for _, m := range page.Messages {
		out[m.Subject] = m.ID
	}
	return out
}

// TestIMAPMovesAndDeferredRemovalsThroughTheApp follows the same routes
// the app uses, with the real adapter talking to the played IMAP server.
func TestIMAPMovesAndDeferredRemovalsThroughTheApp(t *testing.T) {
	w := newPlayedWorld(t)
	pw := w.start(t, nil, w.lifeProviders())
	w.setSecrets(t, pw, false)
	ana, _ := pw.signUp("ana@example.org")
	var m contracts.Mailbox
	pw.decode(pw.call(ana, "POST", "/api/v1/mailboxes/connect/imap",
		`{"host":"fastmail","username":"`+imaptest.Username+`","app_password":"`+imaptest.Password+`","history_days":30,"label":"imap"}`), 201, &m)
	pw.until(t, 6, "the initial baseline", func() bool {
		return pw.mailboxState(ana, m.ID) == contracts.MailboxSyncing
	})
	move := func(subject string, days int) providers.Occurrence {
		at := devClock().AddDate(0, 0, -days)
		return w.im.Move(w.im.AddTo("Junk", rawMail(subject, "Moved", at), at), "INBOX")
	}
	move("Too old", 60)
	recent := move("Recent", 10)
	pw.until(t, 6, "the move admitted by date", func() bool {
		return pw.messages(ana, m.ID)["Recent"] != ""
	})
	if len(pw.messages(ana, m.ID)) != 1 {
		t.Fatal("the inbox exposed a message moved in from outside the history window")
	}
	if err := pw.shared.mem.DeleteEntry(t.Context(), inbox.Partition(m.ID), mailboxes.KeyDeletions); err != nil {
		t.Fatal(err)
	}
	w.im.Expunge(recent)
	devAhead.Add(int64(providersync.PresenceEvery))
	deferred := func() bool {
		var got contracts.Mailbox
		pw.decode(pw.call(ana, "GET", "/api/v1/mailboxes/"+m.ID, ""), 200, &got)
		if got.Sync == nil || got.State != contracts.MailboxSyncing {
			t.Fatalf("expected the mailbox to keep syncing, got %s", got.State)
		}
		return got.Sync.DeletionsDeferred
	}
	pw.until(t, 6, "the notice reached the person", deferred)
	if pw.messages(ana, m.ID)["Recent"] == "" {
		t.Fatal("the pending copy was already gone")
	}
	devAhead.Add(int64(time.Hour + 5*time.Minute))
	pw.until(t, 6, "the removal finished and the notice cleared", func() bool {
		return len(pw.messages(ana, m.ID)) == 0 && !deferred()
	})
}

// mailboxState is a mailbox's state as the person sees it.
func (pw *provWorld) mailboxState(b provBrowser, mailbox string) contracts.MailboxState {
	var m contracts.Mailbox
	pw.decode(pw.call(b, "GET", "/api/v1/mailboxes/"+mailbox, ""), 200, &m)
	return m.State
}

// outboxHas says whether the dev outbox holds a message to with subject.
func (pw *provWorld) outboxHas(to, subject string) int {
	var out []struct{ To, Subject string }
	_ = json.Unmarshal([]byte(pw.call(pw.browser(), "GET", "/dev/outbox", "").body), &out)
	n := 0
	for _, m := range out {
		if m.To == to && m.Subject == subject {
			n++
		}
	}
	return n
}

// rawMail is a message with subject and text, dated at.
func rawMail(subject, text string, at time.Time) []byte {
	return []byte("From: Kestrel <kestrel@played.example>\r\nTo: osprey@played.example\r\nSubject: " + subject +
		"\r\nDate: " + at.Format(time.RFC1123Z) + "\r\nMessage-ID: <" + url.QueryEscape(subject) + "@played.example>\r\nContent-Type: text/plain\r\n\r\n" + text + "\r\n")
}

var _ = http.MethodGet

// T54 (ADR 0042, E12, E19), the provider half of the whole service, with
// T205's words and T46 over it: each kind's mailbox lives its life over the
// composed service in dev mode, against the played providers through the
// real egress, with the real engine: connected through the routes (Gmail
// and Outlook by their trip, IMAP by its app password), its history of 30
// days imported and nothing older, live mail copied, a deletion at the
// provider mirrored, the person's own deletion kept, its grant broken with
// the person told once by mail and then mended by connecting again, and
// disconnected; with the model and vendor uses closed, nothing of it asked
// of the model. Nothing was tunnelled but to the providers' own names, and
// no log line holds a token, a password, an address or a word of the mail.
func TestT54EveryKindsLife(t *testing.T) {
	w := newPlayedWorld(t)
	pw := w.start(t, nil, w.lifeProviders())
	w.setSecrets(t, pw, true)
	w.auth.Redirect = fmt.Sprintf("https://app.permaily.test:%d%s", pw.cfg.port, httpapi.MailConnectCallback)
	ana, account := pw.signUp("ana@example.org")
	now := devClock()
	type kindLife struct {
		kind    contracts.MailboxKind
		add     func(subject string, at time.Time) providers.Occurrence
		del     func(o providers.Occurrence)
		move    func(o providers.Occurrence)
		connect func(again string) string
		brk     func() (heal func())
	}
	lives := []kindLife{
		{
			kind: contracts.MailboxGmail,
			add: func(s string, at time.Time) providers.Occurrence {
				return w.gm.Add(t, rawMail(s, "Text of "+s, at), at)
			},
			del:  func(o providers.Occurrence) { w.gm.Delete(t, o) },
			move: func(o providers.Occurrence) { w.gm.Exclude(t, o) },
			connect: func(again string) string {
				return pw.connectOAuth(t, w, ana, contracts.MailboxGmail, w.google, again)
			},
			brk: func() func() {
				w.auth.Fault = func(kind contracts.MailboxKind, leg string) *oauthtest.Answer {
					if kind == contracts.MailboxGmail && leg == oauthtest.LegRefresh {
						return &oauthtest.Answer{Status: http.StatusBadRequest, Body: `{"error":"invalid_grant"}`}
					}
					return nil
				}
				return func() { w.auth.Fault = nil }
			},
		},
		{
			kind: contracts.MailboxIMAP,
			add: func(s string, at time.Time) providers.Occurrence {
				return w.im.AddTo("INBOX", rawMail(s, "Text of "+s, at), at)
			},
			del:  func(o providers.Occurrence) { w.im.Expunge(o) },
			move: func(o providers.Occurrence) { w.im.Exclude(t, o) },
			connect: func(again string) string {
				if again != "" {
					var m contracts.Mailbox
					pw.decode(pw.call(ana, "POST", "/api/v1/mailboxes/"+again+"/reconnect/imap", `{"app_password":"`+imaptest.Password+`"}`), 200, &m)
					return m.ID
				}
				var m contracts.Mailbox
				pw.decode(pw.call(ana, "POST", "/api/v1/mailboxes/connect/imap",
					`{"host":"fastmail","username":"`+imaptest.Username+`","app_password":"`+imaptest.Password+`","history_days":30,"label":"imap"}`), 201, &m)
				return m.ID
			},
			brk: func() func() {
				w.im.SetScript(func(c imaptest.Command) *imaptest.Reply {
					if c.Name == "LOGIN" || c.Name == "AUTHENTICATE" {
						return &imaptest.Reply{Raw: "{tag} NO [AUTHENTICATIONFAILED] Invalid credentials\r\n"}
					}
					return nil
				})
				return func() { w.im.SetScript(nil) }
			},
		},
		{
			kind: contracts.MailboxOutlook,
			add: func(s string, at time.Time) providers.Occurrence {
				return providers.Occurrence{Kind: contracts.MailboxOutlook, ID: w.gr.Deliver("inbox", at, rawMail(s, "Text of "+s, at))}
			},
			del:  func(o providers.Occurrence) { w.gr.Purge(o.ID) },
			move: func(o providers.Occurrence) { w.gr.Exclude(t, o) },
			connect: func(again string) string {
				return pw.connectOAuth(t, w, ana, contracts.MailboxOutlook, w.msft, again)
			},
			brk: func() func() {
				w.auth.Fault = func(kind contracts.MailboxKind, leg string) *oauthtest.Answer {
					if kind == contracts.MailboxOutlook && leg == oauthtest.LegRefresh {
						return &oauthtest.Answer{Status: http.StatusBadRequest, Body: `{"error":"invalid_grant"}`}
					}
					return nil
				}
				return func() { w.auth.Fault = nil }
			},
		},
	}
	told := 0
	for _, l := range lives {
		func() {
			old := l.add("Heron "+string(l.kind)+" old", now.Add(-60*24*time.Hour))
			_ = old
			first := l.add("Heron "+string(l.kind)+" first", now.Add(-10*24*time.Hour))
			second := l.add("Heron "+string(l.kind)+" second", now.Add(-5*24*time.Hour))
			id := l.connect("")
			if !strings.HasPrefix(id, "mbx_") {
				t.Fatalf("connect: sent to %s", id)
			}
			has := func(subjects ...string) func() bool {
				return func() bool {
					got := pw.messages(ana, id)
					for _, s := range subjects {
						if _, ok := got[s]; !ok {
							return false
						}
					}
					return true
				}
			}
			pw.until(t, 12, "the history imported", has("Heron "+string(l.kind)+" first", "Heron "+string(l.kind)+" second"))
			if _, ok := pw.messages(ana, id)["Heron "+string(l.kind)+" old"]; ok {
				t.Fatal("a message older than the history window was copied")
			}
			// Live mail.
			l.add("Heron "+string(l.kind)+" live", devClock())
			pw.until(t, 6, "live mail copied", has("Heron "+string(l.kind)+" live"))
			// A deletion at the provider is mirrored.
			l.del(first)
			pw.until(t, 30, "a deletion mirrored", func() bool { _, ok := pw.messages(ana, id)["Heron "+string(l.kind)+" first"]; return !ok })
			// A move into spam is mirrored as a deletion (choice 4).
			spam := l.add("Heron "+string(l.kind)+" spam", devClock())
			pw.until(t, 6, "the message to move copied", has("Heron "+string(l.kind)+" spam"))
			l.move(spam)
			pw.until(t, 30, "a move mirrored", func() bool { _, ok := pw.messages(ana, id)["Heron "+string(l.kind)+" spam"]; return !ok })
			// The person's own deletion holds: not copied again.
			msg := pw.messages(ana, id)["Heron "+string(l.kind)+" second"]
			if a := pw.call(ana, "DELETE", "/api/v1/mailboxes/"+id+"/messages/"+msg, ""); a.code >= 300 {
				t.Fatalf("delete: %d %s", a.code, a.body)
			}
			pw.poll(t)
			pw.poll(t)
			if _, ok := pw.messages(ana, id)["Heron "+string(l.kind)+" second"]; ok {
				t.Fatal("a copy the person deleted came back")
			}
			_ = second
			// The model's routes are closed to it.
			if a := pw.call(ana, "POST", "/api/v1/mailboxes/"+id+"/matches", `{"formula":`+aboutF+`,"ask_model":true}`); !strings.Contains(a.body, `"source_closed"`) {
				t.Fatalf("the model asked of a provider mailbox: %d %s", a.code, a.body)
			}
			// The grant breaks: the person is told once, and connecting
			// again mends it.
			heal := l.brk()
			devAhead.Add(int64(2 * time.Hour))
			pw.until(t, 8, "the grant broken", func() bool {
				return pw.mailboxState(ana, id) == contracts.MailboxNeedsReauth
			})
			told++
			for i := 0; pw.outboxHas("ana@example.org", "Permaily can't read one of your mailboxes") < told && i < 300; i++ {
				time.Sleep(100 * time.Millisecond)
			}
			if n := pw.outboxHas("ana@example.org", "Permaily can't read one of your mailboxes"); n != told {
				t.Fatalf("%s: told %d times of %d breaks (the queue: %+v)", l.kind, n, told, *pw.p.notices.status())
			}
			heal()
			if again := l.connect(id); again != id {
				t.Fatalf("connecting again: sent to %s", again)
			}
			l.add("Heron "+string(l.kind)+" after", devClock())
			pw.until(t, 8, "read again after the repair", has("Heron "+string(l.kind)+" after"))
			// Disconnected, with a fresh proof.
			pw.confirm(ana, "ana@example.org")
			if a := pw.call(ana, "DELETE", "/api/v1/mailboxes/"+id, ""); a.code >= 300 {
				t.Fatalf("disconnect: %d %s", a.code, a.body)
			}
		}()
	}
	// T205's composed half: each kind's notices, sent through the queue and
	// SES's place in dev mode, name its kind and, once it is disconnected,
	// where to remove Permaily's access at the provider.
	for _, subject := range []string{
		"A Gmail mailbox was added to your Permaily account", "An IMAP mailbox was added to your Permaily account", "An Outlook mailbox was added to your Permaily account",
		"A Gmail mailbox was disconnected from your Permaily account", "An IMAP mailbox was disconnected from your Permaily account",
		"An Outlook mailbox was disconnected from your Permaily account",
	} {
		for i := 0; pw.outboxHas("ana@example.org", subject) == 0 && i < 100; i++ {
			time.Sleep(50 * time.Millisecond)
		}
		if n := pw.outboxHas("ana@example.org", subject); n != 1 {
			t.Errorf("%q sent %d times", subject, n)
		}
	}
	var sent []struct{ To, Subject, Text string }
	_ = json.Unmarshal([]byte(pw.call(pw.browser(), "GET", "/dev/outbox", "").body), &sent)
	for _, m := range sent {
		if m.Subject == "An Outlook mailbox was disconnected from your Permaily account" &&
			(!strings.Contains(m.Text, "account.live.com/consent/Manage") || !strings.Contains(m.Text, "myapps.microsoft.com") || !strings.Contains(m.Text, "password doesn't remove it")) {
			t.Errorf("Outlook's disconnect: %s", m.Text)
		}
	}
	for _, a := range w.proxy.authorities() {
		if _, ok := w.proxy.upstreams[a]; !ok {
			t.Errorf("a CONNECT to %s", a)
		}
	}
	out := pw.logs.String()
	for _, secret := range []string{gmailtest.AccessToken, graphtest.AccessToken, imaptest.Password, "played-refresh", "osprey", "Heron", "ana@example.org", account, w.google.Sub} {
		if strings.Contains(out, secret) {
			t.Fatalf("the log holds %q", secret)
		}
	}
}

// T68 (ADR 0042, E2), as far as it goes without a staging instance: an
// open image's Gmail and IMAP mailboxes, imported, the Gmail grant broken
// while the mail system is down, so its notice is queued and not sent; a
// rollback to the dormant image over the same storage, the open one
// stopped, which composes no engine, polls and connects nothing and
// reaches no provider, while the person still lists, reads, downloads and
// deletes their copies. The notice waits there, neither sent nor refused,
// and the IMAP mailbox the person removes leaves no schedule entry (the
// code review of #314). Then forward again to an open image, whose engine
// goes on from where the first left: the notice sent once, the grant
// mended by connecting again, nothing lost or rewritten, the copy deleted
// while dormant not copied again, new mail copied. Last, back to dormant,
// where the person deletes their account: a scan of the storage then finds
// nothing of it.
func TestT68RollbackAndForward(t *testing.T) {
	ctx := context.Background()
	w := newPlayedWorld(t)
	a := w.start(t, nil, w.lifeProviders())
	w.setSecrets(t, a, false)
	w.auth.Redirect = fmt.Sprintf("https://app.permaily.test:%d%s", a.cfg.port, httpapi.MailConnectCallback)
	ana, account := a.signUp("ana@example.org")
	at := devClock().Add(-3 * 24 * time.Hour)
	w.gm.Add(t, rawMail("Kept gmail", "kept", at), at)
	w.gm.Add(t, rawMail("Deleted gmail", "deleted while dormant", at), at)
	w.im.AddTo("INBOX", rawMail("Kept imap", "kept", at), at)
	gmailBox := a.connectOAuth(t, w, ana, contracts.MailboxGmail, w.google, "")
	var imapBox contracts.Mailbox
	a.decode(a.call(ana, "POST", "/api/v1/mailboxes/connect/imap",
		`{"host":"fastmail","username":"`+imaptest.Username+`","app_password":"`+imaptest.Password+`","history_days":30,"label":"imap"}`), 201, &imapBox)
	a.until(t, 12, "both imported", func() bool {
		return len(a.messages(ana, gmailBox)) == 2 && len(a.messages(ana, imapBox.ID)) == 1
	})
	before := map[string]map[string]string{gmailBox: a.messages(ana, gmailBox), imapBox.ID: a.messages(ana, imapBox.ID)}
	mem := a.shared.mem
	scheduled := func(id string) bool {
		_, err := mem.GetEntry(ctx, providersync.SchedulePartition(id), id)
		return err == nil
	}
	if !scheduled(gmailBox) || !scheduled(imapBox.ID) {
		t.Fatal("the open image scheduled no poll")
	}

	// The Gmail grant breaks while the mail system is down: its notice is
	// queued, its first attempt fails, and the grant is written noticed.
	const told = "Permaily can't read one of your mailboxes"
	devMailDown.Store(true)
	defer devMailDown.Store(false)
	failed := a.p.notices.status().Failed
	w.auth.Fault = func(kind contracts.MailboxKind, leg string) *oauthtest.Answer {
		if kind == contracts.MailboxGmail && leg == oauthtest.LegRefresh {
			return &oauthtest.Answer{Status: http.StatusBadRequest, Body: `{"error":"invalid_grant"}`}
		}
		return nil
	}
	devAhead.Add(int64(2 * time.Hour))
	a.until(t, 8, "the grant broken", func() bool { return a.mailboxState(ana, gmailBox) == contracts.MailboxNeedsReauth })
	waitFor(t, "the notice's first attempt to fail", func() bool { return a.p.notices.status().Failed > failed })
	w.auth.Fault = nil
	a.stop(t)
	devMailDown.Store(false)

	d := startProviders(t, a.shared, imageProviders(t), nil)
	if d.p.providers.sync != nil {
		t.Fatal("the dormant image composed an engine")
	}
	del := before[gmailBox]["Deleted gmail"]
	if r := d.call(ana, "DELETE", "/api/v1/mailboxes/"+gmailBox+"/messages/"+del, ""); r.code >= 300 {
		t.Fatalf("delete while dormant: %d %s", r.code, r.body)
	}
	for _, id := range []string{gmailBox, imapBox.ID} {
		if st := d.mailboxState(ana, id); st != contracts.MailboxProviderOff && (id != gmailBox || st != contracts.MailboxNeedsReauth) {
			t.Errorf("%s while dormant: %s", id, st)
		}
		for _, m := range d.messages(ana, id) {
			if r := d.call(ana, "GET", "/api/v1/mailboxes/"+id+"/messages/"+m+"/raw", ""); r.code != 200 {
				t.Errorf("a download while dormant: %d", r.code)
			}
		}
	}
	if r := d.call(ana, "POST", "/api/v1/mailboxes/connect/start", `{"provider":"gmail","history_days":30,"label":"x"}`); !strings.Contains(r.body, "providers_closed") {
		t.Fatalf("connecting while dormant: %s", r.body)
	}
	// The notice waits: the dormant queue's passes try it, with no engine
	// to check it, and neither send nor refuse it.
	for range 3 {
		devAhead.Add(int64(notices.RetryMax))
		if err := d.p.notices.svc.Drain(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if st := d.p.notices.status(); d.outboxHas("ana@example.org", told) != 0 || st.Refused != 0 || st.Dropped != 0 || st.Failed < 3 {
		t.Fatalf("the notice while dormant: sent %d, %+v", d.outboxHas("ana@example.org", told), st)
	}
	// The IMAP mailbox removed while dormant leaves no schedule entry.
	d.confirm(ana, "ana@example.org")
	if r := d.call(ana, "DELETE", "/api/v1/mailboxes/"+imapBox.ID, ""); r.code >= 300 {
		t.Fatalf("removing a mailbox while dormant: %d %s", r.code, r.body)
	}
	devAhead.Add(int64(mailboxes.SweepGrace + time.Minute))
	for range 2 {
		if err := d.p.mailboxes.Sweep(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if scheduled(imapBox.ID) {
		t.Fatal("the schedule entry of a mailbox removed while dormant stayed")
	}
	if !scheduled(gmailBox) {
		t.Fatal("the dormant image deleted the schedule of a mailbox it kept")
	}
	if d.dials.count() != 0 {
		t.Fatalf("the dormant image dialled %d times", d.dials.count())
	}
	d.stop(t)

	b := w.start(t, a.shared, w.lifeProviders())
	w.auth.Redirect = fmt.Sprintf("https://app.permaily.test:%d%s", b.cfg.port, httpapi.MailConnectCallback)
	// The notice, checked by the open image's engine, is sent once.
	for range 2 {
		if err := b.p.notices.svc.Drain(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if n := b.outboxHas("ana@example.org", told); n != 1 {
		t.Fatalf("the notice queued before the rollback was sent %d times going forward", n)
	}
	// Connecting again mends the grant.
	if again := b.connectOAuth(t, w, ana, contracts.MailboxGmail, w.google, gmailBox); again != gmailBox {
		t.Fatalf("connecting again: sent to %s", again)
	}
	now := devClock()
	w.gm.Add(t, rawMail("After gmail", "after", now), now)
	b.until(t, 12, "new mail copied after going forward", func() bool {
		_, g := b.messages(ana, gmailBox)["After gmail"]
		return g
	})
	for range 3 {
		b.poll(t)
	}
	after := b.messages(ana, gmailBox)
	if _, ok := after["Deleted gmail"]; ok {
		t.Fatal("the copy deleted while dormant was copied again")
	}
	if after["Kept gmail"] != before[gmailBox]["Kept gmail"] {
		t.Fatalf("a copy was lost or rewritten: %v, before %v", after, before[gmailBox])
	}
	if scheduled(imapBox.ID) || b.outboxHas("ana@example.org", told) != 1 {
		t.Fatal("going forward scheduled the removed mailbox again, or told again")
	}
	b.stop(t)

	// Back to dormant, where the person deletes their account: nothing of
	// it is left in the storage once its day came and the sweep ran.
	e := startProviders(t, a.shared, imageProviders(t), nil)
	e.confirm(ana, "ana@example.org")
	if r := e.call(ana, "POST", "/api/v1/account/delete", ""); r.code != 200 || !strings.Contains(r.body, `"state":"closing"`) {
		t.Fatalf("deleting the account while dormant: %d %s", r.code, r.body)
	}
	devAhead.Add(int64(7*24*time.Hour + time.Minute))
	operator := "https://api.permaily.test/v1/admin/accounts/" + account
	for i := 0; e.call(e.browser(), "GET", operator, "").code != 404; i++ {
		if i > 100 {
			t.Fatal("the dormant image did not remove the account when its day came")
		}
		time.Sleep(100 * time.Millisecond)
	}
	devAhead.Add(int64(mailboxes.SweepGrace + time.Minute))
	for range 2 {
		if err := e.p.mailboxes.Sweep(ctx); err != nil {
			t.Fatal(err)
		}
	}
	// The account's removal deletes once more what a write under way may
	// have left (ADR 0030): its receipts and connections, twenty minutes on.
	devAhead.Add(int64(time.Hour))
	for i := 0; ; i++ {
		var left []string
		for _, l := range leftOf(t, a.shared, account, gmailBox, imapBox.ID) {
			switch {
			case l.record && strings.HasPrefix(l.name, "mailboxes-"+account+"@"):
				// ADR 0026: a removed account's record is its closed list,
				// kept for good, naming the account and no mailbox.
				if r, err := mem.GetRecord(ctx, l.name); err != nil || strings.Contains(string(r.Value), gmailBox) || strings.Contains(string(r.Value), imapBox.ID) {
					left = append(left, "a closed list naming a mailbox: "+l.name)
				}
			case strings.HasPrefix(l.name, providersync.PartitionDue) && !l.expires.IsZero() && l.expires.Before(devClock().Add(providersync.DueLife)):
				// A due minute expires (ADR 0042, G13), as it does after an
				// open image's Unschedule.
			default:
				left = append(left, l.String())
			}
		}
		if len(left) == 0 {
			break
		}
		if i > 100 {
			t.Fatalf("the storage still holds the deleted account's:\n%s", strings.Join(left, "\n"))
		}
		time.Sleep(100 * time.Millisecond)
	}
	if e.dials.count() != 0 {
		t.Fatalf("the dormant image dialled %d times", e.dials.count())
	}
}

// leftover is what leftOf found: an entry (its partition and key) or a
// record, or a mailbox's item or messages.
type leftover struct {
	record  bool
	name    string
	expires time.Time
}

func (l leftover) String() string {
	if l.expires.IsZero() {
		return l.name
	}
	return fmt.Sprintf("%s (expires %s)", l.name, l.expires.Format(time.RFC3339))
}

// leftOf scans dev mode's storage for what names any of ids (an account's
// and its mailboxes' identifiers, with or without their prefix): entries,
// records, and the mailboxes' items and messages. Values are sealed, so
// what names them is their partitions, keys and record names. The anchored
// commits are not scanned: ADR 0026 keeps their names and hashes for the
// lock period.
func leftOf(t *testing.T, s *devStorage, ids ...string) []leftover {
	t.Helper()
	var names []string
	for _, id := range ids {
		names = append(names, id, id[strings.IndexByte(id, '_')+1:])
	}
	holds := func(v string) bool {
		for _, n := range names {
			if strings.Contains(v, n) {
				return true
			}
		}
		return false
	}
	var left []leftover
	for _, e := range s.mem.AllEntries() {
		if holds(e.Partition) || holds(e.Key) {
			left = append(left, leftover{name: e.Partition + " " + e.Key, expires: e.ExpiresAt})
		}
	}
	for _, r := range s.mem.RecordNames() {
		if holds(r) {
			left = append(left, leftover{record: true, name: r})
		}
	}
	for _, id := range ids[1:] {
		if m, err := s.mem.GetMailbox(context.Background(), id); err == nil && m != nil {
			left = append(left, leftover{name: "the item of " + id})
		}
		if msgs, err := s.mem.ListMessages(context.Background(), id, 100, ""); err == nil && len(msgs) > 0 {
			left = append(left, leftover{name: fmt.Sprintf("%d messages of %s", len(msgs), id)})
		}
	}
	return left
}

// bigMail is a message of about size bytes of text.
func bigMail(subject string, size int, at time.Time) []byte {
	line := strings.Repeat("The osprey ledger, line of text. ", 2) + "\r\n"
	var b strings.Builder
	b.WriteString("From: Kestrel <kestrel@played.example>\r\nTo: osprey@played.example\r\nSubject: " + subject +
		"\r\nDate: " + at.Format(time.RFC1123Z) + "\r\nContent-Type: text/plain\r\n\r\n")
	for b.Len() < size {
		b.WriteString(line)
	}
	return []byte(b.String())
}

// T146 and T81, as far as they go on this machine (the enclave's own
// figures come from staging): the composed service's heap while two raw
// imports of 20 MiB (a Gmail mailbox and an IMAP one, of two accounts, so
// both run at once) are read through the real egress and stored beside an
// SMTP delivery of 20 MiB, sampled every 5 ms; its growth over the idle
// heap stays within what the record sizes for them: two raw imports' class
// (73 MiB each), a poll's pages for each (16 MiB), and a held message's
// three times its size (ADR 0026, "Admission"), with what the played
// servers in the same process hold to answer them.
func TestT146ThePeakThroughTheComposedImage(t *testing.T) {
	const size = 20 << 20
	w := newPlayedWorld(t)
	pw := w.start(t, nil, w.lifeProviders())
	w.setSecrets(t, pw, false)
	w.auth.Redirect = fmt.Sprintf("https://app.permaily.test:%d%s", pw.cfg.port, httpapi.MailConnectCallback)
	ana, _ := pw.signUp("ana@example.org")
	bea, _ := pw.signUp("bea@example.org")
	at := devClock().Add(-2 * 24 * time.Hour)
	w.gm.Add(t, bigMail("Big gmail", size, at), at)
	w.im.AddTo("INBOX", bigMail("Big imap", size, at), at)
	var fwd contracts.Mailbox
	pw.decode(pw.call(ana, "POST", "/api/v1/mailboxes", `{"label":"Forwarded"}`), 201, &fwd)
	gmailBox := pw.connectOAuth(t, w, ana, contracts.MailboxGmail, w.google, "")
	var imapBox contracts.Mailbox
	pw.decode(pw.call(bea, "POST", "/api/v1/mailboxes/connect/imap",
		`{"host":"fastmail","username":"`+imaptest.Username+`","app_password":"`+imaptest.Password+`","history_days":30,"label":"imap"}`), 201, &imapBox)

	forwarded := string(bigMail("Big forwarded", size, devClock()))
	// What is live, not what waits for a collection: the collector runs
	// at a tenth of the heap's growth meanwhile, as GOMEMLIMIT makes it run
	// near the image's bound.
	defer debug.SetGCPercent(debug.SetGCPercent(10))
	runtime.GC()
	var base runtime.MemStats
	runtime.ReadMemStats(&base)
	var peak atomic.Uint64
	stop := make(chan struct{})
	sampled := make(chan struct{})
	go func() {
		defer close(sampled)
		var m runtime.MemStats
		for {
			select {
			case <-stop:
				return
			case <-time.After(5 * time.Millisecond):
			}
			runtime.ReadMemStats(&m)
			for p := peak.Load(); m.HeapInuse > p && !peak.CompareAndSwap(p, m.HeapInuse); p = peak.Load() {
			}
		}
	}()
	smtpDone := make(chan struct{})
	go func() {
		defer close(smtpDone)
		pw.send(forwarded, fwd.Address)
	}()
	start := time.Now()
	pw.until(t, 12, "both big messages imported", func() bool {
		_, g := pw.messages(ana, gmailBox)["Big gmail"]
		_, i := pw.messages(bea, imapBox.ID)["Big imap"]
		return g && i
	})
	<-smtpDone
	took := time.Since(start)
	close(stop)
	<-sampled
	growth := int64(peak.Load()) - int64(base.HeapInuse)
	const mib = 1 << 20
	// What the record sizes for the enclave's side, and what the played
	// servers in this same process hold to answer (Gmail's raw message as
	// base64 in JSON, IMAP's literal, the SMTP client's dot-encoding): at
	// most three times a message's size, beside it. The enclave's own
	// figures, alone, come from staging (T81).
	record := int64(providersync.RawImports*providersync.RawImportBytes + 2*providersync.PageBytes + 3*25*mib)
	bound := record + 3*size
	t.Logf("idle heap %d MiB, peak %d MiB, growth %d MiB (the record's %d MiB for the enclave, %d MiB with the played servers), two imports beside an SMTP delivery in %s",
		base.HeapInuse/mib, peak.Load()/mib, growth/mib, record/mib, bound/mib, took.Round(time.Millisecond))
	if !raceOn && growth > bound {
		t.Fatalf("the heap grew %d MiB, past the %d MiB the record sizes with the played servers", growth/mib, bound/mib)
	}
	if n := pw.engine(t).Pool().RawMade(); n > providersync.RawImports {
		t.Fatalf("%d bodies' buffers made", n)
	}
	// After the imports only the egress's idle connections hold theirs
	// (one an origin, kept until they close).
	pool := pw.engine(t).Pool()
	conns, _ := pool.Held(providersync.ClassConnection)
	if n, bytes := pool.Held(providersync.ClassRaw); n != 0 || bytes != int64(conns)*providersync.ConnectionBytes || conns > 3 {
		t.Fatalf("after the imports: %d raw reservations, %d connections, %d bytes held", n, conns, bytes)
	}
}
