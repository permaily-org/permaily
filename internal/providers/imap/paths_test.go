package imap

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"math/big"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/providerstest"
)

var bg = context.Background()

// The login's answers: a greeting that is not one, PREAUTH, capabilities
// missing or without IMAP4rev1, LOGINDISABLED, and each refusal's
// outcome. A password is never in an error.
func TestLoginAnswers(t *testing.T) {
	for _, tc := range []struct {
		name     string
		greeting string
		caps     string
		answer   func(tag, line string) string
		want     error
	}{
		{"no greeting", "* BYE not now\r\n", "", nil, providers.ErrUnavailable},
		{"PREAUTH", "* PREAUTH [CAPABILITY IMAP4rev1] someone\r\n", "", nil, providers.ErrUnavailable},
		{"no capabilities", "* OK hi\r\n", "", func(tag, line string) string {
			if line == "CAPABILITY" {
				return tag + " BAD no\r\n"
			}
			return standard
		}, providers.ErrUnavailable},
		{"no IMAP4rev1", "", "IMAP3 AUTH=PLAIN", nil, providers.ErrUnavailable},
		{"LOGINDISABLED", "", "IMAP4rev1 LOGINDISABLED", nil, providers.ErrLoginDisabled},
		{"AUTHENTICATIONFAILED", "", "", authAnswer("NO [AUTHENTICATIONFAILED] no"), providers.ErrAuthenticationFailed},
		{"NO without a code", "", "", authAnswer("NO no"), providers.ErrAuthenticationFailed},
		{"EXPIRED", "", "", authAnswer("NO [EXPIRED] no"), providers.ErrAuthenticationFailed},
		{"UNAVAILABLE", "", "", authAnswer("NO [UNAVAILABLE] later"), providers.ErrUnavailable},
		{"ALERT", "", "", authAnswer("NO [ALERT] go to the site"), providers.ErrUnavailable},
		{"BAD", "", "", authAnswer("BAD what"), providers.ErrUnavailable},
		{"the connection ends", "", "", func(tag, line string) string {
			if strings.HasPrefix(line, "AUTHENTICATE") {
				return ""
			}
			return standard
		}, providers.ErrUnavailable},
		{"capabilities after it fail", "", "", func(tag, line string) string {
			switch {
			case strings.HasPrefix(line, "AUTHENTICATE"):
				return tag + " OK in\r\n"
			case line == "CAPABILITY":
				return tag + " BAD no\r\n"
			}
			return standard
		}, providers.ErrUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := open(t, &scripted{greeting: tc.greeting, caps: tc.caps, answer: tc.answer}, time.Second)
			if !errors.Is(err, tc.want) {
				t.Fatalf("%v, want %v", err, tc.want)
			}
			if err != nil && strings.Contains(err.Error(), "pw") {
				t.Fatal("the password in the error")
			}
		})
	}
	// A greeting without capabilities: go-imap's client asks for them by
	// itself, at once, and the permit is always there first.
	for range 300 {
		s, _, err := open(t, &scripted{greeting: "* OK hi\r\n", caps: "IMAP4rev1 AUTH=PLAIN"}, time.Second)
		if err != nil {
			t.Fatalf("a greeting without capabilities: %v", err)
		}
		s.kill()
	}
	// LOGIN without AUTH=PLAIN, and the capabilities asked after an OK
	// that does not carry them.
	h := &scripted{caps: "IMAP4rev1", answer: func(tag, line string) string {
		if strings.HasPrefix(line, "LOGIN") {
			return tag + " OK in\r\n"
		}
		return standard
	}}
	s, b, err := open(t, h, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if !s.caps.Has(imap.CapIMAP4rev1) {
		t.Fatalf("caps %v", s.caps)
	}
	time.Sleep(50 * time.Millisecond) // go-imap's own CAPABILITY, charged ahead
	got := h.commands()
	if !strings.HasPrefix(got[0], "LOGIN") || got[1] != "CAPABILITY" || b.Count() < len(got) {
		t.Fatalf("%q, %d charges", got, b.Count())
	}
}

