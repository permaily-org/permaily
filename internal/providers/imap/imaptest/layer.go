package imaptest

import (
	"bufio"
	"bytes"
	"net"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/emersion/go-imap/v2"
)

// layer stands between the TLS connection and go-imap's server: it reads
// each command whole, records it, fails the test on one that could write,
// plays the script, and adds CONDSTORE (RFC 7162, as the spike's scripted
// server answers it): HIGHESTMODSEQ in EXAMINE ... (CONDSTORE)'s answer,
// a MODSEQ for each message, CHANGEDSINCE answering only what changed after
// it. The in-memory server never sees CONDSTORE's syntax, which it would
// refuse; with Options.CondStore false the layer passes it on, and the
// bare server's BAD is what a host without CONDSTORE answers.
type layer struct {
	s  *Server
	tc net.Conn
	br *bufio.Reader

	wmu sync.Mutex // writes to the client

	// The client's side, read by go-imap's server through Read.
	in   []byte
	lit  int64
	cont bool
	sasl bool

	// What the layer does to the server's answers, under mu.
	mu       sync.Mutex
	out      []byte // a server line being assembled
	olit     int64
	greeted  bool
	examines map[string]string // tag → folder of an EXAMINE ... (CONDSTORE)
	fetches  map[string]fetchMod
	searches map[string]string // the sets asked by UID SEARCHes waiting, by tag
	sizes    map[string]bool   // tags of UID FETCHes without a body waiting
	selected string
	closed   bool
}

type fetchMod struct {
	modseq       bool
	changedSince uint64
	has          bool
}

func newLayer(s *Server, tc net.Conn) *layer {
	s.mu.Lock()
	s.sessions++
	s.most = max(s.most, s.sessions)
	s.mu.Unlock()
	return &layer{s: s, tc: tc, br: bufio.NewReaderSize(tc, 64<<10), examines: map[string]string{}, fetches: map[string]fetchMod{},
		searches: map[string]string{}, sizes: map[string]bool{}}
}

func (l *layer) Close() error {
	l.mu.Lock()
	if !l.closed {
		l.closed = true
		l.s.mu.Lock()
		l.s.sessions--
		l.s.mu.Unlock()
	}
	l.mu.Unlock()
	return l.tc.Close()
}

func (l *layer) LocalAddr() net.Addr                { return l.tc.LocalAddr() }
func (l *layer) RemoteAddr() net.Addr               { return l.tc.RemoteAddr() }
func (l *layer) SetDeadline(t time.Time) error      { return nil }
func (l *layer) SetReadDeadline(t time.Time) error  { return nil }
func (l *layer) SetWriteDeadline(t time.Time) error { return nil }

// send writes to the client.
func (l *layer) send(b []byte) error {
	l.wmu.Lock()
	defer l.wmu.Unlock()
	_, err := l.tc.Write(b)
	return err
}

var (
	literalEnd   = regexp.MustCompile(`\{(\d+)\+?\}\r\n$`)
	condExamine  = regexp.MustCompile(`(?i)^EXAMINE (.+) \(CONDSTORE\)$`)
	changedSince = regexp.MustCompile(`(?i) \(CHANGEDSINCE (\d+)\)$`)
	uidItem      = regexp.MustCompile(`(?i)\bUID (\d+)`)
	modseqItem   = regexp.MustCompile(`(?i) ?\bMODSEQ\b`)
)

// Read gives go-imap's server the client's commands, as the layer passes
// them on.
func (l *layer) Read(p []byte) (int, error) {
	for len(l.in) == 0 {
		if l.lit > 0 {
			buf := make([]byte, min(l.lit, 32<<10))
			n, err := l.br.Read(buf)
			l.lit -= int64(n)
			l.in = buf[:n]
			if err != nil && n == 0 {
				return 0, err
			}
			continue
		}
		line, err := l.br.ReadBytes('\n')
		if err != nil {
			return 0, err
		}
		l.in = l.command(line)
	}
	n := copy(p, l.in)
	l.in = l.in[n:]
	return n, nil
}

