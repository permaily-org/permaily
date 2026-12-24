package mailboxes

import (
	"encoding/json"
	"strings"
	"testing"
)

// ADR 0042, "Launch: one barrier", 1: the record, its sealed part, the
// account's list and the list's entries keep, through a decode and an
// encode, every member this release does not know, as it was; a member that
// differs from a known field's name only in case is that field's (as
// encoding/json reads it), never kept beside it.
func TestKeptWhole(t *testing.T) {
	later := `{"x_later":{"from":"a later release"},"STATE":"ignored"}`
	for name, v := range map[string]any{
		"record": &mailboxDoc{}, "sealed": &privateDoc{}, "list": &listDoc{}, "entry": &listEntry{},
	} {
		if err := json.Unmarshal([]byte(later), v); err != nil {
			t.Fatal(name, err)
		}
		out, err := json.Marshal(v)
		if err != nil {
			t.Fatal(name, err)
		}
		if !strings.Contains(string(out), `"x_later":{"from":"a later release"}`) {
			t.Errorf("%s lost the later member: %s", name, out)
		}
		if (name == "record" || name == "list") && strings.Contains(string(out), `"STATE"`) {
			t.Errorf("%s kept a known field's member under another case: %s", name, out)
		}
	}
	// A list's entries keep theirs inside the list.
	var l listDoc
	if err := json.Unmarshal([]byte(`{"v":1,"mailboxes":[{"id":"mbx_a","x_entry":1}],"x_list":2}`), &l); err != nil {
		t.Fatal(err)
	}
	out, _ := json.Marshal(l)
	if !strings.Contains(string(out), `"x_entry":1`) || !strings.Contains(string(out), `"x_list":2`) {
		t.Fatalf("the list: %s", out)
	}
	// A known member is always its own field's: an encoding never holds
	// two of one name.
	var d mailboxDoc
	_ = json.Unmarshal([]byte(`{"state":"active","x":1}`), &d)
	d.State = "disconnecting"
	out, _ = json.Marshal(d)
	if strings.Count(string(out), `"state"`) != 1 || !strings.Contains(string(out), `"state":"disconnecting"`) {
		t.Fatalf("a known member: %s", out)
	}
	// What is not an object of its fields is an error, never a record.
	for _, v := range []any{&mailboxDoc{}, &privateDoc{}, &listDoc{}, &listEntry{}} {
		if err := json.Unmarshal([]byte(`"a string"`), v); err == nil {
			t.Errorf("%T read a string", v)
		}
	}
	// The sealed part's nested source keeps a later release's member too.
	var p privateDoc
	if err := json.Unmarshal([]byte(`{"address":"a@x","source":{"address":"g@gmail.com","x_source":3}}`), &p); err != nil {
		t.Fatal(err)
	}
	if out, _ := json.Marshal(p); !strings.Contains(string(out), `"x_source":3`) {
		t.Fatalf("the source lost the later member: %s", out)
	}
}
