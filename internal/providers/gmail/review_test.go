package gmail

import (
	"errors"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/permaily-org/permaily/internal/providers"
)

// Review of #304, finding 1: only a label added can say a message is
// excluded. A labelsRemoved entry names the labels removed, never the
// message's, so one without the message's labelIds is unknown; and a
// record that names a message several times never says excluded when, in
// some order of its entries, the message is not: a label added and removed
// in the same record is unknown. Classes are listed in the unit's order:
// messagesAdded, labelsAdded, labelsRemoved, messagesDeleted.
func TestARemovedLabelNeverSaysExcluded(t *testing.T) {
	const (
		u = providers.ClassUnknown
		e = providers.ClassExcluded
		i = providers.ClassIncluded
	)
	add := func(label string) string {
		return `"labelsAdded":[{"message":{"id":"m1"},"labelIds":["` + label + `"]}]`
	}
	rem := func(label string) string {
		return `"labelsRemoved":[{"message":{"id":"m1"},"labelIds":["` + label + `"]}]`
	}
	const added = `"messagesAdded":[{"message":{"id":"m1"}}]`
	for _, c := range []struct {
		name    string
		members []string
		want    []providers.Class
	}{
		{"TRASH removed", []string{rem("TRASH")}, []providers.Class{u}},
		{"SPAM removed", []string{rem("SPAM")}, []providers.Class{u}},
		{"TRASH added", []string{add("TRASH")}, []providers.Class{e}},
		{"TRASH added, INBOX removed", []string{add("TRASH"), rem("INBOX")}, []providers.Class{e, u}},
		{"INBOX removed, TRASH added", []string{rem("INBOX"), add("TRASH")}, []providers.Class{e, u}},
		{"TRASH added and removed", []string{add("TRASH"), rem("TRASH")}, []providers.Class{u, u}},
		{"TRASH removed and added", []string{rem("TRASH"), add("TRASH")}, []providers.Class{u, u}},
		// The owner's decision (second review): an excluding label said and
		// one removed in the same record, whichever, is unknown.
		{"TRASH added, SPAM removed", []string{add("TRASH"), rem("SPAM")}, []providers.Class{u, u}},
		{"SPAM and TRASH added, SPAM removed", []string{`"labelsAdded":[{"message":{"id":"m1"},"labelIds":["SPAM"]},{"message":{"id":"m1"},"labelIds":["TRASH"]}]`, rem("SPAM")}, []providers.Class{u, u, u}},
		{"SPAM and TRASH added, both removed", []string{`"labelsAdded":[{"message":{"id":"m1"},"labelIds":["SPAM","TRASH"]}]`, `"labelsRemoved":[{"message":{"id":"m1"},"labelIds":["TRASH"]},{"message":{"id":"m1"},"labelIds":["SPAM"]}]`}, []providers.Class{u, u, u}},
		{"added, then TRASH removed", []string{added, rem("TRASH")}, []providers.Class{u, u}},
		{"TRASH removed, then added", []string{rem("TRASH"), added}, []providers.Class{u, u}},
		{"added and TRASH added", []string{added, add("TRASH")}, []providers.Class{u, e}},
		{"INBOX added", []string{add("INBOX")}, []providers.Class{u}},
		{"SENT added", []string{add("SENT")}, []providers.Class{u}},
		{"labels given decide", []string{`"labelsRemoved":[{"message":{"id":"m1","labelIds":["TRASH"]},"labelIds":["INBOX"]}]`}, []providers.Class{e}},
		{"labels given disagree", []string{`"labelsAdded":[{"message":{"id":"m1","labelIds":["TRASH"]},"labelIds":["TRASH"]}]`, `"labelsRemoved":[{"message":{"id":"m1","labelIds":["INBOX"]},"labelIds":["TRASH"]}]`}, []providers.Class{u, u}},
		{"labels given beside an addition", []string{add("TRASH"), `"labelsRemoved":[{"message":{"id":"m1","labelIds":["INBOX"]},"labelIds":["TRASH"]}]`}, []providers.Class{u, u}},
		{"labels given beside a removal of INBOX", []string{`"labelsRemoved":[{"message":{"id":"m1","labelIds":["INBOX"]},"labelIds":["SENT"]}]`}, []providers.Class{i}},
		{"labels given SPAM on an addition, SPAM removed", []string{`"messagesAdded":[{"message":{"id":"m1","labelIds":["SPAM"]}}]`, rem("SPAM")}, []providers.Class{u, u}},
		{"SPAM removed, labels given SPAM on an addition", []string{rem("SPAM"), `"messagesAdded":[{"message":{"id":"m1","labelIds":["SPAM"]}}]`}, []providers.Class{u, u}},
		{"labels given TRASH on an addition, SPAM removed", []string{`"messagesAdded":[{"message":{"id":"m1","labelIds":["TRASH"]}}]`, rem("SPAM")}, []providers.Class{u, u}},
		{"labels given TRASH on the removal of TRASH", []string{`"labelsRemoved":[{"message":{"id":"m1","labelIds":["TRASH"]},"labelIds":["TRASH"]}]`}, []providers.Class{u}},
		{"labels given SPAM, INBOX removed", []string{`"messagesAdded":[{"message":{"id":"m1","labelIds":["SPAM"]}}]`, rem("INBOX")}, []providers.Class{e, u}},
		{"another message's removal", []string{`"messagesAdded":[{"message":{"id":"m1","labelIds":["SPAM"]}}]`, `"labelsRemoved":[{"message":{"id":"m2"},"labelIds":["SPAM"]}]`}, []providers.Class{e, u}},
		{"deleted after TRASH added", []string{add("TRASH"), `"messagesDeleted":[{"message":{"id":"m1"}}]`}, []providers.Class{e, u}},
	} {
		in := `{"history":[{"id":"2",` + strings.Join(c.members, ",") + `}],"historyId":"3"}`
		h, err := decodeHistory(strings.NewReader(in), 1, 10)
		if err != nil || len(h.units) != 1 {
			t.Fatalf("%s: %+v %v", c.name, h, err)
		}
		var got []providers.Class
		for _, ch := range h.units[0].Changes {
			got = append(got, ch.Class)
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("%s: classes %v, want %v", c.name, got, c.want)
		}
	}
}

