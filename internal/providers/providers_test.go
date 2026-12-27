package providers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
)

const (
	gmail   = contracts.MailboxGmail
	outlook = contracts.MailboxOutlook
	imap    = contracts.MailboxIMAP
)

// An occurrence is well-formed only within its kind's bounds, and its scope
// and identifier are what its claim is named by.
func TestOccurrenceBounds(t *testing.T) {
	long := strings.Repeat("a", MaxIDBytes)
	folder := strings.Repeat("é", MaxFolderBytes/2)
	cases := []struct {
		name string
		o    Occurrence
		ok   bool
	}{
		{"a Gmail id", Occurrence{Kind: gmail, ID: "18c2a7f0e1d2b3a4"}, true},
		{"a Graph id at its bound", Occurrence{Kind: outlook, ID: long}, true},
		{"a Graph id past it", Occurrence{Kind: outlook, ID: long + "a"}, false},
		{"an empty id", Occurrence{Kind: gmail}, false},
		{"an id with a space", Occurrence{Kind: gmail, ID: "a b"}, false},
		{"an id with a control", Occurrence{Kind: gmail, ID: "a\x00"}, false},
		{"an id with a byte above ASCII", Occurrence{Kind: gmail, ID: "a\x80"}, false},
		{"a Gmail id with a folder", Occurrence{Kind: gmail, ID: "a", Folder: "INBOX"}, false},
		{"a Graph id with a UID", Occurrence{Kind: outlook, ID: "a", UID: 1}, false},
		{"an IMAP UID", Occurrence{Kind: imap, Folder: "INBOX", UIDValidity: 7, UID: 42}, true},
		{"an IMAP folder at its bound", Occurrence{Kind: imap, Folder: folder, UIDValidity: 7, UID: 42}, true},
		{"an IMAP folder past it", Occurrence{Kind: imap, Folder: folder + "a", UIDValidity: 7, UID: 42}, false},
		{"an IMAP folder of invalid UTF-8", Occurrence{Kind: imap, Folder: "\xff", UIDValidity: 7, UID: 42}, false},
		{"an IMAP folder with a control", Occurrence{Kind: imap, Folder: "a\tb", UIDValidity: 7, UID: 42}, false},
		{"an IMAP folder with a C1 control", Occurrence{Kind: imap, Folder: "a\u0085b", UIDValidity: 7, UID: 42}, false},
		{"an IMAP folder with DEL", Occurrence{Kind: imap, Folder: "a\x7fb", UIDValidity: 7, UID: 42}, false},
		{"an IMAP UID without UIDVALIDITY", Occurrence{Kind: imap, Folder: "INBOX", UID: 42}, false},
		{"an IMAP UID zero", Occurrence{Kind: imap, Folder: "INBOX", UIDValidity: 7}, false},
		{"an IMAP message with an id", Occurrence{Kind: imap, ID: "a", Folder: "INBOX", UIDValidity: 7, UID: 1}, false},
		{"an empty folder", Occurrence{Kind: imap, UIDValidity: 7, UID: 1}, false},
		{"forwarding", Occurrence{Kind: contracts.MailboxForwarding, ID: "a"}, false},
	}
	for _, c := range cases {
		if err := c.o.Check(); (err == nil) != c.ok {
			t.Errorf("%s: %v", c.name, err)
		}
	}
	g := Occurrence{Kind: gmail, ID: "m1"}
	o := Occurrence{Kind: outlook, ID: "AAMk"}
	i := Occurrence{Kind: imap, Folder: "Archive/2026", UIDValidity: 1700000000, UID: 42}
	if g.Scope() != "gmail" || o.Scope() != "graph" || i.Scope() != "imap\x00Archive/2026\x001700000000" || i.Scope() != IMAPScope("Archive/2026", 1700000000) {
		t.Errorf("scopes: %q %q %q", g.Scope(), o.Scope(), i.Scope())
	}
	if g.Identifier() != "m1" || o.Identifier() != "AAMk" || i.Identifier() != "42" {
		t.Error("identifiers")
	}
	// Two folders whose names would run together with their UIDVALIDITY
	// have scopes of their own.
	if IMAPScope("a1", 2) == IMAPScope("a", 12) {
		t.Error("scopes run together")
	}
}

