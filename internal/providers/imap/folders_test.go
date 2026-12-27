package imap

import (
	"strconv"
	"strings"
	"testing"

	"github.com/emersion/go-imap/v2"

	"github.com/permaily-org/permaily/internal/providers"
)

func pinned() Host {
	h := playedHost()
	h.SpecialUse = false
	h.Pinned = map[string][]string{`\Junk`: {"Spam"}, `\Trash`: {"Bin"}, `\Sent`: {"Sent"}, `\Drafts`: {"Entwürfe"}}
	return h
}

// The precedence table: exclusion wins, children follow their parents,
// folders never read are not, and what cannot be placed is unknown.
func TestClassify(t *testing.T) {
	data := []listed{
		{name: "INBOX", delim: "/"},
		{name: "Junk", delim: "/", roles: []string{`\Junk`}},
		{name: "Junk/Sub", delim: "/"},
		{name: "All Mail", delim: "/", roles: []string{`\All`}},
		{name: "Starred", delim: "/", roles: []string{`\Flagged`}},
		{name: "Holder", delim: "/", roles: []string{`\Noselect`}},
		{name: "Ghost", delim: "/", roles: []string{`\NonExistent`}},
		{name: "Trash", delim: "/", roles: []string{`\Trash`, `\Noselect`}},
		{name: "Work", delim: "/"},
		{name: "Work/2026", delim: "/"},
		{name: "Archive", delim: "/", roles: []string{`\Archive`}},
		{name: "Flat", delim: ""},
		{name: "bad\x01name", delim: "/"},
		{name: "Work", delim: "/"},
	}
	l := classify(data, playedHost(), true)
	if l.Complete {
		t.Fatal("a name that cannot name an occurrence left the listing complete")
	}
	for name, want := range map[string]providers.Class{
		"INBOX": providers.ClassIncluded, "Junk": providers.ClassExcluded, "Junk/Sub": providers.ClassExcluded,
		"All Mail": providers.ClassNotRead, "Starred": providers.ClassNotRead, "Holder": providers.ClassNotRead,
		"Ghost": providers.ClassNotRead, "Trash": providers.ClassExcluded, "Work/2026": providers.ClassIncluded,
		"Archive": providers.ClassIncluded, "Flat": providers.ClassIncluded, "bad\x01name": providers.ClassUnknown,
	} {
		if got := l.ClassOf(name); got != want {
			t.Errorf("%q: %v, want %v", name, got, want)
		}
	}
	if len(l.Folders) != 12 {
		t.Fatalf("%d folders: a name listed twice is one", len(l.Folders))
	}

	// Without SPECIAL-USE attributes the pinned names decide, after
	// decoding, and the attributes a host sends anyway are not read.
	l = classify([]listed{
		{name: "INBOX", delim: "."}, {name: "Spam", delim: "."}, {name: "Spam.Old", delim: "."},
		{name: "Entwürfe", delim: "."}, {name: "Entw&APw-rfe", delim: "."}, {name: "Junk", delim: ".", roles: []string{`\Junk`}},
	}, pinned(), false)
	for name, want := range map[string]providers.Class{
		"Spam": providers.ClassExcluded, "Spam.Old": providers.ClassExcluded, "Entwürfe": providers.ClassExcluded,
		"Entw&APw-rfe": providers.ClassIncluded, "Junk": providers.ClassIncluded,
	} {
		if got := l.ClassOf(name); got != want {
			t.Errorf("pinned %q: %v, want %v", name, got, want)
		}
	}
	// SPECIAL-USE offered but no folder carrying an attribute: the pinned
	// names, as without it.
	if l := classify([]listed{{name: "INBOX"}, {name: "Spam"}}, pinned(), true); l.ClassOf("Spam") != providers.ClassExcluded {
		t.Fatalf("attributes offered and absent: %+v", l)
	}
	// Neither: nothing but INBOX is read.
	h := playedHost()
	if l := classify([]listed{{name: "INBOX"}, {name: "Spam"}}, h, false); l.ClassOf("Spam") != providers.ClassUnknown || l.ClassOf("INBOX") != providers.ClassIncluded {
		t.Fatalf("no roles: %+v", l)
	}
}