// command handles one line the client sent: what to pass to the server.
func (l *layer) command(line []byte) []byte {
	if m := literalEnd.FindSubmatch(line); m != nil {
		n, _ := strconv.ParseInt(string(m[1]), 10, 64)
		defer func() { l.lit, l.cont = n, true }()
	}
	if l.cont {
		l.cont = false
		return line
	}
	if l.sasl {
		l.sasl = false
		return line
	}
	text := strings.TrimRight(string(line), "\r\n")
	tag, rest, _ := strings.Cut(text, " ")
	name, args, _ := strings.Cut(rest, " ")
	name = strings.ToUpper(name)
	if name == "UID" {
		sub, subArgs, _ := strings.Cut(args, " ")
		name, args = "UID "+strings.ToUpper(sub), subArgs
	}
	c := Command{Tag: tag, Name: name, Args: args}
	switch name {
	case "LOGIN":
		c.Args = ""
	case "AUTHENTICATE":
		mech, _, hasIR := strings.Cut(args, " ")
		c.Args = strings.ToUpper(mech)
		l.sasl = !hasIR
	}
	l.s.record(c)
	if writes(name, args) {
		l.s.tb.Errorf("imaptest: the client sent %s, which may change the mailbox", c.Line())
	}
	if script := l.s.scripted(); script != nil {
		if r := script(c); r != nil {
			if !r.Silent {
				_ = l.send([]byte(strings.ReplaceAll(r.Raw, "{tag}", tag)))
			}
			if r.Close {
				_ = l.Close()
			}
			return nil
		}
	}
	l.mu.Lock()
	switch name {
	case "UID SEARCH":
		l.searches[tag] = strings.TrimPrefix(strings.ToUpper(args), "UID ")
	case "UID FETCH":
		if !strings.Contains(strings.ToUpper(args), "BODY") {
			l.sizes[tag] = true
		}
	}
	l.mu.Unlock()
	if !l.s.opts.CondStore {
		if name == "EXAMINE" {
			l.setSelected(args)
		}
		return line
	}
	switch name {
	case "ENABLE":
		if strings.EqualFold(args, "CONDSTORE") {
			_ = l.send([]byte("* ENABLED CONDSTORE\r\n" + tag + " OK ENABLE completed\r\n"))
			return nil
		}
	case "EXAMINE":
		if m := condExamine.FindStringSubmatch(text[len(tag)+1:]); m != nil {
			l.mu.Lock()
			l.examines[tag] = unquote(m[1])
			l.mu.Unlock()
			l.setSelected(m[1])
			return []byte(tag + " EXAMINE " + m[1] + "\r\n")
		}
		l.setSelected(args)
	case "UID FETCH":
		mod := fetchMod{}
		if m := changedSince.FindStringSubmatch(args); m != nil {
			mod.changedSince, _ = strconv.ParseUint(m[1], 10, 64)
			mod.has = true
			args = args[:len(args)-len(m[0])]
		}
		if strings.Contains(strings.ToUpper(args), "MODSEQ") {
			mod.modseq = true
			args = modseqItem.ReplaceAllString(args, "")
			args = strings.Replace(args, "( ", "(", 1)
		}
		if mod.modseq || mod.has {
			l.mu.Lock()
			l.fetches[tag] = mod
			l.mu.Unlock()
			return []byte(tag + " UID FETCH " + args + "\r\n")
		}
	}
	return line
}

func (l *layer) setSelected(arg string) {
	l.mu.Lock()
	l.selected = unquote(arg)
	l.mu.Unlock()
}

