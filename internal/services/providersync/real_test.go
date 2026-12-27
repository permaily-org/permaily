package providersync_test

import (
	"bytes"
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/inbox"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/egress"
	"github.com/permaily-org/permaily/internal/providers/gmail"
	"github.com/permaily-org/permaily/internal/providers/gmail/gmailtest"
	"github.com/permaily-org/permaily/internal/providers/graph"
	"github.com/permaily-org/permaily/internal/providers/graph/graphtest"
	pimap "github.com/permaily-org/permaily/internal/providers/imap"
	"github.com/permaily-org/permaily/internal/providers/imap/imaptest"
	"github.com/permaily-org/permaily/internal/providers/providerstest"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/services/providersync"
)

// played is one kind's played server reached by its real adapter through
// the real egress (its policy as the image compiles it, its transport or
// IMAP dialer, a CONNECT proxy played on a pipe): what pull request 9
// composes, with the played server in place of the provider.
type played struct {
	kind    contracts.MailboxKind
	adapter providers.Adapter
	box     providerstest.Mailbox
	gm      *gmailtest.Server
	gr      *graphtest.Server
	im      *imaptest.Server
	// imapDial is the IMAP adapter's dial, to build it again with another
	// bound (withIMAPBound).
	imapDial pimap.Dial
	// down makes the proxy refuse every tunnel: the provider unreachable
	// (setDown closes the transport's idle connections, so none is reused).
	down      atomic.Bool
	closeIdle func()
	mu        sync.Mutex
	connects  []string
	refused   lockedLog
}

type lockedLog struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// realWorld is a world whose provider is the kind's played server, reached
// by the real adapter through the real egress.
func realWorld(t *testing.T, kind contracts.MailboxKind) *world {
	t.Helper()
	w := newWorld(t, kind)
	p := &played{kind: kind}
	var (
		policy    *egress.Policy
		err       error
		addr      string
		roots     *x509.CertPool
		authority string
	)
	switch kind {
	case contracts.MailboxGmail:
		p.gm = gmailtest.New(t)
		p.box, addr, roots, authority = p.gm, p.gm.Addr(), p.gm.Roots(), gmailtest.Host+":443"
		policy, err = egress.New(nil, false)
		w.tokens.token = gmailtest.AccessToken
	case contracts.MailboxOutlook:
		p.gr = graphtest.New(t)
		p.box, addr, roots, authority = p.gr, p.gr.Addr(), p.gr.Roots(), graphtest.Host+":443"
		policy, err = egress.New(nil, true)
		w.tokens.token = graphtest.AccessToken
	case contracts.MailboxIMAP:
		p.im = imaptest.New(t, imaptest.Options{SpecialUse: true, CondStore: true})
		p.box, addr, roots, authority = p.im, p.im.Addr(), p.im.Roots, imaptest.HostName+":993"
		policy, err = egress.New([]string{imaptest.HostName}, false)
	}
	if err != nil {
		t.Fatal(err)
	}
	cfg := egress.Config{Dial: p.proxy(addr), Roots: roots, Log: slog.New(slog.NewTextHandler(&p.refused, nil))}
	switch kind {
	case contracts.MailboxGmail:
		tr := policy.Transport(cfg)
		t.Cleanup(tr.CloseIdleConnections)
		p.closeIdle = tr.CloseIdleConnections
		a, err := gmail.New(func(token string) http.RoundTripper { return composed{tr.Bearer(token)} })
		if err != nil {
			t.Fatal(err)
		}
		p.adapter = a
	case contracts.MailboxOutlook:
		tr := policy.Transport(cfg)
		t.Cleanup(tr.CloseIdleConnections)
		p.closeIdle = tr.CloseIdleConnections
		p.adapter = graph.New(func(token string) http.RoundTripper { return composed{tr.Bearer(token)} })
	case contracts.MailboxIMAP:
		d := policy.IMAP(cfg)
		p.closeIdle = func() {}
		p.imapDial = d.Dial
		p.adapter = pimap.New(pimap.Config{Dial: d.Dial, Hosts: []pimap.Host{p.im.Host()}, Timeout: 10 * time.Second})
	}
	t.Cleanup(func() {
		// Nothing the adapter sent was refused by the egress except while
		// the proxy was down, and nothing was tunnelled anywhere else.
		for _, a := range p.authorities() {
			if a != authority {
				t.Errorf("a CONNECT to %q", a)
			}
		}
		if r := p.refused.String(); r != "" && !strings.Contains(r, "egress_refused") {
			t.Errorf("the egress logged: %s", r)
		}
	})
	w.st.Forbid(gmailtest.AccessToken, graphtest.AccessToken, imaptest.Password)
	w.real = p
	return w
}

