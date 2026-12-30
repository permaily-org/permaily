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

	"github.com/emersion/go-imap/v2"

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
	// CommandTimeout is each command's, from its line to its tagged answer:
	// providers' CallTimeout (R3).
	CommandTimeout = providers.CallTimeout
)

// pending is a command written and not yet answered with its tag.
type pending struct {
	tag, name string
	// body says the command asked BODY.PEEK[], so its answer may carry a
	// body's literal.
	body bool
	// uids is a UID FETCH's set: a response with what it asked for any
	// other UID is refused. set is it parsed, once (contains).
	uids string
	set  imap.UIDSet
	// sasl: an AUTHENTICATE without an initial response, whose response
	// line the writer takes until the host answers it.
	sasl bool
	// rd is what the preflight reads of the command's own answer.
	rd *reading
	// seq is the command's place among those written, from 1: a response
	// whose first byte was read before it was written is not its answer.
	seq uint64
}

// reading is what the preflight read of one command's answer in its window,
// from its line written to its tagged answer: what the session decides
// from, rather than what go-imap's client made of the responses, which it
// hands to whichever command waits when it decodes them, drops when one
// repeats a UID, and merges or replaces when they repeat. It is kept, by
// the command's name, until the next command of that name begins.
type reading struct {
	name, tag string
	// results counts a UID SEARCH's own results: a SEARCH, or an ESEARCH
	// with its tag and UID. More than one is refused.
	results int
	// codes counts an EXAMINE's UIDVALIDITY and UIDNEXT; one of either
	// twice is refused.
	codes map[string]int
	// uids are a UID FETCH's answers, gathered per UID of its set; anon
	// counts the FETCH responses in its window that name no UID.
	uids map[uint32]*gathered
	anon int
}

// gathered is what a UID FETCH's responses said of one UID of its set, all
// of them together: any number of responses, flag updates among them, each
// field once or always the same.
type gathered struct {
	data    bool // a date, a size or a body
	hasDate bool
	date    string // INTERNALDATE as quoted
	hasSize bool
	size    int64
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
	readings map[string]*reading // the last command of each name
	seq      uint64              // commands begun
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
// met before the decoder holds what passes it. What it hands over is the
// chunk as read, but a body sent as a quoted string, held until it ends and
// handed over as the literal it is equivalent to (scanner.out).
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
			w.ready = w.scan.out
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
	p.rd = &reading{name: p.name, tag: p.tag}
	w.seq++
	p.seq = w.seq
	if w.readings == nil {
		w.readings = map[string]*reading{}
	}
	w.readings[p.name] = p.rd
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

// fetched checks one FETCH response, f, and gathers what it carries. One
// that carries what UID FETCH asks (a date, a size, a body) must answer a
// UID FETCH that waits, for a UID of its set: a response outside the slice
// is refused (T96) before go-imap's client, which hands such a response to
// no command, drops it; so is one no command asked, which go-imap's client
// would hand to the next UID FETCH of that UID as its answer. One with
// only flags is the host's own news of a flag, and passes. For a UID of
// the set, every response is gathered (reading): a field said twice
// differently is refused.
func (w *wire) fetched(f fetchLine, from uint64) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	p := w.waiting("UID FETCH", from)
	if p == nil {
		if f.data {
			return providers.ErrInvalid
		}
		return nil
	}
	if f.uid == 0 || !p.contains(f.uid) {
		if f.data {
			return providers.ErrInvalid
		}
		if f.uid == 0 && p.rd != nil {
			p.rd.anon++
		}
		return nil
	}
	if p.rd == nil {
		return nil
	}
	if p.rd.uids == nil {
		p.rd.uids = map[uint32]*gathered{}
	}
	g := p.rd.uids[f.uid]
	if g == nil {
		g = &gathered{}
		p.rd.uids[f.uid] = g
	}
	g.data = g.data || f.data
	if f.hasDate {
		if g.hasDate && g.date != f.date {
			return providers.ErrInvalid
		}
		g.hasDate, g.date = true, f.date
	}
	if f.hasSize {
		if g.hasSize && g.size != f.size {
			return providers.ErrInvalid
		}
		g.hasSize, g.size = true, f.size
	}
	return nil
}