// A position holds only its kind's fields, within their bounds.
func TestPositionBounds(t *testing.T) {
	linkAt := "https://graph.microsoft.com/v1.0/me/mailFolders('x')/messages/delta?$deltatoken="
	linkAt += strings.Repeat("a", MaxLinkBytes-len(linkAt))
	cases := []struct {
		name string
		kind contracts.MailboxKind
		p    Position
		ok   bool
	}{
		{"gmail's zero", gmail, Position{}, true},
		{"gmail's history and token", gmail, Position{HistoryID: 9, PageToken: "tok"}, true},
		{"gmail's token at its bound", gmail, Position{PageToken: strings.Repeat("t", MaxTokenBytes)}, true},
		{"gmail's token past it", gmail, Position{PageToken: strings.Repeat("t", MaxTokenBytes+1)}, false},
		{"gmail's token with a space", gmail, Position{PageToken: "a b"}, false},
		{"gmail with a link", gmail, Position{Link: linkAt}, false},
		{"gmail with a UID", gmail, Position{UIDNext: 1}, false},
		{"graph's zero: a new round", outlook, Position{}, true},
		{"graph's link at its bound", outlook, Position{Link: linkAt}, true},
		{"graph's link past it", outlook, Position{Link: linkAt + "a"}, false},
		{"graph's link to another user", outlook, Position{Link: "https://graph.microsoft.com/v1.0/users/x/messages/delta"}, false},
		{"graph's link elsewhere", outlook, Position{Link: "https://evil.example/v1.0/me/x"}, false},
		{"graph with a history", outlook, Position{HistoryID: 1}, false},
		{"graph with a token", outlook, Position{PageToken: "t"}, false},
		{"graph with a modseq", outlook, Position{ModSeq: 1}, false},
		{"imap's", imap, Position{UIDValidity: 7, UIDNext: 100, ModSeq: 9}, true},
		{"imap with a link", imap, Position{Link: linkAt}, false},
		{"imap with a token", imap, Position{PageToken: "t"}, false},
		{"imap with a history", imap, Position{HistoryID: 1}, false},
		{"forwarding", contracts.MailboxForwarding, Position{}, false},
	}
	for _, c := range cases {
		if err := c.p.Check(c.kind); (err == nil) != c.ok {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}

// Gmail's precedence table (ADR 0042, "Folders"; T28 checks it again
// through the adapter).
func TestGmailClass(t *testing.T) {
	cases := map[string]struct {
		labels []string
		want   Class
	}{
		"the inbox":                  {[]string{"INBOX", "UNREAD"}, ClassIncluded},
		"archived":                   {nil, ClassIncluded},
		"a category":                 {[]string{"CATEGORY_UPDATES"}, ClassIncluded},
		"a user label":               {[]string{"Label_12"}, ClassIncluded},
		"sent to oneself":            {[]string{"SENT", "INBOX"}, ClassIncluded},
		"sent":                       {[]string{"SENT"}, ClassExcluded},
		"spam":                       {[]string{"SPAM"}, ClassExcluded},
		"a user label with spam":     {[]string{"Label_12", "SPAM"}, ClassExcluded},
		"trash":                      {[]string{"TRASH", "INBOX"}, ClassExcluded},
		"a draft":                    {[]string{"DRAFT"}, ClassExcluded},
		"a chat":                     {[]string{"CHAT"}, ClassExcluded},
		"the inbox, starred, a spam": {[]string{"INBOX", "STARRED", "SPAM"}, ClassExcluded},
	}
	for name, c := range cases {
		if got := GmailClass(c.labels); got != c.want {
			t.Errorf("%s: %v", name, got)
		}
	}
	if len(GraphExcludedWellKnown) != 9 || len(IMAPExcludedRoles) != 4 || len(IMAPNotReadRoles) != 4 {
		t.Error("the tables changed")
	}
}

// A listing places what it lists, and nothing else.
func TestFolderList(t *testing.T) {
	l := FolderList{Complete: true, Folders: []Folder{
		{ID: "inbox-id", Class: ClassIncluded},
		{ID: "junk-id", WellKnown: "junkemail", Class: ClassExcluded},
		{ID: "under-junk", Parent: "junk-id", Class: ClassExcluded},
	}}
	if l.ClassOf("inbox-id") != ClassIncluded || l.ClassOf("under-junk") != ClassExcluded || l.ClassOf("elsewhere") != ClassUnknown {
		t.Error("classes")
	}
	if l.WellKnownOf("junk-id") != "junkemail" || l.WellKnownOf("under-junk") != "" || l.WellKnownOf("elsewhere") != "" {
		t.Error("well-known")
	}
}

// A unit's canonical bytes are the same for the same unit read twice and
// differ for any change in it, and fields never run together.
func TestUnitCanonical(t *testing.T) {
	at := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	base := Unit{ID: "1234", Changes: []Change{
		{Occurrence: Occurrence{Kind: gmail, ID: "m1"}, Kind: ChangeAdded, Labels: []string{"INBOX"}, Size: UnknownSize},
		{Occurrence: Occurrence{Kind: gmail, ID: "m2"}, Kind: ChangeRemoved, Size: UnknownSize},
	}}
	same := Unit{ID: "1234", Changes: []Change{
		{Occurrence: Occurrence{Kind: gmail, ID: "m1"}, Kind: ChangeAdded, Labels: []string{"INBOX"}, Size: UnknownSize},
		{Occurrence: Occurrence{Kind: gmail, ID: "m2"}, Kind: ChangeRemoved, Size: UnknownSize},
	}}
	if !bytes.Equal(base.Canonical(), same.Canonical()) {
		t.Fatal("the same unit, other bytes")
	}
	variants := []func(u *Unit){
		func(u *Unit) { u.ID = "1235" },
		func(u *Unit) { u.Changes[0].Kind = ChangeChanged },
		func(u *Unit) { u.Changes[0].Labels = []string{"INBOX", "SPAM"} },
		func(u *Unit) { u.Changes[0].Labels = []string{"INBO", "X"} },
		func(u *Unit) { u.Changes[1].Parent = "p" },
		func(u *Unit) { u.Changes[1].Date = at },
		func(u *Unit) { u.Changes[1].Size = 0 },
		func(u *Unit) { u.Changes = u.Changes[:1] },
		func(u *Unit) { u.Changes[0].Occurrence.ID = "m1x" },
		func(u *Unit) { u.Changes[0], u.Changes[1] = u.Changes[1], u.Changes[0] },
		func(u *Unit) {
			u.Changes[0].Occurrence = Occurrence{Kind: imap, Folder: "INBOX", UIDValidity: 1, UID: 23}
		},
	}
	seen := map[string]int{string(base.Canonical()): -1}
	for i, change := range variants {
		u := Unit{ID: base.ID, Changes: []Change{base.Changes[0], base.Changes[1]}}
		u.Changes[0].Labels = append([]string(nil), base.Changes[0].Labels...)
		change(&u)
		b := string(u.Canonical())
		if j, ok := seen[b]; ok {
			t.Errorf("variant %d gives the bytes of %d", i, j)
		}
		seen[b] = i
	}
	// A UID 1 of UIDVALIDITY 23 is not UID 12 of UIDVALIDITY 3.
	a := Unit{Changes: []Change{{Occurrence: Occurrence{Kind: imap, Folder: "F", UIDValidity: 23, UID: 1}}}}
	b := Unit{Changes: []Change{{Occurrence: Occurrence{Kind: imap, Folder: "F", UIDValidity: 2, UID: 31}}}}
	if bytes.Equal(a.Canonical(), b.Canonical()) {
		t.Error("UIDs run together")
	}
}

// A secret is never printed, logged or marshalled, whatever the verb, also
// inside a struct.
func TestSecretsStayInside(t *testing.T) {
	const value = "1//0refresh-quokka-71"
	c := Credential{Kind: gmail, AccessToken: NewSecret(value), IMAP: IMAPAccount{Host: "yahoo", Username: "u", AppPassword: NewSecret(value)}}
	r := Refreshed{AccessToken: NewSecret(value), RefreshToken: NewSecret(value)}
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%X", "%d", "%T"} {
		for _, v := range []any{c, &c, r, c.AccessToken} {
			if out := fmt.Sprintf(verb, v); strings.Contains(out, value) || strings.Contains(out, fmt.Sprintf("%x", value)) {
				t.Errorf("%s printed it: %s", verb, out)
			}
		}
	}
	var logs bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&logs, nil))
	log.Info("x", "token", c.AccessToken, "credential", c, "subject", Subject{Kind: gmail, ID: "1234567890"})
	log.Info("y", slog.Any("refreshed", r))
	if strings.Contains(logs.String(), value) || strings.Contains(logs.String(), "1234567890") {
		t.Errorf("logged: %s", logs.String())
	}
	for _, v := range []any{c, r, c.AccessToken, map[string]Secret{"k": c.AccessToken}} {
		if out, err := json.Marshal(v); err == nil || strings.Contains(string(out), value) {
			t.Errorf("marshalled: %s %v", out, err)
		}
	}
	if _, err := c.AccessToken.MarshalText(); err == nil || c.AccessToken.String() != "[secret]" || c.AccessToken.GoString() != "[secret]" {
		t.Error("String, GoString or MarshalText")
	}
	if c.AccessToken.Reveal() != value || c.AccessToken.IsZero() || !(Secret{}).IsZero() {
		t.Error("Reveal")
	}
}

