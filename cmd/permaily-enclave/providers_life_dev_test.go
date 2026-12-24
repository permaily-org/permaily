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
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/httpapi"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/gmail/gmailtest"
	"github.com/permaily-org/permaily/internal/providers/graph/graphtest"
	pimap "github.com/permaily-org/permaily/internal/providers/imap"
	"github.com/permaily-org/permaily/internal/providers/imap/imaptest"
	"github.com/permaily-org/permaily/internal/providers/oauth"
	"github.com/permaily-org/permaily/internal/providers/oauth/oauthtest"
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
		connect func(again string) string
		brk     func() (heal func())
	}
	lives := []kindLife{
		{
			kind: contracts.MailboxGmail,
			add:  func(s string, at time.Time) providers.Occurrence { return w.gm.Add(t, rawMail(s, "Text of "+s, at), at) },
			del:  func(o providers.Occurrence) { w.gm.Delete(t, o) },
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
			del: func(o providers.Occurrence) { w.im.Expunge(o) },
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
			del: func(o providers.Occurrence) { w.gr.Purge(o.ID) },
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
				t.Fatalf("%s: told %d times of %d breaks", l.kind, n, told)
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