// fetchLine is what the preflight read of one FETCH response.
type fetchLine struct {
	uid     uint32
	data    bool
	hasDate bool
	date    string
	hasSize bool
	size    int64
}

// searchAnswer is what the preflight read of one SEARCH or ESEARCH response.
type searchAnswer struct {
	numbered bool   // "* 3 SEARCH": no response go-imap should take
	esearch  bool   // ESEARCH, not SEARCH
	tag      string // the ESEARCH's TAG correlator
	tagged   bool   // it had one, and it was read whole
	uid      bool   // the ESEARCH says its numbers are UIDs
	twice    bool   // the ESEARCH says one return item twice
}

// searched checks one SEARCH or ESEARCH response: the answer of the UID
// SEARCH that waits, an ESEARCH with that command's tag and UID, the only
// result of that command. go-imap's client gives a SEARCH to any search
// waiting when it decodes it and merges two, gives an ESEARCH without a tag
// to any, drops one with another tag, and lets a second replace the first:
// none of those is ever the command's complete answer, so each is refused;
// nor is an ESEARCH that says a return item twice, of which go-imap's
// client keeps the last.
func (w *wire) searched(l searchAnswer, from uint64) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	p := w.waiting("UID SEARCH", from)
	switch {
	case p == nil, l.numbered, l.twice:
		return providers.ErrInvalid
	case l.esearch && (!l.tagged || l.tag != p.tag || !l.uid):
		return providers.ErrInvalid
	}
	if p.rd != nil {
		p.rd.results++
		if p.rd.results > 1 {
			return providers.ErrInvalid
		}
	}
	return nil
}

// selectCode checks an untagged response's code: a UIDVALIDITY or a UIDNEXT
// is an EXAMINE's, which go-imap's client gives to whichever select waits
// when it decodes it, so it is refused outside an EXAMINE's window, and
// twice in one.
func (w *wire) selectCode(code string, from uint64) error {
	if code != "UIDVALIDITY" && code != "UIDNEXT" {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	p := w.waiting("EXAMINE", from)
	if p == nil {
		return providers.ErrInvalid
	}
	if p.rd != nil {
		if p.rd.codes == nil {
			p.rd.codes = map[string]int{}
		}
		p.rd.codes[code]++
		if p.rd.codes[code] > 1 {
			return providers.ErrInvalid
		}
	}
	return nil
}

// listed checks a LIST response: a LIST's answer, which go-imap's client
// adds to whichever LIST waits when it decodes it, so it is refused
// outside a LIST's window.
func (w *wire) listed(from uint64) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.waiting("LIST", from) == nil {
		return providers.ErrInvalid
	}
	return nil
}

// waiting is the command of name that waits for its tagged answer, or nil;
// w.mu held. from is the commands begun when the response's first byte was
// read: a command written after it was not asked yet, so the response is
// not its answer (nil), whatever go-imap's client, which hands a response
// over once it ends, makes of it.
func (w *wire) waiting(name string, from uint64) *pending {
	for i := range w.pending {
		if w.pending[i].name == name {
			if w.pending[i].seq > from {
				return nil
			}
			return &w.pending[i]
		}
	}
	return nil
}

// begun is the number of commands begun.
func (w *wire) begun() uint64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.seq
}

// last is a copy of what the preflight read of the last command of name,
// once its tagged answer has been read; nil when none began.
func (w *wire) last(name string) *reading {
	w.mu.Lock()
	defer w.mu.Unlock()
	rd := w.readings[name]
	if rd == nil {
		return nil
	}
	c := *rd
	c.uids = make(map[uint32]*gathered, len(rd.uids))
	for k, v := range rd.uids {
		g := *v
		c.uids[k] = &g
	}
	return &c
}