func unquote(v string) string {
	if len(v) >= 2 && v[0] == '"' && v[len(v)-1] == '"' {
		v = strings.ReplaceAll(v[1:len(v)-1], `\"`, `"`)
		v = strings.ReplaceAll(v, `\\`, `\`)
	}
	return v
}

// Write takes the server's answers and passes them to the client, line by
// line, the layer's changes made.
func (l *layer) Write(p []byte) (int, error) {
	l.mu.Lock()
	var out []byte
	for i := 0; i < len(p); {
		if l.olit > 0 {
			n := min(int64(len(p)-i), l.olit)
			out = append(out, p[i:i+int(n)]...)
			l.olit -= n
			i += int(n)
			continue
		}
		j := bytes.IndexByte(p[i:], '\n')
		if j < 0 {
			l.out = append(l.out, p[i:]...)
			break
		}
		line := append(l.out, p[i:i+j+1]...)
		l.out = nil
		i += j + 1
		out = append(out, l.answer(line)...)
		if m := literalEnd.FindSubmatch(line); m != nil {
			l.olit, _ = strconv.ParseInt(string(m[1]), 10, 64)
		}
	}
	l.mu.Unlock()
	if len(out) > 0 {
		if err := l.send(out); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

// answer changes one line of the server's: the greeting, HIGHESTMODSEQ
// before an EXAMINE's tagged OK, MODSEQ in FETCH and CHANGEDSINCE's filter.
func (l *layer) answer(line []byte) []byte {
	text := l.s.editCaps(string(line))
	line = []byte(text)
	if !l.greeted {
		l.greeted = true
		if l.s.opts.Greeting != "" {
			return []byte(l.s.opts.Greeting + "\r\n")
		}
	}
	tag, rest, _ := strings.Cut(text, " ")
	if folder, ok := l.examines[tag]; ok && strings.HasPrefix(rest, "OK") {
		delete(l.examines, tag)
		l.s.mu.Lock()
		f := l.s.folders[folder]
		var highest uint64
		if f != nil {
			highest = f.highest
		}
		l.s.mu.Unlock()
		return []byte("* OK [HIGHESTMODSEQ " + strconv.FormatUint(highest, 10) + "] Highest\r\n" + text)
	}
	if _, ok := l.searches[tag]; ok || l.sizes[tag] {
		delete(l.searches, tag)
		delete(l.sizes, tag)
	}
	if _, ok := l.fetches[tag]; ok {
		delete(l.fetches, tag)
		return line
	}
	if tag == "*" && len(l.searches) > 0 && strings.HasPrefix(strings.ToUpper(rest), "SEARCH") {
		return l.searchLine(rest)
	}
	if tag == "*" && strings.Contains(rest, " FETCH (") {
		out := line
		for _, mod := range l.fetches {
			out = l.fetchLine(text, mod)
			break
		}
		return l.flagUpdate(out)
	}
	return line
}

// searchLine is a UID SEARCH's result as the host answers it: none at all
// while Unanswer holds, an ESEARCH with Options.ESearch.
func (l *layer) searchLine(rest string) []byte {
	l.s.mu.Lock()
	unanswered, contradict := l.s.unanswered, l.s.contradict
	l.s.mu.Unlock()
	if unanswered {
		return nil
	}
	var set imap.UIDSet
	for _, f := range strings.Fields(rest)[1:] {
		if n, err := strconv.ParseUint(f, 10, 32); err == nil {
			set.AddNum(imap.UID(n))
		}
	}
	var tag, asked string
	for t, a := range l.searches {
		tag, asked = t, a
	}
	// others: the UIDs asked that the true result leaves out.
	var others imap.UIDSet
	if contradict {
		if a, err := imapwireUIDs(asked); err == nil {
			for _, r := range a {
				for u := r.Start; u <= r.Stop && u != 0; u++ {
					if !set.Contains(u) {
						others.AddNum(u)
					}
				}
			}
		}
	}
	if !l.s.opts.ESearch {
		out := "* " + rest
		if contradict && len(others) > 0 {
			out += "* SEARCH" + strings.ReplaceAll(" "+others.String(), ",", " ") + "\r\n"
		}
		return []byte(out)
	}
	out := `* ESEARCH (TAG "` + tag + `") UID`
	if len(set) > 0 {
		out += " ALL " + set.String()
	}
	if contradict && len(others) > 0 {
		out += " ALL " + others.String()
	}
	return []byte(out + "\r\n")
}

// imapwireUIDs reads a UID set as a command writes it: numbers and ranges
// apart by commas.
func imapwireUIDs(v string) (imap.UIDSet, error) {
	var set imap.UIDSet
	for _, part := range strings.Split(strings.TrimSpace(v), ",") {
		a, b, isRange := strings.Cut(part, ":")
		lo, err := strconv.ParseUint(a, 10, 32)
		if err != nil {
			return nil, err
		}
		hi := lo
		if isRange {
			if hi, err = strconv.ParseUint(b, 10, 32); err != nil {
				return nil, err
			}
		}
		set.AddRange(imap.UID(min(lo, hi)), imap.UID(max(lo, hi)))
	}
	return set, nil
}

// flagUpdate puts a flag update of the same message before a size fetch's
// response, with Options.FlagUpdates.
func (l *layer) flagUpdate(out []byte) []byte {
	if !l.s.opts.FlagUpdates || len(l.sizes) == 0 || len(out) == 0 {
		return out
	}
	text := string(out)
	m := uidItem.FindStringSubmatch(text)
	if m == nil || !strings.Contains(text, "RFC822.SIZE") && !strings.Contains(text, "INTERNALDATE") {
		return out
	}
	seq := text[:strings.Index(text, " FETCH (")]
	return []byte(seq + " FETCH (UID " + m[1] + " FLAGS ())\r\n" + text)
}

// fetchLine adds a FETCH response's MODSEQ and drops it when CHANGEDSINCE
// asked for later changes.
func (l *layer) fetchLine(text string, mod fetchMod) []byte {
	m := uidItem.FindStringSubmatch(text)
	if m == nil {
		return []byte(text)
	}
	uid, _ := strconv.ParseUint(m[1], 10, 32)
	l.s.mu.Lock()
	var modseq uint64
	if f := l.s.folders[l.selected]; f != nil {
		modseq = f.modseq[imap.UID(uid)]
	}
	l.s.mu.Unlock()
	if mod.has && modseq <= mod.changedSince {
		return nil
	}
	if !mod.modseq {
		return []byte(text)
	}
	i := strings.Index(text, " FETCH (") + len(" FETCH (")
	return []byte(text[:i] + "MODSEQ (" + strconv.FormatUint(modseq, 10) + ") " + text[i:])
}

// capList is a capability list in a CAPABILITY response or code.
var capList = regexp.MustCompile(`(?i)CAPABILITY((?: [^ \]\r\n]+)+)`)

// editCaps makes the capabilities go-imap's server lists the host's:
// go-imap's server lists only what it implements, and AUTH=PLAIN always.
func (s *Server) editCaps(text string) string {
	return capList.ReplaceAllStringFunc(text, func(m string) string {
		caps := strings.Fields(m)[1:]
		out := []string{"CAPABILITY"}
		for _, c := range caps {
			if s.opts.NoAuthPlain && strings.EqualFold(c, "AUTH=PLAIN") {
				continue
			}
			out = append(out, c)
		}
		for _, add := range []struct {
			on  bool
			cap string
		}{{s.opts.CondStore, "CONDSTORE"}, {s.opts.SpecialUse, "SPECIAL-USE"}, {s.opts.ListExtended, "LIST-EXTENDED"}, {s.opts.LoginDisabled, "LOGINDISABLED"}} {
			if add.on && !slices.Contains(out, add.cap) {
				out = append(out, add.cap)
			}
		}
		return strings.Join(out, " ")
	})
}
