package inbox_test

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/permaily-org/permaily/internal/inbox"
)

// agreesWithTheParser is the preflight's promise, checked against
// go-message as walkParts reads raw: a message the preflight passes has
// every boundary the parser split a part on among those it saw, at most
// MaxMIMEParts entities, and no part header past
// MaxHeaderBytes.
func agreesWithTheParser(t testing.TB, raw []byte) (passed bool) {
	t.Helper()
	saw, err := inbox.PreflightMIMESaw(raw)
	if err != nil {
		return false
	}
	used, parts, maxHeader := inbox.ParserMIME(raw)
	for _, b := range used {
		if !slices.Contains(saw, b) {
			t.Fatalf("the parser split on a boundary the preflight did not see: %q (saw %q)\n%q", b, saw, clip(raw))
		}
	}
	if parts > inbox.MaxMIMEParts || maxHeader > inbox.MaxHeaderBytes {
		t.Fatalf("passed, and the parser read %d entities, a header of %d bytes\n%q", parts, maxHeader, clip(raw))
	}
	return true
}

func clip(raw []byte) []byte {
	if len(raw) > 400 {
		return raw[:400]
	}
	return raw
}

// bigPart is a multipart message whose Content-Type field is ct and whose
// first part's header is past MaxHeaderBytes.
func bigPart(ct string) string {
	return "From: a@example.org\r\n" + ct + "\r\n\r\n--b1\r\nX-Pad: " + strings.Repeat("a", inbox.MaxHeaderBytes+10) +
		"\r\nContent-Type: text/plain\r\n\r\nhi\r\n--b1--\r\n"
}

// The review of #306 (P2): boundaries go-message reads that a scan of
// physical lines missed, each with a part header past MaxHeaderBytes, are
// refused; and a corpus of the ways a boundary is written agrees with the
// parser.
func TestPreflightMIMEAgreesWithTheParser(t *testing.T) {
	for name, ct := range map[string]string{
		"value folded":          "Content-Type: multipart/mixed; boundary=\r\n b1",
		"equals folded":         "Content-Type: multipart/mixed; boundary\r\n =b1",
		"space before colon":    "Content-Type : multipart/mixed; boundary=b1",
		"tab before colon":      "Content-Type\t: multipart/mixed; boundary=b1",
		"an encoded word":       `Content-Type: multipart/mixed; boundary="=?utf-8?q?b1?="`,
		"rfc 2231":              `Content-Type: multipart/mixed; boundary*=utf-8''b1`,
		"no space around":       "content-type:multipart/mixed;boundary=b1",
		"upper case":            "CONTENT-TYPE: MULTIPART/MIXED; BOUNDARY=\"b1\"",
		"parameters unreadable": "Content-Type: multipart/mixed; boundary=b1; boundary=b2",
		"nbsp before equals":    "Content-Type: multipart/mixed; boundary\u00a0=b1",
		"nbsp before the name":  "Content-Type: multipart/mixed; \u00a0boundary=b1",
		"nbsp after equals":     "Content-Type: multipart/mixed; boundary=\u00a0b1",
	} {
		raw := []byte(bigPart(ct))
		_, _, h := inbox.ParserMIME(raw)
		if passed := agreesWithTheParser(t, raw); passed || h <= inbox.MaxHeaderBytes {
			// Refused, as it must be when the parser builds the big header;
			// a header the parser never builds may be refused too.
			if passed {
				t.Errorf("%s: passed (the parser's largest header %d)", name, h)
			}
		}
	}
	// A part header of many short fields, under MaxHeaderBytes in raw bytes
	// and past it as walkParts measures it (a name, a value and four bytes
	// a field), is refused.
	short := "From: a@example.org\r\nContent-Type: multipart/mixed; boundary=b1\r\n\r\n--b1\r\n" + strings.Repeat("a:\r\n", 60000) + "\r\nhi\r\n--b1--\r\n"
	if _, _, h := inbox.ParserMIME([]byte(short)); len(short) > inbox.MaxHeaderBytes || h <= inbox.MaxHeaderBytes {
		t.Fatalf("the short fields prove nothing: %d raw, %d to the parser", len(short), h)
	}
	if agreesWithTheParser(t, []byte(short)) {
		t.Error("passed a part header past MaxHeaderBytes as the parser counts it")
	}
	// A multipart type whose parameters do not parse gives the reader an
	// empty boundary, which it refuses: "--" lines split nothing, so the
	// preflight need not count them.
	empty := "From: a@example.org\r\nContent-Type: multipart/mixed; boundary=b1; boundary=b2\r\n\r\n" + strings.Repeat("--\r\nX: y\r\n\r\nz\r\n", inbox.MaxMIMEParts)
	if _, parts, _ := inbox.ParserMIME([]byte(empty)); parts != 1 {
		t.Fatalf("the parser split on the empty boundary: %d", parts)
	}
	if !agreesWithTheParser(t, []byte(empty)) {
		t.Error("refused what the parser reads as one entity")
	}
	for _, raw := range preflightCorpus() {
		agreesWithTheParser(t, []byte(raw))
	}
}

