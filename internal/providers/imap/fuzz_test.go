package imap

import (
	"bytes"
	"context"
	"errors"
	"io"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
)

// A transcript of a host's answers to a session's commands, T1 to T9.
var seedAnswers = []string{
	"* OK [CAPABILITY IMAP4rev1 AUTH=PLAIN SASL-IR] hi\r\nT1 OK [CAPABILITY IMAP4rev1 CONDSTORE SPECIAL-USE] in\r\n",
	"* LIST (\\HasNoChildren) \"/\" INBOX\r\n* LIST (\\Junk) \"/\" \"Junk\"\r\n* LIST () \"/\" Entw&APw-rfe\r\n* LIST () \"/\" {5}\r\nAb/cd\r\nT2 OK\r\n",
	"* 3 EXISTS\r\n* OK [UIDVALIDITY 9] v\r\n* OK [UIDNEXT 20] n\r\n* OK [HIGHESTMODSEQ 715194045007] h\r\n* FLAGS (\\Seen)\r\nT3 OK [READ-ONLY] done\r\n",
	"* 1 FETCH (UID 15 INTERNALDATE \"24-Dec-2026 10:00:00 +0000\" RFC822.SIZE 12 MODSEQ (65402) FLAGS (\\Seen))\r\nT4 OK\r\n",
	"* SEARCH 15 17\r\nT5 OK\r\n",
	"* ESEARCH (TAG \"T6\") UID ALL 15:17,19\r\nT6 OK\r\n",
	"* 1 FETCH (UID 15 INTERNALDATE \"24-Dec-2026 10:00:00 +0000\" BODY[] {5}\r\nhello)\r\nT7 OK\r\n",
	"* NO [ALERT] text ( with [ odd \" marks\r\n+ go on\r\n* BYE bye\r\nT8 NO [NONEXISTENT] gone\r\n",
}

// fixed is a connection that answers what it is given, then the end, and
// takes whatever is written.
type fixed struct {
	recording
	r io.Reader
}

func (f *fixed) Read(p []byte) (int, error) { return f.r.Read(p) }

// FuzzScanner (T39): the preflight over any bytes, cut anywhere, under any
// command: it never panics, and whether it refuses does not depend on how
// the bytes were cut into reads.
func FuzzScanner(f *testing.F) {
	for i, s := range seedAnswers {
		f.Add([]byte(s), uint16(i+1), byte(i))
	}
	f.Add([]byte("* 1 FETCH (UID 1 BODY[] {27262976}\r\n"), uint16(3), byte(6))
	// The 2026-12-24 review's answers: a result of another tag, without one
	// or merged; data no command asked; EXAMINE's numbers outside it.
	f.Add([]byte("* ESEARCH (TAG \"T1\") UID\r\n* ESEARCH (TAG \"X9\") UID ALL 1:4294967295\r\nT1 OK\r\n"), uint16(5), byte(4))
	f.Add([]byte("* SEARCH 16\r\n* SEARCH\r\n* 1 SEARCH 4294967295\r\nT1 OK\r\n"), uint16(7), byte(4))
	f.Add([]byte("* 1 FETCH (UID 15 FLAGS (\\Seen))\r\n* 1 FETCH (UID 15 INTERNALDATE \"24-Dec-2026 10:00:00 +0000\" RFC822.SIZE 12)\r\n* 1 FETCH (UID 15 RFC822.SIZE 13)\r\n"), uint16(9), byte(3))
	f.Add([]byte("* OK [UIDVALIDITY 9] v\r\n* OK [UIDVALIDITY 10] v\r\n* OK [UIDNEXT 99] n\r\n"), uint16(4), byte(2))
	f.Fuzz(func(t *testing.T, data []byte, cut uint16, which byte) {
		names := []string{"CAPABILITY", "LIST", "EXAMINE", "UID FETCH", "UID SEARCH", "LOGOUT", "UID FETCH", "NOOP"}
		run := func(size int) error {
			w, _ := newRecorded()
			name := names[int(which)%len(names)]
			w.pending = []pending{{tag: "T1", name: name, body: which%2 == 0, uids: "1:100"}}
			w.commands = []string{name}
			for len(data) > 0 {
				n := min(size, len(data))
				if err := w.scan.feed(data[:n]); err != nil {
					return err
				}
				data = data[n:]
			}
			return nil
		}
		whole := run(len(data) + 1)
		parts := run(int(cut)%64 + 1)
		if (whole == nil) != (parts == nil) {
			t.Fatalf("whole: %v; cut every %d: %v", whole, int(cut)%64+1, parts)
		}
	})
}

