package imap

import (
	"bytes"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
)

// recording is a connection that keeps what is written to it and reads
// nothing.
type recording struct {
	net.Conn
	mu      sync.Mutex
	written bytes.Buffer
	once    sync.Once
	done    chan struct{}
	greeted bool
}

// Read greets once, with capabilities enough for every command the client
// has, then waits for the end.
func (r *recording) Read(p []byte) (int, error) {
	if !r.greeted {
		r.greeted = true
		return copy(p, "* OK [CAPABILITY IMAP4rev1 MOVE UIDPLUS UNSELECT ENABLE CONDSTORE] hi\r\n"), nil
	}
	<-r.done
	return 0, io.EOF
}

func (r *recording) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.written.Write(p)
}
func (r *recording) Close() error {
	r.once.Do(func() { close(r.done) })
	return nil
}
func (r *recording) SetDeadline(time.Time) error      { return nil }
func (r *recording) SetReadDeadline(time.Time) error  { return nil }
func (r *recording) SetWriteDeadline(time.Time) error { return nil }

func (r *recording) bytes() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.written.String()
}

func newRecorded() (*wire, *recording) {
	r := &recording{done: make(chan struct{})}
	return newWire(r, time.Second), r
}

// T33: every command outside the allowlist is refused before a byte of it
// reaches the connection, and closes the session; so is an allowed one no
// charge was spent for.
func TestT33TheWriterRefusesWhatIsNotAllowed(t *testing.T) {
	refused := []string{
		"T1 SELECT INBOX", "T1 STORE 1 +FLAGS (\\Seen)", "T1 UID STORE 1 +FLAGS (\\Deleted)", "T1 COPY 1 Junk",
		"T1 UID COPY 1 Junk", "T1 MOVE 1 Junk", "T1 UID MOVE 1 Junk", "T1 EXPUNGE", "T1 UID EXPUNGE 1", "T1 CLOSE",
		"T1 APPEND INBOX {3}", "T1 CREATE x", "T1 DELETE INBOX", "T1 RENAME a b", "T1 SUBSCRIBE a", "T1 UNSUBSCRIBE a",
		"T1 STARTTLS", "T1 IDLE", "T1 UNSELECT", "T1 ID NIL", "T1 NAMESPACE", "T1 STATUS INBOX (MESSAGES)",
		"T1 ENABLE QRESYNC", "T1 ENABLE UTF8=ACCEPT", "T1 ENABLE CONDSTORE QRESYNC", "T1 AUTHENTICATE XOAUTH2 dG9r",
		"T1 SETMETADATA INBOX (/x y)", "T1 SETACL INBOX me rw", "T1 FETCH 1 (BODY[])", "T1 UID FETCH 1 (BODY[])",
		"T1 UID FETCH 1 (BODY.PEEK[HEADER])", "T1 UID FETCH 1 (RFC822)", "T1 UID FETCH 1 (ENVELOPE)",
		"T1 UID FETCH 1:* (UID)", "T1 UID FETCH 1 (UID UID)", "T1 UID FETCH 1 ()", "T1 UID FETCH 1 (UID) (VANISHED)",
		"T1 UID SEARCH UNSEEN", "T1 UID SEARCH OR UID 1 UID 2", "T1 SEARCH ALL", "T1 UID SEARCH UID 1:*",
		"T1 LIST \"\" \"*\" RETURN (STATUS (MESSAGES))", "T1 LIST INBOX *", "T1 LSUB \"\" \"*\"", "T1 EXAMINE {5}",
		"T1 EXAMINE INBOX (QRESYNC (1 2))", "T1 LOGOUT now", "T1 CAPABILITY x", "T1 NOOP x", "X1 NOOP", "NOOP",
		"T1 UID", "T1 UID THREAD", "T1 CHECK",
	}
	for _, line := range refused {
		w, r := newRecorded()
		w.grant()
		if _, err := w.Write([]byte(line + "\r\n")); !errors.Is(err, ErrRefused) {
			t.Errorf("%q: %v", line, err)
		}
		if r.bytes() != "" {
			t.Errorf("%q reached the connection: %q", line, r.bytes())
		}
		if _, err := w.Write([]byte("T2 NOOP\r\n")); err == nil {
			t.Errorf("%q: the session went on", line)
		}
	}
	allowed := []string{
		"T1 CAPABILITY", "T1 NOOP", "T1 LOGOUT", "T1 ENABLE CONDSTORE", `T1 LIST "" "*"`, `T1 LIST "" "*" RETURN (SPECIAL-USE)`,
		"T1 EXAMINE INBOX", `T1 EXAMINE "Sent Items" (CONDSTORE)`, "T1 UID FETCH 1:3,5 (UID INTERNALDATE RFC822.SIZE)",
		"T1 UID FETCH 1 (UID FLAGS MODSEQ) (CHANGEDSINCE 12345)", "T1 UID SEARCH UID 1:3,9", "T1 UID SEARCH ALL",
		"T1 UID FETCH 7 (UID INTERNALDATE BODY.PEEK[])", `T1 LOGIN "me" "pw"`, "T1 AUTHENTICATE PLAIN AG1lAHB3",
	}
	for _, line := range allowed {
		w, r := newRecorded()
		if _, err := w.Write([]byte(line + "\r\n")); !errors.Is(err, ErrRefused) || r.bytes() != "" {
			t.Errorf("%q without a charge: %v %q", line, err, r.bytes())
		}
		w, r = newRecorded()
		w.grant()
		if _, err := w.Write([]byte(line + "\r\n")); err != nil || r.bytes() != line+"\r\n" {
			t.Errorf("%q: %v, wrote %q", line, err, r.bytes())
		}
	}
}

