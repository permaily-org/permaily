package imap

import (
	"bytes"
	"errors"
	"strconv"
	"strings"
)

// ErrRefused is a command outside the writer's allowlist, or one no charge
// was spent for: never sent, and the session closed. The adapter writes
// only allowed, charged commands, so it is a bug wherever it is met.
var ErrRefused = errors.New("imap: a command outside the allowlist")

// maxCommand bounds a command line the adapter writes.
const maxCommand = 64 << 10

// fetchItems are the items UID FETCH may ask, in the fixed order the
// writer puts them on the wire whatever order go-imap's client wrote them
// in (it ranges over a map: the spike's item 7).
var fetchItems = []string{"UID", "FLAGS", "INTERNALDATE", "RFC822.SIZE", "MODSEQ", "BODY.PEEK[]"}

// Write is the command writer (ADR 0042, "The connection"): go-imap's
// client writes through it, and it lets through only CAPABILITY,
// AUTHENTICATE PLAIN, LOGIN, ENABLE CONDSTORE, LIST, EXAMINE, UID FETCH of
// fetchItems, UID SEARCH by UID or ALL, NOOP and LOGOUT, each charged
// before it is written. Anything else is refused before a byte of it is
// sent, and the session closes. A command's line is held until it is whole,
// checked, and only then written.
func (w *wire) Write(p []byte) (int, error) {
	w.wmu.Lock()
	defer w.wmu.Unlock()
	if err := w.failed(); err != nil {
		return 0, err
	}
	for i := 0; i < len(p); {
		if w.wlit > 0 {
			n := min(int64(len(p)-i), w.wlit)
			if _, err := w.tc.Write(p[i : i+int(n)]); err != nil {
				return 0, w.fail(errWrite)
			}
			w.wlit -= n
			i += int(n)
			continue
		}
		j := bytes.IndexByte(p[i:], '\n')
		if j < 0 {
			w.wbuf = append(w.wbuf, p[i:]...)
			if len(w.wbuf) > maxCommand {
				return 0, w.fail(ErrRefused)
			}
			break
		}
		w.wbuf = append(w.wbuf, p[i:i+j+1]...)
		i += j + 1
		line := w.wbuf
		w.wbuf = nil
		out, err := w.command(line)
		if err != nil {
			return 0, w.fail(err)
		}
		if _, err := w.tc.Write(out); err != nil {
			return 0, w.fail(errWrite)
		}
	}
	return len(p), nil
}

// errWrite is a write the connection failed: the host is gone.
var errWrite = errors.New("imap: the connection failed")

// command checks one whole line the client wrote, and answers what to
// write of it.
func (w *wire) command(line []byte) ([]byte, error) {
	if len(line) > maxCommand || !bytes.HasSuffix(line, []byte("\r\n")) {
		return nil, ErrRefused
	}
	body := string(line[:len(line)-2])
	if !printable(body) {
		return nil, ErrRefused
	}
	switch {
	case w.cont:
		// The rest of a LOGIN after its literal: its arguments.
		w.cont = false
		if n, ok := literalAtEnd(body); ok {
			w.cont, w.wlit = true, n
		}
		return line, nil
	case w.saslLine():
		// AUTHENTICATE PLAIN's response, or "*" to cancel it.
		if body != "*" && !base64Shape(body) {
			return nil, ErrRefused
		}
		return line, nil
	}
	tag, rest, ok := strings.Cut(body, " ")
	if !tagShape(tag) || !ok {
		return nil, ErrRefused
	}
	name, args, _ := strings.Cut(rest, " ")
	name = strings.ToUpper(name)
	p := pending{tag: tag, name: name}
	switch name {
	case "CAPABILITY", "NOOP", "LOGOUT":
		if args != "" {
			return nil, ErrRefused
		}
	case "LOGIN":
		if args == "" {
			return nil, ErrRefused
		}
		if n, ok := literalAtEnd(args); ok {
			w.cont, w.wlit = true, n
		}
	case "AUTHENTICATE":
		mech, ir, hasIR := strings.Cut(args, " ")
		if strings.ToUpper(mech) != "PLAIN" || hasIR && !base64Shape(ir) {
			return nil, ErrRefused
		}
		p.sasl = !hasIR
	case "ENABLE":
		if strings.ToUpper(args) != "CONDSTORE" {
			return nil, ErrRefused
		}
	case "LIST":
		if args != `"" "*"` && args != `"" "*" RETURN (SPECIAL-USE)` {
			return nil, ErrRefused
		}
	case "EXAMINE":
		mbox := strings.TrimSuffix(args, " (CONDSTORE)")
		if !mailboxShape(mbox) {
			return nil, ErrRefused
		}
	case "UID":
		sub, subArgs, _ := strings.Cut(args, " ")
		p.name = "UID " + strings.ToUpper(sub)
		switch p.name {
		case "UID FETCH":
			canon, body, err := uidFetch(subArgs)
			if err != nil {
				return nil, err
			}
			p.body = body
			p.uids, _, _ = strings.Cut(canon, " ")
			line = []byte(tag + " UID FETCH " + canon + "\r\n")
		case "UID SEARCH":
			if !uidSearch(subArgs) {
				return nil, ErrRefused
			}
		default:
			return nil, ErrRefused
		}
	default:
		return nil, ErrRefused
	}
	if !w.take(name) {
		return nil, ErrRefused
	}
	w.begin(p)
	return line, nil
}

