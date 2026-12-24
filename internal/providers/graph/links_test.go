package graph

import (
	"strings"
	"testing"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/graph/graphtest"
)

const folder = "AQMkADNkNAAAgEMAAAA="

// T140: a delta's continuations, bound to their folder: both documented
// forms followed, in the canonical form; everything else refused.
func TestBindDelta(t *testing.T) {
	ok := map[string]string{
		// The documented examples' forms (delta-query-messages).
		"https://graph.microsoft.com/v1.0/me/mailfolders('" + folder + "')/messages/delta?$skiptoken=GwcBoTmPuoTQWfcsAbkYM": "https://graph.microsoft.com/v1.0/me/mailFolders('" + folder + "')/messages/delta?$skiptoken=GwcBoTmPuoTQWfcsAbkYM",
		"https://graph.microsoft.com/v1.0/me/mailFolders/" + folder + "/messages/delta?$deltatoken=P4lmXpj_37r--Jgi8":       "https://graph.microsoft.com/v1.0/me/mailFolders/" + folder + "/messages/delta?$deltatoken=P4lmXpj_37r--Jgi8",
		"https://graph.microsoft.com/v1.0/me/mailFolders/" + folder + "/messages/delta?$skiptoken=EPuhZ-r3EBfs":             "https://graph.microsoft.com/v1.0/me/mailFolders/" + folder + "/messages/delta?$skiptoken=EPuhZ-r3EBfs",
		// Percent-encoded: the key, the quotes, the id, the $select's commas.
		"https://graph.microsoft.com/v1.0/me/mailFolders(%27AQMkADNkNAAAgEMAAAA%3D%27)/messages/delta?%24deltatoken=a%2Bb&%24select=id%2CreceivedDateTime%2CparentFolderId": "https://graph.microsoft.com/v1.0/me/mailFolders('" + folder + "')/messages/delta?$deltatoken=a%2Bb&$select=id,receivedDateTime,parentFolderId",
		"https://graph.microsoft.com/v1.0/me/mailFolders/" + folder + "/messages/delta?$select=id,receivedDateTime,parentFolderId&$skiptoken=a.b":                           "https://graph.microsoft.com/v1.0/me/mailFolders/" + folder + "/messages/delta?$skiptoken=a.b&$select=id,receivedDateTime,parentFolderId",
	}
	for in, want := range ok {
		got, r, err := bindDelta(in, folder)
		if err != nil || got != want {
			t.Errorf("%s:\n got %q %v\nwant %q", in, got, err, want)
			continue
		}
		if again, _, err := bindDelta(got, folder); err != nil || again != got {
			t.Errorf("the canonical form does not bind to itself: %q %v", again, err)
		}
		if u := r.url(); "https://"+u.Host+u.EscapedPath()+"?"+u.RawQuery != got {
			t.Errorf("the request is not the canonical link: %v", u)
		}
	}
	base := "https://graph.microsoft.com/v1.0/me/mailFolders('" + folder + "')/messages/delta"
	refused := []string{
		"",
		base,
		base + "?",
		base + "?$skiptoken=",
		strings.Replace(base, folder, "AQMkOther=", 1) + "?$skiptoken=a",                                             // another folder
		strings.Replace(base, "/me/", "/users/someone/", 1) + "?$skiptoken=a",                                        // another user
		strings.Replace(base, "/me/", "/me/me/", 1) + "?$skiptoken=a",                                                // another path
		strings.Replace(base, "/messages/delta", "/childFolders", 1) + "?$skiptoken=a",                               // another operation
		strings.Replace(base, "/messages/delta", "/messages/delta/x", 1) + "?$skiptoken=a",                           // more path
		strings.Replace(base, "https://", "http://", 1) + "?$skiptoken=a",                                            // another scheme
		strings.Replace(base, "graph.microsoft.com", "graph.microsoft.com.evil.example", 1) + "?$skiptoken=a",        // another host
		strings.Replace(base, "graph.microsoft.com", "graph.microsoft.com:8443", 1) + "?$skiptoken=a",                // a port
		strings.Replace(base, "graph.microsoft.com", "user@graph.microsoft.com", 1) + "?$skiptoken=a",                // userinfo
		strings.Replace(base, "https://graph.microsoft.com", "https://evil.example@graph.microsoft.com", 1) + "?x=a", // userinfo, another
		strings.Replace(base, "/v1.0/", "/beta/", 1) + "?$skiptoken=a",                                               // another version
		strings.Replace(base, "mailFolders", "MAILFOLDERS", 1) + "?$skiptoken=a",                                     // an undocumented spelling
		strings.Replace(base, "messages/delta", "Messages/Delta", 1) + "?$skiptoken=a",
		base + "?$skiptoken=a&$deltatoken=b",                                                          // two positions
		base + "?$skiptoken=a&$skiptoken=b",                                                           // a parameter twice
		base + "?$skiptoken=a&%24skiptoken=b",                                                         // a parameter twice, once encoded
		base + "?$skiptoken=a&$top=5",                                                                 // an extra parameter
		base + "?$skiptoken=a&$filter=receivedDateTime",                                               // a filter
		base + "?$skiptoken=a&$select=id",                                                             // a $select the request did not send
		base + "?$skiptoken=a&changeType=created",                                                     // a change type
		base + "?$skiptoken=a#frag",                                                                   // a fragment
		base + "?$skiptoken=a%zz",                                                                     // a broken escape
		base + "?$skiptoken=a\"b",                                                                     // a quote in the token
		base + "?skiptoken",                                                                           // no value
		base + "?$skiptoken=a b",                                                                      // a space
		base + "?$skiptoken=a+b",                                                                      // a plus, which the egress refuses
		base + "?$skiptoken=a%2",                                                                      // a short escape
		base + "?$skiptoken=a/b",                                                                      // a slash
		"https://graph.microsoft.com/v1.0/me/mailFolders/AQMk%2FX/messages/delta?$skiptoken=a",        // an encoded slash
		"https://graph.microsoft.com/v1.0/me/mailFolders/a/b/messages/delta?$skiptoken=a",             // a slash
		"https://graph.microsoft.com/v1.0/me/mailFolders('a/b')/messages/delta?$skiptoken=a",          // a slash in quotes
		"https://graph.microsoft.com/v1.0/me/mailFolders(" + folder + ")/messages/delta?$skiptoken=a", // no quotes
		"https://graph.microsoft.com/v1.0/me/mailFolders('" + folder + "/messages/delta?$skiptoken=a", // no closing
		"https://graph.microsoft.com/v1.0/me/mailFolders/%2E%2E/messages/delta?$skiptoken=a",          // dots
		"https://graph.microsoft.com/v1.0/me/mailFolders/" + folder + "%zz/messages/delta?$skiptoken=a",
		"https://graph.microsoft.com/v1.0/me/mailFolders('" + folder + "%zz')/messages/delta?$skiptoken=a",
		base + "?$skiptoken=" + strings.Repeat("a", providers.MaxLinkBytes), // too long
	}
	for _, in := range refused {
		if got, _, err := bindDelta(in, folder); !isFailure(err, providers.ErrContinuationRefused) {
			t.Errorf("accepted %q as %q", in, got)
		}
	}
}

