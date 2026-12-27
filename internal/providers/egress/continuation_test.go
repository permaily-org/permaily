package egress

import (
	"context"
	"errors"
	"net/http"
	"testing"
)

// T140, this package's half (G6): a delta's nextLink and deltaLink in the
// `mailFolders('<id>')/messages/delta` form for the cursor's folder are
// followed; the same template naming another folder, another user, or with
// an extra query parameter is refused before connecting.
func TestT140ContinuationsAreBoundToTheirCursor(t *testing.T) {
	p := policy(t, true)
	w := newWorld(t, p)
	tr := p.Transport(w.cfg)
	const folder = "AAMkAGI2THVSAAA="
	delta := Cursor{Listing: MessagesDelta, Folder: folder}
	selected := Cursor{Listing: MessagesDelta, Folder: folder, Select: "id,receivedDateTime,parentFolderId"}
	children := Cursor{Listing: ChildFolderListing, Folder: folder}
	top := Cursor{Listing: FolderListing}
	// A listing's first request as Microsoft documents its paging, and as
	// the spike's graphsim answers it: `$top`, `includeHiddenFolders`, `$select`.
	paged := Cursor{Listing: FolderListing, Top: "10", IncludeHiddenFolders: "true", Select: "id,displayName,parentFolderId"}
	pagedChildren := Cursor{Listing: ChildFolderListing, Folder: folder, Top: "200", IncludeHiddenFolders: "false"}

	for _, c := range []struct {
		link   string
		cursor Cursor
		want   string
	}{
		{"https://graph.microsoft.com/v1.0/me/mailFolders('AAMkAGI2THVSAAA=')/messages/delta?$skiptoken=abc-_123", delta,
			"https://graph.microsoft.com/v1.0/me/mailFolders('AAMkAGI2THVSAAA=')/messages/delta?$skiptoken=abc-_123"},
		{"https://graph.microsoft.com/v1.0/me/mailFolders('AAMkAGI2THVSAAA=')/messages/delta?$deltatoken=xyz", delta,
			"https://graph.microsoft.com/v1.0/me/mailFolders('AAMkAGI2THVSAAA=')/messages/delta?$deltatoken=xyz"},
		{"https://graph.microsoft.com/v1.0/me/mailFolders(%27AAMkAGI2THVSAAA%3D%27)/messages/delta?%24deltatoken=xyz", delta,
			"https://graph.microsoft.com/v1.0/me/mailFolders('AAMkAGI2THVSAAA=')/messages/delta?%24deltatoken=xyz"},
		{"https://graph.microsoft.com/v1.0/me/mailFolders/AAMkAGI2THVSAAA%3D/messages/delta?$deltatoken=xyz", delta,
			"https://graph.microsoft.com/v1.0/me/mailFolders/AAMkAGI2THVSAAA=/messages/delta?$deltatoken=xyz"},
		{"https://graph.microsoft.com/v1.0/me/mailFolders('AAMkAGI2THVSAAA=')/messages/delta?$skiptoken=a&$select=id,receivedDateTime,parentFolderId", selected,
			"https://graph.microsoft.com/v1.0/me/mailFolders('AAMkAGI2THVSAAA=')/messages/delta?$skiptoken=a&$select=id,receivedDateTime,parentFolderId"},
		{"https://graph.microsoft.com/v1.0/me/mailFolders('AAMkAGI2THVSAAA=')/messages/delta?$skiptoken=a", selected,
			"https://graph.microsoft.com/v1.0/me/mailFolders('AAMkAGI2THVSAAA=')/messages/delta?$skiptoken=a"},
		{"https://graph.microsoft.com/v1.0/me/mailFolders/AAMkAGI2THVSAAA=/childFolders?$skiptoken=a", children,
			"https://graph.microsoft.com/v1.0/me/mailFolders/AAMkAGI2THVSAAA=/childFolders?$skiptoken=a"},
		{"https://graph.microsoft.com/v1.0/me/mailFolders?$skiptoken=a", top,
			"https://graph.microsoft.com/v1.0/me/mailFolders?$skiptoken=a"},
		// Microsoft's lowercase spelling of a delta's links, as its own
		// examples show them, rebuilt in the canonical one (amended
		// 2026-12-24, pull request 5).
		{"https://graph.microsoft.com/v1.0/me/mailfolders('AAMkAGI2THVSAAA=')/messages/delta?$skiptoken=GwcBoTmPuoTQWfcsAbkYM", delta,
			"https://graph.microsoft.com/v1.0/me/mailFolders('AAMkAGI2THVSAAA=')/messages/delta?$skiptoken=GwcBoTmPuoTQWfcsAbkYM"},
		{"https://graph.microsoft.com/v1.0/me/mailfolders('AAMkAGI2THVSAAA=')/messages/delta?$deltatoken=GwcBoTmPuoGNlgXgF1nyUNMXY&$select=id,receivedDateTime,parentFolderId", selected,
			"https://graph.microsoft.com/v1.0/me/mailFolders('AAMkAGI2THVSAAA=')/messages/delta?$deltatoken=GwcBoTmPuoGNlgXgF1nyUNMXY&$select=id,receivedDateTime,parentFolderId"},
		{"https://graph.microsoft.com/v1.0/me/mailfolders/AAMkAGI2THVSAAA=/messages/delta?$skiptoken=a", delta,
			"https://graph.microsoft.com/v1.0/me/mailFolders/AAMkAGI2THVSAAA=/messages/delta?$skiptoken=a"},
		// Folder listings paged as Microsoft documents (amended 2026-12-24).
		{"https://graph.microsoft.com/v1.0/me/mailFolders?%24skip=10", top,
			"https://graph.microsoft.com/v1.0/me/mailFolders?%24skip=10"},
		{"https://graph.microsoft.com/v1.0/me/mailFolders?%24skip=10&%24top=10&includeHiddenFolders=true", paged,
			"https://graph.microsoft.com/v1.0/me/mailFolders?%24skip=10&%24top=10&includeHiddenFolders=true"},
		{"https://graph.microsoft.com/v1.0/me/mailFolders?$top=10&$skip=999999999&$select=id%2CdisplayName%2CparentFolderId", paged,
			"https://graph.microsoft.com/v1.0/me/mailFolders?$top=10&$skip=999999999&$select=id%2CdisplayName%2CparentFolderId"},
		{"https://graph.microsoft.com/v1.0/me/mailFolders?$skiptoken=a&includeHiddenFolders=true", paged,
			"https://graph.microsoft.com/v1.0/me/mailFolders?$skiptoken=a&includeHiddenFolders=true"},
		{"https://graph.microsoft.com/v1.0/me/mailFolders/AAMkAGI2THVSAAA=/childFolders?$top=200&$skip=0&includeHiddenFolders=false", pagedChildren,
			"https://graph.microsoft.com/v1.0/me/mailFolders/AAMkAGI2THVSAAA=/childFolders?$top=200&$skip=0&includeHiddenFolders=false"},
	} {
		u, err := p.Continuation(c.link, c.cursor)
		if err != nil || u.String() != c.want {
			t.Errorf("%s: %v, %v", c.link, u, err)
			continue
		}
		// Followed, it is sent as it was bound.
		before := len(w.site("graph.microsoft.com").got())
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, u.String(), nil)
		if _, _, err := roundTrip(tr.Bearer(token), req); err != nil {
			t.Errorf("following %s: %v", u, err)
			continue
		}
		got := w.site("graph.microsoft.com").got()
		if len(got) != before+1 || "https://graph.microsoft.com"+got[before].URI != c.want {
			t.Errorf("%s reached the site as %+v", c.link, got[before:])
		}
	}

	refused := []struct {
		link   string
		cursor Cursor
	}{
		// Another folder, in every form.
		{"https://graph.microsoft.com/v1.0/me/mailFolders('AAMkOTHER')/messages/delta?$skiptoken=a", delta},
		{"https://graph.microsoft.com/v1.0/me/mailFolders/AAMkOTHER/messages/delta?$deltatoken=a", delta},
		{"https://graph.microsoft.com/v1.0/me/mailFolders('aamkagi2thvsaaa=')/messages/delta?$skiptoken=a", delta},
		{"https://graph.microsoft.com/v1.0/me/mailFolders/AAMkOTHER/childFolders?$skiptoken=a", children},
		{"https://graph.microsoft.com/v1.0/me/mailFolders('AAMkAGI2THVSAAA=')/messages/delta?$skiptoken=a", Cursor{Listing: MessagesDelta, Folder: "AAMkOTHER"}},
		// The lowercase spelling bound no less: another folder, another
		// user, an extra parameter; and only a delta's, never a listing's;
		// any other spelling refused.
		{"https://graph.microsoft.com/v1.0/me/mailfolders('AAMkOTHER')/messages/delta?$skiptoken=a", delta},
		{"https://graph.microsoft.com/v1.0/me/mailfolders/AAMkOTHER/messages/delta?$skiptoken=a", delta},
		{"https://graph.microsoft.com/v1.0/users/someone/mailfolders('AAMkAGI2THVSAAA=')/messages/delta?$skiptoken=a", delta},
		{"https://graph.microsoft.com/v1.0/me/mailfolders('AAMkAGI2THVSAAA=')/messages/delta?$skiptoken=a&$top=10", delta},
		{"https://graph.microsoft.com/v1.0/me/mailfolders?$skiptoken=a", top},
		{"https://graph.microsoft.com/v1.0/me/mailfolders/AAMkAGI2THVSAAA=/childFolders?$skiptoken=a", children},
		{"https://graph.microsoft.com/v1.0/me/MailFolders('AAMkAGI2THVSAAA=')/messages/delta?$skiptoken=a", delta},
		{"https://graph.microsoft.com/v1.0/me/MAILFOLDERS('AAMkAGI2THVSAAA=')/messages/delta?$skiptoken=a", delta},
		{"https://graph.microsoft.com/v1.0/me/mailfolders('AAMkAGI2THVSAAA=')/Messages/Delta?$skiptoken=a", delta},
		{"https://graph.microsoft.com/v1.0/me/mailfoldersX('AAMkAGI2THVSAAA=')/messages/delta?$skiptoken=a", delta},
		// Another user, another version, another operation.
		{"https://graph.microsoft.com/v1.0/users/someone@example.com/mailFolders('AAMkAGI2THVSAAA=')/messages/delta?$skiptoken=a", delta},
		{"https://graph.microsoft.com/v1.0/users/AAMk/mailFolders/AAMkAGI2THVSAAA=/messages/delta?$skiptoken=a", delta},
		{"https://graph.microsoft.com/beta/me/mailFolders('AAMkAGI2THVSAAA=')/messages/delta?$skiptoken=a", delta},
		{"https://graph.microsoft.com/v1.0/me/mailFolders/AAMkAGI2THVSAAA=/childFolders?$skiptoken=a", delta},
		{"https://graph.microsoft.com/v1.0/me/mailFolders('AAMkAGI2THVSAAA=')/messages/delta?$skiptoken=a", children},
		{"https://graph.microsoft.com/v1.0/me/mailFolders('AAMkAGI2THVSAAA=')/messages/delta?$skiptoken=a", top},
		{"https://graph.microsoft.com/v1.0/me/mailFolders/AAMkAGI2THVSAAA=/messages?$skiptoken=a", delta},
		{"https://graph.microsoft.com/v1.0/me/mailFolders/AAMkAGI2THVSAAA=/messages/delta/x?$skiptoken=a", delta},
		{"https://graph.microsoft.com/v1.0/me/mailFolders/AAMkAGI2THVSAAA=/x/messages/delta?$skiptoken=a", delta},
		{"https://graph.microsoft.com/v1.0/me/mailFolders('AAMkAGI2THVSAAA=')/messages/delta/x?$skiptoken=a", delta},
		{"https://graph.microsoft.com/v1.0/me/mailFolders/delta?$skiptoken=a", top},
		{"https://graph.microsoft.com/v1.0/me/mailFolders?$skiptoken=a", Cursor{Listing: FolderListing, Folder: folder}},
		{"https://graph.microsoft.com/v1.0/me/mailFolders?$skiptoken=a", Cursor{Listing: Listing(9), Folder: folder}},
		// The folder's id decoded twice, unquoted wrong, or holding a slash.
		{"https://graph.microsoft.com/v1.0/me/mailFolders(%2527AAMkAGI2THVSAAA=%2527)/messages/delta?$skiptoken=a", delta},
		{"https://graph.microsoft.com/v1.0/me/mailFolders(AAMkAGI2THVSAAA=)/messages/delta?$skiptoken=a", delta},
		{"https://graph.microsoft.com/v1.0/me/mailFolders(')/messages/delta?$skiptoken=a", delta},
		{"https://graph.microsoft.com/v1.0/me/mailFolders('')/messages/delta?$skiptoken=a", delta},
		{"https://graph.microsoft.com/v1.0/me/mailFolders/AAMk%2FAGI/messages/delta?$skiptoken=a", Cursor{Listing: MessagesDelta, Folder: "AAMk/AGI"}},
		{"https://graph.microsoft.com/v1.0/me/mailFolders/%zz/messages/delta?$skiptoken=a", delta},
		{"https://graph.microsoft.com/v1.0/me/mailFolders/a/messages/delta?$skiptoken=a", Cursor{Listing: MessagesDelta, Folder: "a%41"}},
		{"https://graph.microsoft.com/v1.0/me/mailFolders/../messages/delta?$skiptoken=a", Cursor{Listing: MessagesDelta, Folder: ".."}},
		{"https://graph.microsoft.com/v1.0/me/mailFolders//messages/delta?$skiptoken=a", Cursor{Listing: MessagesDelta}},
		// An extra or a wrong query.
		{"https://graph.microsoft.com/v1.0/me/mailFolders('AAMkAGI2THVSAAA=')/messages/delta?$skiptoken=a&$top=10", delta},
		{"https://graph.microsoft.com/v1.0/me/mailFolders('AAMkAGI2THVSAAA=')/messages/delta?$skiptoken=a&$filter=x", delta},
		{"https://graph.microsoft.com/v1.0/me/mailFolders('AAMkAGI2THVSAAA=')/messages/delta?$skiptoken=a&$skiptoken=b", delta},
		{"https://graph.microsoft.com/v1.0/me/mailFolders('AAMkAGI2THVSAAA=')/messages/delta?$skiptoken=a&$deltatoken=b", delta},
		{"https://graph.microsoft.com/v1.0/me/mailFolders('AAMkAGI2THVSAAA=')/messages/delta?$select=id", delta},
		{"https://graph.microsoft.com/v1.0/me/mailFolders('AAMkAGI2THVSAAA=')/messages/delta?$skiptoken=a&$select=id", delta},
		{"https://graph.microsoft.com/v1.0/me/mailFolders('AAMkAGI2THVSAAA=')/messages/delta?$skiptoken=a&$select=id,body", selected},
		{"https://graph.microsoft.com/v1.0/me/mailFolders('AAMkAGI2THVSAAA=')/messages/delta?$skiptoken=a&$select=%zz", selected},
		{"https://graph.microsoft.com/v1.0/me/mailFolders('AAMkAGI2THVSAAA=')/messages/delta?$deltatoken=", delta},
		{"https://graph.microsoft.com/v1.0/me/mailFolders('AAMkAGI2THVSAAA=')/messages/delta?$deltatoken", delta},
		{"https://graph.microsoft.com/v1.0/me/mailFolders('AAMkAGI2THVSAAA=')/messages/delta", delta},
		{"https://graph.microsoft.com/v1.0/me/mailFolders('AAMkAGI2THVSAAA=')/messages/delta?$skiptoken=a+b", delta},
		{"https://graph.microsoft.com/v1.0/me/mailFolders('AAMkAGI2THVSAAA=')/messages/delta?$skiptoken=a%2", delta},
		{"https://graph.microsoft.com/v1.0/me/mailFolders('AAMkAGI2THVSAAA=')/messages/delta?%zz=a", delta},
		{"https://graph.microsoft.com/v1.0/me/mailFolders/AAMkAGI2THVSAAA=/childFolders?$deltatoken=a", children},
		{"https://graph.microsoft.com/v1.0/me/mailFolders?$deltatoken=a", top},
		// A folder listing's paging off what its request sent (amended
		// 2026-12-24): another or an unsent `$top`, `$select` or
		// `includeHiddenFolders`, a `$skip` that is not a plain decimal of at
		// most 9 digits, no position or two, a parameter twice, anything else.
		{"https://graph.microsoft.com/v1.0/me/mailFolders?$skip=10&$top=10", top},
		{"https://graph.microsoft.com/v1.0/me/mailFolders?$skip=10&$top=11", paged},
		{"https://graph.microsoft.com/v1.0/me/mailFolders?$skip=10&$top=%zz", paged},
		{"https://graph.microsoft.com/v1.0/me/mailFolders?$skip=10&includeHiddenFolders=true", top},
		{"https://graph.microsoft.com/v1.0/me/mailFolders?$skip=10&includeHiddenFolders=false", paged},
		{"https://graph.microsoft.com/v1.0/me/mailFolders?$skip=10&includeHiddenFolders=True", paged},
		{"https://graph.microsoft.com/v1.0/me/mailFolders?$skip=10&$select=id", paged},
		{"https://graph.microsoft.com/v1.0/me/mailFolders?$skip=1000000000", top},
		{"https://graph.microsoft.com/v1.0/me/mailFolders?$skip=-1", top},
		{"https://graph.microsoft.com/v1.0/me/mailFolders?$skip=1e3", top},
		{"https://graph.microsoft.com/v1.0/me/mailFolders?$skip=%31%30", top},
		{"https://graph.microsoft.com/v1.0/me/mailFolders?$skip=", top},
		{"https://graph.microsoft.com/v1.0/me/mailFolders?$top=10", paged},
		{"https://graph.microsoft.com/v1.0/me/mailFolders?$top=10&includeHiddenFolders=true", paged},
		{"https://graph.microsoft.com/v1.0/me/mailFolders?$skip=10&$skiptoken=a", paged},
		{"https://graph.microsoft.com/v1.0/me/mailFolders?$skip=10&$skip=20", top},
		{"https://graph.microsoft.com/v1.0/me/mailFolders?$skip=10&$top=10&$top=10", paged},
		{"https://graph.microsoft.com/v1.0/me/mailFolders?$skip=10&$filter=x", paged},
		{"https://graph.microsoft.com/v1.0/me/mailFolders?$skip=10&$count=true", paged},
		{"https://graph.microsoft.com/v1.0/me/mailFolders?$skip=10&$deltatoken=a", paged},
		{"https://graph.microsoft.com/v1.0/me/mailFolders/AAMkOTHER/childFolders?$skip=10&$top=200&includeHiddenFolders=false", pagedChildren},
		{"https://graph.microsoft.com/v1.0/users/x/mailFolders?$skip=10", top},
		{"https://graph.microsoft.com/v1.0/me/mailFolders/delta?$skip=10", top},
		// A delta does not change: no `$skip`, `$top` or
		// `includeHiddenFolders`, even when the cursor names them.
		{"https://graph.microsoft.com/v1.0/me/mailFolders('AAMkAGI2THVSAAA=')/messages/delta?$skip=10", delta},
		{"https://graph.microsoft.com/v1.0/me/mailFolders('AAMkAGI2THVSAAA=')/messages/delta?$skiptoken=a&$top=10",
			Cursor{Listing: MessagesDelta, Folder: folder, Top: "10"}},
		{"https://graph.microsoft.com/v1.0/me/mailFolders('AAMkAGI2THVSAAA=')/messages/delta?$skiptoken=a&includeHiddenFolders=true",
			Cursor{Listing: MessagesDelta, Folder: folder, IncludeHiddenFolders: "true"}},
		// Another host, port, scheme, userinfo or fragment.
		{"https://graph.microsoft.com.example.com/v1.0/me/mailFolders('AAMkAGI2THVSAAA=')/messages/delta?$skiptoken=a", delta},
		{"https://GRAPH.microsoft.com/v1.0/me/mailFolders('AAMkAGI2THVSAAA=')/messages/delta?$skiptoken=a", delta},
		{"https://graph.microsoft.com:443/v1.0/me/mailFolders('AAMkAGI2THVSAAA=')/messages/delta?$skiptoken=a", delta},
		{"http://graph.microsoft.com/v1.0/me/mailFolders('AAMkAGI2THVSAAA=')/messages/delta?$skiptoken=a", delta},
		{"https://u:p@graph.microsoft.com/v1.0/me/mailFolders('AAMkAGI2THVSAAA=')/messages/delta?$skiptoken=a", delta},
		{"https://graph.microsoft.com/v1.0/me/mailFolders('AAMkAGI2THVSAAA=')/messages/delta?$skiptoken=a#f", delta},
		{"//graph.microsoft.com/v1.0/me/mailFolders('AAMkAGI2THVSAAA=')/messages/delta?$skiptoken=a", delta},
		{"https:graph.microsoft.com", delta},
		{"https://graph.microsoft.com/%zz", delta},
		{"\x7f", delta},
	}
	for _, c := range refused {
		if u, err := p.Continuation(c.link, c.cursor); !errors.Is(err, ErrContinuation) {
			t.Errorf("%s for %+v: %v, %v", c.link, c.cursor, u, err)
		}
	}
	if n := len(w.site("graph.microsoft.com").got()); n != 16 {
		t.Fatalf("the site got %d requests, want the 16 bound ones", n)
	}
}