func authAnswer(status string) func(tag, line string) string {
	return func(tag, line string) string {
		if strings.HasPrefix(line, "AUTHENTICATE") {
			return tag + " " + status + "\r\n"
		}
		return standard
	}
}

// A refused charge sends nothing, at each of the login's charges.
func TestLoginRefusedCharges(t *testing.T) {
	for n := range 3 {
		client, server := net.Pipe()
		h := &scripted{caps: "IMAP4rev1 AUTH=PLAIN", answer: func(tag, line string) string {
			if strings.HasPrefix(line, "AUTHENTICATE") {
				return tag + " OK in\r\n"
			}
			return standard
		}}
		go h.serve(server)
		b := &countdown{left: n}
		a := New(Config{Hosts: []Host{playedHost()}})
		if _, err := a.start(bg, client, playedHost(), playedAccount(), b); !errors.Is(err, errNoBudget) {
			t.Fatalf("charge %d: %v", n, err)
		}
		if got := h.commands(); len(got) > n {
			t.Fatalf("charge %d refused, %q sent", n, got)
		}
	}
}

var errNoBudget = errors.New("no budget")

// countdown spends left charges, then refuses.
type countdown struct{ left int }

func (c *countdown) Charge(context.Context, int) error {
	if c.left == 0 {
		return errNoBudget
	}
	c.left--
	return nil
}