// preflightCorpus is messages whose boundaries are written in each way the
// parser reads, small enough to pass.
func preflightCorpus() []string {
	var out []string
	for _, ct := range []string{
		"Content-Type: multipart/mixed; boundary=b1",
		"Content-Type: multipart/mixed; boundary=\"b1\"",
		"Content-Type: multipart/mixed;\r\n boundary=\"b1\"",
		"Content-Type: multipart/mixed; boundary=\r\n b1",
		"Content-Type: multipart/mixed; boundary\r\n\t= b1",
		"Content-Type :multipart/mixed; boundary=b1",
		"Content-type: multipart/alternative; charset=utf-8; boundary=b1; x=y",
		"Content-Type: multipart/mixed; boundary=b1 ; x=\"boundary=zz\"",
		"Content-Type: multipart/mixed; boundary=\"b 1\"",
		"Content-Type: multipart/mixed; boundary=b1\r\nContent-Type: multipart/mixed; boundary=b2",
		"Content-Type: text/plain",
	} {
		out = append(out, "From: a@example.org\r\n"+ct+"\r\n\r\npre\r\n--b1\r\nContent-Type: text/plain\r\n\r\none\r\n--b1  \r\n\r\ntwo\r\n--b 1\r\n\r\nthree\r\n--b1--\r\n")
	}
	out = append(out, "From: a@example.org\nContent-Type: multipart/mixed; boundary=b1\n\n--b1\nContent-Type: text/plain\n\nlf\n--b1--\n")
	out = append(out, "From: a@example.org\r\nContent-Type: multipart/mixed; boundary=o\r\n\r\n--o\r\nContent-Type: multipart/alternative; boundary=\"i\"\r\n\r\n--i\r\n\r\nx\r\n--i--\r\n--o--\r\n")
	return out
}

// FuzzPreflightMIME: whatever the parser finds as a boundary, the preflight
// saw or refused, and what it passes is within the parser's limits.
func FuzzPreflightMIME(f *testing.F) {
	for _, raw := range preflightCorpus() {
		f.Add([]byte(raw))
	}
	f.Add([]byte(bigPart("Content-Type: multipart/mixed; boundary=\r\n b1")[:600]))
	f.Fuzz(func(t *testing.T, raw []byte) {
		if len(raw) > 1<<20 {
			return
		}
		if agreesWithTheParser(t, raw) {
			return
		}
		// The acceptance side: a message the parser reads cleanly and
		// within the bounds is refused only over a boundary (the exceptions
		// of TestPreflightMIMEExceptions, E1 to E7), never for anything
		// else it holds.
		p := inbox.Parse(context.Background(), raw)
		_, parts, maxHeader := inbox.ParserMIME(raw)
		if !p.Meta.Partial && !p.Meta.Unparsed && parts <= inbox.MaxMIMEParts && maxHeader <= inbox.MaxHeaderBytes &&
			!bytes.Contains(bytes.ToLower(raw), []byte("boundary")) {
			t.Fatalf("refused a message the parser reads cleanly, with no boundary in it:\n%q", clip(raw))
		}
	})
}
