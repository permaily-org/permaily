package msgauth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/emersion/go-msgauth/dkim"

	"github.com/permaily-org/permaily/internal/inbox"
)

// presentation writes TXT strings as DNS-over-HTTPS's data does: each
// quoted, its quotes and backslashes escaped, separated by spaces.
func presentation(parts ...string) string {
	q := make([]string, len(parts))
	for i, p := range parts {
		q[i] = `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(p) + `"`
	}
	return strings.Join(q, " ")
}

// answer is one answer object as JSON.
func answer(typ int, data string) string {
	b, err := json.Marshal(map[string]any{"name": "s1._domainkey.example.org.", "type": typ, "TTL": 300, "data": data})
	if err != nil {
		panic(err)
	}
	return string(b)
}

// reply is a reply with its answers, each given as JSON.
func reply(answers ...string) string {
	return `{"Status":0,"TC":false,"Answer":[` + strings.Join(answers, ",") + `]}`
}

func txtAnswers(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = answer(16, presentation(fmt.Sprintf("record %d", i)))
	}
	return out
}

// serve answers every lookup with body; chunked leaves its length undeclared.
func serve(t *testing.T, body []byte, chunked bool) DoH {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if chunked {
			w.(http.Flusher).Flush()
		} else {
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		}
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return DoH{Client: srv.Client(), Endpoint: srv.URL}
}

// refusedTemporarily says err is the resolver's temporary refusal, the one
// go-msgauth takes for a temporary failure, and names nothing looked up.
func refusedTemporarily(t *testing.T, name string, err error) {
	t.Helper()
	var ne net.Error
	// go-msgauth asks Temporary of the error itself, as it was returned.
	if !errors.Is(err, ErrResolverTemporary) || !errors.As(err, &ne) || !ne.Temporary() { //nolint:staticcheck // what go-msgauth reads

		t.Errorf("%s: %v, want a temporary refusal", name, err)
		return
	}
	if _, ok := err.(net.Error); !ok { //nolint:errorlint // go-msgauth type-asserts, so the error must not be wrapped
		t.Errorf("%s: %T is wrapped; go-msgauth type-asserts net.Error", name, err)
	}
	if strings.Contains(err.Error(), "example.org") {
		t.Errorf("%s: %q names the domain", name, err)
	}
}

// T181: sixteen TXT answers are accepted, each joined.
func TestT181SixteenAnswersAreAccepted(t *testing.T) {
	for _, chunked := range []bool{false, true} {
		got, err := serve(t, []byte(reply(txtAnswers(16)...)), chunked).LookupTXT(context.Background(), "s1._domainkey.example.org")
		if err != nil || len(got) != 16 || got[15] != "record 15" {
			t.Fatalf("chunked %v: %q, %v", chunked, got, err)
		}
	}
}

// pastBounds are T181's and T190's replies that their bounds refuse.
func pastBounds() map[string][]byte {
	sixteen := strings.Join(txtAnswers(16), ",")
	one := answer(16, presentation("v=DKIM1; p=x"))
	empties := strings.Repeat("{},", 80_000)
	padded := func(n int) []byte {
		r := reply(answer(16, presentation("x")))
		pad := answer(5, strings.Repeat("a", n-len(r)-1-len(answer(5, ""))))
		out := []byte(reply(answer(16, presentation("x")), pad))
		if len(out) != n {
			panic(len(out))
		}
		return out
	}
	invalid := padded(MaxReplyBytes)
	invalid[bytes.Index(invalid, []byte(`"aaaa`))+2] = 0xff
	return map[string][]byte{
		"17 answers":                              []byte(reply(txtAnswers(17)...)),
		"16 answers and {}":                       []byte(reply(sixteen, `{}`)),
		"16 answers and null":                     []byte(reply(sixteen, `null`)),
		"80,000 empty answers":                    []byte(reply(empties[:len(empties)-1])),
		"a byte past 256 KiB":                     padded(MaxReplyBytes + 1),
		"17 answers, then Answer with one record": []byte(`{"Status":0,"Answer":[` + sixteen + `,` + one + `],"Answer":[` + one + `]}`),
		"17 answers, then answer with one record": []byte(`{"Status":0,"Answer":[` + sixteen + `,` + one + `],"answer":[` + one + `]}`),
		"two answer fields of one record":         []byte(`{"Status":0,"Answer":[` + one + `],"ANSWER":[` + one + `]}`),
		"two answer fields, the first empty":      []byte(`{"Status":0,"Answer":[],"answer":[` + one + `]}`),
		"invalid UTF-8 in 256 KiB":                invalid,
	}
}