// contains says uid is in a UID FETCH's set, parsed at its first response.
func (p *pending) contains(uid uint32) bool {
	if p.set == nil {
		p.set = uidSet(p.uids)
	}
	return p.set.Contains(imap.UID(uid))
}

// uidSet is a set as uidSetShape allows it, read once a command begins so
// a response costs no parse of it: a part that is no UID left out.
func uidSet(v string) imap.UIDSet {
	var set imap.UIDSet
	for _, part := range strings.Split(v, ",") {
		a, b, isRange := strings.Cut(part, ":")
		lo, err := strconv.ParseUint(a, 10, 32)
		if err != nil || lo == 0 {
			continue
		}
		hi := lo
		if isRange {
			if hi, err = strconv.ParseUint(b, 10, 32); err != nil || hi == 0 {
				continue
			}
		}
		set = append(set, imap.UIDRange{Start: imap.UID(min(lo, hi)), Stop: imap.UID(max(lo, hi))})
	}
	return set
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

	// out is what the last chunk hands go-imap's decoder: its bytes, but a
	// body's quoted string, held in qbody (decoded, within MaxLine) until
	// its closing quote and then handed over as "{n}\r\n" and its bytes.
	out   []byte
	qbody []byte
	hold  bool // the byte just read is held, not handed over

	st     int
	line   int   // non-literal bytes of this physical line
	lit    int64 // bytes of the literal being passed
	body   bool  // the literal is a body's
	num    int64 // a literal's announced length, as read
	digits int
	n      int64 // bytes of this chunk counted against MaxAnswer

	started     bool   // the response's first byte was read
	from        uint64 // the commands begun then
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

	// The values the session decides from (reading): a FETCH response's
	// date and size, an ESEARCH's tag and whether it says UID.
	capture  int    // the quoted string being read is kept: capDate, capTag
	capt     []byte // its bytes so far
	captBad  bool   // it held an escape, or was longer than maxCapture
	uidSeen  bool
	hasDate  bool
	date     string
	hasSize  bool
	size     int64
	esTag    string
	esTagged bool // the tag was read whole, once
	esTagBad bool // a tag too long to compare, or a second one
	esFirst  bool // the first word after the correlator was read
	esUID    bool // and it was UID
	esItems  uint8
	esValue  bool // the next word is a return item's value
	esTwice  bool // a return item said twice, or one go-imap's client drops
}

// What a quoted string is kept for.
const (
	capNone = iota
	capDate // a FETCH response's INTERNALDATE
	capTag  // an ESEARCH's TAG correlator
)

// maxCapture is the longest quoted string kept: a date-time is 26 bytes,
// and a tag of go-imap's client a few.
const maxCapture = 64

const (
	stLine = iota
	stCR
	stQuoted
	stEscape
	stMarker // inside {digits}
	stMarkerCR
	stMarkerLF
	stLiteral
	stBodyQuoted // a body's quoted string
	stBodyEscape // after a backslash in it
)

// maxTok is as much of a token as the scanner keeps: enough for a
// response's type, a code's name and "BODY[]".
const maxTok = 32

