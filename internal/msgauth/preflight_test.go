package msgauth

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/textproto"
	"strings"
	"testing"

	"github.com/emersion/go-msgauth/dkim"
)

// bound is the bound Preflight says raw passes, or "".
func bound(raw []byte) string {
	var tc *TooComplexError
	if err := Preflight(raw); errors.As(err, &tc) {
		return tc.Bound
	} else if err != nil {
		return err.Error()
	}
	return ""
}

// field is a header field of exactly n bytes with CRLF, its first line
// named name, folded into lines of at most width bytes with CRLF.
func field(name string, n, width int) string {
	var b strings.Builder
	first := name + ": "
	for b.Len() < n {
		left := n - b.Len()
		w := min(width, left)
		if left > width && left-width < 3 {
			w = width - 3 // leave the last line room for SP and CRLF
		}
		if b.Len() == 0 {
			b.WriteString(first + strings.Repeat("a", max(w-len(first)-2, 0)) + "\r\n")
		} else {
			if w < 3 {
				panic("a field that cannot end on a line of its width")
			}
			b.WriteString(" " + strings.Repeat("a", w-3) + "\r\n")
		}
	}
	if b.Len() != n {
		panic(fmt.Sprintf("field of %d bytes, want %d", b.Len(), n))
	}
	return b.String()
}

func shortLines(n int) string {
	var b strings.Builder
	for i := range n {
		fmt.Fprintf(&b, "X-%d: a\r\n", i)
	}
	return b.String()
}

func TestPreflightAcceptsOrdinaryMail(t *testing.T) {
	for _, raw := range []string{
		"", "\r\n", "\n", "From: a\r\n\r\nbody", "From: a\n\nbody\n", "no empty line at all", "From: a\r\n continued\r\n\r\n",
		" a header that starts folded\r\n\r\n", "From: a\r\n\r\n" + strings.Repeat(" \t\r\n", MaxBlankRun/4) + "x",
	} {
		if b := bound([]byte(raw)); b != "" {
			t.Errorf("%q: %s", raw, b)
		}
	}
}

// T190: 2,000 lines of short fields within 256 KiB pass and 2,001 do not;
// the empty line that ends the header is not one of them.
func TestT190HeaderLines(t *testing.T) {
	if b := bound([]byte(shortLines(MaxHeaderLines) + "\r\nbody")); b != "" {
		t.Errorf("2,000 lines: %s", b)
	}
	if b := bound([]byte(shortLines(MaxHeaderLines+1) + "\r\nbody")); b != "header lines" {
		t.Errorf("2,001 lines: %q", b)
	}
	if b := bound([]byte(shortLines(MaxHeaderLines))); b != "" {
		t.Errorf("2,000 lines and no empty line: %s", b)
	}
}

// The header block is at most 256 KiB, its empty line included (the
// arithmetic of M5's shape counts it: 244,556 bytes for 292 lines).
func TestHeaderBlockBytes(t *testing.T) {
	block := func(n int) []byte {
		var b strings.Builder
		for b.Len()+2 < n {
			w := min(200, n-2-b.Len())
			if left := n - 2 - b.Len() - w; left > 0 && left < 20 {
				w -= 20
			}
			line := fmt.Sprintf("X-%06d: ", b.Len())
			b.WriteString(line + strings.Repeat("a", w-len(line)-2) + "\r\n")
		}
		if b.Len()+2 != n {
			panic(b.Len())
		}
		return []byte(b.String() + "\r\nbody")
	}
	if b := bound(block(MaxHeaderBytes)); b != "" {
		t.Errorf("256 KiB: %s", b)
	}
	if b := bound(block(MaxHeaderBytes + 1)); b != "header block" {
		t.Errorf("256 KiB and a byte: %q", b)
	}
	if b := bound([]byte(strings.Repeat("a", MaxHeaderBytes+1))); b != "header block" {
		t.Errorf("a message without an empty line is all header: %q", b)
	}
}

