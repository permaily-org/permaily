// Package jsonscan reads one JSON value as it streams, keeping only what its
// caller asks for (ADR 0042, "Memory": every list and string bounded by the
// codec). It is the codec under Gmail's and Graph's answers: what a decoder
// skips is read and dropped, never held, and skipping allocates nothing
// whatever its shape; a member's name is compared in place and never held;
// a string value is held only up to the bound its reader gives, and refused
// past it before more is read; an answer is read only to its bound, and
// refused past it, never truncated.
//
// It refuses, in one object, a member its reader acts on named twice, or
// named in another case (Members): encoding/json lets the last duplicate
// win and matches names in any case, so an answer could say one thing to
// one reader and another to the next (review of #304, finding 4).
package jsonscan

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

// The scanner's own failures: a shape JSON or the reader does not take, and
// a value past its bound.
var (
	ErrShape = errors.New("jsonscan: an answer of another shape")
	ErrBound = errors.New("jsonscan: a value past its bound")
)

// MaxDepth bounds the nesting of a value the scanner skips; MaxKey a
// member's name, decoded; MaxNumber a number's text.
const (
	MaxDepth  = 32
	MaxKey    = 256
	MaxNumber = 32
)

// limited reads at most left bytes of r, and answers over past them: an
// answer is refused at its bound, never truncated.
type limited struct {
	r      io.Reader
	left   int64
	over   error
	isOver func(error) bool
	err    error // the first read error that is not EOF, as the transport gave it
}

func (l *limited) Read(p []byte) (int, error) {
	if l.left <= 0 {
		// One byte more says whether the answer goes on past its bound. A
		// transport that bounds the body at the same bound answers its own
		// bound's error for that byte: past the bound too. Any other error
		// is the read's failure, never a bound: a reset at the bound is not
		// an answer too large (review of #304).
		var one [1]byte
		n, err := l.r.Read(one[:])
		switch {
		case n > 0, err != nil && l.isOver != nil && l.isOver(err):
			return 0, l.over
		case err != nil && !errors.Is(err, io.EOF) && l.err == nil:
			l.err = err
		}
		return 0, err
	}
	if int64(len(p)) > l.left {
		p = p[:l.left]
	}
	n, err := l.r.Read(p)
	l.left -= int64(n)
	if err != nil && !errors.Is(err, io.EOF) && l.err == nil {
		l.err = err
	}
	return n, err
}

// Scanner reads one JSON value as it streams.
type Scanner struct {
	r   *bufio.Reader
	lim *limited
	// key holds a member's name while it is compared; num a number's text.
	key []byte
	num [MaxNumber + 1]byte
}

// New is a scanner of at most bound bytes of r: past them, its reads answer
// over. isOver, when given, says whether a read's error is the transport's
// own bound at that byte (read as over, too); any other error is the
// read's (ReadErr).
func New(r io.Reader, bound int64, over error, isOver func(error) bool) *Scanner {
	l := &limited{r: r, left: bound, over: over, isOver: isOver}
	return &Scanner{r: bufio.NewReaderSize(l, 16<<10), lim: l, key: make([]byte, 0, MaxKey)}
}

// Buffer is the scanner's buffered reader, for a reader that decodes a
// value in place (Gmail's raw base64url).
func (s *Scanner) Buffer() *bufio.Reader { return s.r }

// Read is how many bytes of an answer of bound were read under the scanner,
// buffered or not.
func (s *Scanner) Read(bound int64) int64 { return bound - s.lim.left }

// ReadErr is the first error the transport gave that was not EOF, or nil.
func (s *Scanner) ReadErr() error { return s.lim.err }

// readErr is a read's error: EOF inside a value is a truncated answer.
func readErr(err error) error {
	if errors.Is(err, io.EOF) {
		return ErrShape
	}
	return err
}

// Next is the next byte that is not white space.
func (s *Scanner) Next() (byte, error) {
	for {
		c, err := s.r.ReadByte()
		if err != nil {
			return 0, readErr(err)
		}
		switch c {
		case ' ', '\t', '\r', '\n':
			continue
		}
		return c, nil
	}
}

// Expect reads the next byte that is not white space, which must be want.
func (s *Scanner) Expect(want byte) error {
	c, err := s.Next()
	if err != nil {
		return err
	}
	if c != want {
		return ErrShape
	}
	return nil
}

// End checks that nothing but white space follows the value.
func (s *Scanner) End() error {
	if _, err := s.Next(); !errors.Is(err, ErrShape) {
		if err != nil {
			return err
		}
		return ErrShape
	}
	return nil
}