// FuzzWire (T39): go-imap's decoder behind the preflight over any bytes,
// as a session's commands are answered: nothing panics or hangs, and every
// command ends.
func FuzzWire(f *testing.F) {
	f.Add([]byte(strings.Join(seedAnswers, "")))
	for _, s := range seedAnswers {
		f.Add([]byte(seedAnswers[0] + s))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		conn := &fixed{recording: recording{done: make(chan struct{})}, r: bytes.NewReader(data)}
		w := newWire(conn, time.Second)
		for range 16 {
			w.grant()
		}
		w.grantCaps()
		c := imapclient.New(w, nil)
		defer c.Close()
		if c.WaitGreeting() != nil {
			return
		}
		_ = c.Login("me", "pw").Wait()
		_, _ = c.List("", "*", nil).Collect()
		_, _ = c.Select("INBOX", &imap.SelectOptions{ReadOnly: true, CondStore: true}).Wait()
		var set imap.UIDSet
		set.AddRange(15, 19)
		_, _ = c.Fetch(set, &imap.FetchOptions{UID: true, InternalDate: true, RFC822Size: true}).Collect()
		_, _ = c.UIDSearch(&imap.SearchCriteria{UID: []imap.UIDSet{set}}, nil).Wait()
		_, _ = c.UIDSearch(&imap.SearchCriteria{UID: []imap.UIDSet{set}}, nil).Wait()
		cmd := c.Fetch(imap.UIDSetNum(15), &imap.FetchOptions{UID: true, InternalDate: true, BodySection: []*imap.FetchItemBodySection{{Peek: true}}})
		for m := cmd.Next(); m != nil; m = cmd.Next() {
			for it := m.Next(); it != nil; it = m.Next() {
				if b, ok := it.(imapclient.FetchItemDataBodySection); ok && b.Literal != nil {
					if b.Literal.Size() > MaxBodyLiteral {
						t.Fatalf("a body of %d handed over", b.Literal.Size())
					}
					_, _ = io.Copy(io.Discard, b.Literal)
				}
			}
		}
		_ = cmd.Close()
	})
}

// session answers a session's commands from a script: the login, then
// answer for each other.
func fuzzSession(t *testing.T, answer func(tag, line string) string) *session {
	h := &scripted{caps: "IMAP4rev1 AUTH=PLAIN SASL-IR SPECIAL-USE", answer: answer}
	s, _, err := open(t, h, time.Second)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	return s
}

// FuzzList (T39): any LIST answer, names in modified UTF-7 or not: the
// listing holds only names an occurrence may carry, at most MaxFolders,
// each placed.
func FuzzList(f *testing.F) {
	f.Add("* LIST (\\Junk) \"/\" Junk\r\n* LIST () \"/\" Entw&APw-rfe\r\n* LIST (\\Noselect) \"/\" \"a/b\"\r\n")
	f.Add("* LIST () \".\" &-\r\n* LIST () NIL Flat\r\n* LIST () \"/\" {3}\r\na/b\r\n")
	f.Add("* LIST () \"/\" &AGE-\r\n* LIST (\\All \\Trash) \"/\" \"x\\\\y\"\r\n")
	f.Fuzz(func(t *testing.T, answer string) {
		s := fuzzSession(t, func(tag, line string) string {
			if strings.HasPrefix(line, "LIST") {
				return answer + tag + " OK\r\n"
			}
			return standard
		})
		l, err := s.Folders(context.Background())
		if err != nil {
			return
		}
		if len(l.Folders) > providers.MaxFolders {
			t.Fatalf("%d folders", len(l.Folders))
		}
		for _, f := range l.Folders {
			if !folderOK(f.ID) || f.Class < providers.ClassUnknown || f.Class > providers.ClassNotRead {
				t.Fatalf("%+v", f)
			}
		}
	})
}