// A field is at most 16 KiB with each line counted with CRLF, as DKIM's
// parse rebuilds it, so an LF-only field is counted a byte a line longer
// than its bytes.
func TestHeaderFieldBytes(t *testing.T) {
	for _, c := range []struct {
		name, raw, want string
	}{
		{"16 KiB", field("X-Long", MaxHeaderFieldBytes, 78), ""},
		{"16 KiB on one line", field("X-Long", MaxHeaderFieldBytes, MaxHeaderFieldBytes), ""},
		{"16 KiB and a byte", field("X-Long", MaxHeaderFieldBytes+1, 78), "header field"},
		{"LF only, counted with CRLF, 16 KiB", "X-Long: " + strings.Repeat("a", MaxHeaderFieldBytes-10) + "\n", ""},
		{"LF only, counted with CRLF, 16 KiB and a byte", "X-Long: " + strings.Repeat("a", MaxHeaderFieldBytes-9) + "\n", "header field"},
	} {
		if b := bound([]byte(c.raw + "\r\nbody")); b != c.want {
			t.Errorf("%s: %q, want %q", c.name, b, c.want)
		}
	}
}

// fill adds lines from next to a header while Preflight lets them in, and
// says the header with the most lines it let in and the bound the next line
// passed.
func fill(prefix string, next func(i int) string) (string, string) {
	h := prefix
	for i := 0; ; i++ {
		line := next(i)
		if b := bound([]byte(h + line + "\r\n")); b != "" {
			return h, b
		}
		h += line
	}
}

// m5Family is the eleventh review's shape (M5): fields whose first line is
// 14,337 bytes, each followed by up to 17 continuation lines of SP CRLF.
func m5Family(i int) string {
	if i%18 == 0 {
		return fmt.Sprintf("X-F%04d: ", i/18) + strings.Repeat("a", 14337-9-2) + "\r\n"
	}
	return " \r\n"
}

// shortFolds is a field folded at 30 bytes, then another, until the fold
// cost binds (within the first, before it reaches 16 KiB).
func shortFolds(i int) string {
	if i%500 == 0 {
		return fmt.Sprintf("X-S%03d: ", i/500) + strings.Repeat("a", 30-8-2) + "\r\n"
	}
	return " " + strings.Repeat("a", 30-3) + "\r\n"
}

// nearFoldCap is several near-limit folded fields, the first of them a 16
// KiB field folded at 78 characters, the others folded at 1,024, until the
// fold cost binds.
func nearFoldCap() (string, string) {
	return fill(field("X-Folded", MaxHeaderFieldBytes, 78), func(i int) string {
		if i%16 == 0 {
			return fmt.Sprintf("X-N%03d: ", i/16) + strings.Repeat("a", 1024-8-2) + "\r\n"
		}
		return " " + strings.Repeat("a", 1024-3) + "\r\n"
	})
}

// T190's fold-cost shapes (L5, M5): the review's 16 fields of 16,002 bytes
// over 1,984 lines, and M5's 17 fields stopped just under 4 MiB counted by
// length, are too complex; a 16 KiB field folded at 78 characters, and the
// largest shapes of the families the count admits, are not, and each
// family's next line is refused for its fold cost.
func TestT190FoldCost(t *testing.T) {
	var l5 strings.Builder
	for i := range 16 {
		l5.WriteString(field(fmt.Sprintf("X-L%02d", i), 16002, 130))
	}
	if n := strings.Count(l5.String(), "\n"); n != 1984 || l5.Len() > MaxHeaderBytes {
		t.Fatalf("L5's shape: %d lines, %d bytes", n, l5.Len())
	}
	if b := bound([]byte(l5.String() + "\r\nbody")); b != "header fold cost" {
		t.Errorf("L5's shape: %q", b)
	}

	var m5 strings.Builder
	for i := range 16*18 + 4 { // 16 fields of 17 continuations, one of 3
		m5.WriteString(m5Family(i))
	}
	m5raw := m5.String() + "\r\n"
	if n := strings.Count(m5raw, "\n") - 1; n != 292 || len(m5raw) != 244_556 || lengthCost(m5raw) != 4_193_766 {
		t.Fatalf("M5's shape: %d lines, %d bytes, %d counted by length", n, len(m5raw), lengthCost(m5raw))
	}
	if b := bound([]byte(m5raw + "body")); b != "header fold cost" {
		t.Errorf("M5's shape: %q", b)
	}

	if b := bound([]byte(field("X-Folded", MaxHeaderFieldBytes, 78) + "\r\nbody")); b != "" {
		t.Errorf("16 KiB folded at 78: %q", b)
	}
	for name, next := range map[string]func(int) string{"M5's family": m5Family, "short folds": shortFolds} {
		h, b := fill("", next)
		if b != "header fold cost" {
			t.Errorf("%s: the next line passes %q, not the fold cost", name, b)
		}
		if bound([]byte(h+"\r\n")) != "" {
			t.Errorf("%s: the largest shape is refused", name)
		}
	}
	h, next := nearFoldCap()
	if b := bound([]byte(h + "\r\n")); b != "" || next != "header fold cost" {
		t.Errorf("near the cap: %q, the next line %q", b, next)
	}
}

