package inbox

import (
	"bytes"
	"errors"
	"hash/maphash"
	"strings"
)

// The preflight of every MIME walk: a delivery's, a read's (boundMIME) and a
// provider import's (ADR 0026, "What a message may hold"; ADR 0042, "Too
// complex", H7 and choice 43). msgauth.Preflight bounds the top header block
// and the body's blank runs; this bounds the MIME entities walkParts would
// read, before it reads them, because go-message's multipart reader builds a
// part's header whole before walkParts can check its size or count it.

// MaxHeaderCost bounds what the header blocks of all the entities of a
// message, its own included, cost the parser in memory (headerCost), as
// MaxHeaderBytes bounds each of them. It is about 7,000 fields of an ordinary
// length: MaxMIMEParts parts of a dozen fields each.
const MaxHeaderCost = 4 << 20

// headerFieldCost is what a field counts in the budget whatever its length,
// rounded up from what keeping it takes.
const headerFieldCost = 512

// What a parameter of a Content-Type or a Content-Disposition counts in the
// budget, and one in RFC 2231 form (a "*" in its name) besides, rounded up
// from what reading it takes.
const (
	headerParamCost    = 192
	headerExtParamCost = 512 // besides headerParamCost
)

// headerCost adds up what the parser keeps of the header lines of a message:
// for each field headerFieldCost, for each line three times its bytes (the
// field as written, in a buffer that doubles, and its value again), and for
// each ";" of a field whose parameters are parsed what one parameter costs
// (one inside a quoted value counts too: it only overcounts). A folded line
// belongs to the field before it.
type headerCost struct {
	total int
	// params says the field being read has its parameters parsed, and ext
	// that the parameter being read already counted as an RFC 2231 one.
	params, ext bool
}

// add counts a header line, without its line end, and says whether the
// message is still within MaxHeaderCost.
func (c *headerCost) add(content []byte) bool {
	if len(content) > 0 && !plainSpace(content[0]) {
		c.total += headerFieldCost
		c.params, c.ext = parameterised(content), false
	}
	c.total += 3 * len(content)
	if c.params {
		for _, b := range content {
			switch {
			case b == ';':
				c.total += headerParamCost
				c.ext = false
			case b == '*' && !c.ext:
				c.total += headerExtParamCost
				c.ext = true
			}
		}
	}
	return c.total <= MaxHeaderCost
}

// fieldNamed says whether the line that starts a field gives it this name,
// in lower case, as go-message reads a name.
func fieldNamed(content, name []byte) bool {
	colon := bytes.IndexByte(content, ':')
	return colon >= 0 && bytes.EqualFold(bytes.Trim(content[:colon], " \t"), name)
}

var (
	contentTypeName        = []byte("content-type")
	contentDispositionName = []byte("content-disposition")
)

// parameterised says whether the parameters of the field that starts with
// this line are parsed.
func parameterised(content []byte) bool {
	return fieldNamed(content, contentTypeName) || fieldNamed(content, contentDispositionName)
}

// ErrMIMETooComplex says a message has more entities than MaxMIMEParts, a
// part whose header block passes MaxHeaderBytes, header blocks that pass
// MaxHeaderCost together, or a Content-Type field this preflight cannot read
// plainly. A provider import counts it as
// too_complex and does not copy it; a forwarded message is stored whole and
// read up to that entity (boundMIME).
var ErrMIMETooComplex = errors.New("inbox: message too complex for its MIME bounds")

// PreflightMIME scans raw in place, allocating nothing, for what walkParts
// would meet, read as go-message reads it: header lines end at LF (a CR
// before it dropped), a line that starts with SP or HTAB continues the field
// before it, a field's name is what comes before its first colon with the
// spaces and tabs around it removed, and a header block ends at an empty
// line. Every boundary parameter of every Content-Type field is collected
// (a multipart type whose parameters do not parse gives the multipart
// reader an empty boundary, which it refuses, so no part); every line that
// is an opening delimiter of one of them ("--", the boundary, then only
// spaces and tabs) counts one entity besides the message itself; and the
// header block after each counts each line's bytes and three more, never
// less than walkParts' headerSize. Every header line, the message's own
// included, also counts in the message's MaxHeaderCost. It overcounts (every boundary is taken to
// be in force everywhere) and never undercounts, so a message it passes is
// within MaxMIMEParts entities whose header blocks are within MaxHeaderBytes.
//
// A Content-Type's parameters are read as mime.ParseMediaType reads them,
// across folds: the media type up to the first semicolon, then parameters,
// each after a semicolon, a quoted value followed through its escapes. Only
// a boundary parameter must be plain, since it alone decides what the
// parser builds: one in RFC 2231 form, one whose value is an encoded word
// or holds a backslash, a quoted one a fold breaks, or one with a byte other
// than SP and HTAB between its semicolon, its name, its "=" and its value
// refuses the message, because
// the parser may read in it a boundary this scan would not. Every other
// parameter may hold anything the parser reads (RFC 2231, encoded words,
// backslashes, any byte). The top header block's size in bytes is
// msgauth.Preflight's.
func PreflightMIME(raw []byte) error {
	_, err := preflightMIME(raw, nil)
	return err
}

