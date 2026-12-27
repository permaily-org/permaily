//go:build dev

package main

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/smtp"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/domain"
	"github.com/permaily-org/permaily/internal/msgauth"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/egress"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
)

// The world of the composed image's tests of providers (ADR 0042, pull
// request 9): one dev enclave run as the image runs, over a storage a
// test may hand to the next (a rollback), with dev mode's provider egress
// counting every dial, and the helpers a person's browser and the
// operator use.

const provAdmin = "pma_providers_e2e_token"

// countingDial is dev mode's provider egress in these tests: it counts
// every dial and reaches nothing.
type countingDial struct {
	mu    sync.Mutex
	dials int
	// next, when set, is where a dial goes on to: the played providers.
	next egress.Dial
}

func (d *countingDial) dial(ctx context.Context) (net.Conn, error) {
	d.mu.Lock()
	d.dials++
	d.mu.Unlock()
	if d.next != nil {
		return d.next(ctx)
	}
	return nil, errNoProvider
}

// lifeMailProvider, when a test sets it, is the next enclave's provider
// egress (the played providers), its dials counted.
var lifeMailProvider *devMailProvider

func (d *countingDial) count() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.dials
}

type provWorld struct {
	t      *testing.T
	cfg    config
	shared *devStorage
	logs   *lockedBuffer
	p      *platform
	dials  *countingDial
	// ran is closed once the enclave's run returned (stop).
	ran chan struct{}
	// headers are put before every message connectProvider imports.
	headers string
}

// startProvidersWith runs one dev enclave with pc over a new storage,
// DKIM's lookups told to asked and answered with no record.
func startProvidersWith(t *testing.T, pc providers.Config, asked func(name string)) *provWorld {
	t.Helper()
	w := startProvidersLookup(t, nil, pc, func(_ context.Context, name string) ([]string, error) {
		asked(name)
		return nil, errors.New("no record")
	})
	return w
}

// startProviders runs one dev enclave with pc over shared (a new storage
// when nil); setup may change its configuration.
func startProviders(t *testing.T, shared *devStorage, pc providers.Config, setup func(*config)) *provWorld {
	t.Helper()
	return startProvidersLookup(t, shared, pc, nil, setup)
}