// lengthCost is the fold cost counted by length, as L5 counted it: for each
// line, the field's length through it.
func lengthCost(h string) int {
	cost, field := 0, 0
	for _, line := range strings.SplitAfter(h, "\n") {
		if line == "" || line == "\r\n" {
			continue
		}
		if line[0] == ' ' || line[0] == '\t' {
			field += len(line)
		} else {
			field = len(line)
		}
		cost += field
	}
	return cost
}

// A body's run of CR, LF, SP and HTAB is at most 64 KiB, wherever it is;
// whitespace in the header is not the body's.
func TestBlankRun(t *testing.T) {
	head := "From: a\r\n\r\n"
	for _, c := range []struct {
		name, raw, want string
	}{
		{"64 KiB", head + "a" + strings.Repeat("\r\n", MaxBlankRun/2) + "b", ""},
		{"64 KiB at the start", head + strings.Repeat("\n", MaxBlankRun), ""},
		{"64 KiB and a byte", head + "a" + strings.Repeat("\r\n", MaxBlankRun/2) + " b", "blank run"},
		{"64 KiB and a byte at the end", head + strings.Repeat(" ", MaxBlankRun+1), "blank run"},
		{"mixed", head + strings.Repeat(" \t\r\n", MaxBlankRun/4) + "\t", "blank run"},
		{"two runs of 64 KiB", head + strings.Repeat("\n", MaxBlankRun) + "x" + strings.Repeat("\n", MaxBlankRun), ""},
		{"folded whitespace in the header", "From: a\r\n" + strings.Repeat(" \r\n", 1000) + "\r\nb", ""},
	} {
		if b := bound([]byte(c.raw)); b != c.want {
			t.Errorf("%s: %q, want %q", c.name, b, c.want)
		}
	}
}

// The preflight scans in place and allocates nothing, on what it accepts and
// on what it refuses.
func TestPreflightAllocatesNothing(t *testing.T) {
	for _, raw := range [][]byte{
		[]byte(shortLines(MaxHeaderLines) + "\r\n" + strings.Repeat("text\r\n", 100_000)),
		[]byte(m5Family(0) + "\r\nbody"),
		[]byte(shortLines(MaxHeaderLines + 1)),
	} {
		if n := testing.AllocsPerRun(10, func() { _ = Preflight(raw) }); n != 0 {
			t.Errorf("%v allocations", n)
		}
	}
	if err := Preflight([]byte(shortLines(MaxHeaderLines + 1))); !errors.Is(err, ErrTooComplex) || strings.Contains(err.Error(), "X-") {
		t.Errorf("%v", err)
	}
}

// T190: a message past a header bound is too complex before DKIM, which is
// never called: no lookup, no canonicalizer.
func TestT190TooComplexBeforeDKIM(t *testing.T) {
	signers := newSigners(t, 5)
	core := signAll(t, []byte(headerOf(false)+"Hello there.\r\n"), signers, dkim.CanonicalizationRelaxed)
	rec := instrument(t)
	for name, pad := range map[string]string{
		"2,001 lines": shortLines(MaxHeaderLines),
		"fold cost":   strings.Repeat(field("X-Folded", MaxHeaderFieldBytes, 78), 2),
		"a field":     field("X-Long", MaxHeaderFieldBytes+1, 1000),
		"the block":   strings.Repeat(field("X-Long", MaxHeaderFieldBytes, MaxHeaderFieldBytes), MaxHeaderBytes/MaxHeaderFieldBytes),
	} {
		raw := insertHeader(core, pad)
		lookups := 0
		got, err := ImportDKIM(func(context.Context, string) ([]string, error) {
			lookups++
			return nil, errors.New("no")
		})(context.Background(), raw)
		if !errors.Is(err, ErrTooComplex) || got != nil || lookups != 0 || len(rec.take()) != 0 {
			t.Errorf("%s: %+v, %v, %d lookups", name, got, err, lookups)
		}
	}
}

