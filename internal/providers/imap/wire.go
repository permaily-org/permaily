package imap

import (
	"errors"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/permaily-org/permaily/internal/providers"
)

// The wrapped connection's bounds (ADR 0042, "The client and its bounds"):
// what any answer can make the enclave hold, checked before go-imap's
// decoder is handed a byte of it.
const (
	// MaxLine is a physical line of an answer, its literals left out.
	MaxLine = 64 << 10
	// MaxLiteral is any literal but a message's body; MaxBodyLiteral a
	// BODY[] literal, at most MaxMessageBytes plus the byte that says the
	// message is too large.
	MaxLiteral     = 64 << 10
	MaxBodyLiteral = providers.MaxMessageBytes + 1
	// MaxAnswer is everything a command is answered with but body
	// literals.
	MaxAnswer = providers.MaxIMAPAnswerBytes
	// MaxDepth is the nesting of parentheses, MaxTokens the tokens of one
	// response, MaxUnsolicited the responses a command is not answered
	// with.
	MaxDepth       = 16
	MaxTokens      = 10_000
	MaxUnsolicited = 1_000
	// CommandTimeout is each command's, from its line to its tagged answer.
	CommandTimeout = 30 * time.Second
)

// pending is a command written and not yet answered with its tag.
type pending struct {
	tag, name string
	// body says the command asked BODY.PEEK[], so its answer may carry a
	// body's literal.
	body bool
	// uids is a UID FETCH's set: a response with what it asked for any
	// other UID is refused.
	uids string
	// sasl: an AUTHENTICATE without an initial response, whose response
	// line the writer takes until the host answers it.
	sasl bool
}

// solicited are the untagged responses each command is answered with; any
// other is unsolicited and counted against MaxUnsolicited.
var solicited = map[string][]string{
	"CAPABILITY":   {"CAPABILITY"},
	"LOGIN":        {"CAPABILITY"},
	"AUTHENTICATE": {"CAPABILITY"},
	"ENABLE":       {"ENABLED"},
	"LIST":         {"LIST"},
	"EXAMINE":      {"EXISTS", "RECENT", "FLAGS", "OK"},
	"UID FETCH":    {"FETCH"},
	"UID SEARCH":   {"SEARCH", "ESEARCH"},
	"NOOP":         {"EXISTS", "RECENT", "EXPUNGE", "FETCH"},
	"LOGOUT":       {"BYE"},
}

// wire is the connection go-imap's client is given (ADR 0042, "The client
// and its bounds"): its writes go through the command writer (writer.go),
// its reads through the preflight (the scanner below). Only the client's
// reading goroutine reads it.
type wire struct {
	tc      net.Conn
	timeout time.Duration

	// The command writer's state, under wmu.
	wmu  sync.Mutex
	wbuf []byte
	wlit int64 // bytes of a literal of the command being written
	cont bool  // the LOGIN being written continues after its literal

	// The preflight's state: the reading goroutine's alone.
	scan  scanner
	raw   []byte
	ready []byte
	rerr  error

	// What both sides share, under mu.
	mu       sync.Mutex
	pending  []pending
	permits  int // tagged commands charged and not yet written
	caps     int // CAPABILITY commands of go-imap's own, charged ahead
	answer   int64
	unsol    int
	deadline time.Time // the call's, from its context
	failure  error
	authCaps bool // the last authentication's tagged OK carried CAPABILITY
	commands []string
}

func newWire(tc net.Conn, timeout time.Duration) *wire {
	w := &wire{tc: tc, timeout: timeout, raw: make([]byte, 32<<10)}
	w.scan.w = w
	_ = tc.SetDeadline(time.Now().Add(timeout)) // the greeting's
	return w
}

// fail records the session's first failure, closes the connection, and
// answers the failure recorded.
func (w *wire) fail(err error) error {
	w.mu.Lock()
	if w.failure == nil {
		w.failure = err
	}
	err = w.failure
	w.mu.Unlock()
	_ = w.tc.Close()
	return err
}

// failed is the session's failure, if any.
func (w *wire) failed() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.failure
}

// saslLine says the line being written is an AUTHENTICATE's response: one
// waits for its tagged answer, and has not been given its line. It takes
// the one line.
func (w *wire) saslLine() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	for i, p := range w.pending {
		if p.sasl {
			w.pending[i].sasl = false
			return true
		}
	}
	return false
}

