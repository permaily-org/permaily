package providers

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
)

// Review of #294, finding 3: every field of a Change, changed on its own,
// changes the unit's canonical bytes; a date is kept to the nanosecond and
// with its offset, and the class is part of the observation.
func TestEveryFieldOfAChangeIsInTheDigest(t *testing.T) {
	at := time.Date(2026, 12, 24, 10, 0, 0, 123_456_789, time.UTC)
	base := Change{
		Occurrence: Occurrence{Kind: imap, Folder: "INBOX", UIDValidity: 7, UID: 9},
		Kind:       ChangeAdded, Labels: []string{"INBOX"}, Parent: "p", Date: at, Size: 10, Class: ClassIncluded,
	}
	canon := func(c Change) string { return string(Unit{ID: "u", Changes: []Change{c}}.Canonical()) }
	variants := map[string]func(c *Change){
		"Occurrence.Kind":        func(c *Change) { c.Occurrence.Kind = gmail },
		"Occurrence.ID":          func(c *Change) { c.Occurrence.ID = "x" },
		"Occurrence.Folder":      func(c *Change) { c.Occurrence.Folder = "Archive" },
		"Occurrence.UIDValidity": func(c *Change) { c.Occurrence.UIDValidity = 8 },
		"Occurrence.UID":         func(c *Change) { c.Occurrence.UID = 10 },
		"Kind":                   func(c *Change) { c.Kind = ChangeChanged },
		"Labels":                 func(c *Change) { c.Labels = []string{"INBOX", "SPAM"} },
		"Parent":                 func(c *Change) { c.Parent = "q" },
		"Date, a nanosecond":     func(c *Change) { c.Date = at.Add(time.Nanosecond) },
		"Date, a microsecond":    func(c *Change) { c.Date = at.Add(time.Microsecond) },
		"Date, its offset":       func(c *Change) { c.Date = at.In(time.FixedZone("x", 3600)) },
		"Date, unknown":          func(c *Change) { c.Date = time.Time{} },
		"Size":                   func(c *Change) { c.Size = UnknownSize },
		"Class":                  func(c *Change) { c.Class = ClassExcluded },
	}
	// Every field of Change and of Occurrence has a variant: a field added
	// later without one fails here.
	covered := map[string]bool{}
	for name := range variants {
		covered[strings.SplitN(name, ",", 2)[0]] = true
	}
	for _, typ := range []reflect.Type{reflect.TypeOf(Change{}), reflect.TypeOf(Occurrence{})} {
		for i := range typ.NumField() {
			name := typ.Field(i).Name
			if typ == reflect.TypeOf(Occurrence{}) {
				name = "Occurrence." + name
			}
			if name != "Occurrence" && !covered[name] {
				t.Errorf("%s has no variant", name)
			}
		}
	}
	want := canon(base)
	for name, change := range variants {
		c := base
		c.Occurrence = base.Occurrence
		c.Labels = append([]string(nil), base.Labels...)
		change(&c)
		if canon(c) == want {
			t.Errorf("%s: the same digest", name)
		}
	}
}

// Review of #294, finding 4: a subject reaches no log line, print, JSON or
// nested value but through Canonical, which ParseSubject reads back.
func TestASubjectIsShownOnlyByCanonical(t *testing.T) {
	const user = "quokka.47@fastmail.test"
	s := Subject{Kind: imap, Host: "fastmail", ID: user}
	acct := IMAPAccount{Host: "fastmail", Username: user, AppPassword: NewSecret("pw-9c1")}
	if s.Canonical() != "imap:fastmail:"+user {
		t.Fatalf("canonical: %s", s.Canonical())
	}
	if back, err := ParseSubject(s.Canonical()); err != nil || back != s {
		t.Fatalf("read back: %+v %v", back, err)
	}
	type nested struct {
		Subject  Subject
		Subjects []Subject
		Ptr      *Subject
		Account  IMAPAccount
		AcctPtr  *IMAPAccount
		Cred     Credential
		Config   Config
	}
	cfg := Closed()
	cfg.TestSubjects = []Subject{s}
	v := nested{Subject: s, Subjects: []Subject{s}, Ptr: &s, Account: acct, AcctPtr: &acct, Cred: Credential{Kind: imap, IMAP: acct}, Config: cfg}
	leaks := func(where, out string) {
		t.Helper()
		if strings.Contains(out, user) || strings.Contains(out, "pw-9c1") || strings.Contains(out, fmt.Sprintf("%x", user)) {
			t.Errorf("%s shows it: %s", where, out)
		}
	}
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%d"} {
		for _, x := range []any{s, &s, acct, &acct, v, &v, cfg} {
			leaks(verb, fmt.Sprintf(verb, x))
		}
	}
	leaks("Sprint", fmt.Sprint(s, acct, v))
	leaks("String", s.String()+acct.String()+s.GoString()+acct.GoString())
	// A Credential holds Secrets, which refuse to be marshalled at all.
	jv := v
	jv.Cred = Credential{}
	jv.Cred.AccessToken = Secret{}
	out, err := json.Marshal(struct {
		Subject  Subject
		Subjects []Subject
		Ptr      *Subject
		Account  IMAPAccount
		AcctPtr  *IMAPAccount
		Config   Config
	}{jv.Subject, jv.Subjects, jv.Ptr, jv.Account, jv.AcctPtr, jv.Config})
	if err != nil {
		t.Fatal(err)
	}
	leaks("json", string(out))
	var logs bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&logs, nil))
	log.Info("x", "subject", s, "nested", v, "account", acct, slog.Any("ptr", &v), slog.Group("g", "s", s))
	slog.New(slog.NewTextHandler(&logs, nil)).Info("y", "nested", v, "s", s, "a", acct)
	leaks("slog", logs.String())
	if len(logs.String()) == 0 {
		t.Fatal("nothing logged")
	}
	_ = contracts.MailboxIMAP
}

// Review of #294, finding 5: a strict decode takes one JSON value and
// nothing after it: a trailing bracket, a second value or garbage is
// refused, where Decoder.More let a closing bracket through.
func TestStrictDecodingRefusesWhatFollowsTheValue(t *testing.T) {
	type v struct {
		A int `json:"a"`
	}
	var x v
	if err := UnmarshalStrict([]byte(` {"a":1} `+"\n"), &x); err != nil || x.A != 1 {
		t.Fatalf("one value: %+v %v", x, err)
	}
	for _, bad := range []string{`{"a":1}}`, `{"a":1}]`, `{"a":1}{"a":2}`, `{"a":1} 2`, `{"a":1}x`, `{"a":1,"b":2}`, ``, `{"a":1`, `{"a":1}` + "\x00"} {
		if err := UnmarshalStrict([]byte(bad), &x); err == nil {
			t.Errorf("%q read", bad)
		}
	}
	closed := `{"gmail":{"dkim":false,"model":false,"vendors":false},"imap":{"dkim":false,"model":false,"vendors":false},"outlook":{"dkim":false,"model":false,"vendors":false}}`
	for _, tail := range []string{"}", "]", " {}", "x"} {
		if _, err := ParseUses(closed + tail); err == nil {
			t.Errorf("uses with %q after", tail)
		}
		if _, err := ParseDetermination(`[]` + tail); err == nil {
			t.Errorf("determination with %q after", tail)
		}
		if _, err := ParseTestSubjects(`["gmail:1"]` + tail); err == nil {
			t.Errorf("test subjects with %q after", tail)
		}
	}
}
