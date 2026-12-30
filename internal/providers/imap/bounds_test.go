package imap

import (
	"context"
	"errors"
	"io"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
)

// scan feeds the preflight answers to one command, as a command of name
// waits for them.
func scan(name string, body bool, answer string) error {
	w, _ := newRecorded()
	w.pending = []pending{{tag: "T1", name: name, body: body, uids: "1:100"}}
	w.commands = []string{name}
	return w.scan.feed([]byte(answer))
}

// T35: each bound, just within and just past, at the preflight: a line,
// a literal (a body's and any other), a command's answer, nesting, tokens
// and unsolicited responses.
func TestT35ThePreflightsBounds(t *testing.T) {
	line := func(n int) string { return "* OK " + strings.Repeat("a", n-len("* OK ")-2) + "\r\n" }
	list := func(depth int) string {
		return "* 1 FETCH (UID 1 FLAGS " + strings.Repeat("(", depth-1) + strings.Repeat(")", depth-1) + ")\r\n"
	}
	tokens := func(n int) string {
		return "* SEARCH" + strings.Repeat(" 7", n-2) + "\r\n"
	}
	unsolicited := func(n int) string { return strings.Repeat("* 4 EXISTS\r\n", n) }
	answer := func(n int) string {
		var b strings.Builder
		for b.Len() < n {
			b.WriteString("* 1 FETCH (UID 1 FLAGS (\\Seen))\r\n")
		}
		return b.String()
	}
	for _, tc := range []struct {
		name    string
		command string
		body    bool
		within  string
		past    string
	}{
		{"a line of 64 KiB", "UID FETCH", false, line(MaxLine), line(MaxLine + 1)},
		{"a literal of 64 KiB", "UID FETCH", false, "* LIST () \"/\" {65536}\r\n", "* LIST () \"/\" {65537}\r\n"},
		{"a body's literal", "UID FETCH", true, "* 1 FETCH (UID 1 BODY[] {" + strconv.Itoa(MaxBodyLiteral) + "}\r\n", "* 1 FETCH (UID 1 BODY[] {" + strconv.Itoa(MaxBodyLiteral+1) + "}\r\n"},
		{"a body announced at 26 MiB", "UID FETCH", true, "", "* 1 FETCH (UID 1 BODY[] {27262976}\r\n"},
		{"a literal's length of eleven digits", "UID FETCH", true, "", "* 1 FETCH (UID 1 BODY[] {12345678901}\r\n"},
		{"nesting of 16", "UID FETCH", false, list(MaxDepth), list(MaxDepth + 1)},
		{"tokens", "UID SEARCH", false, tokens(MaxTokens), tokens(MaxTokens + 1)},
		{"unsolicited responses", "UID FETCH", false, unsolicited(MaxUnsolicited), unsolicited(MaxUnsolicited + 1)},
		{"an answer of 1 MiB", "UID FETCH", false, answer(MaxAnswer - 64), answer(MaxAnswer + 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.within != "" {
				if err := scan(tc.command, tc.body, tc.within); err != nil {
					t.Fatalf("within: %v", err)
				}
			}
			if err := scan(tc.command, tc.body, tc.past); !errors.Is(err, providers.ErrBounds) {
				t.Fatalf("past: %v", err)
			}
		})
	}
	// What go-imap's decoder and the preflight could read two ways, or what
	// nobody asked, is refused: a CR or an LF alone, a line's end inside a
	// quoted string, a body to a command that asked none or as a list or an
	// atom, a FETCH item outside the
	// allowlist, a UID past 32 bits.
	for _, answer := range []string{
		"* OK hi\n", "* OK hi\rthere\r\n", "* 1 FETCH (FLAGS (\\Seen))\n", "* LIST () \"/\" \"a\r\n",
		"* LIST () \"/\" \"a\\\r\n", "* 1 FETCH (UID 1 BODY[] {5}\r\nhello)\r\n", "* 1 FETCH (UID 1 ENVELOPE NIL)\r\n",
		"* 1 FETCH (UID 1 BODYSTRUCTURE (\"text\"))\r\n", "* 1 FETCH (UID 99999999999 FLAGS ())\r\n", "* 1 FETCH (UID x)\r\n",
		"* LIST () \"/\" {5}\rx",
	} {
		if err := scan("UID FETCH", false, answer); !errors.Is(err, providers.ErrInvalid) {
			t.Errorf("%q: %v", answer, err)
		}
	}
	for _, answer := range []string{"* 1 FETCH (UID 1 BODY[] \"a\\x\")\r\n", "* 1 FETCH (UID 1 BODY[] (x))\r\n", "* 1 FETCH (UID 1 BODY[] x)\r\n"} {
		if err := scan("UID FETCH", true, answer); !errors.Is(err, providers.ErrInvalid) {
			t.Errorf("a body as %q: %v", answer, err)
		}
	}
	if err := scan("UID FETCH", true, "* 1 FETCH (UID 1 BODY[] NIL MODSEQ (5) FLAGS (\\Seen))\r\n* 2 FETCH (UID 2 INTERNALDATE \"x\" BODY[] {0}\r\n)\r\n* 3 FETCH (UID 3 BODY[] \"hello\")\r\n"); err != nil {
		t.Errorf("a body of NIL, an empty one and a quoted one: %v", err)
	}
	// A capability list holds atoms only, wherever go-imap's client reads
	// one: it spins on a parenthesis in it (found by FuzzWire).
	for _, answer := range []string{"* OK [CAPABILITY IMAP4rev1 (v] hi\r\n", "* CAPABILITY a (\r\n", "* CAPABILITY a\x01\r\n", "* CAPABILITY(0\r\n", "* OK [CAPABILITY(a)] x\r\n", "T1 OK [CAPABILITY \"x\"] in\r\n",
		// go-imap's client reads a status or a list behind a number too.
		"* 1 OK [CAPABILITY IMAP4rev1 COST(", "* 01 ok [CAPABILITY(", "* 1 CAPABILITY a(", "* 1 PREAUTH hi\r\n",
		// ENABLED holds the same list.
		"* ENABLED CONDSTORE (", "* ENABLED(", "* 1 ENABLED X"} {
		if err := scan("CAPABILITY", false, answer); !errors.Is(err, providers.ErrInvalid) {
			t.Fatalf("%q: %v", answer, err)
		}
	}
	if err := scan("CAPABILITY", false, "* OK [CAPABILITY IMAP4rev1 AUTH=PLAIN X-[A]] (hi) \"there\r\n* CAPABILITY IMAP4rev1 [x\r\n* ENABLED CONDSTORE\r\n* ENABLED\r\n"); err != nil {
		t.Fatalf("atoms: %v", err)
	}
	// A status's text is no structure: its parentheses, brackets and quotes
	// count for nothing.
	if err := scan("NOOP", false, "* OK [ALERT] "+strings.Repeat("( [ \" {9}", 3000)+"\r\n"); err != nil {
		t.Fatalf("text: %v", err)
	}
	// A body's bytes are not the command's answer; a literal of a LIST is.
	big := "* 1 FETCH (UID 1 BODY[] {2000000}\r\n" + strings.Repeat("x", 2_000_000) + ")\r\n"
	if err := scan("UID FETCH", true, big); err != nil {
		t.Fatalf("a body of 2 MB: %v", err)
	}
	many := strings.Repeat("* LIST () \"/\" {60000}\r\n"+strings.Repeat("x", 60000)+"\r\n", 20)
	if err := scan("LIST", false, many); !errors.Is(err, providers.ErrBounds) {
		t.Fatalf("20 literals of 60 KB: %v", err)
	}
}

