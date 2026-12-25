package inbox_test

import (
	"context"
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
