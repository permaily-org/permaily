package inbox

import (
	"bytes"
	"errors"
)

// The provider ingress's own preflight (ADR 0042, "Too complex", H7 and
// choice 43): msgauth.Preflight bounds the top header block and the body's
// blank runs; this bounds the MIME entities walkParts would read, before it
// reads them, because go-message's multipart reader builds a part's header
// whole before walkParts can check its size or count it.

// ErrMIMETooComplex says a message has more entities than MaxMIMEParts, a
// part whose header block passes MaxHeaderBytes, or a boundary this
// preflight cannot read the simple way. A provider import counts it as
// too_complex and does not copy it.
var ErrMIMETooComplex = errors.New("inbox: message too complex for its MIME bounds")

// PreflightMIME scans raw in place, allocating nothing, for what walkParts
// would meet: every boundary any header block declares (a Content-Type
// field's boundary parameter, quoted or a token, wherever it appears in the
// field), then every line that is one of those boundaries' delimiters,
// each opening delimiter counting one entity besides the message itself,
// and the header block after each opening delimiter, counted in raw bytes,
// line ends included. It overcounts (every declared boundary is taken to
// be in force everywhere) and never undercounts what walkParts reads, so a
// message it passes is within MaxMIMEParts entities whose header blocks are
// within MaxHeaderBytes. A boundary it cannot read so (an RFC 2231
// boundary*, a quoted one with a backslash or without its closing quote on
// its line) refuses the message: mime.ParseMediaType might read one that
// this scan does not see. The top header block is msgauth.Preflight's.
func PreflightMIME(raw []byte) error {
	var boundaries [MaxMIMEParts][]byte
	declared, parts, headerBytes := 0, 1, 0
	inHeader, top, contentType := true, true, false
	for off := 0; off < len(raw); {
		line := raw[off:]
		if i := bytes.IndexByte(line, '\n'); i >= 0 {
			line = line[:i+1]
		}
		off += len(line)
		content := trimLineEnd(line)
		if inHeader {
			if len(content) == 0 {
				inHeader, top = false, false
				continue
			}
			if !top {
				if headerBytes += len(line); headerBytes > MaxHeaderBytes {
					return ErrMIMETooComplex
				}
			}
			if content[0] != ' ' && content[0] != '\t' {
				contentType = hasPrefixFold(content, "content-type:")
			}
			if contentType {
				var err error
				if declared, err = declare(content, &boundaries, declared); err != nil {
					return err
				}
			}
			continue
		}
		if opening := delimiter(content, boundaries[:declared]); opening {
			if parts++; parts > MaxMIMEParts {
				return ErrMIMETooComplex
			}
			inHeader, headerBytes, contentType = true, 0, false
		}
	}
	return nil
}

// trimLineEnd is line without its LF and a CR before it.
func trimLineEnd(line []byte) []byte {
	line = bytes.TrimSuffix(line, []byte("\n"))
	return bytes.TrimSuffix(line, []byte("\r"))
}

// hasPrefixFold says whether b starts with prefix, ASCII case folded.
func hasPrefixFold(b []byte, prefix string) bool {
	if len(b) < len(prefix) {
		return false
	}
	for i := range len(prefix) {
		c := b[i]
		if 'A' <= c && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != prefix[i] {
			return false
		}
	}
	return true
}

// declare adds to bs every boundary parameter in one line of a
// Content-Type field, and gives back how many bs holds.
func declare(line []byte, bs *[MaxMIMEParts][]byte, n int) (int, error) {
	const name = "boundary"
	for i := 0; i+len(name) <= len(line); i++ {
		if !hasPrefixFold(line[i:], name) {
			continue
		}
		j := i + len(name)
		for j < len(line) && (line[j] == ' ' || line[j] == '\t') {
			j++
		}
		if j < len(line) && line[j] == '*' {
			return n, ErrMIMETooComplex
		}
		if j >= len(line) || line[j] != '=' {
			continue
		}
		j++
		for j < len(line) && (line[j] == ' ' || line[j] == '\t') {
			j++
		}
		var value []byte
		if j < len(line) && line[j] == '"' {
			k := bytes.IndexByte(line[j+1:], '"')
			if k < 0 {
				return n, ErrMIMETooComplex
			}
			value = line[j+1 : j+1+k]
			if bytes.IndexByte(value, '\\') >= 0 {
				return n, ErrMIMETooComplex
			}
		} else {
			k := j
			for k < len(line) && line[k] != ';' && line[k] != ' ' && line[k] != '\t' {
				k++
			}
			value = line[j:k]
		}
		if len(value) == 0 {
			continue
		}
		if n == len(bs) {
			return n, ErrMIMETooComplex
		}
		bs[n] = value
		n++
	}
	return n, nil
}

// delimiter says whether line is an opening delimiter of one of bs ("--",
// the boundary, then only spaces and tabs); a closing one ("--" after the
// boundary) opens nothing.
func delimiter(line []byte, bs [][]byte) bool {
	if len(line) < 3 || line[0] != '-' || line[1] != '-' {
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
