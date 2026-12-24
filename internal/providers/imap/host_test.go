package imap

import (
	"bufio"
	"context"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/providerstest"
)

// scripted is a host of the package's own tests over a pipe: a greeting,
// a login that works, and every other command answered by answer (the
// whole answer, tag included), or a tagged BAD.
type scripted struct {
	greeting string
	caps     string
	// answer is the raw answer to one command line (its tag already cut
	// off as tag); "" closes the connection; hang never answers; standard
	// is the usual answer (a login that works, CAPABILITY, LOGOUT, BAD).
	answer func(tag, line string) string

	mu  sync.Mutex
	got []string
}

// hang never answers; standard is the host's usual answer.
const (
	hang       = "\x00hang"
	standard   = "\x00standard"
	closeAfter = "\x00close"
)

func (h *scripted) commands() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.got...)
}

func (h *scripted) serve(conn net.Conn) {
	defer conn.Close()
	greeting := h.greeting
	if greeting == "" {
		greeting = "* OK [CAPABILITY " + h.capabilities() + "] ready\r\n"
	}
	if _, err := io.WriteString(conn, greeting); err != nil {
		return
	}
	r := bufio.NewReader(conn)
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		tag, rest, _ := strings.Cut(line, " ")
		h.mu.Lock()
		h.got = append(h.got, rest)
		h.mu.Unlock()
		out := standard
		if h.answer != nil {
			out = h.answer(tag, rest)
		}
		if out != standard {
			goto send
		}
		switch name, _, _ := strings.Cut(strings.ToUpper(rest), " "); name {
		case "CAPABILITY":
			out = "* CAPABILITY " + h.capabilities() + "\r\n" + tag + " OK done\r\n"
		case "AUTHENTICATE", "LOGIN":
			out = tag + " OK [CAPABILITY " + h.capabilities() + "] in\r\n"
		case "LOGOUT":
			out = "* BYE bye\r\n" + tag + " OK done\r\n"
		default:
			out = tag + " BAD unexpected\r\n"
		}
	send:
		switch out {
		case "":
			return
		case hang:
			continue
		}
		body, closing := strings.CutSuffix(out, closeAfter)
		if _, err := io.WriteString(conn, body); err != nil || closing {
			return
		}
	}
}

func (h *scripted) capabilities() string {
	if h.caps != "" {
		return h.caps
	}
	return "IMAP4rev1 SASL-IR AUTH=PLAIN"
}

// playedHost is a verified host for the package's tests.
func playedHost() Host {
	return Host{
		ID: "played", Brand: "Played", Name: "imap.played.test", FailureDomain: "played", AppPassword: "required",
		AppPasswords: "https://played.test/app-passwords", VerifiedOn: "2026-12-24", SpecialUse: true,
	}
}

func playedAccount() providers.IMAPAccount {
	return providers.IMAPAccount{Host: "played", Username: "me@played.test", AppPassword: providers.NewSecret("pw")}
}

// open starts a session with h over a pipe, each command's timeout given.
func open(t testing.TB, h *scripted, timeout time.Duration) (*session, *providerstest.Budget, error) {
	t.Helper()
	client, server := net.Pipe()
	go h.serve(server)
	a := New(Config{Hosts: []Host{playedHost()}, Timeout: timeout})
	b := &providerstest.Budget{}
	s, err := a.start(context.Background(), client, playedHost(), playedAccount(), b)
	if err != nil {
		_ = client.Close()
		return nil, b, err
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, b, nil
}

func mustOpen(t testing.TB, h *scripted) *session {
	t.Helper()
	s, _, err := open(t, h, 2*time.Second)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	return s
}

var inbox = providers.Scope{Kind: contracts.MailboxIMAP, Folder: "INBOX"}

// examineOK is an EXAMINE's answer with validity and next.
func examineOK(tag string, validity, next int) string {
	return "* 3 EXISTS\r\n* OK [UIDVALIDITY " + itoa(validity) + "] v\r\n* OK [UIDNEXT " + itoa(next) + "] n\r\n" + tag + " OK [READ-ONLY] done\r\n"
}

func itoa(n int) string { return strconv.Itoa(n) }