// FuzzFolderName (T39): every name an occurrence may carry is one go-imap's
// client writes for EXAMINE as the writer allows it, in modified UTF-7.
func FuzzFolderName(f *testing.F) {
	for _, s := range []string{"INBOX", "Entwürfe", "a&b", "Sent Items", `a"b\c`, "日本語/子", "~", "*%", "a\u00a0b"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, name string) {
		if !folderOK(name) {
			return
		}
		w, r := newRecorded()
		w.grant()
		c := imapclient.New(w, nil)
		defer c.Close()
		c.Select(name, &imap.SelectOptions{ReadOnly: true, CondStore: true})
		if err := w.failed(); err != nil {
			t.Fatalf("EXAMINE of %q refused: %v", name, err)
		}
		if got := r.bytes(); !strings.HasPrefix(got, "T1 EXAMINE ") || !strings.HasSuffix(got, " (CONDSTORE)\r\n") {
			t.Fatalf("EXAMINE of %q written %q", name, got)
		}
	})
}

// FuzzFetch (T39): any answer to a slice's size fetch and to a body's
// fetch: the changes are of the slice, sorted, within their bounds; a body
// is in its buffer.
func FuzzFetch(f *testing.F) {
	f.Add("* 1 FETCH (UID 15 INTERNALDATE \"24-Dec-2026 10:00:00 +0000\" RFC822.SIZE 12)\r\n* 2 FETCH (UID 16 FLAGS ())\r\n")
	f.Add("* 1 FETCH (UID 15 BODY[] {5}\r\nhello)\r\n")
	f.Add("* 1 FETCH (UID 99 RFC822.SIZE 1)\r\n* 3 EXPUNGE\r\n")
	// The 2026-12-24 review's answers: a flag update before the data, the
	// fields apart, a field twice, a UID answered with flags alone.
	f.Add("* 1 FETCH (UID 15 FLAGS (\\Seen))\r\n* 1 FETCH (UID 15 INTERNALDATE \"24-Dec-2026 10:00:00 +0000\" RFC822.SIZE 12)\r\n")
	f.Add("* 1 FETCH (UID 15 RFC822.SIZE 12)\r\n* 1 FETCH (UID 15 INTERNALDATE \"24-Dec-2026 10:00:00 +0000\")\r\n* 2 FETCH (UID 16 FLAGS ())\r\n")
	f.Add("* 1 FETCH (UID 15 INTERNALDATE \"24-Dec-2026 10:00:00 +0000\" RFC822.SIZE 12)\r\n* 1 FETCH (UID 15 RFC822.SIZE 13)\r\n")
	f.Add("* 1 FETCH (UID 15 FLAGS ())\r\n* 1 FETCH (UID 15 BODY[] {5}\r\nhello)\r\n")
	f.Fuzz(func(t *testing.T, answer string) {
		s := fuzzSession(t, func(tag, line string) string {
			switch {
			case strings.HasPrefix(line, "EXAMINE"):
				return examineOK(tag, 9, 20)
			case strings.HasPrefix(line, "LIST"):
				return "* LIST () \"/\" INBOX\r\n" + tag + " OK\r\n"
			case strings.HasPrefix(line, "UID FETCH"):
				return answer + tag + " OK\r\n"
			}
			return standard
		})
		p, err := s.Live(context.Background(), providers.LiveRequest{Scope: inbox, From: providers.Position{UIDValidity: 9, UIDNext: 15}, Limit: 5})
		if err == nil {
			// Every change has the date and the size the host gave it: none
			// is a default for what was asked and not got.
			last := uint32(0)
			for _, c := range p.Units[0].Changes {
				if c.Occurrence.Check() != nil || c.Occurrence.UID < 15 || c.Occurrence.UID > 19 || c.Occurrence.UID <= last || c.Size < 0 || c.Date.IsZero() ||
					!regexp.MustCompile(`(?i)RFC822\.SIZE 0*`+strconv.FormatInt(c.Size, 10)+`\b`).MatchString(answer) {
					t.Fatalf("%+v", c)
				}
				last = c.Occurrence.UID
			}
		}
		s = fuzzSession(t, func(tag, line string) string {
			switch {
			case strings.HasPrefix(line, "EXAMINE"):
				return examineOK(tag, 9, 20)
			case strings.HasPrefix(line, "LIST"):
				return "* LIST () \"/\" INBOX\r\n" + tag + " OK\r\n"
			case strings.HasPrefix(line, "UID FETCH"):
				return answer + tag + " OK\r\n"
			}
			return standard
		})
		buf := make([]byte, 64)
		got, err := s.Raw(context.Background(), providers.Occurrence{Kind: contracts.MailboxIMAP, Folder: "INBOX", UIDValidity: 9, UID: 15}, buf)
		if err == nil && (len(got.Body) > len(buf) || len(got.Body) > 0 && &got.Body[0] != &buf[0]) {
			t.Fatalf("a body outside its buffer: %d", len(got.Body))
		}
		if errors.Is(err, providers.ErrNotFound) && answeredFor15.MatchString(answer) {
			t.Fatalf("a message the host answered for is absent: %q", answer)
		}
	})
}