// boundMIME returns raw, or, when PreflightMIME refuses it, what comes before
// the entity it refuses (nothing when that is the message itself), and says
// so: what a walk may read without building a header past its limits.
func boundMIME(raw []byte) ([]byte, bool) {
	at, err := preflightMIME(raw, nil)
	if err != nil {
		return raw[:at], true
	}
	return raw, false
}

// preflightMIME is PreflightMIME, telling seen each boundary it collects, and
// with an error where the entity it refuses starts: its delimiter's line, or
// 0 for the message itself.
func preflightMIME(raw []byte, seen func(boundary []byte)) (int, error) {
	bs := boundaries{seed: maphash.MakeSeed()}
	entity, parts, headerBytes := 0, 1, 0
	inHeader, top := true, true
	var cost headerCost
	var p params
	for off := 0; off < len(raw); {
		start, line := off, raw[off:]
		if i := bytes.IndexByte(line, '\n'); i >= 0 {
			line = line[:i+1]
		}
		off += len(line)
		content := trimLineEnd(line)
		if inHeader {
			if len(content) == 0 {
				inHeader, top, p = false, false, params{}
				continue
			}
			if !cost.add(content) {
				return entity, ErrMIMETooComplex
			}
			if !top {
				if headerBytes += len(content) + 3; headerBytes > MaxHeaderBytes {
					return entity, ErrMIMETooComplex
				}
			}
			value := content
			if content[0] != ' ' && content[0] != '\t' {
				p = params{}
				if !fieldNamed(content, contentTypeName) {
					continue
				}
				p.on, value = true, content[bytes.IndexByte(content, ':')+1:]
			} else if !p.on {
				continue
			}
			if err := p.read(value, &bs, seen); err != nil {
				return entity, err
			}
			continue
		}
		if bs.delimiter(content) {
			entity = start
			if parts++; parts > MaxMIMEParts {
				return entity, ErrMIMETooComplex
			}
			inHeader, headerBytes, p = true, 0, params{}
		}
	}
	return 0, nil
}

// trimLineEnd is line without its LF and a CR before it.
func trimLineEnd(line []byte) []byte {
	line = bytes.TrimSuffix(line, []byte("\n"))
	return bytes.TrimSuffix(line, []byte("\r"))
}

// The states of a Content-Type field's parameter scan, carried across its
// lines (a fold reads as a space).
const (
	paramType   = iota // the media type, up to the first semicolon
	paramStart         // after a semicolon: spaces, then a parameter's name
	paramOther         // inside another parameter's name or token value
	paramQuoted        // inside another parameter's quoted value
	paramName          // after "boundary": spaces, then "="
	paramValue         // after "=": spaces, then the value
)

// params is the scan of one Content-Type field.
type params struct {
	on      bool
	state   int
	escaped bool // the byte before, in a quoted value, was a backslash
	odd     bool // since the semicolon, a byte mime may read as white space
}

// plainSpace is SP or HTAB.
func plainSpace(c byte) bool { return c == ' ' || c == '\t' }

// oddSpace is a byte that is not plain but may be, or begin, what
// mime.ParseMediaType trims as white space (unicode.IsSpace): VT, FF, CR,
// and any byte of a multi-byte character.
func oddSpace(c byte) bool { return c == '\v' || c == '\f' || c == '\r' || c >= 0x80 }

