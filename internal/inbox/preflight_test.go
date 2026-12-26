package inbox_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/permaily-org/permaily/internal/inbox"
)

// multipart is a message of n text parts under boundary b, each part's
// header padded to pad bytes.
func multipart(b string, n, pad int) string {
	var s strings.Builder
	s.WriteString("From: a@example.org\r\nSubject: parts\r\nContent-Type: multipart/mixed; boundary=\"" + b + "\"\r\n\r\npreamble\r\n")
	for i := range n {
		fmt.Fprintf(&s, "--%s\r\nContent-Type: text/plain\r\n", b)
		if pad > 0 {
			s.WriteString("X-Pad: " + strings.Repeat("a", pad) + "\r\n")
		}
		fmt.Fprintf(&s, "\r\npart %d\r\n", i)
	}
	s.WriteString("--" + b + "--\r\n")
	return s.String()
}

// ADR 0042, "Too complex" (choice 43): the provider ingress's MIME
// preflight passes what walkParts reads within MaxMIMEParts entities and
// MaxHeaderBytes a header block, and refuses past either, and a boundary it
// cannot read the simple way; what it passes, the parser reads within its
// limits (no Partial from them).
func TestPreflightMIME(t *testing.T) {
	ok := map[string]string{
		"plain":           "From: a@example.org\r\nSubject: hi\r\n\r\nhello\r\n",
		"all parts":       multipart("b1", inbox.MaxMIMEParts-1, 0),
		"a big header":    multipart("b1", 3, inbox.MaxHeaderBytes-200),
		"token boundary":  strings.Replace(multipart("b1", 3, 0), `boundary="b1"`, "BOUNDARY = b1", 1),
		"folded":          strings.Replace(multipart("b1", 3, 0), `; boundary="b1"`, ";\r\n boundary=\"b1\"", 1),
		"closing padding": strings.Replace(multipart("b1", 3, 0), "--b1--", "--b1--  ", 1),
		"no multipart":    "From: a@example.org\r\n\r\n--b1\r\nnot a part\r\n",
		"no value":        strings.Replace(multipart("b1", 3, 0), `; boundary="b1"`, `; boundary="b1"; note="boundary words"; xboundary=""`, 1),
		"folded subject":  "From: a@example.org\r\nSubject: a\r\n b\r\n\r\nhi\r\n",
		"another field":   "From: a@example.org\r\nX-Note: boundary=b1\r\n\r\n" + strings.Repeat("--b1\r\nline\r\n", inbox.MaxMIMEParts),
	}
	for name, raw := range ok {
		if err := inbox.PreflightMIME([]byte(raw)); err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if p := inbox.Parse(context.Background(), []byte(raw)); p.Meta.Partial {
			t.Errorf("%s: passed the preflight, partial to the parser", name)
		}
	}
	// A boundary with no value at a field's end, or before the next field,
	// is no boundary to the parser (it reads the message as one entity), so
	// it is accepted.
	for name, raw := range map[string]string{
		"an empty value":           "From: a@example.org\r\nContent-Type: multipart/mixed; boundary=; x=y\r\n\r\nx\r\n",
		"a name at the end":        "From: a@example.org\r\nContent-Type: multipart/mixed; boundary\r\n\r\nx\r\n",
		"an equals before a field": "From: a@example.org\r\nContent-Type: multipart/mixed; boundary=\r\nX-Other: y\r\n\r\nx\r\n",
	} {
		if err := inbox.PreflightMIME([]byte(raw)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	nested := "From: a@example.org\r\nContent-Type: multipart/mixed; boundary=outer\r\n\r\n--outer\r\n" +
		"Content-Type: multipart/alternative; boundary=\"inner\"\r\n\r\n" + strings.Repeat("--inner\r\nContent-Type: text/plain\r\n\r\nx\r\n", inbox.MaxMIMEParts) +
		"--inner--\r\n--outer--\r\n"
	refused := map[string]string{
		"one part too many":     multipart("b1", inbox.MaxMIMEParts, 0),
		"a part's header":       multipart("b1", 2, inbox.MaxHeaderBytes),
		"nested parts":          nested,
		"rfc 2231":              strings.Replace(multipart("b1", 3, 0), `boundary="b1"`, `boundary*0="b1"`, 1),
		"an escaped quote":      strings.Replace(multipart("b1", 3, 0), `boundary="b1"`, `boundary="b\"1"`, 1),
		"an unterminated quote": strings.Replace(multipart("b1", 3, 0), `boundary="b1"`, `boundary="b1`, 1),
		"too many boundaries":   "From: a@example.org\r\nContent-Type: multipart/mixed" + strings.Repeat("; boundary=b", inbox.MaxMIMEParts+1) + "\r\n\r\nx\r\n",
	}
	for name, raw := range refused {
		if err := inbox.PreflightMIME([]byte(raw)); !errors.Is(err, inbox.ErrMIMETooComplex) {
			t.Errorf("%s: %v", name, err)
		}
	}
	big := []byte(multipart("b1", inbox.MaxMIMEParts-1, 100))
	if n := testing.AllocsPerRun(20, func() { _ = inbox.PreflightMIME(big) }); n != 0 {
		t.Errorf("the preflight allocates %v times", n)
	}
}