// insertHeader adds fields at the end of a signed message's header, where
// no signature covers them.
func insertHeader(signed []byte, fields string) []byte {
	at := headerEnd(signed)
	return append(append(append([]byte{}, signed[:at]...), fields...), signed[at:]...)
}

// headerEnd is where the empty line that ends raw's header starts.
func headerEnd(raw []byte) int {
	at := bodyOffset(raw) - 1
	if at > 0 && raw[at-1] == '\r' {
		at--
	}
	return at
}

// shape is what the reference reader finds in a header.
type shape struct {
	lines, maxField, fold, block int
	ended                        bool
}

// referenceShape reads a header the way go-msgauth does, through
// textproto.Reader.ReadLine over a bufio.Reader of 4 KiB, and counts what
// Preflight bounds; the block's length it takes from the bytes, which the
// reader does not say.
func referenceShape(raw []byte) shape {
	var s shape
	tr := textproto.NewReader(bufio.NewReaderSize(bytes.NewReader(raw), 4096))
	field := 0
	count := func(l string) {
		s.lines++
		length := len(l) + 2
		if s.lines > 1 && (l[0] == ' ' || l[0] == '\t') {
			field += length
		} else {
			field = length
		}
		s.maxField = max(s.maxField, field)
		s.fold += (5*field+3)/4 + 8
		if length > 4096 {
			s.fold += 3 * length
		}
	}
	for {
		l, err := tr.ReadLine()
		if err != nil {
			break
		}
		if l == "" {
			s.ended = true
			break
		}
		count(l)
	}
	s.block = len(raw)
	if s.ended {
		s.block = bodyOffset(raw)
		return s
	}
	// A last line that no LF ends and that fills the reader's buffer exactly
	// is read and then lost to the end of the input. The library has held it
	// all the same, so it counts, as Preflight counts it.
	if tail := raw[bytes.LastIndexByte(raw, '\n')+1:]; len(tail) > 0 && s.lines == bytes.Count(raw, []byte("\n")) {
		count(string(tail))
	}
	return s
}

func referenceBound(raw []byte) string {
	s := referenceShape(raw)
	switch {
	case s.block > MaxHeaderBytes:
		return "header block"
	case s.lines > MaxHeaderLines:
		return "header lines"
	case s.maxField > MaxHeaderFieldBytes:
		return "header field"
	case s.fold > MaxHeaderFoldBytes:
		return "header fold cost"
	}
	if s.ended {
		run := 0
		for _, c := range raw[s.block:] {
			if bytes.IndexByte([]byte("\r\n \t"), c) >= 0 {
				run++
				if run > MaxBlankRun {
					return "blank run"
				}
			} else {
				run = 0
			}
		}
	}
	return ""
}

// Preflight's verdict is the reference reader's, on the shapes above.
func TestPreflightReadsAsTheLibraryDoes(t *testing.T) {
	h, _ := fill("", m5Family)
	near, _ := nearFoldCap()
	for _, raw := range []string{
		h + "\r\n", h + " \r\n\r\n", shortLines(MaxHeaderLines+1) + "\r\n", near + "\r\nx",
		"a\r\r\n\r\nb", "a\rb\n\n", "a\n\r\n", "\r\r\n", strings.Repeat("a", 5000) + "\r\n\r\n",
		strings.Repeat("a", 4096), strings.Repeat("a", MaxHeaderFieldBytes), "a: b\r\n " + strings.Repeat("a", 2*4096-1),
	} {
		// The reference counts the block only up to its first bound passed,
		// as Preflight does: compare the verdict, not the counts.
		if got, want := bound([]byte(raw)), referenceBound([]byte(raw)); (got == "") != (want == "") {
			t.Errorf("%.40q: %q, the reference %q", raw, got, want)
		}
	}
}