// feed scans one chunk of the server's bytes, and leaves in out what of
// it go-imap's decoder is handed.
func (s *scanner) feed(b []byte) error {
	s.n = 0
	s.out = s.out[:0]
	for i := 0; i < len(b); i++ {
		if s.st == stLiteral {
			n := min(int64(len(b)-i), s.lit)
			if !s.body {
				s.n += n
			}
			s.out = append(s.out, b[i:i+int(n)]...)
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
		if !s.hold {
			s.out = append(s.out, b[i])
		}
		s.hold = false
	}
	return s.w.count(s.n)
}

// bodyQuoted reads a byte of a body's quoted string, held: its escapes
// (only \" and \\, RFC 9051's quoted-specials) decoded into qbody, no CR,
// LF or NUL; at its closing quote, the literal it is equivalent to is
// handed over in its place. MaxLine bounds it, as every byte of a line.
func (s *scanner) bodyQuoted(c byte) error {
	s.hold = true
	switch {
	case c == '\r' || c == '\n' || c == 0:
		return providers.ErrInvalid
	case s.st == stBodyEscape:
		if c != '"' && c != '\\' {
			return providers.ErrInvalid
		}
		s.st = stBodyQuoted
	case c == '\\':
		s.st = stBodyEscape
		return nil
	case c == '"':
		s.st = stLine
		s.out = strconv.AppendInt(append(s.out, '{'), int64(len(s.qbody)), 10)
		s.out = append(append(s.out, '}', '\r', '\n'), s.qbody...)
		s.qbody = s.qbody[:0]
		return nil
	}
	s.qbody = append(s.qbody, c)
	return nil
}

func (s *scanner) byte(c byte) error {
	if !s.started {
		s.started, s.from = true, s.w.begun()
	}
	s.line++
	if s.line > MaxLine {
		return providers.ErrBounds
	}
	switch s.st {
	case stBodyQuoted, stBodyEscape:
		return s.bodyQuoted(c)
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
			s.captBad = true // neither a date nor a tag holds one
		case '"':
			s.st = stLine
			return s.endCapture()
		case '\r', '\n':
			return providers.ErrInvalid // a quoted string holds no line's end
		default:
			if s.capture != capNone {
				if len(s.capt) < maxCapture {
					s.capt = append(s.capt, c)
				} else {
					s.captBad = true
				}
			}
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
		// go-imap v2.0.0-beta.10's client never returns from a capability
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
			// A body as a quoted string (RFC 9051's nstring) wedges
			// go-imap's client: it is held and handed over as the literal
			// it is equivalent to (bodyQuoted), ahead of its UID refused
			// as a literal is (startLiteral).
			if s.uid == 0 {
				return providers.ErrInvalid
			}
			s.afterBody = false
			s.st, s.hold = stBodyQuoted, true
			s.qbody = s.qbody[:0]
			return s.count()
		}
		s.afterStatus = false
		s.st = stQuoted
		s.startCapture()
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
	raw := string(s.tok)
	t := strings.ToUpper(raw)
	s.tok = s.tok[:0]
	prev := s.last
	s.last = t
	n := len(s.words)
	if s.code == 0 && n >= 2 && s.words[0] == "*" && s.words[1] == "ESEARCH" {
		s.esearchWord(prev, raw, t)
	}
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
		case len(s.words) == 2 && s.words[0] == "*" && isCapList(t):
			s.capList = true
		case len(s.words) == 3 && s.words[0] == "*" && isNumber(s.words[1]) && (isStatus(t) || isCapList(t)):
			// "* 1 OK": no response, but go-imap's client drops the number
			// and reads the status, its code and its list with it.
			return providers.ErrInvalid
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
		switch prev {
		case "UID":
			v, err := strconv.ParseUint(t, 10, 32)
			if err != nil || s.uidSeen {
				// Two UIDs in one response: go-imap's client hands it
				// over by one and keeps the other.
				return providers.ErrInvalid
			}
			s.uid, s.uidSeen = uint32(v), true
		case "RFC822.SIZE":
			v, err := strconv.ParseInt(t, 10, 64)
			if err != nil || s.hasSize && s.size != v {
				return providers.ErrInvalid
			}
			s.hasSize, s.size = true, v
		}
	}
	return nil
}

// esearchWord reads a word of an ESEARCH response after its first two: the
// TAG correlator's value as an atom, whether the first word after the
// correlator is UID, and each return item go-imap's client reads, which
// must not come twice.
func (s *scanner) esearchWord(prev, raw, t string) {
	switch {
	case s.depth == 1 && prev == "TAG":
		s.setTag(raw, len(raw) >= maxTok)
	case s.depth == 0 && !s.esFirst:
		s.esFirst, s.esUID = true, t == "UID"
		if !s.esUID {
			s.esItem(t)
		}
	case s.depth == 0:
		s.esItem(t)
	}
}

