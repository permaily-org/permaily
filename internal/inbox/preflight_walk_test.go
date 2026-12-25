package inbox_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/inbox"
)

// endlessHeader is a message of about size bytes whose one part has a header
// block past every limit.
func endlessHeader(size int) []byte {
	head := "From: a@example.org\r\nSubject: endless\r\nContent-Type: multipart/mixed; boundary=b\r\n\r\n--b\n"
	return []byte(head + strings.Repeat("a:\n", (size-len(head))/3))
}

// Every walk of a message, at delivery (Parse) and each time it is read
// (MessageText, HTMLInput), runs the preflight first and allocates a few times
// the message at most, at any size.
func TestAnEndlessPartHeaderIsNeverBuilt(t *testing.T) {
	ctx := context.Background()
	for _, size := range []int{512 << 10, 2 << 20} {
		raw := endlessHeader(size)
		for name, walk := range map[string]func(){
			"Parse":       func() { inbox.Parse(ctx, raw) },
			"MessageText": func() { inbox.MessageText(ctx, raw, inbox.MessageTextMax) },
			"HTMLInput":   func() { _, _, _, _ = inbox.HTMLInput(ctx, raw, inbox.Box{}, "") },
		} {
			if n := allocated(walk); n > uint64(4*size) {
				t.Errorf("%s of %d KiB allocates %d KiB", name, size>>10, n>>10)
			}
		}
	}
	p := inbox.Parse(ctx, endlessHeader(512<<10))
	if !p.Meta.Partial || p.Meta.Unparsed || p.Meta.Subject != "endless" || len(p.Meta.From) != 1 {
		t.Errorf("the message is not kept as a partial one with its header: %+v", p.Meta)
	}
}

// What comes before the entity that passes a limit is still read: its text,
// and its attachments, listed as before.
func TestTheWalkReadsWhatIsBeforeALimit(t *testing.T) {
	ctx := context.Background()
	before := "From: a@example.org\r\nContent-Type: multipart/mixed; boundary=b\r\n\r\n" +
		"--b\r\nContent-Type: text/plain\r\n\r\nread me\r\n" +
		"--b\r\nContent-Type: text/html\r\n\r\n<p>read me</p>\r\n" +
		"--b\r\nContent-Type: application/pdf\r\nContent-Disposition: attachment; filename=a.pdf\r\n\r\npdf\r\n"
	for name, past := range map[string]string{
		"a header block":         "--b\r\n" + strings.Repeat("X-Pad: "+strings.Repeat("p", 990)+"\r\n", inbox.MaxHeaderBytes/1000+1) + "\r\nx\r\n--b--\r\n",
		"the number of parts":    strings.Repeat("--b\r\n\r\nx\r\n", inbox.MaxMIMEParts) + "--b--\r\n",
		"an unreadable boundary": "--b\r\nContent-Type: multipart/mixed; boundary*0=c\r\n\r\n--c\r\n\r\nx\r\n--c--\r\n--b--\r\n",
	} {
		raw := []byte(before + past)
		p := inbox.Parse(ctx, raw)
		if !p.Meta.Partial || p.Text != "read me" || len(p.Meta.Attachments) == 0 || p.Meta.Attachments[0].Name != "a.pdf" || p.Meta.Attachments[0].Size != 3 {
			t.Errorf("%s: partial %v, text %q, attachments %v", name, p.Meta.Partial, p.Text, p.Meta.Attachments)
		}
		in, status, ok, err := inbox.HTMLInput(ctx, raw, inbox.Box{}, "")
		if err != nil || !ok || status != "" || !strings.Contains(string(in.HTML), "read me") {
			t.Errorf("%s: the HTML before it: %v %q %v", name, ok, status, err)
		}
	}
}

// Finding whether a line is a delimiter costs the same however many
// boundaries a message declares, and the delimiters found are the same.
func TestThePreflightDoesNotCompareEachLineWithEachBoundary(t *testing.T) {
	message := func(declared int) []byte {
		var s strings.Builder
		s.WriteString("Content-Type: multipart/mixed")
		for i := range declared {
			fmt.Fprintf(&s, ";\r\n boundary=b%03d", i)
		}
		s.WriteString("\r\n\r\n" + strings.Repeat("--b99x\n", 300_000))
		return []byte(s.String())
	}
	took := func(raw []byte) time.Duration {
		best := time.Hour
		for range 5 {
			start := time.Now()
			if err := inbox.PreflightMIME(raw); err != nil {
				t.Fatal(err)
			}
			best = min(best, time.Since(start))
		}
		return best
	}
	if one, all := took(message(1)), took(message(inbox.MaxMIMEParts)); all > 10*one {
		t.Errorf("%v with one boundary, %v with %d", one, all, inbox.MaxMIMEParts)
	}
}

