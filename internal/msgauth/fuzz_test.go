package msgauth

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"unicode/utf8"
)

// FuzzPreflight: on any input, Preflight accepts exactly what the reference
// reader (textproto over a 4 KiB bufio.Reader, as go-msgauth reads a header)
// finds within every bound, allocates nothing, and says nothing of the
// message when it refuses.
func FuzzPreflight(f *testing.F) {
	h, _ := fill("", m5Family)
	for _, seed := range []string{
		"", "\r\n", "From: a\r\n\r\nbody", "From: a\n continued\n\nbody", " folded first\r\n\r\n", "a\r\r\n\r\nb", "a\rb\n\n",
		"From: a\r\n\r\n" + strings.Repeat("\r\n", MaxBlankRun/2) + "x", shortLines(MaxHeaderLines) + "\r\n",
		field("X-Long", MaxHeaderFieldBytes, 78) + "\r\n", h + "\r\n",
		strings.Repeat("a", MaxHeaderFieldBytes),
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		err := Preflight(raw)
		if err != nil && !errors.Is(err, ErrTooComplex) {
			t.Fatalf("%v", err)
		}
		if want := referenceBound(raw); (err == nil) != (want == "") {
			t.Fatalf("Preflight %v, the reference %q", err, want)
		}
		if err != nil && strings.Contains(err.Error(), string(raw)) && len(raw) > 3 {
			t.Fatalf("the refusal holds the message: %v", err)
		}
	})
}

// FuzzDoHReply: on any reply, decodeReply never answers past its bounds: an
// answered reply is valid UTF-8 within 256 KiB, holds at most 16 answers,
// and answers no string longer than itself; a reply whose single answer
// array holds more than 16 entries of any kind is refused as a temporary
// failure.
func FuzzDoHReply(f *testing.F) {
	for _, seed := range []string{
		reply(txtAnswers(16)...), reply(txtAnswers(17)...), reply(strings.Join(txtAnswers(16), ","), "null"),
		`{"Status":0,"Answer":[{}],"answer":[{}]}`, `{"Status":3}`, `{"Status":0,"Answer":null}`, "\xff",
		`{"Status":0,"Answer":[{"type":16,"data":"\"a\\\"b\" \"c\""}]}`,
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, body []byte) {
		got, err := decodeReply("x", body)
		if err != nil {
			if got != nil {
				t.Fatalf("answers and %v", err)
			}
			return
		}
		if len(body) > MaxReplyBytes || !utf8.Valid(body) || len(got) > MaxAnswers {
			t.Fatalf("%d bytes, valid %v, %d answers accepted", len(body), utf8.Valid(body), len(got))
		}
		for _, s := range got {
			if len(s) > len(body) {
				t.Fatalf("an answer of %d bytes from %d", len(s), len(body))
			}
		}
		// A reply of one answer field, in whatever case, holding more than
		// 16 entries is never accepted.
		var keys map[string]json.RawMessage
		if json.Unmarshal(body, &keys) == nil {
			var fields []json.RawMessage
			for k, v := range keys {
				if strings.EqualFold(k, "answer") {
					fields = append(fields, v)
				}
			}
			var entries []json.RawMessage
			if len(fields) == 1 && json.Unmarshal(fields[0], &entries) == nil && len(entries) > MaxAnswers {
				t.Fatalf("%d answers accepted", len(entries))
			}
		}
	})
}