// Subjects: each kind's canonical form, read back, and the malformed ones
// refused.
func TestSubjects(t *testing.T) {
	good := []Subject{
		{Kind: gmail, ID: "110248495921238986420"},
		{Kind: outlook, Tenant: "9188040d-6c67-4c5b-b112-36a304b66dad", Object: "00000000-0000-0000-66f3-3332eca7ea81"},
		{Kind: imap, Host: "fastmail", ID: "me@fastmail.com"},
	}
	for _, s := range good {
		back, err := ParseSubject(s.Canonical())
		if err != nil || back != s {
			t.Errorf("%s: %+v %v", s, back, err)
		}
	}
	for _, v := range []string{
		"", "gmail:", "gmail:a:b", "gmail:a b", "outlook:t", "outlook::o", "imap:fastmail:Me@fastmail.com",
		"imap::me", "forwarding:x", "pop3:x", "gmail:" + strings.Repeat("1", 256),
	} {
		if s, err := ParseSubject(v); err == nil {
			t.Errorf("%q read as %+v", v, s)
		}
	}
	for _, s := range []Subject{
		{Kind: gmail, ID: "1", Host: "h"}, {Kind: outlook, Tenant: "t", Object: "o", ID: "x"}, {Kind: imap, Host: "h", ID: "u", Tenant: "t"}, {},
	} {
		if s.Check() == nil {
			t.Errorf("%+v passed", s)
		}
	}
}