// T33: UID FETCH's items go on the wire in one fixed order whatever order
// the client wrote them in (go-imap ranges over a map).
func TestT33TheWriterFixesTheItemOrder(t *testing.T) {
	for _, line := range []string{
		"T1 UID FETCH 1:3 (BODY.PEEK[] RFC822.SIZE UID INTERNALDATE)",
		"T1 UID FETCH 1:3 (INTERNALDATE UID BODY.PEEK[] RFC822.SIZE)",
		"T1 UID FETCH 1:3 (rfc822.size internaldate body.peek[] uid)",
	} {
		w, r := newRecorded()
		w.grant()
		if _, err := w.Write([]byte(line + "\r\n")); err != nil {
			t.Fatal(err)
		}
		if got := r.bytes(); got != "T1 UID FETCH 1:3 (UID INTERNALDATE RFC822.SIZE BODY.PEEK[])\r\n" {
			t.Errorf("%q written as %q", line, got)
		}
	}
	// Through go-imap's client, many times: the map's order changes from
	// run to run, the wire's does not.
	for range 20 {
		w, r := newRecorded()
		w.grant()
		c := imapclient.New(w, nil)
		c.Fetch(imap.UIDSetNum(4), &imap.FetchOptions{UID: true, Flags: true, InternalDate: true, RFC822Size: true, ModSeq: true})
		if got := r.bytes(); got != "T1 UID FETCH 4 (UID FLAGS INTERNALDATE RFC822.SIZE MODSEQ)\r\n" {
			t.Fatalf("written as %q", got)
		}
		_ = c.Close()
	}
}

// T33: the writer holds a line until it is whole, passes a LOGIN's
// literals through, and takes AUTHENTICATE's response line as its own.
func TestT33TheWriterAssemblesLinesAndLiterals(t *testing.T) {
	w, r := newRecorded()
	w.grant()
	for _, part := range []string{"T1 LOG", "IN {5}\r\n", "me\r\nx", " {3}\r\n", "p\"w", "\r\n"} {
		if _, err := w.Write([]byte(part)); err != nil {
			t.Fatalf("%q: %v", part, err)
		}
	}
	if got := r.bytes(); got != "T1 LOGIN {5}\r\nme\r\nx {3}\r\np\"w\r\n" {
		t.Fatalf("written %q", got)
	}
	w.grant()
	if _, err := w.Write([]byte("T2 AUTHENTICATE PLAIN\r\nAG1lAHB3\r\n")); err != nil {
		t.Fatal(err)
	}
	w.grant()
	if _, err := w.Write([]byte("T3 AUTHENTICATE PLAIN\r\nnot base64!\r\n")); !errors.Is(err, ErrRefused) {
		t.Fatalf("a SASL line that is not base64: %v", err)
	}
	w, _ = newRecorded()
	w.grant()
	if _, err := w.Write([]byte("T1 NOOP " + strings.Repeat("x", maxCommand))); !errors.Is(err, ErrRefused) {
		t.Fatalf("a line past its bound: %v", err)
	}
	w, _ = newRecorded()
	w.grant()
	if _, err := w.Write([]byte("T1 NOOP\n")); !errors.Is(err, ErrRefused) {
		t.Fatalf("a line without CR: %v", err)
	}
	w, _ = newRecorded()
	w.grant()
	if _, err := w.Write([]byte("T1 EXAMINE \"a\x01\"\r\n")); !errors.Is(err, ErrRefused) {
		t.Fatalf("a control character: %v", err)
	}
	w.grant()
	if _, err := w.Write([]byte("T1 NOOP\r\n")); err == nil {
		t.Fatal("a refused session wrote again")
	}
}

// T33: what go-imap's client can be asked that writes, or reads more than
// the allowlist, never reaches the host.
func TestT33TheClientsWritingCommandsNeverReachTheHost(t *testing.T) {
	set := imap.UIDSetNum(1)
	for name, send := range map[string]func(c *imapclient.Client){
		"STORE": func(c *imapclient.Client) {
			c.Store(set, &imap.StoreFlags{Op: imap.StoreFlagsAdd, Flags: []imap.Flag{imap.FlagSeen}}, nil)
		},
		"COPY":    func(c *imapclient.Client) { c.Copy(set, "Junk") },
		"MOVE":    func(c *imapclient.Client) { c.Move(set, "Junk") },
		"EXPUNGE": func(c *imapclient.Client) { c.Expunge() },
		"CREATE":  func(c *imapclient.Client) { c.Create("x", nil) },
		"DELETE":  func(c *imapclient.Client) { c.Delete("INBOX") },
		"RENAME":  func(c *imapclient.Client) { c.Rename("a", "b", nil) },
		"SELECT":  func(c *imapclient.Client) { c.Select("INBOX", nil) },
		"BODY[]": func(c *imapclient.Client) {
			c.Fetch(set, &imap.FetchOptions{BodySection: []*imap.FetchItemBodySection{{}}})
		},
		"ENVELOPE":  func(c *imapclient.Client) { c.Fetch(set, &imap.FetchOptions{Envelope: true}) },
		"SUBSCRIBE": func(c *imapclient.Client) { c.Subscribe("x") },
		"STATUS":    func(c *imapclient.Client) { c.Status("INBOX", &imap.StatusOptions{NumMessages: true}) },
		"UNSELECT":  func(c *imapclient.Client) { c.Unselect() },
	} {
		w, r := newRecorded()
		w.grant()
		c := imapclient.New(w, nil)
		send(c)
		_ = c.Close()
		if r.bytes() != "" {
			t.Errorf("%s reached the host: %q", name, r.bytes())
		}
		if !errors.Is(w.failed(), ErrRefused) {
			t.Errorf("%s: %v", name, w.failed())
		}
	}
}