// Open's refusals: another kind, a second session of one account, an
// account the list does not offer, a dial that fails.
func TestOpenRefusals(t *testing.T) {
	a := New(Config{Hosts: []Host{playedHost()}, Dial: func(context.Context, string) (*tls.Conn, error) {
		return nil, errors.New("refused")
	}})
	cred := providers.Credential{Kind: contracts.MailboxIMAP, IMAP: playedAccount()}
	b := &providerstest.Budget{}
	if _, err := a.Open(bg, providers.Credential{Kind: contracts.MailboxGmail}, b); !errors.Is(err, providers.ErrInvalid) {
		t.Fatalf("another kind: %v", err)
	}
	if _, err := a.Open(bg, cred, b); !errors.Is(err, providers.ErrUnavailable) {
		t.Fatalf("a failed dial: %v", err)
	}
	// The slot is free again after a failed open.
	a.open["played\x00me@played.test"] = &session{opening: bg}
	if _, err := a.Open(bg, cred, b); !errors.Is(err, providers.ErrBusy) {
		t.Fatalf("a second session: %v", err)
	}
	delete(a.open, "played\x00me@played.test")
	for name, acct := range map[string]providers.IMAPAccount{
		"a host not offered": {Host: "yahoo", Username: "me", AppPassword: providers.NewSecret("pw")},
		"no username":        {Host: "played", AppPassword: providers.NewSecret("pw")},
		"a control":          {Host: "played", Username: "me\r\nT9 DELETE INBOX", AppPassword: providers.NewSecret("pw")},
		"no password":        {Host: "played", Username: "me"},
		"a long password":    {Host: "played", Username: "me", AppPassword: providers.NewSecret(strings.Repeat("p", 257))},
	} {
		if err := a.Login(bg, acct, b); !errors.Is(err, providers.ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := a.Login(bg, playedAccount(), nil); !errors.Is(err, providers.ErrInvalid) {
		t.Fatalf("no budget: %v", err)
	}
	ended, cancel := context.WithCancel(bg)
	cancel()
	if err := a.Login(ended, playedAccount(), b); !errors.Is(err, context.Canceled) {
		t.Fatalf("an ended context: %v", err)
	}
	if err := New(Config{Hosts: []Host{playedHost()}}).Login(bg, playedAccount(), b); !errors.Is(err, providers.ErrUnavailable) {
		t.Fatalf("no dial: %v", err)
	}
	refused := &providers.Failure{Outcome: providers.OutcomeEgressRefused}
	a.dial = func(context.Context, string) (*tls.Conn, error) { return nil, refused }
	if err := a.Login(bg, playedAccount(), b); !errors.Is(err, providers.ErrEgressRefused) {
		t.Fatalf("the egress's refusal: %v", err)
	}
	a.dial = func(ctx context.Context, _ string) (*tls.Conn, error) {
		<-ctx.Done()
		return nil, errors.New("late")
	}
	short, cancel := context.WithTimeout(bg, 20*time.Millisecond)
	defer cancel()
	if err := a.Login(short, playedAccount(), b); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a dial past its context: %v", err)
	}
}

// T34: a handshake the dial did not finish, below TLS 1.2, without a chain
// verified, or not for the listed name, is never used. (Go's TLS no longer
// negotiates 1.1 with its defaults, so a played host cannot show the version
// check; a state can.)
func TestT34HandshakeChecks(t *testing.T) {
	client, server := net.Pipe()
	defer server.Close()
	if handshakeOK(tls.Client(client, &tls.Config{ServerName: "imap.played.test", MinVersion: tls.VersionTLS12}), "imap.played.test") {
		t.Fatal("a handshake not done")
	}
	cert := selfSigned(t, "imap.played.test")
	ok := tls.ConnectionState{HandshakeComplete: true, Version: tls.VersionTLS13, ServerName: "imap.played.test",
		PeerCertificates: []*x509.Certificate{cert}, VerifiedChains: [][]*x509.Certificate{{cert}}}
	if !stateOK(ok, "imap.played.test") {
		t.Fatal("a good state refused")
	}
	for name, edit := range map[string]func(*tls.ConnectionState){
		"TLS 1.1":        func(cs *tls.ConnectionState) { cs.Version = tls.VersionTLS11 },
		"not done":       func(cs *tls.ConnectionState) { cs.HandshakeComplete = false },
		"no chain":       func(cs *tls.ConnectionState) { cs.VerifiedChains = nil },
		"another SNI":    func(cs *tls.ConnectionState) { cs.ServerName = "imap.other.test" },
		"no certificate": func(cs *tls.ConnectionState) { cs.PeerCertificates = nil },
		"another's cert": func(cs *tls.ConnectionState) {
			other := selfSigned(t, "imap.other.test")
			cs.PeerCertificates = []*x509.Certificate{other}
		},
	} {
		cs := ok
		edit(&cs)
		if stateOK(cs, "imap.played.test") {
			t.Errorf("%s accepted", name)
		}
	}
}

func selfSigned(t *testing.T, name string) *x509.Certificate {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), DNSNames: []string{name}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return cert
}