// T35: past a bound the session closes and the step ends bounds (a size
// fetch's answer past 1 MiB: ErrPageTooLarge, which the engine asks again
// smaller); a silent command ends it timeout, at its own deadline; the
// allocator under the preflight: a body announced at 26 MiB is refused
// before anything of it is held.
func TestT35PastABoundTheSessionCloses(t *testing.T) {
	ctx := context.Background()
	from := providers.Position{UIDValidity: 9, UIDNext: 1}
	live := providers.LiveRequest{Scope: inbox, From: from, Limit: 50}
	o := providers.Occurrence{Kind: contracts.MailboxIMAP, Folder: "INBOX", UIDValidity: 9, UID: 1}
	for _, tc := range []struct {
		name   string
		answer func(tag, line string) string
		call   func(s *session) error
		want   error
	}{
		{"a line of 65 KiB", func(tag, line string) string {
			if !strings.HasPrefix(line, "EXAMINE") {
				return standard
			}
			return "* OK " + strings.Repeat("a", 65<<10) + "\r\n" + tag + " OK\r\n"
		}, func(s *session) error { _, err := s.Baseline(ctx, inbox); return err }, providers.ErrBounds},
		{"nesting 17", fetchAnswer("* 1 FETCH (UID 1 FLAGS " + strings.Repeat("(", 16) + strings.Repeat(")", 16) + ")\r\n"),
			func(s *session) error { _, err := s.Live(ctx, live); return err }, providers.ErrBounds},
		{"10,001 tokens", fetchAnswer("* 1 FETCH (UID 1 FLAGS (" + strings.Repeat("a ", 10_001) + "))\r\n"),
			func(s *session) error { _, err := s.Live(ctx, live); return err }, providers.ErrBounds},
		{"1,001 unsolicited responses", fetchAnswer(strings.Repeat("* 9 EXISTS\r\n", 1001)),
			func(s *session) error { _, err := s.Live(ctx, live); return err }, providers.ErrBounds},
		{"a size fetch past 1 MiB", fetchAnswer(strings.Repeat("* 1 FETCH (UID 1 FLAGS (\\Seen))\r\n", 40_000)),
			func(s *session) error { _, err := s.Live(ctx, live); return err }, providers.ErrPageTooLarge},
		{"a body announced at 26 MiB", fetchAnswer("* 1 FETCH (UID 1 BODY[] {27262976}\r\n"),
			func(s *session) error { _, err := s.Raw(ctx, o, make([]byte, 1<<16)); return err }, providers.ErrBounds},
		{"a silent command", func(tag, line string) string {
			if strings.HasPrefix(line, "EXAMINE") {
				return hang
			}
			return standard
		}, func(s *session) error { _, err := s.Baseline(ctx, inbox); return err }, providers.ErrTimeout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &scripted{answer: tc.answer}
			timeout := 5 * time.Second
			if errors.Is(tc.want, providers.ErrTimeout) {
				timeout = 300 * time.Millisecond
			}
			s, _, err := open(t, h, timeout)
			if err != nil {
				t.Fatal(err)
			}
			if err := tc.call(s); !errors.Is(err, tc.want) {
				t.Fatalf("%v, want %v", err, tc.want)
			}
			if _, err := s.Folders(ctx); err == nil {
				t.Fatal("the session went on")
			}
		})
	}
}