// stringBody reads a JSON string whose opening quote was read, of at most
// limit bytes once decoded.
func (s *Scanner) stringBody(limit int) (string, error) {
	buf := make([]byte, 0, min(limit+2, 64))
	buf = append(buf, '"')
	escaped := false
	for {
		c, err := s.r.ReadByte()
		if err != nil {
			return "", readErr(err)
		}
		if c < 0x20 {
			return "", ErrShape
		}
		buf = append(buf, c)
		// An escape writes at most six bytes for each byte it decodes to.
		if len(buf) > 6*limit+2 {
			return "", ErrBound
		}
		switch c {
		case '\\':
			escaped = true
			e, err := s.r.ReadByte()
			if err != nil {
				return "", readErr(err)
			}
			buf = append(buf, e)
		case '"':
			if !escaped {
				v := string(buf[1 : len(buf)-1])
				if len(v) > limit {
					return "", ErrBound
				}
				return v, nil
			}
			var v string
			if json.Unmarshal(buf, &v) != nil {
				return "", ErrShape
			}
			if len(v) > limit {
				return "", ErrBound
			}
			return v, nil
		}
	}
}

// keyBody reads a member's name whose opening quote was read into s.key,
// decoded as encoding/json decodes it (an invalid UTF-8 byte or a lone
// surrogate as U+FFFD), at most MaxKey bytes; it allocates nothing.
func (s *Scanner) keyBody() error {
	s.key = s.key[:0]
	put := func(b ...byte) error {
		if len(s.key)+len(b) > MaxKey {
			return ErrBound
		}
		s.key = append(s.key, b...)
		return nil
	}
	for {
		c, err := s.r.ReadByte()
		if err != nil {
			return readErr(err)
		}
		switch {
		case c < 0x20:
			return ErrShape
		case c == '"':
			return nil
		case c != '\\':
			if err := put(c); err != nil {
				return err
			}
			continue
		}
		e, err := s.r.ReadByte()
		if err != nil {
			return readErr(err)
		}
		switch e {
		case '"', '\\', '/':
			err = put(e)
		case 'b':
			err = put('\b')
		case 'f':
			err = put('\f')
		case 'n':
			err = put('\n')
		case 'r':
			err = put('\r')
		case 't':
			err = put('\t')
		case 'u':
			var r rune
			if r, err = s.hex4(); err != nil {
				return err
			}
			if utf16.IsSurrogate(r) {
				r = s.lowSurrogate(r)
			}
			var enc [utf8.UTFMax]byte
			err = put(enc[:utf8.EncodeRune(enc[:], r)]...)
		default:
			return ErrShape
		}
		if err != nil {
			return err
		}
	}
}

// hex4 reads four hexadecimal digits.
func (s *Scanner) hex4() (rune, error) {
	var r rune
	for range 4 {
		h, err := s.r.ReadByte()
		if err != nil {
			return 0, readErr(err)
		}
		switch {
		case h >= '0' && h <= '9':
			r = r<<4 | rune(h-'0')
		case h >= 'a' && h <= 'f':
			r = r<<4 | rune(h-'a'+10)
		case h >= 'A' && h <= 'F':
			r = r<<4 | rune(h-'A'+10)
		default:
			return 0, ErrShape
		}
	}
	return r, nil
}

// lowSurrogate joins a high surrogate with the \u escape of a low one that
// follows it, as encoding/json does; anything else leaves U+FFFD and the
// bytes after it unread.
func (s *Scanner) lowSurrogate(hi rune) rune {
	if next, err := s.r.Peek(6); err == nil && next[0] == '\\' && next[1] == 'u' {
		var lo rune
		ok := true
		for _, h := range next[2:6] {
			switch {
			case h >= '0' && h <= '9':
				lo = lo<<4 | rune(h-'0')
			case h >= 'a' && h <= 'f':
				lo = lo<<4 | rune(h-'a'+10)
			case h >= 'A' && h <= 'F':
				lo = lo<<4 | rune(h-'A'+10)
			default:
				ok = false
			}
		}
		if r := utf16.DecodeRune(hi, lo); ok && r != unicode.ReplacementChar {
			_, _ = s.r.Discard(6)
			return r
		}
	}
	return unicode.ReplacementChar
}

// Str reads a string value of at most limit bytes decoded; null reads as
// absent (ok false).
func (s *Scanner) Str(limit int) (v string, ok bool, err error) {
	c, err := s.Next()
	if err != nil {
		return "", false, err
	}
	switch c {
	case '"':
		v, err = s.stringBody(limit)
		return v, err == nil, err
	case 'n':
		return "", false, s.literal("null"[1:])
	}
	return "", false, ErrShape
}

// Null reads a null if one is next, and leaves anything else unread.
func (s *Scanner) Null() (bool, error) {
	c, err := s.Next()
	if err != nil {
		return false, err
	}
	if c == 'n' {
		return true, s.literal("null"[1:])
	}
	return false, s.r.UnreadByte()
}