// Review of #304, finding 6: a nextPageToken is bounded by MaxTokenBytes
// (1,024), not by a label's 256 bytes, on both paginations.
func TestAPageTokenIsBoundedByItsOwnRule(t *testing.T) {
	for _, n := range []int{1, 256, 257, 1024, 1025} {
		tok := strings.Repeat("A", n)
		h, herr := decodeHistory(strings.NewReader(`{"nextPageToken":"`+tok+`","historyId":"3"}`), 1, 10)
		l, lerr := decodeList(strings.NewReader(`{"messages":[],"nextPageToken":"`+tok+`"}`), 10)
		if n <= providers.MaxTokenBytes {
			if herr != nil || h.next != tok || lerr != nil || l.next != tok {
				t.Errorf("a token of %d bytes: history %v, list %v", n, herr, lerr)
			}
			continue
		}
		if herr == nil || lerr == nil {
			t.Errorf("a token of %d bytes taken: history %v, list %v", n, herr, lerr)
		}
	}
	for _, bad := range []string{"a b", "a\\u0000b", "\\u00e9"} {
		if _, err := decodeHistory(strings.NewReader(`{"nextPageToken":"`+bad+`","historyId":"3"}`), 1, 10); err == nil {
			t.Errorf("a token %q taken", bad)
		}
	}
}