// startProvidersLookup is startProviders with DKIM's lookup (nil: the
// system's).
func startProvidersLookup(t *testing.T, shared *devStorage, pc providers.Config, lookup msgauth.LookupTXT, setups ...func(*config)) *provWorld {
	t.Helper()
	if shared == nil {
		var err error
		if shared, err = newDevStorage(); err != nil {
			t.Fatal(err)
		}
	}
	devShared.Store(shared)
	t.Cleanup(func() { devShared.Store(nil) })
	dials := &countingDial{}
	mp := &devMailProvider{dial: dials.dial, lookup: lookup}
	if lifeMailProvider != nil {
		dials.next = lifeMailProvider.dial
		mp.roots, mp.imapHosts, mp.clock = lifeMailProvider.roots, lifeMailProvider.imapHosts, lifeMailProvider.clock
	}
	devMailProviders.Store(mp)
	t.Cleanup(func() { devMailProviders.Store(nil) })
	sum := sha256.Sum256([]byte(provAdmin))
	cfg := config{
		domain: "permaily.test", acmeDirectory: "unused", port: freePort(t), smtpPort: freePort(t), mtaSTSMode: "testing",
		adminTokenSHA256: hex.EncodeToString(sum[:]), providers: pc, clientPort: 8443,
		// The poller's passes are the test's (engine).
		providersManual: true,
		model:           modelConfig{organization: "org-prov-7f3a", project: "proj-prov-7f3a"},
	}
	for _, setup := range setups {
		if setup != nil {
			setup(&cfg)
		}
	}
	w := &provWorld{t: t, cfg: cfg, shared: shared, logs: &lockedBuffer{}, dials: dials, ran: make(chan struct{})}
	before := len(devPlatforms.all())
	go func() {
		defer close(w.ran)
		_ = run(cfg, slog.New(slog.NewJSONHandler(w.logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	}()
	for i := 0; ; i++ {
		if ps := devPlatforms.all(); len(ps) > before {
			w.p = ps[len(ps)-1]
			break
		}
		if i > 500 {
			t.Fatal("the enclave did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	return w
}

// stop ends the enclave as SIGTERM ends the image, and waits for its run
// to return: what a release does to the instance before it.
func (w *provWorld) stop(t *testing.T) {
	t.Helper()
	w.p.stop()
	select {
	case <-w.ran:
	case <-time.After(30 * time.Second):
		t.Fatal("the enclave did not stop")
	}
}

type provBrowser struct{ jar http.CookieJar }

func (w *provWorld) browser() provBrowser { jar, _ := cookiejar.New(nil); return provBrowser{jar} }

// call asks the enclave as the app's own page does (a path of the app's
// host), or as the operator (an https:// address of the api host, with the
// admin token).
func (w *provWorld) call(b provBrowser, method, path, body string) mailAnswer {
	w.t.Helper()
	const app = "https://app.permaily.test"
	client := &http.Client{Jar: b.jar, Transport: &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // dev mode self-signed certificate
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", fmt.Sprintf("127.0.0.1:%d", w.cfg.port))
		},
	}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	url := app + path
	if strings.HasPrefix(path, "https://") {
		url = path
	}
	var res *http.Response
	var err error
	for range 50 {
		req, _ := http.NewRequest(method, url, strings.NewReader(body))
		if strings.HasPrefix(url, app) {
			req.Header.Set("Sec-Fetch-Site", "same-origin")
			if method != http.MethodGet {
				req.Header.Set("Origin", app)
				req.Header.Set("Content-Type", "application/json")
			}
		}
		if strings.HasPrefix(url, "https://api.") {
			req.Header.Set("Authorization", "Bearer "+provAdmin)
		}
		if res, err = client.Do(req); err == nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err != nil {
		w.t.Fatal(err)
	}
	defer res.Body.Close()
	out, _ := io.ReadAll(res.Body)
	return mailAnswer{code: res.StatusCode, header: res.Header, body: string(out)}
}

func (w *provWorld) decode(a mailAnswer, status int, v any) {
	w.t.Helper()
	if a.code != status || (v != nil && json.Unmarshal([]byte(a.body), v) != nil) {
		w.t.Fatalf("%d %s, want %d", a.code, a.body, status)
	}
}

var provSixDigits = regexp.MustCompile(`\n    (\d{6})\n`)

// outboxCode waits for the message to the address with the subject whose
// text names attempt, and returns its code.
func (w *provWorld) outboxCode(to, subject, attempt string) string {
	w.t.Helper()
	for range 50 {
		var out []struct{ To, Subject, Text string }
		_ = json.Unmarshal([]byte(w.call(w.browser(), "GET", "/dev/outbox", "").body), &out)
		// The newest first: a code asked again is the one that counts.
		for i := len(out) - 1; i >= 0; i-- {
			m := out[i]
			if g := provSixDigits.FindStringSubmatch(m.Text); g != nil && m.To == to && m.Subject == subject && strings.Contains(m.Text, attempt) {
				return g[1]
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	w.t.Fatalf("no message %q", subject)
	return ""
}

// signUp signs a person up by invitation and answers their browser and
// their account.
func (w *provWorld) signUp(address string) (provBrowser, string) {
	w.t.Helper()
	b := w.browser()
	var made struct{ Invitations []string }
	w.decode(w.call(b, "POST", "https://api.permaily.test/v1/admin/invitations", `{"count":1}`), 200, &made)
	var started struct{ Attempt string }
	w.decode(w.call(b, "POST", "/api/v1/auth/email/start", `{"address":"`+address+`","invitation":"`+made.Invitations[0]+`","terms":"`+domain.TermsVersion+`"}`), 200, &started)
	w.decode(w.call(b, "POST", "/api/v1/auth/email/finish", `{"attempt":"`+started.Attempt+`","code":"`+w.outboxCode(address, "Sign in to Permaily", started.Attempt)+`"}`), 200, nil)
	var me contracts.Me
	w.decode(w.call(b, "GET", "/api/v1/me", ""), 200, &me)
	return b, me.Account.ID
}

// confirm gives the browser a fresh proof, by a code by mail.
func (w *provWorld) confirm(b provBrowser, address string) {
	w.t.Helper()
	var c struct{ Attempt string }
	w.decode(w.call(b, "POST", "/api/v1/auth/confirm/email/start", ""), 200, &c)
	w.decode(w.call(b, "POST", "/api/v1/auth/confirm/email/finish", `{"attempt":"`+c.Attempt+`","code":"`+w.outboxCode(address, "Confirm it is you on Permaily", "")+`"}`), 200, nil)
}

// send sends raw to rcpts over SMTP with STARTTLS.
func (w *provWorld) send(raw string, rcpts ...string) {
	w.t.Helper()
	var c *smtp.Client
	var err error
	for range 50 {
		if c, err = smtp.Dial(fmt.Sprintf("127.0.0.1:%d", w.cfg.smtpPort)); err == nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err != nil {
		w.t.Fatal(err)
	}
	defer c.Close()
	if err := c.StartTLS(&tls.Config{InsecureSkipVerify: true}); err != nil { //nolint:gosec // dev mode self-signed certificate
		w.t.Fatal(err)
	}
	if err := c.Mail("sender@example.net"); err != nil {
		w.t.Fatal(err)
	}
	for _, r := range rcpts {
		if err := c.Rcpt(r); err != nil {
			w.t.Fatal(err)
		}
	}
	wc, err := c.Data()
	if err != nil {
		w.t.Fatal(err)
	}
	_, _ = io.WriteString(wc, raw)
	if err := wc.Close(); err != nil {
		w.t.Fatal(err)
	}
	_ = c.Quit()
}

// provSubject is a provider account of kind.
func provSubject(kind contracts.MailboxKind) providers.Subject {
	switch kind {
	case contracts.MailboxIMAP:
		return providers.Subject{Kind: kind, Host: "fastmail", ID: "osprey@fastmail.com"}
	case contracts.MailboxOutlook:
		return providers.Subject{Kind: kind, Tenant: "9188040d-6c67-4c5b-b112-36a304b66dad", Object: "00000000-0000-0000-66f3-3332eca7ea81"}
	}
	return providers.Subject{Kind: kind, ID: "110248495921238986420"}
}

// connectProvider makes a provider mailbox of kind for account through the
// mailboxes service the image composed, as the connect routes do once a
// trip's checks passed, and imports one message with subject and text into
// it: what a dormant image meets after a rollback, and what an open image
// in a test holds.
func (w *provWorld) connectProvider(account string, kind contracts.MailboxKind, subject, text string) (mailbox, message string) {
	w.t.Helper()
	ctx := context.Background()
	s := provSubject(kind)
	g := mailboxes.Grant{Kind: kind, Subject: s, GrantedAt: devClock(), State: mailboxes.GrantOK}
	switch kind {
	case contracts.MailboxIMAP:
		g.IMAP = &providers.IMAPAccount{Host: s.Host, Username: s.ID, AppPassword: providers.NewSecret("osprey-app-password-c1d2")}
	case contracts.MailboxOutlook:
		g.RefreshToken, g.Scopes = providers.NewSecret("M.C5_BAY.osprey-refresh-token-77aa"), []string{"mail.read"}
	default:
		g.RefreshToken, g.Scopes = providers.NewSecret("1//0osprey-refresh-token-91c4"), []string{"https://www.googleapis.com/auth/gmail.readonly"}
	}
	n := mailboxes.NewProvider{Kind: kind, Subject: s, Display: "osprey@provider.example", HistoryDays: 30, Label: "From " + string(kind), Grant: g,
		Standing: func(context.Context) error { return nil }}
	if kind == contracts.MailboxGmail {
		n.Baseline = func(context.Context) (uint64, error) { return 4242, nil }
	}
	m, err := w.p.mailboxes.ConnectProvider(ctx, mailboxes.Caller{Account: account}, n)
	if err != nil {
		w.t.Fatalf("connect %s: %v", kind, err)
	}
	b, err := w.p.mailboxes.Importer().OpenProvider(ctx, m.ID)
	if err != nil {
		w.t.Fatal(err)
	}
	o := providers.Occurrence{Kind: kind, ID: "msg-" + string(kind) + "-1"}
	if kind == contracts.MailboxIMAP {
		o = providers.Occurrence{Kind: kind, Folder: "INBOX", UIDValidity: 7, UID: 1}
	}
	c, err := w.p.mailboxes.Importer().Claim(ctx, b, o)
	if err != nil || !c.MayImport() {
		w.t.Fatalf("claim: %+v %v", c, err)
	}
	raw := w.headers + "From: Kestrel <kestrel@provider.example>\r\nTo: osprey@provider.example\r\nSubject: " + subject + "\r\nDate: " + devClock().Format(time.RFC1123Z) +
		"\r\nMessage-ID: <" + string(kind) + "-1@provider.example>\r\nContent-Type: text/plain\r\n\r\n" + text + "\r\n"
	if err := w.p.mailboxes.Importer().Import(ctx, b, c, mailboxes.ImportMessage{Raw: []byte(raw), Origin: mailboxes.OriginLive, CheckedIn: "n1"}); err != nil {
		w.t.Fatalf("import: %v", err)
	}
	return m.ID, c.Message
}