// grant lets one more tagged command be written, once charged.
func (w *wire) grant() {
	w.mu.Lock()
	w.permits++
	w.mu.Unlock()
}

// grantCaps lets go-imap's client write a CAPABILITY of its own (the one it
// sends after an authentication answered without the code), charged ahead.
func (w *wire) grantCaps() {
	w.mu.Lock()
	w.caps++
	w.mu.Unlock()
}

// revoke drops the permits a call did not use, so nothing later is written
// on a charge it did not make.
func (w *wire) revoke() {
	w.mu.Lock()
	w.permits = 0
	w.mu.Unlock()
}

// setDeadline is the call's context's deadline; zero: none.
func (w *wire) setDeadline(d time.Time) {
	w.mu.Lock()
	w.deadline = d
	w.mu.Unlock()
}

// sawAuthCaps says the last authentication's tagged OK carried its
// capabilities, so go-imap's client holds them without asking.
func (w *wire) sawAuthCaps() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.authCaps
}

// ---- net.Conn ----

// Close is go-imap's client closing the connection, as it does when its
// reader stops on an answer it cannot decode: the session has failed, and
// nothing more is written.
func (w *wire) Close() error {
	_ = w.fail(providers.ErrUnavailable)
	return nil
}

func (w *wire) LocalAddr() net.Addr  { return w.tc.LocalAddr() }
func (w *wire) RemoteAddr() net.Addr { return w.tc.RemoteAddr() }

// SetDeadline, SetReadDeadline and SetWriteDeadline are go-imap's: the
// wire keeps its own, each command's CommandTimeout or the call's context's
// if sooner, and ignores the client's.
func (w *wire) SetDeadline(time.Time) error      { return nil }
func (w *wire) SetReadDeadline(time.Time) error  { return nil }
func (w *wire) SetWriteDeadline(time.Time) error { return nil }

// ---- The preflight ----

// Read hands go-imap's decoder only bytes the preflight has checked: a
// chunk is scanned whole before any of it is handed over, so a bound is
// met before the decoder holds what passes it.
func (w *wire) Read(p []byte) (int, error) {
	for len(w.ready) == 0 {
		if w.rerr != nil {
			return 0, w.rerr
		}
		if err := w.failed(); err != nil {
			return 0, err
		}
		n, err := w.tc.Read(w.raw)
		if n > 0 {
			if serr := w.scan.feed(w.raw[:n]); serr != nil {
				return 0, w.fail(serr)
			}
			w.ready = w.raw[:n]
		}
		if err != nil {
			w.rerr = w.readError(err)
		}
	}
	n := copy(p, w.ready)
	w.ready = w.ready[n:]
	return n, nil
}

// readError is what a failed read ends the session with: the failure that
// closed it, a timeout, or the host gone (BYE, a reset, the end).
func (w *wire) readError(err error) error {
	if f := w.failed(); f != nil {
		return f
	}
	var ne net.Error
	if errors.Is(err, os.ErrDeadlineExceeded) || errors.As(err, &ne) && ne.Timeout() {
		return w.fail(providers.ErrTimeout)
	}
	if errors.Is(err, io.EOF) {
		_ = w.fail(providers.ErrUnavailable)
		return io.EOF
	}
	return w.fail(providers.ErrUnavailable)
}

// begin starts a command's window: its answer's bytes and its unsolicited
// responses counted from zero, its deadline CommandTimeout or the call's.
func (w *wire) begin(p pending) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.pending = append(w.pending, p)
	w.commands = append(w.commands, p.name)
	w.answer, w.unsol = 0, 0
	d := time.Now().Add(w.timeout)
	if !w.deadline.IsZero() && w.deadline.Before(d) {
		d = w.deadline
	}
	_ = w.tc.SetDeadline(d)
}

// answered ends the window of the command with tag; with none left
// waiting, the connection waits for the next command without a deadline.
func (w *wire) answered(tag, code string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for i, p := range w.pending {
		if p.tag != tag {
			continue
		}
		if p.name == "LOGIN" || p.name == "AUTHENTICATE" {
			w.authCaps = code == "CAPABILITY"
		}
		w.pending = append(w.pending[:i], w.pending[i+1:]...)
		break
	}
	if len(w.pending) == 0 {
		_ = w.tc.SetDeadline(time.Time{})
	}
}