// The folder listings' continuations (ADR 0042, "Continuations", as amended
// while building pull request 2).
func TestBindFolders(t *testing.T) {
	ok := []struct{ link, parent, query string }{
		{"https://graph.microsoft.com/v1.0/me/mailFolders?%24skip=10&%24top=100&includeHiddenFolders=false", "", "includeHiddenFolders=false&$top=100&$skip=10"},
		{"https://graph.microsoft.com/v1.0/me/mailFolders?$skip=999999999", "", "includeHiddenFolders=false&$top=100&$skip=999999999"},
		{"https://graph.microsoft.com/v1.0/me/mailFolders?$skiptoken=abc", "", "includeHiddenFolders=false&$top=100&$skiptoken=abc"},
		{"https://graph.microsoft.com/v1.0/me/mailFolders/AQMkADNkNAAAgEMAAAA%3D/childFolders?$skip=3&$top=100", folder, "includeHiddenFolders=false&$top=100&$skip=3"},
	}
	for _, c := range ok {
		r, err := bindFolders(c.link, c.parent)
		if err != nil || r.rawQuery != c.query {
			t.Errorf("%s: %q %v", c.link, r.rawQuery, err)
		}
	}
	root := "https://graph.microsoft.com/v1.0/me/mailFolders"
	child := "https://graph.microsoft.com/v1.0/me/mailFolders/" + folder + "/childFolders"
	refused := []struct{ link, parent string }{
		{root, ""},
		{root + "?$top=100", ""},                          // no position
		{root + "?$skip=1234567890", ""},                  // ten digits
		{root + "?$skip=-1", ""},                          // not a plain decimal
		{root + "?$skip=1e3", ""},                         // not a plain decimal
		{root + "?$skip=1&$skiptoken=a", ""},              // two positions
		{root + "?$skip=1&$skip=2", ""},                   // twice
		{root + "?$skip=1&$top=10", ""},                   // another $top
		{root + "?$skip=1&includeHiddenFolders=true", ""}, // hidden folders
		{root + "?$skip=1&$select=id", ""},                // a $select the request did not send
		{root + "?$skip=1&$filter=x", ""},                 // anything else
		{root + "?$skiptoken=a\"", ""},                    // a quote
		{child + "?$skip=1", ""},                          // another listing
		{root + "?$skip=1", folder},                       // another listing
		{strings.Replace(child, folder, "AQMkOther=", 1) + "?$skip=1", folder},                             // another folder
		{strings.Replace(child, "childFolders", "messages", 1) + "?$skip=1", folder},                       // another operation
		{strings.Replace(child, "/me/", "/users/x/", 1) + "?$skip=1", folder},                              // another user
		{"https://graph.microsoft.com/v1.0/me/mailFolders('" + folder + "')/childFolders?$skip=1", folder}, // the quoted form
		{"https://graph.microsoft.com/v1.0/me/mailFolders/%zz/childFolders?$skip=1", folder},
		{"http://graph.microsoft.com/v1.0/me/mailFolders?$skip=1", ""},
		{"https://graph.microsoft.com:443/v1.0/me/mailFolders?$skip=1", ""},
		{root + "?$skip=1#x", ""},
		{"https://graph.microsoft.com/v1.0/me/mailfolders?$skip=1", ""},                                 // an undocumented spelling
		{"https://graph.microsoft.com/v1.0/me/mailFolders/" + folder + "/childfolders?$skip=1", folder}, // an undocumented spelling
		{root + "?$skiptoken=" + strings.Repeat("a", providers.MaxLinkBytes), ""},
	}
	for _, c := range refused {
		if r, err := bindFolders(c.link, c.parent); !isFailure(err, providers.ErrContinuationRefused) {
			t.Errorf("accepted %q (%q) as %+v", c.link, c.parent, r)
		}
	}
}