// T181 and T190: each reply past a bound is a temporary failure, with its
// length declared and without, and through the verifier a temporary DKIM
// failure ("key unavailable") for forwarded mail and imports alike.
func TestT181RepliesPastTheirBoundsAreTemporaryFailures(t *testing.T) {
	signers := newSigners(t, 1)
	raw := signAll(t, []byte(headerOf(false)+"Hello there.\r\n"), signers, dkim.CanonicalizationRelaxed)
	for name, body := range pastBounds() {
		if len(body) <= MaxReplyBytes && !strings.Contains(name, "past") && name != "invalid UTF-8 in 256 KiB" {
			if err := json.Unmarshal(body, new(any)); err != nil {
				t.Fatalf("%s is not JSON: %v", name, err)
			}
		}
		for _, chunked := range []bool{false, true} {
			d := serve(t, body, chunked)
			got, err := d.LookupTXT(context.Background(), "s1._domainkey.example.org")
			if got != nil {
				t.Errorf("%s: answered %d records", name, len(got))
			}
			refusedTemporarily(t, fmt.Sprintf("%s, chunked %v", name, chunked), err)
			if chunked {
				continue
			}
			forwarded := DKIM(d.LookupTXT)(context.Background(), raw)
			imported, err := ImportDKIM(d.LookupTXT)(context.Background(), raw)
			for _, res := range [][]inbox.AuthResult{forwarded, imported} {
				if err != nil || len(res) != 1 || !strings.HasPrefix(res[0].Result, "fail: dkim: key unavailable: "+ErrResolverTemporary.Error()) {
					t.Errorf("%s: %+v, %v; want a temporary failure", name, res, err)
				}
			}
		}
	}
}

// T181: a reply of exactly 256 KiB is read, one a byte longer is not.
func TestT181AReplyOf256KiBIsRead(t *testing.T) {
	r := reply(answer(16, presentation("v=DKIM1; p=x")))
	pad := answer(5, strings.Repeat("a", MaxReplyBytes-len(r)-1-len(answer(5, ""))))
	body := []byte(reply(answer(16, presentation("v=DKIM1; p=x")), pad))
	if len(body) != MaxReplyBytes {
		t.Fatal(len(body))
	}
	for _, chunked := range []bool{false, true} {
		got, err := serve(t, body, chunked).LookupTXT(context.Background(), "s1._domainkey.example.org")
		if err != nil || len(got) != 1 || got[0] != "v=DKIM1; p=x" {
			t.Errorf("chunked %v: %q, %v", chunked, got, err)
		}
	}
}

// What the bounds do not refuse fails as it always did, never as a
// temporary refusal: a reply that is not JSON, NXDOMAIN, another rcode, an
// HTTP error, an answer that is not an object.
func TestOtherResolverFailuresAreAsBefore(t *testing.T) {
	for name, body := range map[string]string{
		"not JSON":              `{"Status":0,`,
		"NXDOMAIN":              `{"Status":3}`,
		"SERVFAIL":              `{"Status":2}`,
		"an answer of a number": `{"Status":0,"Answer":[5]}`,
		"an answer of a string": `{"Status":0,"Answer":"x"}`,
	} {
		_, err := serve(t, []byte(body), false).LookupTXT(context.Background(), "s1._domainkey.example.org")
		if err == nil || errors.Is(err, ErrResolverTemporary) {
			t.Errorf("%s: %v", name, err)
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "no", http.StatusServiceUnavailable) }))
	defer srv.Close()
	if _, err := (DoH{Client: srv.Client(), Endpoint: srv.URL}).LookupTXT(context.Background(), "x"); err == nil || errors.Is(err, ErrResolverTemporary) {
		t.Errorf("HTTP 503: %v", err)
	}
	// Answers that are not TXT are skipped, and an empty or null answer
	// field is no answer.
	for _, body := range []string{`{"Status":0}`, `{"Status":0,"Answer":null}`, `{"Status":0,"Answer":[]}`, reply(answer(5, "x."), `{}`, `null`)} {
		got, err := serve(t, []byte(body), false).LookupTXT(context.Background(), "x")
		if err != nil || len(got) != 0 {
			t.Errorf("%s: %q, %v", body, got, err)
		}
	}
}

// A reply that declares more than 256 KiB is refused before anything of it
// is read or allocated.
func TestADeclaredLengthPastTheBoundReadsNothing(t *testing.T) {
	read := 0
	body := readCounter{n: &read}
	_, err := readReply(body, MaxReplyBytes+1)
	refusedTemporarily(t, "declared", err)
	if read != 0 {
		t.Errorf("%d bytes read", read)
	}
	if _, err := readReply(strings.NewReader("abc"), 4); err == nil {
		t.Error("a reply shorter than it declared was read")
	}
}

type readCounter struct{ n *int }

func (r readCounter) Read(p []byte) (int, error) { *r.n += len(p); return len(p), nil }

// L6's invariant on its own: once the seventeenth slot is taken, nothing
// that follows clears it, a later and shorter answer field least of all.
func TestT181AnOverflowOnceSeenStays(t *testing.T) {
	one := answer(16, presentation("v=DKIM1; p=x"))
	for _, key := range []string{"Answer", "answer", "ANSWER"} {
		var r dohReply
		body := `{"Status":0,"Answer":[` + strings.Join(txtAnswers(17), ",") + `],"` + key + `":[` + one + `]}`
		if err := json.Unmarshal([]byte(body), &r); err != nil || !r.Answer.overflow() || r.Answer.calls != 2 {
			t.Errorf("%s: %v, overflow %v, %d calls", key, err, r.Answer.overflow(), r.Answer.calls)
		}
	}
}