// A message whose own boundary cannot be read plainly has no entity before
// it: it is partial, with its header and without a body, and never empty.
func TestAMessageWhoseOwnBoundaryIsUnreadableKeepsItsHeader(t *testing.T) {
	ctx := context.Background()
	raw := []byte("From: a@example.org\r\nSubject: odd\r\nContent-Type: multipart/mixed; boundary*0=b\r\n\r\n--b\r\n\r\nx\r\n--b--\r\n")
	p := inbox.Parse(ctx, raw)
	if !p.Meta.Partial || p.Meta.Unparsed || p.Meta.Subject != "odd" || p.Text != "" || len(p.Meta.Attachments) != 0 {
		t.Errorf("%+v %q", p.Meta, p.Text)
	}
	if _, _, ok, err := inbox.HTMLInput(ctx, raw, inbox.Box{}, ""); ok || err != nil {
		t.Errorf("an HTML part: %v %v", ok, err)
	}
	// A part with no media type at all is still text.
	bare := inbox.Parse(ctx, []byte("Subject: bare\r\n\r\nhello"))
	if bare.Text != "hello" || bare.Meta.Partial {
		t.Errorf("%+v", bare)
	}
}

// nestedHeaders is a message of depth multiparts, one in the other, each with
// fields fields in its header.
func nestedHeaders(depth, fields int) []byte {
	var s strings.Builder
	s.WriteString("From: a@example.org\r\nSubject: nested\r\nContent-Type: multipart/mixed; boundary=b0\r\n\r\n")
	for i := range depth {
		fmt.Fprintf(&s, "--b%d\n%sContent-Type: multipart/mixed; boundary=b%d\n\n", i, strings.Repeat("a:\n", fields), i+1)
	}
	fmt.Fprintf(&s, "--b%d\n\nx\n--b%d--\n", depth, depth)
	return []byte(s.String())
}

// The header blocks of a message share one budget, besides each one's limit:
// what they take in memory is bounded for the whole message.
func TestTheHeadersOfAMessageShareOneBudget(t *testing.T) {
	ctx := context.Background()
	const most = 32 << 20
	for name, raw := range map[string][]byte{
		"nested parts": nestedHeaders(15, 50_000),
		"parts in a row": []byte("Subject: row\r\nContent-Type: multipart/mixed; boundary=b\r\n\r\n" +
			strings.Repeat("--b\n"+strings.Repeat("a:\n", 20_000)+"\nx\n", 40) + "--b--\n"),
		"parameters": []byte("Subject: parameters\r\n" + parameters("Content-Type: text/plain", ";a%x*0=1", 25_000) + "\nhello"),
		"parameters of a part": []byte("Subject: parameters\r\nContent-Type: multipart/mixed; boundary=b\r\n\r\n--b\n" +
			parameters("content-disposition : attachment", ";a%x*0*=1", 20_000) + "\nx\n--b--\n"),
		"the top header": []byte("Subject: top\r\n" + strings.Repeat("a:\n", 80_000) + "\nhello"),
	} {
		for walk, f := range map[string]func(){
			"Parse":       func() { inbox.Parse(ctx, raw) },
			"MessageText": func() { inbox.MessageText(ctx, raw, inbox.MessageTextMax) },
			"HTMLInput":   func() { _, _, _, _ = inbox.HTMLInput(ctx, raw, inbox.Box{}, "") },
		} {
			if n := allocated(f); n > most {
				t.Errorf("%s: %s of %d KiB allocates %d KiB", name, walk, len(raw)>>10, n>>10)
			}
		}
		if p := inbox.Parse(ctx, raw); !p.Meta.Partial || p.Meta.Unparsed || p.Meta.Subject == "" {
			t.Errorf("%s: not kept as a partial message with its header: %+v", name, p.Meta)
		}
		if err := inbox.PreflightMIME(raw); !errors.Is(err, inbox.ErrMIMETooComplex) {
			t.Errorf("%s: a provider import would take it: %v", name, err)
		}
	}
}

// parameters is a header field, from its start, with n parameters of a shape.
func parameters(start, shape string, n int) string {
	var s strings.Builder
	s.WriteString(start)
	for i := range n {
		fmt.Fprintf(&s, shape, i)
		if i%40 == 39 {
			s.WriteString("\n ")
		}
	}
	return s.String() + "\n"
}

