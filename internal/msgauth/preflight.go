package msgauth

import "errors"

// The bounds a provider import's message is held to before DKIM reads it
// (ADR 0042, "Sync": "Too complex" and "Memory"; choices 43 and 49). They
// bound what the pinned go-msgauth allocates: its header parse holds one
// string per line and rebuilds a field at each continuation line, and a
// body canonicalizer holds back a run of blank lines and spaces until the
// next byte that is neither. Forwarded mail is not held to them.
const (
	// MaxHeaderBytes bounds the top header block, its terminating empty
	// line included.
	MaxHeaderBytes = 256 << 10
	// MaxHeaderLines bounds the lines of the top header block, the
	// terminating empty line not counted (K7).
	MaxHeaderLines = 2000
	// MaxHeaderFieldBytes bounds one field, its continuation lines
	// included, as DKIM's parse rebuilds it: each line with CRLF.
	MaxHeaderFieldBytes = 16 << 10
	// MaxHeaderFoldBytes bounds the fold cost (L5, M5): for each line of a
	// field, the field's length from its start through that line, CRLF
	// included, counted as allocated (5/4 of it, rounded up, plus 8
	// bytes), and three times the length of every line longer than the
	// line reader's 4 KiB buffer.
	MaxHeaderFoldBytes = 4 << 20
	// MaxBlankRun bounds a run of CR, LF, SP and HTAB in the body, the most
	// a body canonicalizer holds back before it writes (I4).
	MaxBlankRun = 64 << 10
)

// lineBuffer is the size of the bufio.Reader go-msgauth reads through: a
// line longer than it is assembled from fragments.
const lineBuffer = 4096

// ErrTooComplex says a message passes one of the bounds above. A provider
// import counts it as too_complex and does not copy it (choice 43).
var ErrTooComplex = errors.New("msgauth: message too complex")

// TooComplexError names the bound a message passed. It matches
// ErrTooComplex with errors.Is and holds nothing of the message.
type TooComplexError struct {
	// Bound is one of "header block", "header lines", "header field",
	// "header fold cost" and "blank run".
	Bound string
}

func (e *TooComplexError) Error() string { return "msgauth: message too complex: " + e.Bound }

// The refusals, made once so that refusing allocates nothing either; they
// are shared, and nothing changes them.
var (
	tooBigBlock    = &TooComplexError{Bound: "header block"}
	tooManyLines   = &TooComplexError{Bound: "header lines"}
	tooBigField    = &TooComplexError{Bound: "header field"}
	tooCostlyFolds = &TooComplexError{Bound: "header fold cost"}
	tooLongRun     = &TooComplexError{Bound: "blank run"}
)

// Is makes errors.Is(err, ErrTooComplex) hold.
func (e *TooComplexError) Is(target error) bool { return target == ErrTooComplex }

// Preflight checks raw against the bounds above, scanning it in place and
// allocating nothing; it returns nil or a *TooComplexError. It reads the
// header the way go-msgauth does: lines end at LF, a CR before the LF is
// dropped, an empty line ends the header, a line that starts with SP or
// HTAB continues the field before it, and every line is counted with CRLF
// whatever ended it. A message without an empty line is all header.
//
// The provider ingress calls it before DKIM and before its parser (ADR
// 0042, "Too complex"); ImportDKIM calls it again, so DKIM never runs on a
// message that passes a bound. Bounds on MIME entities (MaxMIMEParts, each
// entity's header) belong to the ingress's own preflight, not this one.
func Preflight(raw []byte) error {
	var (
		headerBytes, lines int
		field, fold        int
		inField            bool
	)
	body := len(raw)
	for pos := 0; pos < len(raw); {
		next := len(raw)
		content := len(raw) - pos
		ended := false
		for i := pos; i < len(raw); i++ {
			if raw[i] == '\n' {
				next = i + 1
				content = i - pos
				if content > 0 && raw[i-1] == '\r' {
					content--
				}
				ended = true
				break
			}
		}
		headerBytes += next - pos
		if headerBytes > MaxHeaderBytes {
			return tooBigBlock
		}
		if ended && content == 0 {
			body = next
			break
		}
		lines++
		if lines > MaxHeaderLines {
			return tooManyLines
		}
		length := content + 2
		if inField && (raw[pos] == ' ' || raw[pos] == '\t') {
			field += length
		} else {
			field, inField = length, true
		}
		if field > MaxHeaderFieldBytes {
			return tooBigField
		}
		fold += (5*field+3)/4 + 8
		if length > lineBuffer {
			fold += 3 * length
		}
		if fold > MaxHeaderFoldBytes {
			return tooCostlyFolds
		}
		pos = next
	}
	run := 0
	for _, c := range raw[body:] {
		switch c {
		case '\r', '\n', ' ', '\t':
			run++
			if run > MaxBlankRun {
				return tooLongRun
			}
		default:
			run = 0
		}
	}
	return nil
}
