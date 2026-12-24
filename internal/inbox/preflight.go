package inbox

import (
	"bytes"
	"errors"
	"strings"
)

// The provider ingress's own preflight (ADR 0042, "Too complex", H7 and
// choice 43): msgauth.Preflight bounds the top header block and the body's
// blank runs; this bounds the MIME entities walkParts would read, before it
// reads them, because go-message's multipart reader builds a part's header
// whole before walkParts can check its size or count it.

// ErrMIMETooComplex says a message has more entities than MaxMIMEParts, a
// part whose header block passes MaxHeaderBytes, or a Content-Type field
// this preflight cannot read plainly. A provider import counts it as
// too_complex and does not copy it.
var ErrMIMETooComplex = errors.New("inbox: message too complex for its MIME bounds")

// PreflightMIME scans raw in place, allocating nothing, for what walkParts
// would meet, read as go-message reads it: header lines end at LF (a CR
// before it dropped), a line that starts with SP or HTAB continues the field
// before it, a field's name is what comes before its first colon with the
// spaces and tabs around it removed, and a header block ends at an empty
// line. Every boundary any Content-Type field declares is collected (a
// multipart type whose parameters do not parse gives the multipart reader
// an empty boundary, which it refuses, so no part); every line that is an
// opening delimiter
// of one of them ("--", the boundary, then only spaces and tabs) counts one
// entity besides the message itself; and the header block after each counts
// each line's bytes and three more, never less than walkParts' headerSize.
// It overcounts (every boundary is taken to be in force everywhere) and
// never undercounts, so a message it passes is within MaxMIMEParts entities
// whose header blocks are within MaxHeaderBytes.
//
// A Content-Type field that is not plain refuses the message, because
// mime.ParseMediaType and go-message's RFC 2047 decoding of parameter
// values may read in it a boundary this scan does not: any byte but
// printable ASCII, SP and HTAB, an encoded word ("=?"), an RFC 2231
// parameter ("*"), a backslash, or a quoted boundary a fold breaks. Its
// parameters are read across folds as the unfolded value reads them: the
// name, spaces, "=", spaces and the value, a quoted string or a run of
// token characters. The top header block's size is msgauth.Preflight's.
func PreflightMIME(raw []byte) error { return preflightMIME(raw, nil) }

// preflightMIME is PreflightMIME, telling seen each boundary it collects.
func preflightMIME(raw []byte, seen func(boundary []byte)) error {
	var boundaries [MaxMIMEParts][]byte
	declared, parts, headerBytes := 0, 1, 0
	inHeader, top := true, true
	var p params
	for off := 0; off < len(raw); {
		line := raw[off:]
		if i := bytes.IndexByte(line, '\n'); i >= 0 {
			line = line[:i+1]
		}
		off += len(line)
		content := trimLineEnd(line)
		if inHeader {
			if len(content) == 0 {
				if p.on && p.state != paramScan {
					return ErrMIMETooComplex
				}
				inHeader, top, p = false, false, params{}
				continue
			}
			if !top {
				if headerBytes += len(content) + 3; headerBytes > MaxHeaderBytes {
					return ErrMIMETooComplex
				}
			}
			value := content
			if content[0] != ' ' && content[0] != '\t' {
				if p.on && p.state != paramScan {
					return ErrMIMETooComplex
				}
				p = params{}
				colon := bytes.IndexByte(content, ':')
				if colon < 0 || !bytes.EqualFold(bytes.Trim(content[:colon], " \t"), []byte("content-type")) {
					continue
				}
				p.on, value = true, content[colon+1:]
			} else if !p.on {
				continue
			}
			var err error
			if declared, err = p.read(value, &boundaries, declared, seen); err != nil {
				return err
			}
			continue
		}
		if delimiter(content, boundaries[:declared]) {
			if parts++; parts > MaxMIMEParts {
				return ErrMIMETooComplex
			}
			inHeader, headerBytes, p = true, 0, params{}
		}
	}
	return nil
}

// trimLineEnd is line without its LF and a CR before it.
func trimLineEnd(line []byte) []byte {
	line = bytes.TrimSuffix(line, []byte("\n"))
	return bytes.TrimSuffix(line, []byte("\r"))
}

// The states of a Content-Type field's parameter scan, carried across its
// lines (a fold reads as a space).
const (
	paramScan  = iota // looking for "boundary"
	paramName         // after "boundary": spaces, then "="
	paramValue        // after "=": spaces, then the value
)

// params is the scan of one Content-Type field.
type params struct {
	on    bool
	state int
}

// read scans one line of a Content-Type field's value, adding to bs every
// boundary parameter's value, and gives back how many bs holds.
func (p *params) read(line []byte, bs *[MaxMIMEParts][]byte, n int, seen func([]byte)) (int, error) {
	for _, c := range line {
		if (c < 0x21 || c > 0x7e) && c != ' ' && c != '\t' || c == '*' || c == '\\' {
			return n, ErrMIMETooComplex
		}
	}
	if bytes.Contains(line, []byte("=?")) {
		return n, ErrMIMETooComplex
	}
	const name = "boundary"
	for i := 0; i < len(line); {
		switch p.state {
		case paramScan:
			if len(line)-i >= len(name) && bytes.EqualFold(line[i:i+len(name)], []byte(name)) {
				p.state, i = paramName, i+len(name)
				continue
			}
			i++
		case paramName:
			switch line[i] {
			case ' ', '\t':
				i++
			case '=':
				p.state, i = paramValue, i+1
			default:
				p.state = paramScan
			}
		case paramValue:
			if line[i] == ' ' || line[i] == '\t' {
				i++
				continue
			}
			var value []byte
			if line[i] == '"' {
				k := bytes.IndexByte(line[i+1:], '"')
				if k < 0 {
					return n, ErrMIMETooComplex // a quoted boundary a fold breaks
				}
				value, i = line[i+1:i+1+k], i+2+k
			} else {
				k := i
				for k < len(line) && tokenChar(line[k]) {
					k++
				}
				value, i = line[i:k], max(k, i+1)
			}
			p.state = paramScan
			if len(value) == 0 {
				continue
			}
			if n == len(bs) {
				return n, ErrMIMETooComplex
			}
			bs[n] = value
			n++
			if seen != nil {
				seen(value)
			}
		}
	}
	return n, nil
}

// tokenChar is mime's token character (RFC 2045): printable ASCII but the
// tspecials.
func tokenChar(c byte) bool {
	return c > 0x20 && c < 0x7f && strings.IndexByte(` ()<>@,;:\"/[]?=`, c) < 0
}

// delimiter says whether line is an opening delimiter of one of bs ("--",
// the boundary, then only spaces and tabs); a closing one ("--" after the
// boundary) opens nothing.
func delimiter(line []byte, bs [][]byte) bool {
	if len(line) < 2 || line[0] != '-' || line[1] != '-' {
		return false
	}
	for _, b := range bs {
		if !bytes.HasPrefix(line[2:], b) {
			continue
		}
		rest := line[2+len(b):]
		if bytes.HasPrefix(rest, []byte("--")) {
			continue // a closing delimiter
		}
		if len(bytes.Trim(rest, " \t")) == 0 {
			return true
		}
	}
	return false
}