// take spends a permit for a command: CAPABILITY may spend one charged
// ahead for go-imap's own.
func (w *wire) take(name string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	switch {
	case w.permits > 0:
		w.permits--
	case name == "CAPABILITY" && w.caps > 0:
		w.caps--
	default:
		return false
	}
	return true
}

// uidFetch checks UID FETCH's arguments, "<set> (<items>)" with an optional
// "(CHANGEDSINCE <n>)", and writes them with the items in fetchItems' order.
func uidFetch(args string) (string, bool, error) {
	set, rest, ok := strings.Cut(args, " ")
	if !ok || !uidSetShape(set) || !strings.HasPrefix(rest, "(") {
		return "", false, ErrRefused
	}
	end := strings.IndexByte(rest, ')')
	if end < 0 {
		return "", false, ErrRefused
	}
	items, modifier := strings.Fields(rest[1:end]), rest[end+1:]
	if modifier != "" {
		v, ok := strings.CutPrefix(modifier, " (CHANGEDSINCE ")
		if !ok || !strings.HasSuffix(v, ")") || !digits(strings.TrimSuffix(v, ")")) {
			return "", false, ErrRefused
		}
	}
	seen := map[string]bool{}
	for _, it := range items {
		it = strings.ToUpper(it)
		if seen[it] || !contains(fetchItems, it) {
			return "", false, ErrRefused
		}
		seen[it] = true
	}
	if len(items) == 0 {
		return "", false, ErrRefused
	}
	ordered := make([]string, 0, len(items))
	for _, it := range fetchItems {
		if seen[it] {
			ordered = append(ordered, it)
		}
	}
	return set + " (" + strings.Join(ordered, " ") + ")" + modifier, seen["BODY.PEEK[]"], nil
}

// uidSearch checks UID SEARCH's criteria: "UID <set>" or "ALL".
func uidSearch(args string) bool {
	if args == "ALL" {
		return true
	}
	set, ok := strings.CutPrefix(args, "UID ")
	return ok && uidSetShape(set)
}

// uidSetShape is a set of UIDs without '*': n, n:m, joined by ','.
func uidSetShape(v string) bool {
	if v == "" {
		return false
	}
	for _, part := range strings.Split(v, ",") {
		a, b, isRange := strings.Cut(part, ":")
		if !digits(a) || isRange && !digits(b) {
			return false
		}
	}
	return true
}

func digits(v string) bool {
	if v == "" || len(v) > 20 {
		return false
	}
	for i := 0; i < len(v); i++ {
		if v[i] < '0' || v[i] > '9' {
			return false
		}
	}
	return true
}

// mailboxShape is a mailbox as go-imap's client writes it for EXAMINE: an
// atom or a quoted string, never a literal (the names the adapter examines
// are its own listing's, without control characters).
func mailboxShape(v string) bool {
	if v == "" || strings.HasSuffix(v, "}") {
		return false
	}
	if v[0] != '"' {
		return !strings.ContainsAny(v, ` "(){%*\`)
	}
	if len(v) < 2 || v[len(v)-1] != '"' {
		return false
	}
	inner := v[1 : len(v)-1]
	for i := 0; i < len(inner); i++ {
		switch inner[i] {
		case '\\':
			i++
			if i == len(inner) {
				return false
			}
		case '"':
			return false
		}
	}
	return true
}

// literalAtEnd reads a literal's marker that ends a line: {n} or {n+}.
func literalAtEnd(v string) (int64, bool) {
	if !strings.HasSuffix(v, "}") {
		return 0, false
	}
	open := strings.LastIndexByte(v, '{')
	if open < 0 {
		return 0, false
	}
	n := strings.TrimSuffix(v[open+1:len(v)-1], "+")
	if !digits(n) {
		return 0, false
	}
	size, err := strconv.ParseInt(n, 10, 64)
	if err != nil || size > maxCommand {
		return 0, false
	}
	return size, true
}

func tagShape(v string) bool { return len(v) > 1 && v[0] == 'T' && digits(v[1:]) }

func base64Shape(v string) bool {
	if v == "" || v == "=" {
		return v == "="
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		if (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '+' && c != '/' && c != '=' {
			return false
		}
	}
	return true
}

// printable is a command line's bytes: no control character (a literal's
// bytes are passed apart, never through here).
func printable(v string) bool {
	for i := 0; i < len(v); i++ {
		if v[i] < 0x20 || v[i] == 0x7f {
			return false
		}
	}
	return true
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}