// Failures match by outcome and reason, carry no provider text, and say
// what outcome a step ends with.
func TestFailures(t *testing.T) {
	wrapped := fmt.Errorf("history: %w", Throttled(2*time.Minute))
	if !errors.Is(wrapped, ErrThrottled) || errors.Is(wrapped, ErrUnavailable) {
		t.Error("throttled")
	}
	var f *Failure
	if !errors.As(wrapped, &f) || f.RetryAfter != 2*time.Minute {
		t.Error("retry after")
	}
	if !errors.Is(ErrInvalidGrant, &Failure{Outcome: OutcomeBroken}) || errors.Is(ErrInvalidGrant, ErrScopeRefused) || !errors.Is(ErrPageTooLarge, ErrBounds) || errors.Is(ErrBounds, ErrPageTooLarge) {
		t.Error("broken reasons")
	}
	if errors.Is(ErrInvalidGrant, ErrNotFound) || errors.Is(ErrNotFound, ErrInvalidGrant) {
		t.Error("a failure and a message's answer")
	}
	if ErrContinuationRefused.Error() != "providers: egress_refused (continuation)" || ErrReset.Error() != "providers: reset" {
		t.Errorf("%s / %s", ErrContinuationRefused, ErrReset)
	}
	cases := map[Outcome]error{
		OutcomeOK:          nil,
		OutcomeThrottled:   wrapped,
		OutcomeBroken:      ErrLoginDisabled,
		OutcomeTimeout:     context.DeadlineExceeded,
		OutcomeUnavailable: errors.New("a reset connection"),
		OutcomeReset:       fmt.Errorf("x: %w", ErrReset),
	}
	for want, err := range cases {
		if got := OutcomeOf(err); got != want {
			t.Errorf("%v: %s", err, got)
		}
	}
	seen := map[Outcome]bool{}
	for _, o := range Outcomes {
		if seen[o] || o == "" {
			t.Errorf("%q repeated", o)
		}
		seen[o] = true
	}
	for _, e := range []*Failure{
		ErrThrottled, ErrDailyLimit, ErrUnavailable, ErrTimeout, ErrUnauthorized, ErrForbidden, ErrIdentity, ErrAuthenticationFailed,
		ErrInvalidGrant, ErrScopeRefused, ErrIdentityMismatch, ErrLoginDisabled, ErrReset, ErrBounds, ErrPageTooLarge, ErrBusy,
		ErrEgressRefused, ErrContinuationRefused,
	} {
		if !seen[e.Outcome] {
			t.Errorf("%s: its outcome is not counted", e)
		}
	}
}