// T181: the decoded array never holds past 17 entries, and the decoder
// allocates nothing for an answer past it: 80,000 empty answers cost what
// one does.
func TestT181NoAnswerPastTheSeventeenthAllocates(t *testing.T) {
	few := []byte(reply(strings.Repeat("{},", 16) + "{}"))
	many := []byte(reply(strings.Repeat("{},", 79_999) + "{}"))
	if len(many) > MaxReplyBytes {
		t.Fatal(len(many))
	}
	a := allocatedBy(func() { _, _ = decodeReply("x", few) })
	b := allocatedBy(func() { _, _ = decodeReply("x", many) })
	t.Logf("17 empty answers: %d bytes allocated; 80,000: %d", a, b)
	if b > a+1024 {
		t.Errorf("80,000 empty answers allocate %d bytes, 17 allocate %d", b, a)
	}
	var r dohReply
	if err := json.Unmarshal(many, &r); err != nil || !r.Answer.overflow() || len(r.Answer.slots) != MaxAnswers+1 {
		t.Errorf("%v, overflow %v", err, r.Answer.overflow())
	}
}

// worstReply is a reply at its bound shaped to the decoder's worst case
// (T181): 16 answers, escaped and split strings, the TXT answer or answers
// filling it to 256 KiB. With record given, the first answer is that record
// (split into DNS strings of at most 255 bytes, a notes tag padding it) and
// the others are CNAMEs, so a verification goes on; otherwise all 16 are TXT.
func worstReply(record string) []byte {
	const target = MaxReplyBytes
	unit := `a"b\c ` // escaped in DNS presentation, escaped again in JSON
	split := func(s string) []string {
		var out []string
		for len(s) > 255 {
			out = append(out, s[:255])
			s = s[255:]
		}
		return append(out, s)
	}
	build := func(pad int) []byte {
		var answers []string
		if record != "" {
			answers = append(answers, answer(16, presentation(split(record+"; n="+strings.Repeat(unit, pad))...)))
			for i := 1; i < MaxAnswers; i++ {
				answers = append(answers, answer(5, presentation(strings.Repeat(unit, 8))))
			}
		} else {
			for i := 0; i < MaxAnswers; i++ {
				answers = append(answers, answer(16, presentation(split(strings.Repeat(unit, pad/MaxAnswers))...)))
			}
		}
		return []byte(reply(answers...))
	}
	lo, hi := 0, target
	for lo < hi { // the largest pad within the bound
		mid := (lo + hi + 1) / 2
		if len(build(mid)) <= target {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	return build(lo)
}

// escapedReply is a valid reply of 256 KiB whose strings are all \u
// escapes (T190).
func escapedReply() []byte {
	head := `{"Status":0,"Answer":[{"type":16,"data":"`
	tail := `"}]}`
	n := (MaxReplyBytes - len(head) - len(tail)) / 6
	b := []byte(head + strings.Repeat(`\u20ac`, n) + tail)
	return append(b[:len(b)-len(tail)], []byte(strings.Repeat(" ", MaxReplyBytes-len(b))+tail)...)
}

// fixedTransport answers every request with body, its length undeclared so
// the reader takes its whole bound.
type fixedTransport struct{ body []byte }

func (f fixedTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(f.body)), ContentLength: -1, Header: http.Header{}}, nil
}

// T181 and T190: a reply's decoded peak stays within the 1 MiB a reply is
// given ("Memory"), for the decoder's worst case, a reply of \u escapes
// and one refused for invalid UTF-8; counted with the collector off, so
// every allocation counts as live.
func TestT181AReplyCostsAtMost1MiB(t *testing.T) {
	pub := newSigners(t, 1)[0].record
	invalid := []byte(reply(answer(16, presentation(strings.Repeat("a", MaxReplyBytes-200)))))
	invalid = invalid[:MaxReplyBytes]
	invalid[100] = 0xff
	for name, body := range map[string][]byte{
		"16 TXT answers, escaped and split": worstReply(""),
		"a key and 15 CNAMEs":               worstReply(pub),
		"all \\u escapes":                   escapedReply(),
		"invalid UTF-8":                     invalid,
	} {
		if len(body) > MaxReplyBytes || len(body) < MaxReplyBytes-64 {
			t.Fatalf("%s: %d bytes", name, len(body))
		}
		d := DoH{Client: &http.Client{Transport: fixedTransport{body}}, Endpoint: "https://doh.invalid/dns-query"}
		var got []string
		var err error
		n := allocatedBy(func() { got, err = d.LookupTXT(context.Background(), "s1._domainkey.example.org") })
		t.Logf("%s: %d bytes allocated (%s) for %d answers, %v", name, n, mib(n), len(got), err)
		if n > 1<<20 {
			t.Errorf("%s: %d bytes allocated, past 1 MiB", name, n)
		}
		if name == "invalid UTF-8" {
			refusedTemporarily(t, name, err)
		} else if err != nil || len(got) == 0 {
			t.Errorf("%s: %d answers, %v", name, len(got), err)
		}
	}
}
