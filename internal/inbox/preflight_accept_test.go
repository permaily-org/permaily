package inbox_test

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/permaily-org/permaily/internal/inbox"
)

// The preflight's acceptance side (the re-review of #306, P2): its
// strictness must cost no ordinary mail. Real-shaped messages from Outlook,
// Apple Mail, Gmail, Thunderbird, mailing lists, invoices with accented
// names, calendar invitations, signed and encrypted mail, forwarded messages
// and an old mailer (testdata/mail), the captured Gmail confirmations, and
// variants of each that keep the parser reading them cleanly, all pass: the
// parser reads each without Partial and within the bounds, and the
// preflight accepts it.

func corpus(t *testing.T) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	for _, glob := range []string{"testdata/mail/*.eml", "testdata/gmail/*.eml"} {
		files, err := filepath.Glob(glob)
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range files {
			raw, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			out[f] = raw
		}
	}
	if len(out) < 14 {
		t.Fatalf("a corpus of %d messages", len(out))
	}
	return out
}

var contentType = regexp.MustCompile(`(?im)^content-type:[^\n]*(\n[ \t][^\n]*)*`)

// variants are raw rewritten in ways the parser reads as well: LF line
// ends, every parameter on a line of its own, upper-case field names, and
// RFC 2231, encoded-word, backslash and non-ASCII parameters beside every
// boundary.
func variants(raw []byte) map[string][]byte {
	s := string(raw)
	lf := strings.ReplaceAll(s, "\r\n", "\n")
	nl := "\n"
	if strings.Contains(s, "\r\n") {
		nl = "\r\n"
	}
	fold := contentType.ReplaceAllStringFunc(s, func(f string) string {
		return strings.ReplaceAll(f, "; ", ";"+nl+"\t")
	})
	upper := regexp.MustCompile(`(?m)^(content-type|content-disposition|content-transfer-encoding):`).ReplaceAllStringFunc(strings.ToLower(s[:0])+s, strings.ToUpper)
	odd := contentType.ReplaceAllStringFunc(s, func(f string) string {
		end := strings.TrimRight(f, "\r")
		return end + "; x-name*=utf-8''se%C3%B1or; x-word=\"=?utf-8?q?se=C3=B1or?=\"; x-path=\"C:\\\\a\\b\"; x-raw=\"señor\"" +
			"; x-semi=\"notes; boundary*draft\"; x-said=\"say \\\"hi; boundary*x\\\"\"; \u00a0x-nbsp=1" + f[len(end):]
	})
	return map[string][]byte{"as written": raw, "lf": []byte(lf), "folded": []byte(fold), "upper case": []byte(upper), "odd parameters": []byte(odd)}
}

func TestPreflightMIMEAcceptsRealMail(t *testing.T) {
	all := corpus(t)
	// A leaf whose media type holds what a parameter's name would.
	all["a type like a parameter"] = []byte("From: a@example.org\r\nContent-Type: boundary*x/y; charset=utf-8\r\n\r\nhi\r\n")
	// Odd white space before another parameter, then the boundary.
	all["odd space before another parameter"] = []byte("From: a@example.org\r\nContent-Type: multipart/mixed; \u00a0x-n=1; boundary=\"b1\"\r\n\r\n--b1\r\nContent-Type: text/plain\r\n\r\nhi\r\n--b1--\r\n")
	// A parameter whose name begins as a boundary's.
	all["a name like a boundary"] = []byte("From: a@example.org\r\nContent-Type: text/plain; boundary-note=x; charset=utf-8\r\n\r\nhi\r\n")
	for name, raw := range all {
		for how, v := range variants(raw) {
			p := inbox.Parse(context.Background(), v)
			_, parts, maxHeader := inbox.ParserMIME(v)
			if p.Meta.Partial || p.Meta.Unparsed || parts > inbox.MaxMIMEParts || maxHeader > inbox.MaxHeaderBytes {
				t.Errorf("%s, %s: the parser does not read it cleanly (partial %v, %d entities, header %d)", name, how, p.Meta.Partial, parts, maxHeader)
				continue
			}
			if err := inbox.PreflightMIME(v); err != nil {
				t.Errorf("%s, %s: refused: %v", name, how, err)
				continue
			}
			agreesWithTheParser(t, v)
		}
	}
}

// The exceptions left: messages the parser reads cleanly that the
// preflight refuses, each on purpose. Each is about a boundary, the one
// value that decides how much the parser builds, written in a way a plain
// scan cannot read as mime.ParseMediaType and go-message read it.
func TestPreflightMIMEExceptions(t *testing.T) {
	small := func(ct string) []byte {
		return []byte("From: a@example.org\r\n" + ct + "\r\n\r\n--b1\r\nContent-Type: text/plain\r\n\r\nhi\r\n--b1--\r\n")
	}
	for why, raw := range map[string][]byte{
		// E1: an RFC 2231 boundary (charset, continuations) is assembled and
		// percent-decoded by mime.ParseMediaType.
		"E1 rfc 2231 boundary": small("Content-Type: multipart/mixed; boundary*=us-ascii''b1"),
		// E2: go-message decodes an encoded word in a parameter's value.
		"E2 encoded-word boundary": small(`Content-Type: multipart/mixed; boundary="=?us-ascii?q?b1?="`),
		// E3: a backslash in a quoted boundary is an escape for some bytes
		// only.
		"E3 escaped boundary": small(`Content-Type: multipart/mixed; boundary="b\1"`),
		// E4: a fold inside a quoted boundary becomes a space the scan does
		// not see.
		"E4 folded quoted boundary": small("Content-Type: multipart/mixed; boundary=\"b\r\n 1\""),
		// E5: Unicode white space around a boundary's name or its "=" is
		// trimmed by mime.ParseMediaType.
		"E5 odd space after the name":   small("Content-Type: multipart/mixed; boundary\u00a0=b1"),
		"E5 odd space before the name":  small("Content-Type: multipart/mixed; \u00a0boundary=b1"),
		"E5 odd space after the equals": small("Content-Type: multipart/mixed; boundary=\u00a0b1"),
	} {
		if err := inbox.PreflightMIME(raw); err == nil {
			t.Errorf("%s: accepted", why)
		}
	}
	// E6, E7 are counts, not refusals of a form: every boundary is taken to
	// be in force everywhere, and a part header counts three bytes a line
	// more than its content, so a message within a few bytes of a bound, or
	// with lines that look like another part's delimiter, may be refused
	// though the parser would stay within the bound. Neither occurs in the
	// corpus.
}