// Past MaxFolders or MaxFolderDepth the listing is incomplete, and a
// folder whose parent it may have left out is unknown.
func TestClassifyBounds(t *testing.T) {
	var data []listed
	for i := range providers.MaxFolders + 1 {
		data = append(data, listed{name: "F" + strconv.Itoa(1000+i), delim: "/"})
	}
	data = append(data, listed{name: "F1000/child", delim: "/"})
	l := classify(data, playedHost(), true)
	if l.Complete || len(l.Folders) != providers.MaxFolders {
		t.Fatalf("%d folders, complete %v", len(l.Folders), l.Complete)
	}
	deep := strings.Repeat("d/", providers.MaxFolderDepth) + "d"
	l = classify([]listed{{name: "INBOX", delim: "/"}, {name: "Junk", delim: "/", roles: []string{`\Junk`}}, {name: deep, delim: "/"}, {name: "Orphan/child", delim: "/"}}, playedHost(), true)
	if l.Complete || l.ClassOf(deep) != providers.ClassUnknown || l.ClassOf("Orphan/child") != providers.ClassUnknown {
		t.Fatalf("too deep: %+v", l)
	}
	// Complete, a parent missing is no parent at all.
	l = classify([]listed{{name: "INBOX", delim: "/"}, {name: "Junk", delim: "/", roles: []string{`\Junk`}}, {name: "Orphan/child", delim: "/"}}, playedHost(), true)
	if !l.Complete || l.ClassOf("Orphan/child") != providers.ClassIncluded {
		t.Fatalf("an orphan: %+v", l)
	}
}

func TestFromList(t *testing.T) {
	got := fromList([]*imap.ListData{
		{Mailbox: "INBOX", Delim: '/', Attrs: []imap.MailboxAttr{`\HasNoChildren`}},
		{Mailbox: "Junk", Delim: '/', Attrs: []imap.MailboxAttr{`\junk`, `\Marked`}},
		{Mailbox: "Flat", Attrs: []imap.MailboxAttr{`\NOSELECT`}},
	})
	if len(got) != 3 || got[0].delim != "/" || len(got[0].roles) != 0 || got[1].roles[0] != `\Junk` || len(got[1].roles) != 1 ||
		got[2].delim != "" || got[2].roles[0] != `\Noselect` {
		t.Fatalf("%+v", got)
	}
}

// The closed list: nine candidates, none verified, so none offered; a
// verified host is offered only with its matrix's roles readable.
func TestTheClosedList(t *testing.T) {
	c := Candidates()
	if len(c) != 9 {
		t.Fatalf("%d candidates", len(c))
	}
	domains := map[string]bool{}
	for _, h := range c {
		domains[h.FailureDomain] = true
		if h.VerifiedOn != "" || !idShape(h.ID) || !hostShape(h.Name) || h.AppPasswords != "" {
			t.Errorf("%+v", h)
		}
	}
	if len(domains) != 6 {
		t.Fatalf("%d failure domains", len(domains))
	}
	if hosts := New(Config{}).Hosts(); len(hosts) != 0 {
		t.Fatalf("the image offers %+v before any evidence", hosts)
	}
	if caps := New(Config{}).Capabilities(); caps.CondStore || !caps.NotFoundIsEvidence || caps.WellKnownIsEvidence {
		t.Fatalf("%+v", caps)
	}
	c[0].Pinned = map[string][]string{`\Junk`: {"x"}}
	if Candidates()[0].Pinned != nil {
		t.Fatal("a candidate changed through its copy")
	}
	ok := playedHost()
	ok.CondStore = true
	noPage, noDate, noRoles, badID, badName := ok, ok, ok, ok, ok
	noPage.AppPasswords, noDate.VerifiedOn, noRoles.SpecialUse, badID.ID, badName.Name = "", "", false, "Bad", "a..b"
	noPage.ID, noDate.ID, noRoles.ID, badName.ID = "no-page", "no-date", "no-roles", "bad-name"
	a := New(Config{Hosts: []Host{ok, ok, noPage, noDate, noRoles, badID, badName}})
	if hosts := a.Hosts(); len(hosts) != 1 || hosts[0].ID != "played" || hosts[0].Host != "imap.played.test" {
		t.Fatalf("%+v", hosts)
	}
	if !a.Capabilities().CondStore {
		t.Fatal("every host offered has CONDSTORE")
	}
	for _, v := range []string{"", "-a.b", "a.b-", "A.b", strings.Repeat("a", 64) + ".b", ".a", "a.", "a_b"} {
		if hostShape(v) {
			t.Errorf("host %q", v)
		}
	}
	for _, v := range []string{"", "A", strings.Repeat("a", 33), "a b"} {
		if idShape(v) {
			t.Errorf("id %q", v)
		}
	}
}
