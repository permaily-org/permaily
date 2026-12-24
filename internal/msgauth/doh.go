package msgauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"unicode/utf8"
)

// The bounds of a DNS-over-HTTPS reply, for every ingress, forwarded mail
// as well as provider imports (ADR 0042, "Memory"; choices 49 and 51). A DNS
// message is at most 64 KiB and a DKIM key's TXT answer is one record, or a
// few behind a CNAME, so no real reply comes near them.
const (
	// MaxReplyBytes bounds a reply, read whole into one buffer.
	MaxReplyBytes = 256 << 10
	// MaxAnswers bounds a reply's answers; an empty or null answer counts
	// as one.
	MaxAnswers = 16
)

// ErrResolverTemporary says a DNS-over-HTTPS reply was refused by its
// bounds: larger than MaxReplyBytes, not valid UTF-8, with more than
// MaxAnswers answers, or naming its answer field twice. The error
// DoH.LookupTXT returns then also implements net.Error with Temporary true,
// so go-msgauth reports the signature as a temporary failure ("key
// unavailable"). It holds nothing of the name looked up or of the reply.
var ErrResolverTemporary = errors.New("msgauth: DNS-over-HTTPS reply refused")

type resolverError struct{ reason string }

func (e *resolverError) Error() string { return ErrResolverTemporary.Error() + ": " + e.reason }

// Is makes errors.Is(err, ErrResolverTemporary) hold.
func (e *resolverError) Is(target error) bool { return target == ErrResolverTemporary }

// Timeout and Temporary make it a net.Error that go-msgauth takes for a
// temporary failure (it type-asserts, so the error is never wrapped).
func (e *resolverError) Timeout() bool   { return false }
func (e *resolverError) Temporary() bool { return true }

func refused(reason string) error { return &resolverError{reason: reason} }

// DoH resolves TXT records with DNS-over-HTTPS (JSON API, RFC 8484 companion
// format used by Cloudflare and Google).
type DoH struct {
	Client   *http.Client
	Endpoint string // e.g. https://cloudflare-dns.com/dns-query
}

// dohReply is a reply as it is decoded: Answer is the whole of the reply's
// answer field, whatever the case of its key.
type dohReply struct {
	Status int        `json:"Status"`
	Answer dohAnswers `json:"Answer"`
}

// dohAnswers holds at most MaxAnswers+1 answers in a fixed array, so no
// reply's answer count allocates: encoding/json parses and drops the
// elements past the array. It counts the calls of its UnmarshalJSON
// because encoding/json sends every key that matches the field's name, in
// any case, to this one field: a second call is a duplicate answer field
// (L6). Neither latch is cleared by anything that follows.
type dohAnswers struct {
	calls int
	slots [MaxAnswers + 1]dohSlot
}

func (a *dohAnswers) UnmarshalJSON(b []byte) error {
	a.calls++
	if a.calls > 1 {
		return nil // refused as a duplicate; the first array stays as it was
	}
	return json.Unmarshal(b, &a.slots)
}

// overflow says the slot past MaxAnswers was taken (K8).
func (a *dohAnswers) overflow() bool { return a.slots[MaxAnswers].used }

// dohSlot is one answer. Its UnmarshalJSON marks it used before decoding
// it, so {} and null take a slot as a record does (K8).
type dohSlot struct {
	used bool
	Type int
	Data string
}

func (s *dohSlot) UnmarshalJSON(b []byte) error {
	s.used = true
	var v struct {
		Type int    `json:"type"`
		Data string `json:"data"`
	}
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	s.Type, s.Data = v.Type, v.Data
	return nil
}

// LookupTXT implements LookupTXT. A reply its bounds refuse returns an
// error that matches ErrResolverTemporary; every other failure is reported
// as it always was.
func (d DoH) LookupTXT(ctx context.Context, name string) ([]string, error) {
	u := d.Endpoint + "?type=TXT&name=" + url.QueryEscape(name)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/dns-json")
	res, err := d.Client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("doh: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("doh: HTTP %d", res.StatusCode)
	}
	body, err := readReply(res.Body, res.ContentLength)
	if err != nil {
		return nil, err
	}
	return decodeReply(name, body)
}

// decodeReply checks a reply read whole against its bounds, decodes it with
// json.Unmarshal from that buffer, with no stream buffer, and selects its TXT
// answers. Every bound is checked before any TXT is selected.
func decodeReply(name string, body []byte) ([]string, error) {
	if len(body) > MaxReplyBytes {
		return nil, refused(fmt.Sprintf("longer than %d bytes", MaxReplyBytes))
	}
	if !utf8.Valid(body) {
		// Decoded, an invalid byte would widen into a three-byte
		// replacement character (K7).
		return nil, refused("not valid UTF-8")
	}
	var a dohReply
	if err := json.Unmarshal(body, &a); err != nil {
		return nil, fmt.Errorf("doh: %w", err)
	}
	if a.Answer.calls > 1 {
		return nil, refused("answer field named twice")
	}
	if a.Answer.overflow() {
		return nil, refused(fmt.Sprintf("more than %d answers", MaxAnswers))
	}
	if a.Status == 3 { // NXDOMAIN
		return nil, fmt.Errorf("doh: %s: no such domain", name)
	}
	if a.Status != 0 {
		return nil, fmt.Errorf("doh: %s: rcode %d", name, a.Status)
	}
	var out []string
	for _, ans := range a.Answer.slots[:MaxAnswers] {
		if ans.used && ans.Type == 16 { // TXT
			out = append(out, joinTXT(ans.Data))
		}
	}
	return out, nil
}

// readReply reads a reply whole into one buffer of at most MaxReplyBytes:
// of its declared length when it declares one within the bound, otherwise
// of the bound. A reply past the bound is refused, before anything is read
// when its declared length says so.
func readReply(r io.Reader, declared int64) ([]byte, error) {
	if declared > MaxReplyBytes {
		return nil, refused(fmt.Sprintf("longer than %d bytes", MaxReplyBytes))
	}
	size := MaxReplyBytes
	if declared >= 0 {
		size = int(declared)
	}
	buf := make([]byte, size)
	n, err := io.ReadFull(r, buf)
	switch {
	case errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF):
		if declared >= 0 {
			return nil, fmt.Errorf("doh: %w", io.ErrUnexpectedEOF)
		}
		return buf[:n], nil
	case err != nil:
		return nil, fmt.Errorf("doh: %w", err)
	}
	var one [1]byte
	m, err := io.ReadFull(r, one[:])
	switch {
	case m > 0:
		return nil, refused(fmt.Sprintf("longer than %d bytes", MaxReplyBytes))
	case err != nil && !errors.Is(err, io.EOF):
		return nil, fmt.Errorf("doh: %w", err)
	}
	return buf, nil
}

// joinTXT turns `"part one" "part two"` into `part onepart two`.
func joinTXT(data string) string {
	if !strings.HasPrefix(data, `"`) {
		return data
	}
	var b strings.Builder
	b.Grow(len(data))
	in := false
	escaped := false
	for _, r := range data {
		switch {
		case escaped:
			b.WriteRune(r)
			escaped = false
		case r == '\\' && in:
			escaped = true
		case r == '"':
			in = !in
		case in:
			b.WriteRune(r)
		}
	}
	return b.String()
}