// esItems are the return items go-imap's client keeps, the last of each.
var esItems = map[string]uint8{"ALL": 1, "MIN": 2, "MAX": 4, "COUNT": 8, "MODSEQ": 16}

// esItem reads a word of an ESEARCH's return data, which go-imap's client
// takes as a name and one value, again and again: a name it keeps, once
// (a second says two things, and it keeps the last); then its value, one
// word (a value of any other shape stops its decoder). Any other name it
// drops with its value, and what that said is lost: refused too.
func (s *scanner) esItem(t string) {
	if s.esValue {
		s.esValue = false
		return
	}
	bit := esItems[t]
	if bit == 0 || s.esItems&bit != 0 {
		s.esTwice = true
	}
	s.esItems |= bit
	s.esValue = true
}

// setTag keeps an ESEARCH's tag; one too long to have been read whole, or
// a second, leaves none.
func (s *scanner) setTag(v string, bad bool) {
	if bad || s.esTagged || s.esTagBad {
		s.esTag, s.esTagged, s.esTagBad = "", false, true
		return
	}
	s.esTag, s.esTagged = v, true
}

// startCapture decides whether the quoted string starting is kept: a FETCH
// response's INTERNALDATE, an ESEARCH's TAG.
func (s *scanner) startCapture() {
	s.capture, s.capt, s.captBad = capNone, s.capt[:0], false
	if s.code != 0 || s.depth != 1 {
		return
	}
	switch k := s.kind(); {
	case k == "FETCH" && s.last == "INTERNALDATE":
		s.capture = capDate
	case k == "ESEARCH" && s.last == "TAG":
		s.capture = capTag
	}
}

// endCapture ends a quoted string kept: a date said twice differently in
// one response is refused; a date with an escape, or too long, is no date.
func (s *scanner) endCapture() error {
	what := s.capture
	s.capture = capNone
	switch what {
	case capDate:
		if s.captBad {
			return nil
		}
		v := string(s.capt)
		if s.hasDate && s.date != v {
			return providers.ErrInvalid
		}
		s.hasDate, s.date = true, v
	case capTag:
		s.setTag(string(s.capt), s.captBad)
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

// isCapList says whether a response is a list go-imap's client reads as
// capabilities.
func isCapList(t string) bool { return t == "CAPABILITY" || t == "ENABLED" }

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
		if err := s.w.selectCode(s.codeWord, s.from); err != nil {
			return err
		}
		var err error
		switch k := s.kind(); k {
		case "FETCH":
			err = s.w.fetched(fetchLine{uid: s.uid, data: s.data, hasDate: s.hasDate, date: s.date, hasSize: s.hasSize, size: s.size}, s.from)
		case "SEARCH", "ESEARCH":
			err = s.w.searched(searchAnswer{numbered: s.words[1] != k, esearch: k == "ESEARCH", tag: s.esTag, tagged: s.esTagged, uid: s.esUID, twice: s.esTwice}, s.from)
		case "LIST":
			err = s.w.listed(s.from)
		}
		if err != nil {
			return err
		}
		return s.w.untagged(s.kind())
	}
	s.w.answered(s.words[0], s.codeWord)
	return nil
}

func (s *scanner) reset() {
	s.st = stLine
	s.started, s.from = false, 0
	s.line, s.tokens, s.depth, s.code, s.uid = 0, 0, 0, 0, 0
	s.data = false
	s.words = s.words[:0]
	s.tok = s.tok[:0]
	s.last, s.codeWord = "", ""
	s.text, s.afterStatus, s.capList, s.afterBody = false, false, false, false
	s.capture, s.capt, s.captBad = capNone, s.capt[:0], false
	s.uidSeen, s.hasDate, s.date, s.hasSize, s.size = false, false, "", false, 0
	s.esTag, s.esTagged, s.esTagBad, s.esFirst, s.esUID = "", false, false, false, false
	s.esItems, s.esValue, s.esTwice = 0, false, false
}

func isNumber(v string) bool {
	_, err := strconv.ParseUint(v, 10, 32)
	return err == nil
}