// read scans one line of a Content-Type field's value, adding to bs every
// boundary parameter's value.
func (p *params) read(line []byte, bs *boundaries, seen func([]byte)) error {
	const name = "boundary"
	for i := 0; i < len(line); {
		c := line[i]
		switch p.state {
		case paramType:
			if c == ';' {
				p.state, p.odd = paramStart, false
			}
			i++
		case paramStart:
			switch {
			case plainSpace(c):
				i++
			case oddSpace(c):
				p.odd, i = true, i+1
			case len(line)-i >= len(name) && bytes.EqualFold(line[i:i+len(name)], []byte(name)):
				if p.odd {
					return ErrMIMETooComplex // white space mime may trim before a boundary
				}
				p.state, i = paramName, i+len(name)
			default:
				p.state = paramOther
			}
		case paramOther:
			switch c {
			case ';':
				p.state, p.odd = paramStart, false
			case '"':
				p.state, p.escaped = paramQuoted, false
			}
			i++
		case paramQuoted:
			switch {
			case p.escaped:
				p.escaped = false
			case c == '\\':
				p.escaped = true // a backslash before a quote escapes it
			case c == '"':
				p.state = paramOther
			}
			i++
		case paramName:
			switch {
			case plainSpace(c):
				i++
			case c == '=':
				p.state, i = paramValue, i+1
			case c == '*' || oddSpace(c):
				return ErrMIMETooComplex // RFC 2231, or white space mime may trim
			default:
				p.state = paramOther // another parameter's name, or no "=": no boundary to the parser
			}
		case paramValue:
			if plainSpace(c) {
				i++
				continue
			}
			var value []byte
			if c == '"' {
				k := bytes.IndexByte(line[i+1:], '"')
				if k < 0 {
					return ErrMIMETooComplex // a quoted boundary a fold breaks
				}
				value, i = line[i+1:i+1+k], i+2+k
				if bytes.IndexByte(value, '\\') >= 0 || bytes.Contains(value, []byte("=?")) {
					return ErrMIMETooComplex
				}
			} else {
				k := i
				for k < len(line) && tokenChar(line[k]) {
					k++
				}
				switch {
				case k == i && oddSpace(c):
					return ErrMIMETooComplex // white space mime may trim
				case k == i:
					p.state = paramOther // no value: no boundary to the parser
					continue
				}
				value, i = line[i:k], k
			}
			p.state = paramOther
			if !bs.add(value) {
				return ErrMIMETooComplex
			}
			if seen != nil {
				seen(value)
			}
		}
	}
	return nil
}

// tokenChar is mime's token character (RFC 2045): printable ASCII but the
// tspecials.
func tokenChar(c byte) bool {
	return c > 0x20 && c < 0x7f && strings.IndexByte(` ()<>@,;:\"/[]?=`, c) < 0
}

// boundaries are the boundaries collected, found by their hash: a message may
// declare MaxMIMEParts of them and hold millions of lines that start with
// "--", and comparing each line with each boundary took 16 seconds of one.
// The seed is of one scan, so no message can be written to make them collide.
// A boundary is kept without the spaces and tabs at its end, as a line is
// compared.
type boundaries struct {
	seed  maphash.Seed
	n     int
	value [MaxMIMEParts][]byte
	next  [MaxMIMEParts]int // the next of the same slot, counted from 1; 0 ends
	first [1024]int         // the slots, the same way
}

// slot is where a boundary with this value is found.
func (bs *boundaries) slot(value []byte) *int {
	return &bs.first[maphash.Bytes(bs.seed, value)%uint64(len(bs.first))]
}

// add keeps a boundary, or says there is no room for it.
func (bs *boundaries) add(value []byte) bool {
	if bs.n == len(bs.value) {
		return false
	}
	value = bytes.TrimRight(value, " \t")
	slot := bs.slot(value)
	bs.value[bs.n], bs.next[bs.n] = value, *slot
	bs.n++
	*slot = bs.n
	return true
}

// delimiter says whether line is an opening delimiter of one of them ("--",
// the boundary, then only spaces and tabs); a closing one ("--" after the
// boundary) opens nothing.
func (bs *boundaries) delimiter(line []byte) bool {
	if bs.n == 0 || len(line) < 2 || line[0] != '-' || line[1] != '-' {
		return false
	}
	value := bytes.TrimRight(line[2:], " \t")
	for i := *bs.slot(value); i != 0; i = bs.next[i-1] {
		if bytes.Equal(value, bs.value[i-1]) {
			return true
		}
	}
	return false
}