func (p *played) setDown(down bool) {
	p.down.Store(down)
	p.closeIdle()
}

func (p *played) authorities() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.connects)
}

// proxy is the host's CONNECT proxy, played on a pipe: it records each
// CONNECT's authority and tunnels it to the played server, or refuses
// while the provider is down.
func (p *played) proxy(addr string) egress.Dial {
	return func(ctx context.Context) (net.Conn, error) {
		if p.down.Load() {
			return nil, errors.New("played proxy: unreachable")
		}
		client, server := net.Pipe()
		go func() {
			defer server.Close()
			var head []byte
			b := make([]byte, 1)
			for !bytes.HasSuffix(head, []byte("\r\n\r\n")) {
				if _, err := server.Read(b); err != nil || len(head) > 4096 {
					return
				}
				head = append(head, b[0])
			}
			line, _, _ := strings.Cut(string(head), "\r\n")
			p.mu.Lock()
			p.connects = append(p.connects, strings.TrimSuffix(strings.TrimPrefix(line, "CONNECT "), " HTTP/1.1"))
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

// composed is what pull request 9 composes the egress's Bearer with: its
// refusal and its answer past a bound given as the providers' failures.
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

// life is what a mailbox's owner does that the Mailbox interface does not
// name, as each kind's played server does it.
type life struct {
	// restore moves a message from spam back to the inbox.
	restore func(o providers.Occurrence) providers.Occurrence
	// file moves a message into another included place: a user label
	// without INBOX, a folder.
	file func(o providers.Occurrence) providers.Occurrence
	// folder delivers raw into a folder made for it, renames the folder,
	// and answers a func deleting it, which says whether its messages'
	// copies go (IMAP: the folder is gone; Graph: it moved under deleted
	// items, kept until deleted for good, choice 48) and a func deleting
	// them for good.
	folder func(raw []byte, date time.Time) (del func() bool, purge func())
	// breakGrant makes the provider refuse the grant; heal undoes it and
	// answers the reconnection's grant material.
	breakGrant func() (heal func() mailboxesReconnection)
	// throttle makes the next n requests answer the provider's throttle.
	throttle func(n int)
}

// mailboxesReconnection is a reconnection's secrets: a new refresh token, or
// IMAP's app password again.
type mailboxesReconnection struct {
	refresh, password string
}

func lifeOf(t *testing.T, w *world) life {
	p := w.real
	switch w.kind {
	case contracts.MailboxGmail:
		return life{
			restore: func(o providers.Occurrence) providers.Occurrence {
				p.gm.Relabel(o, []string{"INBOX"}, []string{"SPAM"})
				return o
			},
			file: func(o providers.Occurrence) providers.Occurrence {
				p.gm.Relabel(o, []string{"Label_7"}, []string{"INBOX"})
				return o
			},
			folder: func(raw []byte, date time.Time) (func() bool, func()) {
				// A label is made and a filter skips the inbox; renaming a
				// label changes no message; deleting it removes it from
				// every message, which stays in All Mail.
				o := p.gm.AddLabelled(raw, date, "Label_9", "UNREAD")
				return func() bool { p.gm.Relabel(o, nil, []string{"Label_9"}); return false }, func() { p.gm.Delete(t, o) }
			},
			breakGrant: func() func() mailboxesReconnection {
				p.gm.Configure(func(o *gmailtest.Options) {
					o.Hook = func(*http.Request) *gmailtest.Answer {
						a := gmailtest.ErrorAnswer(http.StatusUnauthorized, "global", "authError")
						return &a
					}
				})
				return func() mailboxesReconnection {
					p.gm.Configure(func(o *gmailtest.Options) { o.Hook = nil })
					return mailboxesReconnection{refresh: "1//reconnected"}
				}
			},
			throttle: func(n int) {
				var left atomic.Int32
				left.Store(int32(n))
				p.gm.Configure(func(o *gmailtest.Options) {
					o.Hook = func(*http.Request) *gmailtest.Answer {
						if left.Add(-1) < 0 {
							return nil
						}
						a := gmailtest.ErrorAnswer(http.StatusTooManyRequests, "usageLimits", "rateLimitExceeded")
						return &a
					}
				})
			},
		}
	case contracts.MailboxOutlook:
		return life{
			restore: func(o providers.Occurrence) providers.Occurrence {
				p.gr.Move(o.ID, "inbox")
				return o
			},
			file: func(o providers.Occurrence) providers.Occurrence {
				p.gr.Move(o.ID, p.gr.CreateFolder("inbox", "Filed"))
				return o
			},
			folder: func(raw []byte, date time.Time) (func() bool, func()) {
				f := p.gr.CreateFolder("msgfolderroot", "Clients")
				p.gr.Deliver(f, date, raw)
				p.gr.RenameFolder(f, "Customers")
				return func() bool {
					if err := p.gr.DeleteFolder(f); err != nil {
						t.Fatal(err)
					}
					return false
				}, p.gr.EmptyDeletedItems
			},
			breakGrant: func() func() mailboxesReconnection {
				p.gr.SetAccessToken("graphtest-another-token")
				return func() mailboxesReconnection {
					p.gr.SetAccessToken(graphtest.AccessToken)
					return mailboxesReconnection{refresh: "M.reconnected"}
				}
			},
			throttle: func(n int) {
				p.gr.Respond("", n, graphtest.Answer{Status: http.StatusTooManyRequests, Code: "TooManyRequests", RetryAfter: "3"})
			},
		}
	}
	return life{
		restore: func(o providers.Occurrence) providers.Occurrence { return p.im.Move(o, "INBOX") },
		file: func(o providers.Occurrence) providers.Occurrence {
			p.im.AddFolder("Filed", "")
			return p.im.Move(o, "Filed")
		},
		folder: func(raw []byte, date time.Time) (func() bool, func()) {
			// IMAP has no folder ids: a rename is, to a client that comes
			// back, a folder gone and another made with its messages.
			p.im.AddFolder("Clients", "")
			o := p.im.AddTo("Clients", raw, date)
			p.im.AddFolder("Customers", "")
			p.im.Move(o, "Customers")
			p.im.DeleteFolder("Clients")
			return func() bool { p.im.DeleteFolder("Customers"); return true }, func() {}
		},
		breakGrant: func() func() mailboxesReconnection {
			p.im.SetScript(func(c imaptest.Command) *imaptest.Reply {
				if c.Name == "LOGIN" || c.Name == "AUTHENTICATE" {
					return &imaptest.Reply{Raw: "{tag} NO [AUTHENTICATIONFAILED] played refusal\r\n"}
				}
				return nil
			})
			return func() mailboxesReconnection {
				p.im.SetScript(nil)
				return mailboxesReconnection{password: imaptest.Password}
			}
		},
		throttle: func(n int) {
			// IMAP has no throttle: a host that cannot log in now says
			// UNAVAILABLE.
			var left atomic.Int32
			left.Store(int32(n))
			p.im.SetScript(func(c imaptest.Command) *imaptest.Reply {
				if (c.Name == "LOGIN" || c.Name == "AUTHENTICATE") && left.Add(-1) >= 0 {
					return &imaptest.Reply{Raw: "{tag} NO [UNAVAILABLE] played refusal\r\n"}
				}
				return nil
			})
		},
	}
}

// holds is the message numbers the person holds a copy of, each as often
// as it is held, sorted; a copy of anything else fails the test.
func (w *world) holds(id string) []int {
	w.t.Helper()
	var out []int
	e := w.enclave()
	b := w.box(e, id)
	for _, m := range w.messages(id) {
		raw, err := inbox.NewReaderAt(w.st, w.clock.Now).Raw(bg, b.Box, m.ID)
		if err != nil {
			w.t.Fatalf("a copy that does not open: %v", err)
		}
		n := slices.IndexFunc(numbers, func(n int) bool { return bytes.HasSuffix(raw, providerstest.Message(n)) })
		if n < 0 {
			w.t.Fatalf("a copy of no message the played server was given: %q", raw)
		}
		out = append(out, numbers[n])
	}
	slices.Sort(out)
	return out
}

var numbers = func() []int {
	out := make([]int, 200)
	for i := range out {
		out[i] = i + 1
	}
	return out
}()

// calm polls a mailbox through presence checks and passes until nothing
// is left to do: three hours of the played clock, a poll each five minutes.
func (w *world) calm(e *enclave, id string) {
	w.t.Helper()
	for range 3 {
		w.settle(e, id, 4)
		w.clock.Advance(time.Hour)
	}
	w.settle(e, id, 4)
}

// A mailbox's whole life, for each kind, against its played server through
// the real adapter and the real egress: connecting with history, live
// mail, moves to spam and back, a move to another included place, a
// deletion, a lost position with mail added and deleted while lost, a
// folder made, renamed and deleted, a broken grant and connecting again, a
// throttled and an unreachable provider, and disconnecting. After each,
// what the person holds is what the played server holds in its included
// places (each kind's own rule for a deleted folder), each message once.
func TestALifeAgainstThePlayedServers(t *testing.T) {
	for _, kind := range []contracts.MailboxKind{contracts.MailboxGmail, contracts.MailboxOutlook, contracts.MailboxIMAP} {
		t.Run(string(kind), func(t *testing.T) {
			t.Parallel()
			w := realWorld(t, kind)
			l := lifeOf(t, w)
			box := w.real.box
			want := map[int]bool{}
			add := func(n int) providers.Occurrence {
				want[n] = true
				return box.Add(t, providerstest.Message(n), w.clock.Now())
			}
			check := func(when string) {
				t.Helper()
				var exp []int
				for n, ok := range want {
					if ok {
						exp = append(exp, n)
					}
				}
				slices.Sort(exp)
				if got := w.holds(w.realID); !slices.Equal(got, exp) {
					t.Fatalf("%s: the person holds %v, the played server %v", when, got, exp)
				}
			}

			// Connecting, with history: two in the inbox, one in spam.
			want[1], want[2] = true, true
			box.Add(t, providerstest.Message(1), w.clock.Now().Add(-48*time.Hour))
			o2 := box.Add(t, providerstest.Message(2), w.clock.Now().Add(-24*time.Hour))
			box.AddExcluded(t, providerstest.Message(3), w.clock.Now().Add(-24*time.Hour))
			a := w.enclave()
			w.fill()
			w.realID = w.connect(a)
			id := w.realID
			w.calm(a, id)
			check("connected")

			// Live mail.
			o4 := add(4)
			add(5)
			w.calm(a, id)
			check("live mail")

			// To spam and back, and filed elsewhere.
			o4 = box.Exclude(t, o4)
			want[4] = false
			w.calm(a, id)
			check("moved to spam")
			o4 = l.restore(o4)
			want[4] = true
			w.calm(a, id)
			check("restored")
			o4 = l.file(o4)
			w.calm(a, id)
			check("filed")

			// Deleted for good.
			box.Delete(t, o2)
			want[2] = false
			w.calm(a, id)
			check("deleted")

			// A lost position, mail added and deleted while it is lost.
			box.LosePosition(t)
			add(6)
			box.Delete(t, o4)
			want[4] = false
			w.calm(a, id)
			check("the position lost")

			// A folder made, renamed and deleted.
			want[7] = true
			del, purge := l.folder(providerstest.Message(7), w.clock.Now())
			w.calm(a, id)
			check("a folder made and renamed")
			if del() {
				want[7] = false
			}
			w.calm(a, id)
			check("the folder deleted")
			purge()
			want[7] = false
			w.calm(a, id)
			check("the folder's mail deleted for good")

			// A broken grant: nothing is lost while it is broken; mail that
			// came meanwhile arrives once connected again.
			heal := l.breakGrant()
			for range 4 {
				w.poll(a, id)
				w.clock.Advance(providersync.PollEvery)
			}
			if g := w.grantOf(a, id); g.State != mailboxes.GrantBroken {
				t.Fatalf("the grant is %q after the provider refused it", g.State)
			}
			add(8)
			w.calm(a, id)
			want[8] = false
			check("broken")
			want[8] = true
			r := heal()
			rc := mailboxes.Reconnection{Subject: w.subject(), Scopes: w.grant().Scopes, Standing: func(context.Context) error { return nil }}
			if r.refresh != "" {
				rc.RefreshToken = providers.NewSecret(r.refresh)
			} else {
				rc.AppPassword = providers.NewSecret(r.password)
			}
			if _, err := a.mb.ReconnectProvider(bg, caller(), id, rc); err != nil {
				t.Fatalf("reconnect: %v", err)
			}
			w.calm(a, id)
			check("connected again")

			// Throttled, then unreachable: nothing lost, and the mail that
			// came meanwhile arrives after.
			l.throttle(6)
			add(9)
			w.calm(a, id)
			check("throttled")
			w.real.setDown(true)
			add(10)
			for range 4 {
				w.poll(a, id)
				w.clock.Advance(providersync.PollEvery)
			}
			want[10] = false
			check("unreachable")
			want[10] = true
			w.real.setDown(false)
			w.calm(a, id)
			check("reachable again")

			// Disconnected: every copy deleted, nothing asked of the
			// provider after.
			must(t, a.mb.Disconnect(bg, caller(), id))
			w.sweptFully(a)
			sent := box.Requests()
			for range 3 {
				a.PollNow(bg, id)
				w.clock.Advance(providersync.PollEvery)
			}
			if n := len(w.messages(id)); n != 0 {
				t.Fatalf("%d copies left after disconnecting", n)
			}
			if box.Requests() != sent {
				t.Fatalf("%d requests after disconnecting", box.Requests()-sent)
			}
		})
	}
}

// F11 of the review of #310: Graph's discovery reads every folder's
// children, a request each; a mailbox of the widest and deepest shapes the
// record supports still copies its mail, within a bounded number of polls.
func TestF11WideAndDeepGraphMailboxesCopy(t *testing.T) {
	for name, shape := range map[string]func(s *graphtest.Server) string{
		// Sixty folders with a child each.
		"sixty with a child": func(s *graphtest.Server) string {
			last := ""
			for i := range 60 {
				p := s.CreateFolder("msgfolderroot", "P"+strconv.Itoa(i))
				last = s.CreateFolder(p, "C")
			}
			return last
		},
		// Two hundred folders less the well-known ones, eight deep.
		"two hundred, eight deep": func(s *graphtest.Server) string {
			last := ""
			for i := 0; i < 23; i++ {
				p := "msgfolderroot"
				for range 8 {
					p = s.CreateFolder(p, "D"+strconv.Itoa(i))
				}
				last = p
			}
			return last
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := realWorld(t, contracts.MailboxOutlook)
			w.history = 0
			deep := shape(w.real.gr)
			a := w.enclave()
			w.fill()
			id := w.connect(a)
			in := w.real.gr.Deliver("inbox", w.clock.Now(), providerstest.Message(1))
			there := w.real.gr.Deliver(deep, w.clock.Now(), providerstest.Message(2))
			polls := 0
			for ; polls < 48 && len(w.holds(id)) < 2; polls++ {
				w.poll(a, id)
				w.clock.Advance(providersync.PollEvery)
			}
			if got := w.holds(id); len(got) != 2 {
				t.Fatalf("after %d polls the person holds %v (%s, %s)", polls, got, in, there)
			}
			t.Logf("copied in %d polls, %d requests", polls, w.real.gr.Requests())
		})
	}
}

// G3: a Graph answering each request in 14 seconds: a step sends four,
// so the first walk of the folders (its listings and its nine lookups)
// spans steps, each cut by its deadline; what each read is kept, the walk
// completes, and the steps after it classify and claim the inbox's mail.
// (Copying it takes a fifth request in one step at that pace: the page,
// the body, the parent and its place; see the record.)
func TestG3ASlowWalkKeepsItsProgress(t *testing.T) {
	w := realWorld(t, contracts.MailboxOutlook)
	w.history = 0
	w.real.gr.OnRequest(func(graphtest.Request) { w.clock.Advance(14 * time.Second) })
	a := w.enclave()
	w.fill()
	id := w.connect(a)
	o := w.real.gr.Deliver("inbox", w.clock.Now(), providerstest.Message(1))
	polls := 0
	for ; polls < 10 && w.claim(a, id, providers.Occurrence{Kind: contracts.MailboxOutlook, ID: o}) == nil; polls++ {
		w.poll(a, id)
		if sc, err := a.ScheduleOf(bg, id); err == nil && sc.NextDue.After(w.clock.Now()) {
			w.clock.Advance(sc.NextDue.Sub(w.clock.Now()))
		}
	}
	if a.Counts()["folders_walked"] == 0 || w.claim(a, id, providers.Occurrence{Kind: contracts.MailboxOutlook, ID: o}) == nil {
		t.Fatalf("after %d polls at 14 seconds a request: counts %v", polls, a.Counts())
	}
	t.Logf("walked and claimed in %d polls", polls)
}

// G1: a walk that spans steps while a folder moves: F moves from A, whose
// children the refresh walk has not listed yet, to B, already read as
// having none; the walk ends without F. F is not retired for that: its
// place is read directly, it is there, and its position is kept, so a
// backdated message added to it later still comes through its delta (a
// new round would refuse it by its date).
func TestG1AFolderMovedDuringAWalkKeepsItsPosition(t *testing.T) {
	w := realWorld(t, contracts.MailboxOutlook)
	w.history = 0
	g := w.real.gr
	fb := g.CreateFolder("msgfolderroot", "B")
	fa := g.CreateFolder("msgfolderroot", "A")
	ff := g.CreateFolder(fa, "F")
	a := w.enclave()
	w.fill()
	id := w.connect(a)
	for range 6 {
		w.poll(a, id)
		w.clock.Advance(providersync.PollEvery)
	}
	hasCursor := func() bool {
		for _, c := range readFolds(w, a, id) {
			if c.FolderID == ff {
				return true
			}
		}
		return false
	}
	if !hasCursor() {
		t.Fatal("F has no cursor")
	}
	var armed atomic.Bool
	armed.Store(true)
	g.OnRequest(func(r graphtest.Request) {
		if r.Op == graphtest.OpChildFolders && r.Folder == fa && armed.CompareAndSwap(true, false) {
			if err := g.MoveFolder(ff, fb); err != nil {
				t.Error(err)
			}
		}
	})
	for polls := 0; polls < 24 && hasCursor(); polls++ {
		w.poll(a, id)
		w.clock.Advance(providersync.PollEvery)
	}
	if armed.Load() {
		t.Fatal("no walk listed A's children")
	}
	// New mail in it comes through its kept delta (a backdated one added
	// later is judged by its date since the eighth round's 49293 ruling,
	// as a round's would be).
	g.Deliver(ff, w.clock.Now(), providerstest.Message(1))
	for range 12 {
		w.poll(a, id)
		w.clock.Advance(providersync.PollEvery)
	}
	if got := w.holds(id); len(got) != 1 || !hasCursor() {
		t.Fatalf("new mail in the moved folder: the person holds %v, F's cursor kept %v", got, hasCursor())
	}
}

func TestReviewH2WideMailboxDiscoversNewFolders(t *testing.T) {
	w := realWorld(t, contracts.MailboxOutlook)
	w.history = 0
	g := w.real.gr
	for i := 0; i < 55; i++ {
		g.CreateFolder("msgfolderroot", fmt.Sprintf("C%d", i))
	}
	a := w.enclave()
	w.fill()
	id := w.connect(a)
	for i := 0; i < 12; i++ {
		w.poll(a, id)
		w.clock.Advance(providersync.PollEvery)
	}
	f := g.CreateFolder("msgfolderroot", "New")
	g.Deliver(f, w.clock.Now(), providerstest.Message(1))
	polls := 0
	for ; polls < 24 && len(w.holds(id)) == 0; polls++ {
		w.poll(a, id)
		w.clock.Advance(providersync.PollEvery)
	}
	if len(w.holds(id)) != 1 {
		t.Fatalf("new folder never discovered: counts %v", a.Counts())
	}
	t.Logf("a new folder's mail copied in %d polls", polls)
}

func TestReviewH7SlowGraphMustCopyItsLiveMessage(t *testing.T) {
	w := realWorld(t, contracts.MailboxOutlook)
	w.history = 0
	w.real.gr.OnRequest(func(graphtest.Request) { w.clock.Advance(14 * time.Second) })
	a := w.enclave()
	w.fill()
	id := w.connect(a)
	w.real.gr.Deliver("inbox", w.clock.Now(), providerstest.Message(1))
	for i := 0; i < 12; i++ {
		w.poll(a, id)
		if sc, err := a.ScheduleOf(bg, id); err == nil && sc.NextDue.After(w.clock.Now()) {
			w.clock.Advance(sc.NextDue.Sub(w.clock.Now()))
		}
	}
	if len(w.holds(id)) != 1 {
		t.Fatalf("valid 14-second responses never copy mail: counts %v", a.Counts())
	}
}

// H7: whatever Graph's latency up to a call's own timeout, a mailbox makes
// progress: at 14 and at 24 seconds a request (25 is providers.CallTimeout: R3), a message in the first
// round and a live one are both copied, and how many polls it took is said.
func TestH7SlowGraphCopiesRoundAndLiveMail(t *testing.T) {
	for _, latency := range []time.Duration{14 * time.Second, 24 * time.Second} {
		t.Run(latency.String(), func(t *testing.T) {
			w := realWorld(t, contracts.MailboxOutlook)
			w.history = 0
			w.real.gr.OnRequest(func(graphtest.Request) { w.clock.Advance(latency) })
			a := w.enclave()
			w.fill()
			id := w.connect(a)
			w.real.gr.Deliver("inbox", w.clock.Now(), providerstest.Message(1))
			until := func(n int) int {
				polls := 0
				for ; polls < 48 && len(w.holds(id)) < n; polls++ {
					w.poll(a, id)
					if sc, err := a.ScheduleOf(bg, id); err == nil && sc.NextDue.After(w.clock.Now()) {
						w.clock.Advance(sc.NextDue.Sub(w.clock.Now()))
					}
				}
				if len(w.holds(id)) < n {
					t.Fatalf("at %v a request, %d copied after %d polls: counts %v", latency, len(w.holds(id)), polls, a.Counts())
				}
				return polls
			}
			first := until(1)
			w.real.gr.Deliver("inbox", w.clock.Now(), providerstest.Message(2))
			live := until(2)
			t.Logf("at %v a request: the round's message in %d polls, a live one in %d more", latency, first, live)
		})
	}
}

// withIMAPBound builds the world's IMAP adapter again with bound as its
// call timeout (providers.CallTimeout in production), before an enclave
// is made.
func (w *world) withIMAPBound(bound time.Duration) {
	w.real.adapter = pimap.New(pimap.Config{Dial: w.real.imapDial, Hosts: []pimap.Host{w.real.im.Host()}, Timeout: bound})
}