func (s *Scanner) literal(rest string) error {
	for i := 0; i < len(rest); i++ {
		c, err := s.r.ReadByte()
		if err != nil {
			return readErr(err)
		}
		if c != rest[i] {
			return ErrShape
		}
	}
	return nil
}

// Object reads an object, calling member for each of its members with the
// scanner at the member's value, which member must read: with the name
// when it is one of m's, "" for any other, which member reads too
// (usually Skip). A name of m's met twice, or met in another case, refuses
// the object (Members). Null reads as no member at all. m may be nil: then
// every name is "".
func (s *Scanner) Object(m *Members, member func(name string) error) error {
	c, err := s.Next()
	if err != nil {
		return err
	}
	if c == 'n' {
		return s.literal("null"[1:])
	}
	if c != '{' {
		return ErrShape
	}
	for first := true; ; first = false {
		c, err := s.Next()
		if err != nil {
			return err
		}
		if c == '}' && first {
			return nil
		}
		if !first {
			switch c {
			case '}':
				return nil
			case ',':
				if c, err = s.Next(); err != nil {
					return err
				}
			default:
				return ErrShape
			}
		}
		if c != '"' {
			return ErrShape
		}
		if err := s.keyBody(); err != nil {
			return err
		}
		name, err := m.see(s.key)
		if err != nil {
			return err
		}
		if err := s.Expect(':'); err != nil {
			return err
		}
		if err := member(name); err != nil {
			return err
		}
	}
}

// Array reads an array, calling item for each element with the scanner at
// it; null reads as an empty array.
func (s *Scanner) Array(item func() error) error {
	c, err := s.Next()
	if err != nil {
		return err
	}
	if c == 'n' {
		return s.literal("null"[1:])
	}
	if c != '[' {
		return ErrShape
	}
	for first := true; ; first = false {
		c, err := s.Next()
		if err != nil {
			return err
		}
		if c == ']' && first {
			return nil
		}
		if !first {
			switch c {
			case ']':
				return nil
			case ',':
			default:
				return ErrShape
			}
		} else if err := s.r.UnreadByte(); err != nil {
			return err
		}
		if err := item(); err != nil {
			return err
		}
	}
}

// Skip reads one value and drops it, allocating nothing: no value nested
// deeper than MaxDepth.
func (s *Scanner) Skip() error {
	// open holds the containers the value is inside, innermost last.
	var open [MaxDepth + 1]byte
	n := 0
	for {
		// A value, at depth n.
		if n > MaxDepth {
			return ErrBound
		}
		c, err := s.Next()
		if err != nil {
			return err
		}
		switch {
		case c == '{' || c == '[':
			closer := byte(']')
			if c == '{' {
				closer = '}'
			}
			d, err := s.Next()
			if err != nil {
				return err
			}
			if d == closer {
				break // empty: a value read
			}
			open[n] = c
			n++
			if c == '{' {
				if d != '"' {
					return ErrShape
				}
				if err := s.memberName(); err != nil {
					return err
				}
			} else if err := s.r.UnreadByte(); err != nil {
				return err
			}
			continue // its first member's or element's value
		case c == '"':
			if err := s.skipString(); err != nil {
				return err
			}
		case c == 't':
			err = s.literal("true"[1:])
		case c == 'f':
			err = s.literal("false"[1:])
		case c == 'n':
			err = s.literal("null"[1:])
		case c == '-' || c >= '0' && c <= '9':
			_, err = s.numberFrom(c)
		default:
			return ErrShape
		}
		if err != nil {
			return err
		}
		// A value was read: close what it ends, or go on to the next.
		for {
			if n == 0 {
				return nil
			}
			c, err := s.Next()
			if err != nil {
				return err
			}
			top := open[n-1]
			if c == ']' && top == '[' || c == '}' && top == '{' {
				n--
				continue
			}
			if c != ',' {
				return ErrShape
			}
			if top == '{' {
				if err := s.Expect('"'); err != nil {
					return err
				}
				if err := s.memberName(); err != nil {
					return err
				}
			}
			break
		}
	}
}

// memberName reads the rest of a skipped member's name, whose opening quote
// was read, and its colon.
func (s *Scanner) memberName() error {
	if err := s.skipString(); err != nil {
		return err
	}
	return s.Expect(':')
}

// special are the bytes a string's skip looks at: its end, an escape, and
// the control characters JSON refuses in a string.
var special = func() string {
	b := []byte{'"', '\\'}
	for c := byte(0); c < 0x20; c++ {
		b = append(b, c)
	}
	return string(b)
}()