// Ordinary mail with large headers is far from the budget and reads as
// before: many hops and signatures, recipient lists up to the header's own
// limit, folded one address a line or not, and as many parts as a message may
// have, each with the fields mailers write.
func TestOrdinaryMailWithLargeHeadersReadsWhole(t *testing.T) {
	var hops strings.Builder
	for i := range 100 {
		fmt.Fprintf(&hops, "Received: from mx%d.example.org (mx%d.example.org [192.0.2.%d])\r\n\tby relay.example.net with ESMTPS id %032d\r\n\tfor <you@example.com>; Thu, 24 Dec 2026 10:00:00 +0000\r\n", i, i, i, i)
	}
	for i := range 20 {
		fmt.Fprintf(&hops, "DKIM-Signature: v=1; a=rsa-sha256; d=example%d.org; s=k1;\r\n\th=From:To:Subject:Date;\r\n\tb=%s\r\n", i, strings.Repeat("QUJD\r\n\t", 80)+"QQ==")
		fmt.Fprintf(&hops, "ARC-Seal: i=%d; a=rsa-sha256; cv=pass; d=example.org; b=%s\r\n", i+1, strings.Repeat("QUJD", 90))
	}
	for i := range 1500 {
		fmt.Fprintf(&hops, "X-Mailer-Note-%d: a value of the usual length for a field like this\r\n", i)
	}
	recipients := func(sep string) string {
		return "To: " + strings.Repeat("a.person@example.org,"+sep, (inbox.MaxHeaderBytes-1<<10)/(21+len(sep))) + "last@example.org\r\n"
	}
	var parts strings.Builder
	parts.WriteString("Content-Type: multipart/mixed; boundary=p\r\n\r\n--p\r\nContent-Type: text/plain\r\n\r\nhello\r\n")
	for i := range inbox.MaxMIMEParts - 2 {
		fmt.Fprintf(&parts, "--p\r\nContent-Type: image/png; name=\"a picture %d.png\"\r\nContent-Transfer-Encoding: base64\r\nContent-Disposition: attachment;\r\n\tfilename=\"a picture %d.png\"\r\nContent-ID: <picture%d@example.org>\r\nX-Attachment-Id: picture%d\r\nContent-Description: a picture %d.png\r\nContent-Language: en\r\n\r\nQUJD\r\n", i, i, i, i, i)
	}
	parts.WriteString("--p--\r\n")
	// As Outlook writes them, and long names cut in RFC 2231 pieces.
	outlook := "Content-Type: multipart/mixed; boundary=p\r\n\r\n--p\r\nContent-Type: text/plain; charset=\"utf-8\"\r\n\r\nhello\r\n"
	pieces := outlook
	for i := range inbox.MaxMIMEParts - 2 {
		outlook += fmt.Sprintf("--p\r\nContent-Type: application/pdf; name=\"report %d.pdf\"\r\nContent-Description: report %d.pdf\r\nContent-Disposition: attachment; filename*=utf-8''report%%20%d.pdf; size=48213;\r\n\tcreation-date=\"Thu, 24 Dec 2026 10:00:00 GMT\";\r\n\tmodification-date=\"Thu, 24 Dec 2026 10:00:00 GMT\"\r\nContent-ID: <%d@example.org>\r\nContent-Transfer-Encoding: base64\r\n\r\nQUJD\r\n", i, i, i, i)
	}
	for i := range 100 {
		pieces += "--p\r\nContent-Type: application/pdf\r\nContent-Disposition: attachment"
		for n := range 8 {
			pieces += fmt.Sprintf(";\r\n\tfilename*%d*=%%C3%%A9%%C3%%A9%%C3%%A9%%C3%%A9%%C3%%A9%%C3%%A9%%C3%%A9%%C3%%A9%d", n, i)
		}
		pieces += "\r\n\r\nQUJD\r\n"
	}
	for name, raw := range map[string]string{
		"outlook's attachments":     outlook + "--p--\r\n",
		"names in pieces":           pieces + "--p--\r\n",
		"hops and signatures":       hops.String() + "\r\nhello\r\n",
		"recipients, one a line":    recipients("\r\n ") + "\r\nhello\r\n",
		"recipients, on long lines": recipients(" ") + "\r\nhello\r\n",
		"many parts":                parts.String(),
		"large headers everywhere":  hops.String() + parts.String(),
	} {
		if err := inbox.PreflightMIME([]byte(raw)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		text, from, cut := inbox.MessageText(context.Background(), []byte(raw), inbox.MessageTextMax)
		if strings.TrimSpace(text) != "hello" || from != "plain" || cut {
			t.Errorf("%s: %q %s %v", name, text, from, cut)
		}
	}
}