// The configuration a dormant image compiles passes; every rule of ADR 0042
// about what an image may compile refuses what breaks it.
func TestConfigCheck(t *testing.T) {
	if err := Closed().Check(Production); err != nil || !Closed().Dormant() {
		t.Fatalf("closed: %v", err)
	}
	open := func() Config {
		c := Closed()
		c.Open, c.GoogleClientID = true, "1234-abc.apps.googleusercontent.com"
		c.Determination = []Determination{{Date: "2027-01-15", SHA256: strings.Repeat("ab", 32)}}
		c.Uses[gmail] = Uses{Model: true, Vendors: true, DKIM: true}
		c.Uses[imap] = Uses{Vendors: true}
		return c
	}
	if err := open().Check(Production); err != nil || open().Dormant() {
		t.Fatalf("open: %v", err)
	}
	outlookOn := func() Config {
		c := open()
		c.OutlookOpen, c.MicrosoftClientID = true, "00000000-1111-2222-3333-444444444444"
		c.Uses[outlook] = Uses{Model: true}
		c.TestSubjects = []Subject{{Kind: outlook, Tenant: "t", Object: "o"}}
		return c
	}
	if err := outlookOn().Check(Production); err != nil {
		t.Fatalf("outlook on: %v", err)
	}
	staging := Closed()
	staging.TestSubjects = []Subject{{Kind: gmail, ID: "1"}, {Kind: imap, Host: "yahoo", ID: "a@yahoo.com"}}
	if err := staging.Check(Production); err != nil {
		t.Fatalf("staging: %v", err)
	}
	bad := map[string]func(c *Config){
		"a dormant image with a use open":         func(c *Config) { c.Open = false },
		"a kind missing":                          func(c *Config) { delete(c.Uses, imap) },
		"a kind more":                             func(c *Config) { c.Uses[contracts.MailboxForwarding] = Uses{} },
		"a kind swapped":                          func(c *Config) { delete(c.Uses, imap); c.Uses["pop3"] = Uses{} },
		"outlook's use open while it is off":      func(c *Config) { c.Uses[outlook] = Uses{DKIM: true} },
		"open without a determination":            func(c *Config) { c.Determination = nil },
		"open without Google's client":            func(c *Config) { c.GoogleClientID = "" },
		"a malformed client":                      func(c *Config) { c.GoogleClientID = "a b" },
		"a malformed determination date":          func(c *Config) { c.Determination[0].Date = "2027-13-01" },
		"a malformed determination hash":          func(c *Config) { c.Determination[0].SHA256 = strings.Repeat("AB", 32) },
		"outlook open in a closed image":          func(c *Config) { c.Open, c.OutlookOpen, c.Uses[gmail], c.Uses[imap] = false, true, Uses{}, Uses{} },
		"outlook open without Microsoft's client": func(c *Config) { c.OutlookOpen = true },
		"Microsoft's client before Outlook":       func(c *Config) { c.MicrosoftClientID = "m" },
		"a malformed Microsoft client":            func(c *Config) { c.OutlookOpen, c.MicrosoftClientID = true, "a\x00" },
		"a test subject malformed":                func(c *Config) { c.TestSubjects = []Subject{{Kind: gmail}} },
		"a test subject twice":                    func(c *Config) { c.TestSubjects = []Subject{{Kind: gmail, ID: "1"}, {Kind: gmail, ID: "1"}} },
		"an outlook test subject while it is off": func(c *Config) { c.TestSubjects = []Subject{{Kind: outlook, Tenant: "t", Object: "o"}} },
	}
	for name, change := range bad {
		c := open()
		change(&c)
		if err := c.Check(Production); !errors.Is(err, ErrConfig) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// The staging mode (ADR 0042, "Changed while building pull request 9,
// first half", item 13): a staging image may be open with no determination
// only with the mode compiled in, staging's provenance and storage, test
// subjects and every use closed; every other combination is refused, a
// production image's with the mode set, or open with no determination,
// whatever else it has.
func TestStagingModeCheck(t *testing.T) {
	staging := Image{StagingProvenance: true, StagingStorage: true}
	mode := func() Config {
		c := Closed()
		c.Open, c.StagingMode, c.GoogleClientID = true, true, "1234-abc.apps.googleusercontent.com"
		c.TestSubjects = []Subject{{Kind: gmail, ID: "1"}, {Kind: imap, Host: "yahoo", ID: "a@yahoo.com"}}
		return c
	}
	if err := mode().Check(staging); err != nil {
		t.Fatalf("a staging image in staging mode: %v", err)
	}
	// A dormant staging image without the mode, as staging images compile
	// by default, passes too, and so does an open one with a determination.
	if err := Closed().Check(staging); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		img    Image
		change func(c *Config)
	}{
		"the mode in a production image":        {Production, func(*Config) {}},
		"the mode with production's provenance": {Image{StagingStorage: true}, func(*Config) {}},
		"the mode with production's storage":    {Image{StagingProvenance: true}, func(*Config) {}},
		"the mode without test subjects":        {staging, func(c *Config) { c.TestSubjects = nil }},
		"the mode with the model open":          {staging, func(c *Config) { c.Uses[gmail] = Uses{Model: true} }},
		"the mode with vendors open":            {staging, func(c *Config) { c.Uses[imap] = Uses{Vendors: true} }},
		"the mode with DKIM approved":           {staging, func(c *Config) { c.Uses[gmail] = Uses{DKIM: true} }},
		"the mode with a determination": {staging, func(c *Config) {
			c.Determination = []Determination{{Date: "2027-01-15", SHA256: strings.Repeat("ab", 32)}}
		}},
		"the mode in a dormant image":           {staging, func(c *Config) { c.Open = false }},
		"open with no determination, no mode":   {staging, func(c *Config) { c.StagingMode = false }},
		"production open with no determination": {Production, func(c *Config) { c.StagingMode = false }},
		"the mode without Google's client":      {staging, func(c *Config) { c.GoogleClientID = "" }},
	} {
		c := mode()
		tc.change(&c)
		if err := c.Check(tc.img); !errors.Is(err, ErrConfig) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// The image's arguments, as nix/eif.nix writes them with builtins.toJSON,
// read back strictly; anything else is refused.
func TestParseArguments(t *testing.T) {
	uses, err := ParseUses(`{"gmail":{"dkim":false,"model":false,"vendors":false},"imap":{"dkim":false,"model":false,"vendors":true},"outlook":{"dkim":false,"model":false,"vendors":false}}`)
	if err != nil || len(uses) != 3 || uses[imap] != (Uses{Vendors: true}) || uses[gmail] != (Uses{}) {
		t.Fatalf("%v %v", uses, err)
	}
	for _, bad := range []string{
		``, `null x`, `[]`, `{"gmail":{"model":false,"vendors":false}}`, `{"gmail":{"model":false,"vendors":false,"dkim":false,"push":true}}`,
		`{"pop3":{"model":false,"vendors":false,"dkim":false}}`, `{"gmail":{"model":"no","vendors":false,"dkim":false}}`,
		`{"gmail":{"model":false,"vendors":false,"DKIM":false}}`, `{} {}`,
	} {
		if u, err := ParseUses(bad); err == nil {
			t.Errorf("%q read as %v", bad, u)
		}
	}
	d, err := ParseDetermination(`[{"date":"2027-01-15","sha256":"` + strings.Repeat("0", 64) + `"}]`)
	if err != nil || len(d) != 1 || d[0].Date != "2027-01-15" {
		t.Fatalf("%v %v", d, err)
	}
	for _, bad := range []string{`{}`, `[{"date":"x","sha":"y"}]`, `[] []`} {
		if d, err := ParseDetermination(bad); err == nil {
			t.Errorf("%q read as %v", bad, d)
		}
	}
	s, err := ParseTestSubjects(`["gmail:1","imap:yahoo:a@yahoo.com"]`)
	if err != nil || len(s) != 2 || s[1].Host != "yahoo" {
		t.Fatalf("%v %v", s, err)
	}
	for _, bad := range []string{`["gmail:"]`, `[1]`, `"gmail:1"`} {
		if s, err := ParseTestSubjects(bad); err == nil {
			t.Errorf("%q read as %v", bad, s)
		}
	}
}

// Root is the parent of a listing's top folders (F11 of the review of #310).
func TestTheListingsRoot(t *testing.T) {
	l := FolderList{Folders: []Folder{{ID: "a", Parent: "a-parent"}, {ID: "top", Parent: "root", Top: true}}}
	if l.Root() != "root" || (FolderList{Folders: []Folder{{ID: "a"}}}).Root() != "" {
		t.Fatalf("root %q", l.Root())
	}
}