// skipString reads the rest of a string whose opening quote was read and
// drops it, the bytes between the special ones passed over a buffer at a
// time.
func (s *Scanner) skipString() error {
	for {
		if s.r.Buffered() == 0 {
			if _, err := s.r.Peek(1); err != nil {
				return readErr(err)
			}
		}
		chunk, _ := s.r.Peek(s.r.Buffered())
		k := bytes.IndexAny(chunk, special)
		if k < 0 {
			_, _ = s.r.Discard(len(chunk))
			continue
		}
		_, _ = s.r.Discard(k)
		c, _ := s.r.ReadByte()
		switch {
		case c < 0x20:
			return ErrShape
		case c == '\\':
			if err := s.skipEscape(); err != nil {
				return err
			}
		default:
			return nil
		}
	}
}

// skipEscape reads the rest of an escape whose backslash was read, as JSON
// writes one: one of "\\/bfnrt, or u and four hexadecimal digits.
func (s *Scanner) skipEscape() error {
	e, err := s.r.ReadByte()
	if err != nil {
		return readErr(err)
	}
	if strings.IndexByte(`"\\/bfnrt`, e) >= 0 {
		return nil
	}
	if e != 'u' {
		return ErrShape
	}
	_, err = s.hex4()
	return err
}

// Number reads a number's text, at most MaxNumber bytes; null reads as
// absent (ok false).
func (s *Scanner) Number() (v string, ok bool, err error) {
	c, err := s.Next()
	if err != nil {
		return "", false, err
	}
	switch {
	case c == 'n':
		return "", false, s.literal("null"[1:])
	case c == '-' || c >= '0' && c <= '9':
		b, err := s.numberFrom(c)
		if err != nil {
			return "", false, err
		}
		return string(b), true, nil
	}
	return "", false, ErrShape
}

// numberFrom reads the rest of a number whose first byte was c into s.num,
// and checks it is one.
func (s *Scanner) numberFrom(c byte) ([]byte, error) {
	buf := append(s.num[:0], c)
	for {
		c, err := s.r.ReadByte()
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, err
		}
		if c >= '0' && c <= '9' || c == '.' || c == 'e' || c == 'E' || c == '+' || c == '-' {
			if len(buf) == MaxNumber {
				return nil, ErrBound
			}
			buf = append(buf, c)
			continue
		}
		if err := s.r.UnreadByte(); err != nil {
			return nil, err
		}
		break
	}
	if !number(buf) {
		return nil, ErrShape
	}
	return buf, nil
}

// number says whether b is a JSON number: -? (0 | [1-9][0-9]*) (. [0-9]+)?
// ([eE] [+-]? [0-9]+)?
func number(b []byte) bool {
	i := 0
	digits := func() int {
		j := i
		for i < len(b) && b[i] >= '0' && b[i] <= '9' {
			i++
		}
		return i - j
	}
	if i < len(b) && b[i] == '-' {
		i++
	}
	switch {
	case i < len(b) && b[i] == '0':
		i++
	case digits() == 0:
		return false
	}
	if i < len(b) && b[i] == '.' {
		i++
		if digits() == 0 {
			return false
		}
	}
	if i < len(b) && (b[i] == 'e' || b[i] == 'E') {
		i++
		if i < len(b) && (b[i] == '+' || b[i] == '-') {
			i++
		}
		if digits() == 0 {
			return false
		}
	}
	return i == len(b)
}

// Members are the member names one object's reader acts on: a name met
// twice, or met in another case (as Unicode folds case, the way
// strings.EqualFold does), refuses the object, so no answer can say one
// thing to one reader and another to the next. Any other name is left to
// the reader, as often as it comes.
type Members struct {
	names []string
	seen  uint64
}

// Names makes the Members of one object whose reader acts on names (at most
// 64). A Members is for one object: make one for each.
func Names(names ...string) *Members {
	if len(names) > 64 {
		panic("jsonscan: more than 64 names")
	}
	return &Members{names: names}
}

// see answers the name of m's that key is, or "" for any other; ErrShape
// for one of m's met again, or met in another case.
func (m *Members) see(key []byte) (string, error) {
	if m == nil {
		return "", nil
	}
	for i, n := range m.names {
		switch {
		case string(key) == n:
			if m.seen&(1<<i) != 0 {
				return "", ErrShape
			}
			m.seen |= 1 << i
			return n, nil
		case equalFold(key, n):
			return "", ErrShape
		}
	}
	return "", nil
}

// equalFold is strings.EqualFold of b and s, allocating nothing.
func equalFold(b []byte, s string) bool {
	for len(b) > 0 && len(s) > 0 {
		r, n := utf8.DecodeRune(b)
		b = b[n:]
		t, m := utf8.DecodeRuneInString(s)
		s = s[m:]
		if r == t {
			continue
		}
		if t < r {
			r, t = t, r
		}
		f := unicode.SimpleFold(r)
		for f != r && f < t {
			f = unicode.SimpleFold(f)
		}
		if f != t {
			return false
		}
	}
	return len(b) == len(s)
}