// answeredFor15 is a FETCH response that names UID 15 first.
var answeredFor15 = regexp.MustCompile(`(?i)\* \d+ FETCH \(UID 0*15[ )]`)

// FuzzSearch (T39): any answer to a presence search, SEARCH or ESEARCH
// ("{tag}" the command's tag): one evidence an occurrence, in order, and a
// UID is gone only when the search completed with exactly one result of its
// own (a SEARCH, or an ESEARCH with its tag and UID) that did not name it.
func FuzzSearch(f *testing.F) {
	f.Add("* SEARCH 15 17\r\n")
	f.Add("* ESEARCH (TAG \"T4\") UID ALL 15:17\r\n")
	f.Add("* SEARCH\r\n* 2 EXPUNGE\r\n")
	f.Add("* SEARCH 99\r\n")
	// The 2026-12-24 review's answers: a set past what was asked, to the
	// last UID; no result; the empty ESEARCH; one of another tag, without
	// one, merged.
	f.Add("* ESEARCH (TAG \"{tag}\") UID ALL 1:200000\r\n")
	f.Add("* ESEARCH (TAG \"{tag}\") UID ALL 15:4294967295\r\n")
	f.Add("* SEARCH 4294967295\r\n")
	f.Add("")
	f.Add("* ESEARCH (TAG \"{tag}\") UID\r\n")
	f.Add("* ESEARCH (TAG {tag}) UID ALL 16\r\n")
	f.Add("* ESEARCH (TAG \"X9\") UID ALL 16\r\n")
	f.Add("* ESEARCH UID ALL 16\r\n")
	f.Add("* SEARCH 16\r\n* SEARCH\r\n")
	f.Add("* SEARCH 16\r\n* ESEARCH (TAG \"{tag}\") UID\r\n")
	f.Fuzz(func(t *testing.T, answer string) {
		var mu sync.Mutex
		var sent string
		s := fuzzSession(t, func(tag, line string) string {
			switch {
			case strings.HasPrefix(line, "EXAMINE"):
				return examineOK(tag, 9, 20)
			case strings.HasPrefix(line, "LIST"):
				return "* LIST () \"/\" INBOX\r\n" + tag + " OK\r\n"
			case strings.HasPrefix(line, "UID SEARCH"):
				a := strings.ReplaceAll(answer, "{tag}", tag)
				mu.Lock()
				sent = tag + "\x00" + a
				mu.Unlock()
				return a + tag + " OK\r\n"
			}
			return standard
		})
		var occs []providers.Occurrence
		for uid := uint32(15); uid < 20; uid++ {
			occs = append(occs, providers.Occurrence{Kind: contracts.MailboxIMAP, Folder: "INBOX", UIDValidity: 9, UID: uid})
		}
		done := make(chan struct{})
		var ev []providers.Evidence
		var err error
		go func() {
			defer close(done)
			ev, err = s.Evidence(context.Background(), inbox, occs)
		}()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatalf("the search's answer was never read: %q", answer)
		}
		if err != nil {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		tag, a, _ := strings.Cut(sent, "\x00")
		for i, e := range ev {
			if e.Occurrence != occs[i] || e.Fact == providers.FactNotFound && (e.Proof != providers.ProofAbsent || ownResults(a, tag) != 1) {
				t.Fatalf("%d: %+v of %q", i, e, a)
			}
		}
		if len(ev) != len(occs) {
			t.Fatalf("%d evidences", len(ev))
		}
	})
}

// ownResults counts the lines of answer that can be the search tag's own
// result: a SEARCH, or an ESEARCH with tag and UID.
func ownResults(answer, tag string) int {
	n := 0
	for _, line := range strings.Split(answer, "\r\n") {
		up := strings.ToUpper(line)
		switch {
		case up == "* SEARCH" || strings.HasPrefix(up, "* SEARCH "):
			n++
		case regexp.MustCompile(`^\* (?i:ESEARCH) ?\(TAG ("` + tag + `"|` + tag + `)\) UID`).MatchString(line):
			// go-imap's client reads a response's name in any case, and
			// takes the space before a list as optional.
			n++
		}
	}
	return n
}