// Review of #304, finding 4: a member the decoder acts on, named twice or
// in another case, refuses the answer: no duplicate is read as a fact.
func TestDuplicateMembersInAnyCaseAreRefused(t *testing.T) {
	for _, in := range []string{
		`{"historyId":"5","historyId":"6"}`,
		`{"historyId":"5","HistoryId":"6"}`,
		`{"HISTORYID":"6","historyId":"5"}`,
	} {
		if _, err := decodeProfile(strings.NewReader(in)); err == nil {
			t.Errorf("profile took %s", in)
		}
	}
	for _, in := range []string{
		`{"id":"m1","ID":"m2"}`,
		`{"id":"m1","labelIds":["INBOX"],"LabelIds":["TRASH"]}`,
		`{"id":"m1","labelIds":["INBOX"],"labelIds":["TRASH"]}`,
		`{"id":"m1","historyId":"2","historyID":"9"}`,
		`{"id":"m1","internalDate":"1","InternalDate":"2"}`,
	} {
		if _, err := decodeMessage(strings.NewReader(in), "m1", nil); err == nil {
			t.Errorf("metadata took %s", in)
		}
	}
	for _, in := range []string{
		`{"history":[{"id":"2","Id":"9"}],"historyId":"3"}`,
		`{"history":[{"id":"2","labelsAdded":[{"message":{"id":"m1"},"labelIds":["TRASH"],"LABELIDS":["INBOX"]}]}],"historyId":"3"}`,
		`{"history":[{"id":"2","labelsAdded":[{"message":{"id":"m1"},"Message":{"id":"m2"},"labelIds":["TRASH"]}]}],"historyId":"3"}`,
		`{"history":[{"id":"2","messagesAdded":[{"message":{"id":"m1","Id":"m2"}}]}],"historyId":"3"}`,
		`{"history":[{"id":"2","labelsAdded":[],"LabelsAdded":[]}],"historyId":"3"}`,
		`{"history":[],"History":[],"historyId":"3"}`,
		`{"historyId":"3","nextPageToken":"a","NextPageToken":"b"}`,
	} {
		if _, err := decodeHistory(strings.NewReader(in), 1, 10); err == nil {
			t.Errorf("history took %s", in)
		}
	}
	for _, in := range []string{
		`{"messages":[],"Messages":[{"id":"m1"}]}`,
		`{"messages":[{"id":"m1","ID":"m2"}]}`,
	} {
		if _, err := decodeList(strings.NewReader(in), 10); err == nil {
			t.Errorf("list took %s", in)
		}
	}
}

// A reader that answers n bytes of s and then fails with err.
type cutAt struct {
	s   string
	err error
}

func (c *cutAt) Read(p []byte) (int, error) {
	if c.s == "" {
		return 0, c.err
	}
	n := copy(p, c.s)
	c.s = c.s[n:]
	return n, nil
}

// A sibling of review of #304, finding 2: an answer exactly at its bound
// whose next read fails (a reset) failed at the read, not past its bound: a
// transient failure never reads as a page or a message too large.
func TestAFailureAtTheBoundIsNotPastIt(t *testing.T) {
	reset := errors.New("connection reset")
	page := `{"historyId":"3"}`
	page += strings.Repeat(" ", providers.MaxPageBytes-len(page))
	_, err := decodeHistory(&cutAt{s: page, err: reset}, 1, 10)
	if !errors.Is(err, reset) {
		t.Fatalf("a page at its bound, then a reset: %v", err)
	}
	profile := `{"historyId":"3"}`
	profile += strings.Repeat(" ", smallBody-len(profile))
	if _, err := decodeProfile(&cutAt{s: profile, err: reset}); !errors.Is(err, reset) {
		t.Fatalf("a profile at its bound, then a reset: %v", err)
	}
	// At its bound and then EOF, the answer is whole.
	if _, err := decodeProfile(&cutAt{s: profile, err: io.EOF}); err != nil {
		t.Fatalf("a profile of its bound exactly: %v", err)
	}
	// One byte past it is past it.
	if _, err := decodeProfile(&cutAt{s: profile + " ", err: io.EOF}); !errors.Is(err, errBound) {
		t.Fatalf("a profile past its bound: %v", err)
	}
	// The egress's own bound at that byte is past it too.
	if _, err := decodeProfile(&cutAt{s: profile, err: errOverBound}); !errors.Is(err, errBound) {
		t.Fatalf("a profile the transport cut at its bound: %v", err)
	}
}

// Siblings of review of #304: a default never reads as a fact. An empty
// nextPageToken is not the last page (Google leaves the member out then),
// and an empty raw is not a message.
func TestDefaultsAreNoFacts(t *testing.T) {
	if _, err := decodeHistory(strings.NewReader(`{"nextPageToken":"","historyId":"3"}`), 1, 10); !errors.Is(err, errShape) {
		t.Errorf("an empty history token: %v", err)
	}
	if _, err := decodeList(strings.NewReader(`{"messages":[],"nextPageToken":""}`), 10); !errors.Is(err, errShape) {
		t.Errorf("an empty list token: %v", err)
	}
	if h, err := decodeHistory(strings.NewReader(`{"nextPageToken":null,"historyId":"3"}`), 1, 10); err != nil || h.next != "" {
		t.Errorf("a null token: %v", err)
	}
	for _, raw := range []string{`""`, `"="`, `"=="`} {
		if _, err := decodeMessage(strings.NewReader(`{"id":"m1","raw":`+raw+`}`), "m1", make([]byte, 8)); !errors.Is(err, errShape) {
			t.Errorf("an empty raw %s: %v", raw, err)
		}
	}
}