// Each call's refusals: a scope, a limit or a position out of shape, an
// occurrence of another folder, a buffer with no room, and a session that
// failed, closed, or is in another call.
func TestCallRefusals(t *testing.T) {
	s := mustOpen(t, &scripted{})
	bad := []providers.Scope{{Kind: contracts.MailboxGmail, Folder: "INBOX"}, {Kind: contracts.MailboxIMAP}, {Kind: contracts.MailboxIMAP, Folder: "a\x01"}}
	for _, sc := range bad {
		if _, err := s.Baseline(bg, sc); !errors.Is(err, providers.ErrInvalid) {
			t.Errorf("baseline %+v: %v", sc, err)
		}
		if _, err := s.Evidence(bg, sc, nil); !errors.Is(err, providers.ErrInvalid) {
			t.Errorf("evidence %+v: %v", sc, err)
		}
	}
	for _, r := range []providers.LiveRequest{{Scope: inbox, Limit: 0}, {Scope: inbox, Limit: 51}, {Scope: inbox, Limit: 1, From: providers.Position{Link: "x"}}} {
		if _, err := s.Live(bg, r); !errors.Is(err, providers.ErrInvalid) {
			t.Errorf("live %+v: %v", r, err)
		}
		if _, err := s.Enumerate(bg, providers.EnumerateRequest{Scope: r.Scope, From: r.From, Limit: r.Limit}); !errors.Is(err, providers.ErrInvalid) {
			t.Errorf("enumerate %+v: %v", r, err)
		}
	}
	o := providers.Occurrence{Kind: contracts.MailboxIMAP, Folder: "Other", UIDValidity: 1, UID: 1}
	if _, err := s.Evidence(bg, inbox, []providers.Occurrence{o}); !errors.Is(err, providers.ErrInvalid) {
		t.Errorf("evidence of another folder: %v", err)
	}
	if ev, err := s.Evidence(bg, inbox, nil); err != nil || len(ev) != 0 {
		t.Errorf("no occurrences: %v", err)
	}
	if _, err := s.Raw(bg, o, nil); !errors.Is(err, providers.ErrInvalid) {
		t.Errorf("raw with no room: %v", err)
	}
	if _, err := s.Raw(bg, providers.Occurrence{Kind: contracts.MailboxGmail, ID: "x"}, make([]byte, 9)); !errors.Is(err, providers.ErrInvalid) {
		t.Errorf("raw of gmail: %v", err)
	}
	s.busy = true
	if _, err := s.Folders(bg); !errors.Is(err, providers.ErrInvalid) {
		t.Errorf("two calls at once: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Folders(bg); !errors.Is(err, providers.ErrClosed) {
		t.Errorf("after close: %v", err)
	}
	ended, cancel := context.WithCancel(bg)
	cancel()
	s2 := mustOpen(t, &scripted{})
	if _, err := s2.Folders(ended); !errors.Is(err, context.Canceled) {
		t.Errorf("an ended call: %v", err)
	}
	// A command the adapter did not charge is refused and ends the session.
	s2.c.Noop()
	if _, err := s2.Folders(bg); !errors.Is(err, providers.ErrInvalid) || !errors.Is(err, ErrRefused) {
		t.Errorf("after a refused command: %v", err)
	}
	// The session's context ending ends it.
	s3 := mustOpen(t, &scripted{})
	s3.end(context.Canceled)
	if _, err := s3.Folders(bg); !errors.Is(err, context.Canceled) {
		t.Errorf("an ended session: %v", err)
	}
	_ = s3.Close()
	_ = s3.Close()
}

// The commands' answers that are not the session's end: LIST and the size
// fetch refused, EXAMINE without UIDVALIDITY or UIDNEXT, NO and BAD, a
// UIDNEXT gone back, Enumerate's windows, Raw's answers.
func TestAnswers(t *testing.T) {
	examine := func(tag string) string { return examineOK(tag, 9, 20) }
	list := "* LIST () \"/\" INBOX\r\n* LIST (\\Junk) \"/\" Junk\r\n"
	host := func(by map[string]func(tag, line string) string) *scripted {
		return &scripted{caps: "IMAP4rev1 AUTH=PLAIN SPECIAL-USE", answer: func(tag, line string) string {
			for prefix, f := range by {
				if strings.HasPrefix(line, prefix) {
					return f(tag, line)
				}
			}
			switch {
			case strings.HasPrefix(line, "EXAMINE"):
				return examine(tag)
			case strings.HasPrefix(line, "LIST"):
				return list + tag + " OK\r\n"
			}
			return standard
		}}
	}
	const date = `INTERNALDATE "24-Dec-2026 10:00:00 +0000"`
	from := providers.Position{UIDValidity: 9, UIDNext: 15}
	live := providers.LiveRequest{Scope: inbox, From: from, Limit: 50}
	enum := providers.EnumerateRequest{Scope: inbox, From: providers.Position{UIDValidity: 9, UIDNext: 1}, Limit: 2}
	o := providers.Occurrence{Kind: contracts.MailboxIMAP, Folder: "INBOX", UIDValidity: 9, UID: 3}
	reply := func(r string) func(tag, line string) string {
		return func(tag, _ string) string { return r + tag + " OK\r\n" }
	}
	status := func(r string) func(tag, line string) string {
		return func(tag, _ string) string { return tag + " " + r + "\r\n" }
	}

	t.Run("LIST refused", func(t *testing.T) {
		s := mustOpen(t, host(map[string]func(string, string) string{"LIST": status("NO later")}))
		if _, err := s.Folders(bg); !errors.Is(err, providers.ErrUnavailable) {
			t.Fatal(err)
		}
		if _, err := s.Live(bg, live); !errors.Is(err, providers.ErrUnavailable) {
			t.Fatalf("live, its class unknown: %v", err)
		}
	})
	t.Run("EXAMINE without its numbers", func(t *testing.T) {
		s := mustOpen(t, host(map[string]func(string, string) string{"EXAMINE": reply("* 1 EXISTS\r\n")}))
		if _, err := s.Baseline(bg, inbox); !errors.Is(err, providers.ErrInvalid) {
			t.Fatal(err)
		}
	})
	t.Run("EXAMINE refused", func(t *testing.T) {
		s := mustOpen(t, host(map[string]func(string, string) string{"EXAMINE": status("BAD what")}))
		if _, err := s.Live(bg, live); !errors.Is(err, providers.ErrUnavailable) {
			t.Fatal(err)
		}
		if _, err := s.Raw(bg, o, make([]byte, 9)); !errors.Is(err, providers.ErrUnavailable) {
			t.Fatal(err)
		}
		if ev, err := s.Evidence(bg, inbox, []providers.Occurrence{o}); err != nil || ev[0].Fact != providers.FactNone {
			t.Fatalf("%+v %v", ev, err)
		}
	})
	t.Run("a UIDNEXT gone back", func(t *testing.T) {
		s := mustOpen(t, host(nil))
		p, err := s.Live(bg, providers.LiveRequest{Scope: inbox, From: providers.Position{UIDValidity: 9, UIDNext: 30}, Limit: 50})
		if err != nil || !p.Done || p.Head.UIDNext != 30 || len(p.Units) != 0 {
			t.Fatalf("%+v %v", p, err)
		}
		if _, err := s.Enumerate(bg, providers.EnumerateRequest{Scope: inbox, From: providers.Position{UIDValidity: 8, UIDNext: 1}, Limit: 1}); !errors.Is(err, providers.ErrReset) {
			t.Fatalf("enumerate under another UIDVALIDITY: %v", err)
		}
		if p, err := s.Enumerate(bg, providers.EnumerateRequest{Scope: inbox, From: providers.Position{UIDValidity: 9, UIDNext: 25}, Limit: 1}); err != nil || !p.Done {
			t.Fatalf("enumerate past the end: %+v %v", p, err)
		}
	})
	t.Run("the size fetch refused", func(t *testing.T) {
		s := mustOpen(t, host(map[string]func(string, string) string{"UID FETCH": status("NO later")}))
		if _, err := s.Live(bg, live); !errors.Is(err, providers.ErrUnavailable) {
			t.Fatal(err)
		}
	})
	t.Run("enumerate's windows", func(t *testing.T) {
		s := mustOpen(t, host(map[string]func(string, string) string{
			"UID SEARCH": reply("* SEARCH 2 4 7\r\n"),
			"UID FETCH":  reply("* 1 FETCH (UID 2 " + date + " RFC822.SIZE 5)\r\n* 2 FETCH (UID 4 " + date + " RFC822.SIZE 6)\r\n"),
		}))
		p, err := s.Enumerate(bg, providers.EnumerateRequest{Scope: inbox, From: enum.From, Below: 10, Limit: 2})
		if err != nil || len(p.Units) != 1 || p.Units[0].ID != "9:1:4" || p.Next.UIDNext != 5 || p.Done {
			t.Fatalf("%+v %v", p, err)
		}
		c := p.Units[0].Changes
		if len(c) != 2 || c[0].Size != 5 || c[1].Size != 6 || c[1].Date.IsZero() {
			t.Fatalf("%+v", c)
		}
		// A UID answered without its size is metadata asked and not got:
		// the window is not passed.
		s = mustOpen(t, host(map[string]func(string, string) string{
			"UID SEARCH": reply("* SEARCH 2 4 7\r\n"),
			"UID FETCH":  reply("* 1 FETCH (UID 2 " + date + " RFC822.SIZE 5)\r\n* 2 FETCH (UID 4 " + date + ")\r\n"),
		}))
		if p, err := s.Enumerate(bg, providers.EnumerateRequest{Scope: inbox, From: enum.From, Below: 10, Limit: 2}); !errors.Is(err, providers.ErrUnavailable) {
			t.Fatalf("a size not got: %+v %v", p, err)
		}
	})
	t.Run("enumerate's search refused or outside its window", func(t *testing.T) {
		s := mustOpen(t, host(map[string]func(string, string) string{"UID SEARCH": status("NO later")}))
		if _, err := s.Enumerate(bg, enum); !errors.Is(err, providers.ErrUnavailable) {
			t.Fatal(err)
		}
		s = mustOpen(t, host(map[string]func(string, string) string{"UID SEARCH": reply("* SEARCH 2 40\r\n")}))
		if _, err := s.Enumerate(bg, enum); !errors.Is(err, providers.ErrInvalid) {
			t.Fatal(err)
		}
		if _, err := s.Folders(bg); err != nil {
			t.Fatalf("an answer refused after it was read leaves the session: %v", err)
		}
		s = mustOpen(t, host(map[string]func(string, string) string{"UID SEARCH": reply("* SEARCH\r\n")}))
		if p, err := s.Enumerate(bg, enum); err != nil || !p.Done || len(p.Units[0].Changes) != 0 {
			t.Fatalf("an empty window: %+v %v", p, err)
		}
	})
	t.Run("a search cut", func(t *testing.T) {
		s := mustOpen(t, host(map[string]func(string, string) string{"UID SEARCH": func(string, string) string { return "" }}))
		if _, err := s.Enumerate(bg, enum); !errors.Is(err, providers.ErrUnavailable) {
			t.Fatal(err)
		}
	})
	for name, tc := range map[string]struct {
		answer string
		buf    int
		want   error
	}{
		"a body":                   {"* 1 FETCH (UID 3 " + date + " BODY[] {5}\r\nhello)\r\n", 9, nil},
		"too large for the buffer": {"* 1 FETCH (UID 3 BODY[] {5}\r\nhello)\r\n", 4, providers.ErrTooLarge},
		"past MaxMessageBytes":     {"* 1 FETCH (UID 3 BODY[] {" + strconv.Itoa(providers.MaxMessageBytes+1) + "}\r\n" + strings.Repeat("x", providers.MaxMessageBytes+1) + ")\r\n", providers.MaxMessageBytes + 2, providers.ErrTooLarge},
		"absent":                   {"", 9, providers.ErrNotFound},
		"no body":                  {"* 1 FETCH (UID 3 FLAGS ())\r\n", 9, providers.ErrInvalid},
		"two bodies":               {"* 1 FETCH (UID 3 BODY[] {1}\r\na BODY[] {1}\r\nb)\r\n", 9, providers.ErrInvalid},
		"a body of NIL":            {"* 1 FETCH (UID 3 BODY[] NIL)\r\n", 9, providers.ErrInvalid},
		"a body ahead of its UID":  {"* 1 FETCH (BODY[] {5}\r\nhello UID 3)\r\n", 9, providers.ErrInvalid},
	} {
		t.Run("raw: "+name, func(t *testing.T) {
			s := mustOpen(t, host(map[string]func(string, string) string{"UID FETCH": reply(tc.answer)}))
			got, err := s.Raw(bg, o, make([]byte, tc.buf))
			if !errors.Is(err, tc.want) {
				t.Fatalf("%v, want %v", err, tc.want)
			}
			if tc.want == nil && (string(got.Body) != "hello" || got.Date.IsZero() || got.Class != providers.ClassIncluded) {
				t.Fatalf("%+v", got)
			}
		})
	}
	t.Run("raw: refused, cut, and under other UIDVALIDITYs", func(t *testing.T) {
		s := mustOpen(t, host(map[string]func(string, string) string{"UID FETCH": status("NO later")}))
		if _, err := s.Raw(bg, o, make([]byte, 9)); !errors.Is(err, providers.ErrUnavailable) {
			t.Fatal(err)
		}
		s = mustOpen(t, host(map[string]func(string, string) string{"UID FETCH": func(string, string) string { return "* 1 FETCH (UID 3 BODY[] {5}\r\nhe" + closeAfter }}))
		if _, err := s.Raw(bg, o, make([]byte, 9)); !errors.Is(err, providers.ErrUnavailable) {
			t.Fatalf("a body cut: %v", err)
		}
		s = mustOpen(t, host(nil))
		older, newer := o, o
		older.UIDValidity, newer.UIDValidity = 8, 10
		if _, err := s.Raw(bg, older, make([]byte, 9)); !errors.Is(err, providers.ErrNotFound) {
			t.Fatalf("under a smaller UIDVALIDITY than the folder's: %v", err)
		}
		if _, err := s.Raw(bg, newer, make([]byte, 9)); !errors.Is(err, providers.ErrUnavailable) {
			t.Fatalf("under a greater one: %v", err)
		}
		s = mustOpen(t, host(map[string]func(string, string) string{"EXAMINE": status("NO [NONEXISTENT] gone")}))
		if _, err := s.Raw(bg, o, make([]byte, 9)); !errors.Is(err, providers.ErrNotFound) {
			t.Fatalf("a folder gone: %v", err)
		}
	})
	t.Run("evidence: a search outside what it asked", func(t *testing.T) {
		s := mustOpen(t, host(map[string]func(string, string) string{"UID SEARCH": reply("* SEARCH 3 99\r\n")}))
		if _, err := s.Evidence(bg, inbox, []providers.Occurrence{o}); !errors.Is(err, providers.ErrInvalid) {
			t.Fatal(err)
		}
	})
	t.Run("evidence: a UID of 0, which go-imap reads as '*'", func(t *testing.T) {
		s := mustOpen(t, host(map[string]func(string, string) string{"UID SEARCH": reply("* SEARCH 0\r\n")}))
		if _, err := s.Evidence(bg, inbox, []providers.Occurrence{o}); !errors.Is(err, providers.ErrInvalid) {
			t.Fatal(err)
		}
	})
	t.Run("evidence: the class unknown", func(t *testing.T) {
		s := mustOpen(t, host(map[string]func(string, string) string{"UID SEARCH": reply("* SEARCH 3\r\n"), "LIST": status("NO later")}))
		if _, err := s.Evidence(bg, inbox, []providers.Occurrence{o}); !errors.Is(err, providers.ErrUnavailable) {
			t.Fatal(err)
		}
	})
	t.Run("logout refused", func(t *testing.T) {
		s := mustOpen(t, host(nil))
		s.budget = &countdown{}
		_ = s.Close()
	})
	t.Run("close in a call", func(t *testing.T) {
		s := mustOpen(t, host(nil))
		s.busy = true
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	})
}

// The wire's net.Conn methods pass through or are the wire's own.
func TestWireConn(t *testing.T) {
	client, server := net.Pipe()
	defer server.Close()
	w := newWire(client, time.Second)
	if w.LocalAddr() == nil || w.RemoteAddr() == nil || w.SetDeadline(time.Time{}) != nil || w.SetReadDeadline(time.Time{}) != nil || w.SetWriteDeadline(time.Time{}) != nil {
		t.Fatal("the wire's conn")
	}
	_ = w.Close()
	if _, err := w.Read(make([]byte, 1)); err == nil {
		t.Fatal("read after close")
	}
}

// The writer's shapes.
func TestShapes(t *testing.T) {
	for v, want := range map[string]bool{
		"INBOX": true, `"Sent Items"`: true, `"a\"b"`: true, `"a\\"`: true, `"a"b"`: false, `"a\`: false, `"`: false,
		"a b": false, "": false, "{5}": false, `"open`: false, "a*": false,
	} {
		if mailboxShape(v) != want {
			t.Errorf("mailbox %q", v)
		}
	}
	for v, want := range map[string]int64{"{5}": 5, "x {12+}": 12} {
		if n, ok := literalAtEnd(v); !ok || n != want {
			t.Errorf("literal %q", v)
		}
	}
	for _, v := range []string{"5}", "{x}", "{}", "{" + strconv.Itoa(maxCommand+1) + "}", "{99999999999999999999}"} {
		if _, ok := literalAtEnd(v); ok {
			t.Errorf("literal %q", v)
		}
	}
	for v, want := range map[string]bool{"1": true, "1:3,7": true, "": false, "1:*": false, ",": false, "1:": false, "a": false} {
		if uidSetShape(v) != want {
			t.Errorf("set %q", v)
		}
	}
	for v, want := range map[string]bool{"=": true, "AG1l": true, "": false, "a b": false} {
		if base64Shape(v) != want {
			t.Errorf("base64 %q", v)
		}
	}
	if digits(strings.Repeat("1", 21)) || digits("") || digits("1a") {
		t.Error("digits")
	}
	for v, want := range map[uint32]bool{1: true, 3: true, 7: true, 8: false, 4: false} {
		if uidSet("1:3,7,x,9:y,0,0:4").Contains(imap.UID(v)) != want {
			t.Errorf("in set %d", v)
		}
	}
	if !uidSet("5:2").Contains(3) {
		t.Error("a reversed range")
	}
	if _, _, err := uidFetch("1 (UID) (CHANGEDSINCE x)"); err == nil {
		t.Error("CHANGEDSINCE of a word")
	}
	if _, _, err := uidFetch("1 UID"); err == nil {
		t.Error("items without parentheses")
	}
	if _, _, err := uidFetch("1 (UID"); err == nil {
		t.Error("items unclosed")
	}
	w, _ := newRecorded()
	w.grantCaps()
	if !w.take("CAPABILITY") || w.take("CAPABILITY") || w.take("NOOP") {
		t.Error("go-imap's own CAPABILITY")
	}
	if usernameShape("a\u0085b") || !usernameShape("ä@x") || passwordShape(string([]byte{0xff})) {
		t.Error("account shapes")
	}
}

// A step's end is seen by the next call and the next Open at once, before
// the opening context's own goroutine ends the session.
func TestTheStepsEndIsSeenAtOnce(t *testing.T) {
	h := &scripted{}
	s := mustOpen(t, h)
	step, end := context.WithCancel(bg)
	end()
	s.opening = step // no goroutine of its own: only the call can see it
	before := len(h.commands())
	if _, err := s.Folders(bg); !errors.Is(err, context.Canceled) {
		t.Fatalf("a call after the step's end: %v", err)
	}
	if got := h.commands(); len(got) != before {
		t.Fatalf("sent %q", got[before:])
	}
	a := New(Config{Hosts: []Host{playedHost()}})
	a.open["played\x00me@played.test"] = &session{opening: step}
	cred := providers.Credential{Kind: contracts.MailboxIMAP, IMAP: playedAccount()}
	if _, err := a.Open(bg, cred, &providerstest.Budget{}); errors.Is(err, providers.ErrBusy) {
		t.Fatal("an ended step's session still holds the account")
	}
}