// T140: the played server's continuations in either form are followed, in
// the canonical form; a continuation bent to another folder, another user,
// another host or an extra parameter is refused before anything is sent,
// whether the server answers it or the engine hands it back; and every
// request that names or returns a message asks for immutable ids.
func TestT140Transcripts(t *testing.T) {
	for _, form := range []graphtest.Form{graphtest.FormQuoted, graphtest.FormPlain} {
		r := newRig(t)
		r.srv.SetLinkForm(form)
		inbox := r.scope("inbox")
		for i := range 120 {
			r.deliver("inbox", i)
		}
		cs, head := r.drain(r.s, inbox, providers.Position{})
		if len(cs) != 120 || !strings.HasPrefix(head.Link, "https://graph.microsoft.com/v1.0/me/mailFolders") {
			t.Fatalf("form %d: %d changes, head %q", form, len(cs), head.Link)
		}
		o := r.deliver("inbox", 999)
		live, _ := r.drain(r.s, inbox, head)
		if len(find(live, o)) != 1 {
			t.Fatalf("form %d: the deltaLink followed: %+v", form, live)
		}
		if _, err := r.s.Raw(bg, o, make([]byte, 1<<16)); err != nil {
			t.Fatal(err)
		}
		r.evidence(r.s, o)
		for _, q := range r.srv.Log() {
			switch q.Op {
			case graphtest.OpDelta, graphtest.OpMessage, graphtest.OpValue:
				if !q.ImmutableID || !q.Authorized {
					t.Fatalf("form %d: %+v", form, q)
				}
			}
		}
	}

	bend := map[string]func(string) string{
		"another folder":  func(v string) string { return strings.Replace(v, "AQMk-inbox==", "AQMk-archive==", 1) },
		"another user":    func(v string) string { return strings.Replace(v, "/v1.0/me/", "/v1.0/users/someone/", 1) },
		"another host":    func(v string) string { return strings.Replace(v, "graph.microsoft.com", "graph.example", 1) },
		"extra parameter": func(v string) string { return v + "&$top=1000" },
	}
	for name, f := range bend {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			inbox := r.scope("inbox")
			for i := range 120 {
				r.deliver("inbox", i)
			}
			good, err := r.s.Live(bg, providers.LiveRequest{Scope: inbox})
			if err != nil {
				t.Fatal(err)
			}
			r.srv.RewriteLinks(f)
			before := r.srv.Count(graphtest.OpDelta)
			if _, err := r.s.Live(bg, providers.LiveRequest{Scope: inbox}); !isFailure(err, providers.ErrContinuationRefused) {
				t.Fatalf("a bent nextLink returned: %v", err)
			}
			if r.srv.Count(graphtest.OpDelta) != before+1 {
				t.Fatal("a bent nextLink was followed")
			}
			// A stored continuation bent the same way: refused, nothing sent.
			before = r.srv.Requests()
			if _, err := r.s.Live(bg, providers.LiveRequest{Scope: inbox, From: providers.Position{Link: f(good.Next.Link)}}); err == nil {
				t.Fatal("a bent stored continuation followed")
			}
			if r.srv.Requests() != before {
				t.Fatal("a request sent for a bent stored continuation")
			}
		})
	}
	// A continuation of one folder handed back for another: refused.
	r := newRig(t)
	h := r.head(r.scope("inbox"))
	before := r.srv.Requests()
	if _, err := r.s.Live(bg, providers.LiveRequest{Scope: r.scope("archive"), From: h}); !isFailure(err, providers.ErrContinuationRefused) || r.srv.Requests() != before {
		t.Fatalf("another folder's continuation: %v", err)
	}
	// A position of another kind: invalid, nothing sent.
	if _, err := r.s.Live(bg, providers.LiveRequest{Scope: r.scope("inbox"), From: providers.Position{HistoryID: 7}}); !isFailure(err, providers.ErrInvalid) || r.srv.Requests() != before {
		t.Fatalf("a Gmail position: %v", err)
	}
}