// fetchAnswer answers EXAMINE, then UID FETCH with extra before its OK.
func fetchAnswer(extra string) func(tag, line string) string {
	return func(tag, line string) string {
		switch {
		case strings.HasPrefix(line, "EXAMINE"):
			return examineOK(tag, 9, 60)
		case strings.HasPrefix(line, "UID FETCH"):
			return extra + tag + " OK\r\n"
		case strings.HasPrefix(line, "LIST"):
			return "* LIST () \"/\" INBOX\r\n" + tag + " OK\r\n"
		}
		return standard
	}
}

// T35: the allocator under the preflight. A chunk is checked whole before
// any of it is handed over, so a body announced past its bound, sent in the
// same chunk as its marker, reaches go-imap's decoder not at all: not its
// marker, not a byte of it.
func TestT35ARefusedBodyIsNeverHandedOver(t *testing.T) {
	r := &parted{recording: recording{done: make(chan struct{})}, parts: [][]byte{
		[]byte("* OK [CAPABILITY IMAP4rev1] hi\r\n"),
		append([]byte("* 1 FETCH (UID 1 BODY[] {27262976}\r\n"), make([]byte, 30<<10)...),
	}}
	w := newWire(r, time.Second)
	w.pending = []pending{{tag: "T1", name: "UID FETCH", body: true, uids: "1"}}
	w.commands = []string{"UID FETCH"}
	got := make([]byte, 64<<10)
	n, err := w.Read(got)
	if err != nil || string(got[:n]) != "* OK [CAPABILITY IMAP4rev1] hi\r\n" {
		t.Fatalf("the greeting: %q %v", got[:n], err)
	}
	if n, err := w.Read(got); n != 0 || !errors.Is(err, providers.ErrBounds) {
		t.Fatalf("handed over %d bytes of a refused body: %v", n, err)
	}
	if n, err := w.Read(got); n != 0 || err == nil {
		t.Fatalf("read again: %d %v", n, err)
	}
}

// parted is a connection that answers its parts one read each.
type parted struct {
	recording
	parts [][]byte
}

func (c *parted) Read(p []byte) (int, error) {
	if len(c.parts) == 0 {
		return 0, io.EOF
	}
	n := copy(p, c.parts[0])
	c.parts[0] = c.parts[0][n:]
	if len(c.parts[0]) == 0 {
		c.parts = c.parts[1:]
	}
	return n, nil
}

// A call whose caller's deadline is earlier than the call's own bound,
// on a silent command: the connection's deadline, the caller's, may be met
// an instant before either context's timer has run, and the call ends as
// its caller's end (context.DeadlineExceeded, a step out of its time),
// never as the call's own timeout, a failure backed off from (the sixth
// review's U1, as CI's race job found it). Decided by the deadlines, so it
// holds every time; CI repeats it.
func TestACallerDeadlineBeforeTheBoundIsTheCallers(t *testing.T) {
	for range 20 {
		h := &scripted{answer: func(tag, line string) string {
			if strings.HasPrefix(line, "EXAMINE") {
				return hang
			}
			return standard
		}}
		s, _, err := open(t, h, 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		_, err = s.Baseline(ctx, inbox)
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, providers.ErrTimeout) {
			t.Fatalf("a caller's deadline before the call's bound: %v", err)
		}
	}
}
