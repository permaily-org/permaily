package gmail

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/jsonscan"
)

// decodeAll runs every decoder over one answer, and says which took it.
func decodeAll(in string) map[string]error {
	out := map[string]error{}
	_, out["history"] = decodeHistory(strings.NewReader(in), 1, providers.GmailHistoryMax)
	_, out["list"] = decodeList(strings.NewReader(in), providers.GmailHistoryMax)
	_, out["profile"] = decodeProfile(strings.NewReader(in))
	_, out["metadata"] = decodeMessage(strings.NewReader(in), "m1", nil)
	_, out["raw"] = decodeMessage(strings.NewReader(in), "m1", make([]byte, 1<<10))
	return out
}

// Every decoder refuses what encoding/json refuses: the scanner never
// reads a malformed answer as a value.
func TestTheDecodersRefuseMalformedJSON(t *testing.T) {
	for _, in := range malformed {
		if json.Valid([]byte(in)) {
			t.Fatalf("%q is valid JSON", in)
		}
		for name, err := range decodeAll(in) {
			if err == nil {
				t.Fatalf("%s took %q", name, in)
			}
		}
	}
}

var malformed = []string{
	``, ` `, `{`, `}`, `[`, `{"historyId":"1"`, `{"historyId":"1",}`, `{"historyId":"1" "x":1}`, `{"historyId" "1"}`,
	`{historyId:"1"}`, `{"historyId":"1","x":tru}`, `{"historyId":"1","x":nul}`, `{"historyId":"1","x":fals}`,
	`{"historyId":"1","x":-}`, `{"historyId":"1","x":1.2.3}`, `{"historyId":"1","x":01}`, `{"historyId":"1","x":[1,]}`,
	`{"historyId":"1","x":[1 2]}`, `{"historyId":"1","x":{"a"}}`, `{"historyId":"1","x":"a` + "\x01" + `"}`,
	`{"historyId":"1","x":"\q"}`, `{"historyId":"1","x":"\u12"}`, `{"historyId":"1` + "\x02" + `"}`, `{"hist` + "\n" + `oryId":"1"}`,
	`{"historyId":"1","x":"unterminated}`, `{"historyId":"1","x":[`, `{"historyId":"1","x":{"a":1`, `{"historyId":"1","x":"\`,
	`{"id":"m1","raw":"YWJj` + "\x03" + `"}`, `{"id":"m1","raw":"YWJj\`, `{"id":"m1","raw":"YW\u00"}`, `{"id":"m1","raw":"YW\x41"}`,
	`{"history":[{"id":"2","messagesAdded":[{"message":{"id":"a"}},]}],"historyId":"3"}`, `{"messages":[{"id":"a"}}`,
	`{"historyId":"1"}]`, `nul`, `{"historyId":"1"}x`,
}

// What every decoder takes: the shapes Google documents, with members it
// does not know, white space anywhere, and escapes in names and values.
func TestTheDecodersTakeTheDocumentedShapes(t *testing.T) {
	h, err := decodeHistory(strings.NewReader(" {\n\"history\" : [ {\"id\":\"2\",\"messagesAdded\":[{\"message\":{\"id\":\"m\\u0031\",\"labelIds\":[\"INBOX\",\"INBOX\"]}}]} ] ,\"x\":{},\"y\":[],\"historyId\":\"3\"}\n"), 1, 10)
	if err != nil || len(h.units) != 1 || h.units[0].Changes[0].Occurrence.ID != "m1" || h.historyID != 3 {
		t.Fatalf("%+v %v", h, err)
	}
	if l := h.units[0].Changes[0].Labels; len(l) != 2 || l[0] != l[1] {
		t.Fatal("labels")
	}
	if _, err := decodeHistory(strings.NewReader(`{"history":null,"historyId":"3"}`), 1, 10); err != nil {
		t.Fatalf("a null history: %v", err)
	}
	if _, err := decodeHistory(strings.NewReader(`{"history":[{"id":"2","messagesAdded":null,"labelsAdded":[]}],"historyId":"3"}`), 1, 10); err != nil {
		t.Fatalf("null and empty lists: %v", err)
	}
	if _, err := decodeHistory(strings.NewReader(`{"history":[{"id":"2","messagesAdded":[{"message":{"id":null}}]}],"historyId":"3"}`), 1, 10); !errors.Is(err, errShape) {
		t.Fatalf("a null id: %v", err)
	}
	if _, err := decodeHistory(strings.NewReader(`{"history":[{"id":"2","messagesAdded":[{"message":{"id":"`+strings.Repeat("a", providers.MaxIDBytes+1)+`"}}]}],"historyId":"3"}`), 1, 10); !errors.Is(err, errShape) {
		t.Fatalf("an id past its bound: %v", err)
	}
	if _, err := decodeHistory(strings.NewReader(`{"history":[{"id":"2","messages":[{"id":"a"}],"messages":[]}],"historyId":"3"}`), 1, 10); !errors.Is(err, errShape) {
		t.Fatalf("messages twice: %v", err)
	}
	if _, err := decodeHistory(strings.NewReader(`{"history":[],"history":[],"historyId":"3"}`), 1, 10); !errors.Is(err, errShape) {
		t.Fatalf("history twice: %v", err)
	}
	if _, err := decodeHistory(strings.NewReader(`{"history":[],"nextPageToken":"a","nextPageToken":"b","historyId":"3"}`), 1, 10); !errors.Is(err, errShape) {
		t.Fatalf("a token twice: %v", err)
	}
	if _, err := decodeHistory(strings.NewReader(`{"history":[{"id":"2","id":"3"}],"historyId":"3"}`), 1, 10); !errors.Is(err, errShape) {
		t.Fatalf("a record's id twice: %v", err)
	}
	if _, err := decodeHistory(strings.NewReader(`{"history":[{"id":"2","labelsAdded":[{"message":{"id":"a"},"labelIds":["A"],"labelIds":["B"]}]}],"historyId":"3"}`), 1, 10); !errors.Is(err, errShape) {
		t.Fatalf("an entry's labels twice: %v", err)
	}
	if _, err := decodeHistory(strings.NewReader(`{"history":[{"id":"2","messagesAdded":[{"message":{"id":"a","id":"b"}}]}],"historyId":"3"}`), 1, 10); !errors.Is(err, errShape) {
		t.Fatalf("a message's id twice: %v", err)
	}
	if _, err := decodeHistory(strings.NewReader(`{"history":[{"id":"2","messagesAdded":[{"message":{"id":"a","labelIds":["A"],"labelIds":["B"]}}]}],"historyId":"3"}`), 1, 10); !errors.Is(err, errShape) {
		t.Fatalf("a message's labels twice: %v", err)
	}
	if _, err := decodeHistory(strings.NewReader(`{"history":[{"id":"2","messagesAdded":[{"message":{"id":"a","labelIds":[null]}}]}],"historyId":"3"}`), 1, 10); !errors.Is(err, errShape) {
		t.Fatalf("a null label: %v", err)
	}
	if _, err := decodeHistory(strings.NewReader(`{"history":[{"id":"2","messagesAdded":[{"message":{"id":"a","labelIds":["`+strings.Repeat("L", providers.MaxLabelBytes+1)+`"]}}]}],"historyId":"3"}`), 1, 10); !errors.Is(err, errBound) {
		t.Fatalf("a label past its bound: %v", err)
	}
	if _, err := decodeHistory(strings.NewReader(`{"history":[],"historyId":"`+strings.Repeat("9", 21)+`"}`), 1, 10); !errors.Is(err, errBound) {
		t.Fatalf("a history id past 20 digits: %v", err)
	}
	if _, err := decodeHistory(strings.NewReader(`{"history":[],"historyId":"99999999999999999999"}`), 1, 10); !errors.Is(err, errShape) {
		t.Fatalf("a history id past uint64: %v", err)
	}
	if _, err := decodeHistory(strings.NewReader(`{"history":[],"historyId":"0"}`), 1, 10); !errors.Is(err, errShape) {
		t.Fatalf("a history id of zero: %v", err)
	}
	if _, err := decodeHistory(strings.NewReader(`{"history":[],"historyId":"`+"\\u0031"+`"}`), 1, 10); err != nil {
		t.Fatalf("an escaped history id: %v", err)
	}
	if _, err := decodeHistory(strings.NewReader(`{"`+strings.Repeat("k", jsonscan.MaxKey+1)+`":1,"historyId":"3"}`), 1, 10); !errors.Is(err, errBound) {
		t.Fatalf("a name past its bound: %v", err)
	}
	if _, err := decodeHistory(strings.NewReader(`{"`+strings.Repeat(`\u006b`, jsonscan.MaxKey+1)+`":1,"historyId":"3"}`), 1, 10); !errors.Is(err, errBound) {
		t.Fatalf("an escaped name past its bound: %v", err)
	}
	if _, err := decodeProfile(strings.NewReader(`{"historyId":"1","x":12345678901234567890123456789012345678901234567890}`)); !errors.Is(err, errBound) {
		t.Fatalf("a number past its bound: %v", err)
	}
	if _, err := decodeProfile(strings.NewReader(`{"historyId":"1","x":[-1.5e+3,0,{"a":"\"\\\/\b\f\n\r\t\u00e9"}]}`)); err != nil {
		t.Fatalf("every escape and number skipped: %v", err)
	}
	if _, err := decodeList(strings.NewReader(`{"messages":[{"id":"a"}],"nextPageToken":null}`), 10); err != nil {
		t.Fatalf("a null token: %v", err)
	}
	if _, err := decodeProfile(strings.NewReader(`{"historyId":"5","historyId":"6"}`)); !errors.Is(err, errShape) {
		t.Fatalf("a profile's id twice: %v", err)
	}
	for name, in := range map[string]string{
		"history id twice":     `{"id":"m1","historyId":"1","historyId":"2"}`,
		"date twice":           `{"id":"m1","internalDate":"1","internalDate":"2"}`,
		"id twice":             `{"id":"m1","id":"m1"}`,
		"id null":              `{"id":null}`,
		"a raw in metadata":    `{"id":"m1","raw":"YQ","raw":"YQ"}`,
		"a raw escape not \\u": `{"id":"m1","raw":"Y\bQ"}`,
	} {
		_, err := decodeMessage(strings.NewReader(in), "m1", nil)
		if name == "a raw in metadata" || name == "a raw escape not \\u" {
			// Metadata drops any raw unread; raw refuses it twice or escaped.
			if err != nil {
				t.Fatalf("%s: metadata %v", name, err)
			}
			if _, err := decodeMessage(strings.NewReader(in), "m1", make([]byte, 8)); !errors.Is(err, errShape) {
				t.Fatalf("%s: raw %v", name, err)
			}
			continue
		}
		if !errors.Is(err, errShape) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	m, err := decodeMessage(strings.NewReader(`{"id":"m1","historyId":"0","internalDate":null,"labelIds":null}`), "m1", nil)
	if err != nil || m.historyID != 0 || !m.date.IsZero() || m.given {
		t.Fatalf("nulls and a zero history id: %+v %v", m, err)
	}
	// A raw body exactly at MaxMessageBytes fits a larger buffer; one byte
	// past it does not, whatever the buffer.
	if _, err := decodeMessage(strings.NewReader(`{"id":"m1","raw":"YWJj"}`), "m1", make([]byte, 2)); !errors.Is(err, errFull) {
		t.Fatalf("past the buffer: %v", err)
	}
}

// FuzzDecoders: no answer makes a decoder panic, take malformed JSON, or
// return a value outside the seam's bounds.
func FuzzDecoders(f *testing.F) {
	for _, in := range malformed {
		f.Add(in)
	}
	f.Add(`{"history":[{"id":"2","messagesAdded":[{"message":{"id":"m1","labelIds":["INBOX"]}}],"labelsAdded":[{"message":{"id":"m2"},"labelIds":["SPAM"]}]}],"nextPageToken":"7","historyId":"3"}`)
	f.Add(`{"messages":[{"id":"m1","threadId":"t"}],"nextPageToken":"x","resultSizeEstimate":1}`)
	f.Add(`{"emailAddress":"a@b","historyId":"5"}`)
	f.Add(`{"id":"m1","labelIds":["INBOX"],"historyId":"9","internalDate":"1700000000000","raw":"SGVsbG8="}`)
	// The review of #304's hostile answers: a removal without labels,
	// members twice or in another case, page tokens at and past their
	// bound.
	f.Add(`{"history":[{"id":"2","labelsRemoved":[{"message":{"id":"m1"},"labelIds":["TRASH"]}]}],"historyId":"3"}`)
	f.Add(`{"history":[{"id":"2","labelsAdded":[{"message":{"id":"m1"},"labelIds":["TRASH"]}],"labelsRemoved":[{"message":{"id":"m1"},"labelIds":["TRASH"]}]}],"historyId":"3"}`)
	f.Add(`{"history":[{"id":"2","Id":"9"}],"historyId":"3"}`)
	f.Add(`{"historyId":"5","HistoryId":"6"}`)
	f.Add(`{"id":"m1","ID":"m2","labelIds":["INBOX"],"LabelIds":["SPAM"]}`)
	f.Add(`{"error":{"errors":[{"reason":"rateLimitExceeded","Reason":"x"}]}}`)
	f.Add(`{"nextPageToken":"` + strings.Repeat("A", providers.MaxTokenBytes) + `","historyId":"3"}`)
	f.Add(`{"messages":[],"nextPageToken":"` + strings.Repeat("A", providers.MaxTokenBytes+1) + `"}`)
	f.Fuzz(func(t *testing.T, in string) {
		valid := json.Valid([]byte(in))
		for name, err := range decodeAll(in) {
			if err == nil && !valid {
				t.Fatalf("%s took malformed %q", name, in)
			}
		}
		h, err := decodeHistory(strings.NewReader(in), 1, providers.GmailHistoryMax)
		if err != nil {
			return
		}
		for _, u := range h.units {
			for _, c := range u.Changes {
				if c.Occurrence.Check() != nil || len(c.Labels) > providers.MaxLabels {
					t.Fatalf("a change out of bounds: %+v", c)
				}
				// Only a label added, or the message's own labels, say
				// excluded (review of #304, finding 1).
				if c.Class == providers.ClassExcluded && c.Labels == nil && !strings.Contains(in, "labelsAdded") {
					t.Fatalf("excluded without a label added: %+v of %q", c, in)
				}
			}
		}
		if h.next != "" && (len(h.next) > providers.MaxTokenBytes || providers.Position{HistoryID: 1, PageToken: h.next}.Check("gmail") != nil) {
			t.Fatalf("a token out of bounds: %q", h.next)
		}
	})
}