// A folder listing's continuation bent: the listing stops, nothing is
// followed, and the list is incomplete.
func TestT140FolderContinuations(t *testing.T) {
	r := newRig(t)
	r.srv.SetFolderPage(2)
	r.srv.RewriteLinks(func(v string) string { return v + "&$select=id" })
	l := r.folders(r.s)
	if l.Complete || r.srv.Count(graphtest.OpFolders) != 1 {
		t.Fatalf("complete %v after %d root pages", l.Complete, r.srv.Count(graphtest.OpFolders))
	}
}

// FuzzBindDelta: whatever is accepted is a link under /v1.0/me/ of the
// folder, within its bounds, whose canonical form binds to itself.
func FuzzBindDelta(f *testing.F) {
	f.Add("https://graph.microsoft.com/v1.0/me/mailfolders('" + folder + "')/messages/delta?$skiptoken=a")
	f.Add("https://graph.microsoft.com/v1.0/me/mailFolders/" + folder + "/messages/delta?%24deltatoken=b&%24select=id%2CreceivedDateTime%2CparentFolderId")
	f.Add("https://graph.microsoft.com/v1.0/me/mailFolders(%27" + folder + "%27)/messages/delta?$skiptoken=a%2F")
	f.Fuzz(func(t *testing.T, link string) {
		got, r, err := bindDelta(link, folder)
		if err != nil {
			return
		}
		if (providers.Position{Link: got}).Check(contracts.MailboxOutlook) != nil {
			t.Fatalf("out of bounds: %q", got)
		}
		if u := r.url(); u.Host != Host || u.User != nil || u.Fragment != "" || !strings.HasPrefix(u.Path, "/v1.0/me/mailFolders") {
			t.Fatalf("a request off its origin: %v", u)
		}
		if again, _, err := bindDelta(got, folder); err != nil || again != got {
			t.Fatalf("not canonical: %q -> %q %v", got, again, err)
		}
	})
}