// count adds n bytes to the command's answer.
func (w *wire) count(n int64) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.answer += n
	if w.answer > MaxAnswer {
		return providers.ErrBounds
	}
	return nil
}

// bodyAllowed says a command waiting asked for a body.
func (w *wire) bodyAllowed() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, p := range w.pending {
		if p.body {
			return true
		}
	}
	return false
}

// fetched checks one FETCH response while a UID FETCH waits: one that
// carries what UID FETCH asks (a date, a size, a body) must name a UID of
// the command's set. A response outside the slice is refused (T96) before
// go-imap's client, which hands such a response to no command, drops it.
// One with only flags is the host's own news of a flag, and passes.
func (w *wire) fetched(uid uint32, data bool) error {
	if !data {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, p := range w.pending {
		if p.name == "UID FETCH" && (uid == 0 || !inSet(p.uids, uid)) {
			return providers.ErrInvalid
		}
	}
	return nil
}

// inSet says uid is in a set as uidSetShape allows it.
func inSet(set string, uid uint32) bool {
	for _, part := range strings.Split(set, ",") {
		a, b, isRange := strings.Cut(part, ":")
		lo, err := strconv.ParseUint(a, 10, 32)
		if err != nil {
			continue
		}
		hi := lo
		if isRange {
			if hi, err = strconv.ParseUint(b, 10, 32); err != nil {
				continue
			}
		}
		lo, hi = min(lo, hi), max(lo, hi)
		if uint64(uid) >= lo && uint64(uid) <= hi {
			return true
		}
	}
	return false
}

// untagged counts one untagged response of kind against the commands
// waiting.
func (w *wire) untagged(kind string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, p := range w.pending {
		for _, k := range solicited[p.name] {
			if k == kind {
				return nil
			}
		}
	}
	if len(w.commands) == 0 {
		return nil // the greeting
	}
	w.unsol++
	if w.unsol > MaxUnsolicited {
		return providers.ErrBounds
	}
	return nil
}

// scanner reads an IMAP server's answers a byte at a time, as far as the
// bounds need: lines, quoted strings, literals and their announced lengths,
// parentheses, tokens, and the first words of each response, which say what
// it is. It decides nothing else; go-imap's decoder parses what it lets
// through.
type scanner struct {
	w *wire

	st     int
	line   int   // non-literal bytes of this physical line
	lit    int64 // bytes of the literal being passed
	body   bool  // the literal is a body's
	num    int64 // a literal's announced length, as read
	digits int
	n      int64 // bytes of this chunk counted against MaxAnswer

	tokens      int
	depth       int
	uid         uint32   // a FETCH response's UID
	data        bool     // a FETCH response carries a date, a size or a body
	words       []string // the response's first three words
	tok         []byte   // the token being read (its first bytes)
	last        string   // the last token read
	codeWord    string   // the response code's name
	capList     bool     // inside a capability list: atoms only
	afterBody   bool     // a FETCH's BODY[] was read: its literal or NIL follows
	text        bool     // the rest of the line is human text
	code        int      // inside a response code: its bracket depth
	afterStatus bool     // a status was just read: a code or text follows
}

const (
	stLine = iota
	stCR
	stQuoted
	stEscape
	stMarker // inside {digits}
	stMarkerCR
	stMarkerLF
	stLiteral
)

// maxTok is as much of a token as the scanner keeps: enough for a
// response's type, a code's name and "BODY[]".
const maxTok = 32

// feed scans one chunk of the server's bytes.
func (s *scanner) feed(b []byte) error {
	s.n = 0
	for i := 0; i < len(b); i++ {
		if s.st == stLiteral {
			n := min(int64(len(b)-i), s.lit)
			if !s.body {
				s.n += n
			}
			s.lit -= n
			i += int(n) - 1
			if s.lit == 0 {
				s.st = stLine
			}
			continue
		}
		s.n++
		if err := s.byte(b[i]); err != nil {
			return err
		}
	}
	return s.w.count(s.n)
}

func (s *scanner) byte(c byte) error {
	s.line++
	if s.line > MaxLine {
		return providers.ErrBounds
	}
	switch s.st {
	case stCR:
		if c != '\n' {
			// A CR alone, or an LF alone below, is a line's end to go-imap's
			// decoder and not to the preflight, or the reverse: refused, so
			// the two never disagree on where a response ends.
			return providers.ErrInvalid
		}
		return s.endLine()
	case stQuoted:
		switch c {
		case '\\':
			s.st = stEscape
		case '"':
			s.st = stLine
		case '\r', '\n':
			return providers.ErrInvalid // a quoted string holds no line's end
		}
		return nil
	case stEscape:
		if c == '\r' || c == '\n' {
			return providers.ErrInvalid
		}
		s.st = stQuoted
		return nil
	case stMarker:
		switch {
		case c >= '0' && c <= '9':
			s.digits++
			if s.digits > 10 {
				return providers.ErrBounds
			}
			s.num = s.num*10 + int64(c-'0')
			return nil
		case c == '}' && s.digits > 0:
			s.st = stMarkerCR
			return nil
		}
		s.st = stLine // not a marker: the decoder refuses it
	case stMarkerCR:
		if c == '\r' {
			s.st = stMarkerLF
			return nil
		}
		s.st = stLine
	case stMarkerLF:
		if c == '\n' {
			return s.startLiteral()
		}
		return providers.ErrInvalid
	}
	return s.plain(c)
}

// plain reads a byte of a line outside a quoted string or a marker.
func (s *scanner) plain(c byte) error {
	switch c {
	case '\r':
		s.st = stCR
		return s.endToken()
	case '\n':
		return providers.ErrInvalid
	}
	if s.text {
		return nil
	}
	switch c {
	case ' ', '(', ')', '"':
		// The token before ends first: it may open a capability list.
		if err := s.endToken(); err != nil {
			return err
		}
	}
	if s.capList && (strings.IndexByte(`(){%*"\`, c) >= 0 || c < 0x20 || c == 0x7f) {
		// go-imap v2.0.0-beta.9's client never returns from a capability
		// list holding a parenthesis (it spins): a list is atoms, or
		// refused before the decoder sees it.
		return providers.ErrInvalid
	}
	switch c {
	case ' ':
		return nil
	case '(':
		if s.afterBody {
			return providers.ErrInvalid
		}
		s.depth++
		if s.depth > MaxDepth {
			return providers.ErrBounds
		}
		return s.count()
	case ')':
		if s.afterBody {
			return providers.ErrInvalid
		}
		if s.depth > 0 {
			s.depth--
		}
		return nil
	case '"':
		if s.afterBody {
			// A body as a quoted string wedges go-imap's client: a body is
			// a literal, or NIL.
			return providers.ErrInvalid
		}
		s.afterStatus = false
		s.st = stQuoted
		return s.count()
	case '{':
		if len(s.tok) == 0 {
			s.st, s.num, s.digits = stMarker, 0, 0
			return nil
		}
	case '[':
		if s.afterStatus && len(s.tok) == 0 {
			s.afterStatus = false
			s.code = 1
			return nil
		}
		if s.code > 0 {
			s.code++
		}
	case ']':
		if s.code == 1 {
			err := s.endToken()
			s.code = 0
			s.capList = false
			s.text = true // the code's end: text follows
			return err
		}
		if s.code > 1 {
			s.code--
		}
	}
	if len(s.tok) == 0 {
		if s.afterStatus {
			// A status without a code: the rest is text.
			s.afterStatus = false
			s.text = true
			return nil
		}
		if err := s.count(); err != nil {
			return err
		}
	}
	if len(s.tok) < maxTok {
		s.tok = append(s.tok, c)
	}
	return nil
}

// count counts one token of the response.
func (s *scanner) count() error {
	s.tokens++
	if s.tokens > MaxTokens {
		return providers.ErrBounds
	}
	return nil
}

// endToken ends the token being read: one of the response's first words,
// which say what it is, a code's name, an item of a FETCH response, or the
// last token, which says whether a literal that follows is a body's.
func (s *scanner) endToken() error {
	if len(s.tok) == 0 {
		return nil
	}
	t := strings.ToUpper(string(s.tok))
	s.tok = s.tok[:0]
	prev := s.last
	s.last = t
	switch {
	case s.code == 1 && s.codeWord == "":
		s.codeWord = t
		s.capList = t == "CAPABILITY"
	case s.code == 0 && len(s.words) < 3:
		s.words = append(s.words, t)
		switch {
		case len(s.words) == 1 && t == "+":
			s.text = true
		case len(s.words) == 2 && isStatus(t):
			s.afterStatus = true
		case len(s.words) == 2 && s.words[0] == "*" && t == "CAPABILITY":
			s.capList = true
		}
	case s.depth == 1 && s.code == 0 && s.kind() == "FETCH":
		return s.fetchItem(prev, t)
	}
	return nil
}

// fetchItem checks a token at the top of a FETCH response: the name of an
// item a command may ask (BODY[] only while one asked for a body), a
// number, or a body's NIL. Anything else (an ENVELOPE, a BODYSTRUCTURE, a
// section nobody asked) is refused before go-imap's client parses it. It
// reads the UID, and whether the response carries what UID FETCH asks.
func (s *scanner) fetchItem(prev, t string) error {
	if s.afterBody {
		s.afterBody = false
		if t != "NIL" {
			return providers.ErrInvalid
		}
		return nil
	}
	switch t {
	case "UID", "FLAGS", "MODSEQ":
	case "INTERNALDATE", "RFC822.SIZE":
		s.data = true
	case "BODY[]":
		if !s.w.bodyAllowed() {
			return providers.ErrInvalid
		}
		s.data, s.afterBody = true, true
	default:
		if !digits(t) {
			return providers.ErrInvalid
		}
		if prev == "UID" {
			v, err := strconv.ParseUint(t, 10, 32)
			if err != nil {
				return providers.ErrInvalid
			}
			s.uid = uint32(v)
		}
	}
	return nil
}

// isStatus says a response's second word is a status, after which come an
// optional code and text.
func isStatus(t string) bool {
	switch t {
	case "OK", "NO", "BAD", "BYE", "PREAUTH":
		return true
	}
	return false
}

// startLiteral checks a literal's announced length before any of it is
// read: a body's only in the answer to a command that asked for one.
func (s *scanner) startLiteral() error {
	s.body = s.last == "BODY[]" && s.kind() == "FETCH" && s.w.bodyAllowed()
	limit := int64(MaxLiteral)
	if s.body {
		limit = MaxBodyLiteral
		if s.uid == 0 {
			// go-imap's client gives a response to its command by the UID
			// read before the first literal: a body ahead of its UID would
			// be dropped, and read as a message the host does not hold.
			return providers.ErrInvalid
		}
	}
	if s.num > limit {
		return providers.ErrBounds
	}
	if err := s.count(); err != nil {
		return err
	}
	s.afterBody = false
	s.line = 0
	s.lit = s.num
	s.st = stLine
	if s.lit > 0 {
		s.st = stLiteral
	}
	return nil
}

// kind is the response's type: FETCH of "* 3 FETCH", OK of "* OK", the
// status of a tagged response.
func (s *scanner) kind() string {
	if len(s.words) < 2 {
		return ""
	}
	if s.words[0] == "*" && len(s.words) >= 3 && isNumber(s.words[1]) {
		return s.words[2]
	}
	return s.words[1]
}

// endLine ends a physical line outside a literal, which ends the response.
func (s *scanner) endLine() error {
	defer s.reset()
	if len(s.words) == 0 {
		return nil
	}
	switch s.words[0] {
	case "+":
		return nil
	case "*":
		if s.kind() == "FETCH" {
			if err := s.w.fetched(s.uid, s.data); err != nil {
				return err
			}
		}
		return s.w.untagged(s.kind())
	}
	s.w.answered(s.words[0], s.codeWord)
	return nil
}

func (s *scanner) reset() {
	s.st = stLine
	s.line, s.tokens, s.depth, s.code, s.uid = 0, 0, 0, 0, 0
	s.data = false
	s.words = s.words[:0]
	s.tok = s.tok[:0]
	s.last, s.codeWord = "", ""
	s.text, s.afterStatus, s.capList, s.afterBody = false, false, false, false
}

func isNumber(v string) bool {
	_, err := strconv.ParseUint(v, 10, 32)
	return err == nil
}
