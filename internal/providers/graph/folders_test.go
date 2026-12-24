package graph

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/graph/graphtest"
)

// T31: the excluded folders are found by their well-known names, by opaque
// id, renamed and localised, with their subtrees; a user folder that only
// looks like one is included; listings are followed through checked
// continuations; 201 folders are partial_folders.
func TestT31ExcludedFoldersByWellKnownLookups(t *testing.T) {
	srv := graphtest.NewLocalised(t, "es")
	r := rigOn(t, srv)
	junk, deleted, sent := srv.WellKnownID("junkemail"), srv.WellKnownID("deleteditems"), srv.WellKnownID("sentitems")
	srv.RenameFolder(junk, "Inbox")
	lookalike := srv.CreateFolder("inbox", "Junk Email")
	underJunk := srv.CreateFolder("junkemail", "Rules")
	deeper := srv.CreateFolder(underJunk, "More")
	underSent := srv.CreateFolder("sentitems", "Old")
	underDeleted := srv.CreateFolder("deleteditems", "Gone")
	search := srv.CreateSearchFolder("inbox", "Weekly digests")
	hidden := srv.CreateHiddenFolder("inbox", "Clutter")
	srv.SetFolderPage(3)

	l := r.folders(r.s)
	if !l.Complete {
		t.Fatalf("incomplete: %+v", l)
	}
	want := map[string]providers.Class{
		srv.WellKnownID("inbox"): providers.ClassIncluded, srv.WellKnownID("archive"): providers.ClassIncluded,
		lookalike: providers.ClassIncluded, junk: providers.ClassExcluded, underJunk: providers.ClassExcluded,
		deeper: providers.ClassExcluded, sent: providers.ClassExcluded, underSent: providers.ClassExcluded,
		deleted: providers.ClassExcluded, underDeleted: providers.ClassExcluded, search: providers.ClassNotRead,
		srv.WellKnownID("recoverableitemsdeletions"): providers.ClassExcluded,
	}
	for id, c := range want {
		if got := l.ClassOf(id); got != c {
			t.Errorf("folder %s: class %d, want %d", id, got, c)
		}
	}
	if _, ok := folderOf(l, hidden); ok {
		t.Error("a hidden folder listed")
	}
	if l.WellKnownOf(junk) != "junkemail" || l.WellKnownOf(lookalike) != "" || l.WellKnownOf(underJunk) != "" ||
		l.WellKnownOf(srv.WellKnownID("recoverableitemsdeletions")) != "recoverableitemsdeletions" {
		t.Errorf("well-known names: %+v", l)
	}
	for _, f := range l.Folders {
		if f.WellKnown == "scheduled" {
			t.Error("a folder for a well-known name the mailbox lacks")
		}
	}
	// Listings paged by three, through their nextLinks; one lookup a name.
	if srv.Count(graphtest.OpFolders) < 3 || srv.Count(graphtest.OpFolder) != len(providers.GraphExcludedWellKnown) {
		t.Fatalf("%d root pages, %d lookups", srv.Count(graphtest.OpFolders), srv.Count(graphtest.OpFolder))
	}
	for _, q := range srv.Log() {
		if (q.Op == graphtest.OpFolders || q.Op == graphtest.OpChildFolders) &&
			(!strings.Contains(q.RawQuery, "includeHiddenFolders=false") || !strings.Contains(q.RawQuery, "$top=100")) {
			t.Fatalf("a listing asked %q", q.RawQuery)
		}
	}
}

// T31: 201 folders: partial_folders, at most 200 listed, every one placed.
func TestT31TwoHundredAndOneFolders(t *testing.T) {
	r := newRig(t)
	for i := range 201 {
		r.srv.CreateFolder("inbox", fmt.Sprintf("f%d", i))
	}
	l := r.folders(r.s)
	if l.Complete || len(l.Folders) > providers.MaxFolders {
		t.Fatalf("complete %v with %d folders", l.Complete, len(l.Folders))
	}
	for _, f := range l.Folders {
		if f.ID == "" || f.Class == providers.ClassUnknown {
			t.Fatalf("a folder: %+v", f)
		}
	}
	if l.WellKnownOf(r.srv.WellKnownID("junkemail")) != "junkemail" {
		t.Fatal("junk dropped by the bound")
	}
}

// The bound counts the well-known folders no listing gives: 199 listed and
// one hidden excluded folder still fit, a 200th listed one does not.
func TestFolderBoundCountsHiddenWellKnown(t *testing.T) {
	for _, extra := range []int{0, 1} {
		r := newRig(t)
		listed := len(r.folders(r.s).Folders) - 1 // all but recoverableitemsdeletions
		for i := range providers.MaxFolders - 1 - listed + extra {
			r.srv.CreateFolder("archive", fmt.Sprintf("f%d", i))
		}
		l := r.folders(r.open())
		if len(l.Folders) > providers.MaxFolders || l.Complete != (extra == 0) ||
			l.WellKnownOf(r.srv.WellKnownID("recoverableitemsdeletions")) == "" {
			t.Fatalf("extra %d: complete %v, %d folders", extra, l.Complete, len(l.Folders))
		}
	}
}

// Depth: a folder at MaxFolderDepth with children leaves the list
// incomplete, and nothing below it is listed.
func TestFolderDepth(t *testing.T) {
	r := newRig(t)
	parent := r.srv.WellKnownID("inbox")
	var chain []string
	for i := range providers.MaxFolderDepth {
		parent = r.srv.CreateFolder(parent, fmt.Sprintf("d%d", i))
		chain = append(chain, parent)
	}
	l := r.folders(r.s)
	if l.Complete {
		t.Fatal("complete past the depth")
	}
	if _, ok := folderOf(l, chain[len(chain)-1]); ok {
		t.Fatal("a folder past the depth listed")
	}
	if l.ClassOf(chain[len(chain)-2]) != providers.ClassIncluded {
		t.Fatalf("the deepest listed: %d", l.ClassOf(chain[len(chain)-2]))
	}
}

// T95 (the adapter's half): discovery truncated by a failed listing, a
// refused continuation or a page past its bound is incomplete and lists
// nothing it could not read; healed, the next discovery is complete.
func TestT95TruncatedThenComplete(t *testing.T) {
	cases := map[string]func(srv *graphtest.Server){
		"a listing that fails": func(srv *graphtest.Server) {
			srv.Respond(graphtest.OpChildFolders, 1, graphtest.Answer{Status: http.StatusInternalServerError, Code: "generalException"})
		},
		"a folder gone while listed": func(srv *graphtest.Server) {
			srv.Respond(graphtest.OpChildFolders, 1, graphtest.Answer{Status: http.StatusNotFound, Code: "ErrorItemNotFound"})
		},
		"a page past its bound": func(srv *graphtest.Server) {
			srv.Respond(graphtest.OpChildFolders, 1, graphtest.Answer{Status: http.StatusOK, Body: []byte(`{"value":[],"pad":"` + strings.Repeat("x", providers.MaxPageBytes) + `"}`)})
		},
		"a page of the wrong shape": func(srv *graphtest.Server) {
			srv.Respond(graphtest.OpChildFolders, 1, graphtest.Answer{Status: http.StatusOK, Body: []byte(`{"value":null}`)})
		},
		"an item of the wrong shape": func(srv *graphtest.Server) {
			srv.Respond(graphtest.OpChildFolders, 1, graphtest.Answer{Status: http.StatusOK, Body: []byte(`{"value":[{"id":"a/b","parentFolderId":"x","childFolderCount":0}]}`)})
		},
		"a continuation refused": func(srv *graphtest.Server) {
			srv.SetFolderPage(1)
			srv.RewriteLinks(func(v string) string { return strings.Replace(v, "/v1.0/me/", "/v1.0/users/someone/", 1) })
		},
	}
	for name, breakIt := range cases {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			child := r.srv.CreateFolder("inbox", "Projects")
			grandchild := r.srv.CreateFolder(child, "2026")
			breakIt(r.srv)
			l := r.folders(r.s)
			if l.Complete {
				t.Fatalf("complete: %+v", l)
			}
			if _, ok := folderOf(l, grandchild); ok {
				t.Fatal("a folder from a failed listing")
			}
			r.srv.SetFolderPage(0)
			r.srv.RewriteLinks(nil)
			l = r.folders(r.open())
			if !l.Complete || l.ClassOf(grandchild) != providers.ClassIncluded {
				t.Fatalf("healed: %+v", l)
			}
		})
	}
}

// Discovery fails whole, rather than classifying without them, when a
// well-known lookup fails or the grant or the provider refuses.
func TestFoldersFailClosed(t *testing.T) {
	cases := []struct {
		op   string
		a    graphtest.Answer
		want error
	}{
		{graphtest.OpFolder, graphtest.Answer{Status: http.StatusInternalServerError}, providers.ErrUnavailable},
		{graphtest.OpFolder, graphtest.Answer{Status: http.StatusNotFound, Code: "ErrorInvalidMailboxItemId"}, providers.ErrUnavailable},
		{graphtest.OpFolder, graphtest.Answer{Status: http.StatusOK, Body: []byte(`{"id":"a/b"}`)}, providers.ErrInvalid},
		{graphtest.OpFolder, graphtest.Answer{Status: http.StatusOK, Body: []byte(`{"id":"ok","parentFolderId":"a b"}`)}, providers.ErrInvalid},
		{graphtest.OpFolder, graphtest.Answer{Status: http.StatusForbidden}, providers.ErrForbidden},
		{graphtest.OpFolders, graphtest.Answer{Status: http.StatusUnauthorized}, providers.ErrUnauthorized},
		{graphtest.OpFolders, graphtest.Answer{Status: http.StatusTooManyRequests, RetryAfter: "30"}, providers.ErrThrottled},
		{graphtest.OpChildFolders, graphtest.Answer{Status: http.StatusForbidden, Code: "Forbidden"}, providers.ErrForbidden},
	}
	for _, c := range cases {
		r := newRig(t)
		r.srv.CreateFolder("inbox", "Projects")
		r.srv.Respond(c.op, 1, c.a)
		l, err := r.s.Folders(bg)
		if !isFailure(err, c.want) || len(l.Folders) != 0 {
			t.Fatalf("%s %d: %v %+v", c.op, c.a.Status, err, l)
		}
		noSecrets(t, err)
	}
}

// T119: classification by opaque id and ancestry: a folder whose listed
// parent is not where the listing found it is unknown, and so is its
// subtree; a folder under one the lookups excluded but no listing gave is
// excluded; a folder moved under deleted items is excluded and names no
// well-known folder; emptied there, it is no longer listed and its message
// is not found.
func TestT119ClassificationByAncestry(t *testing.T) {
	r := newRig(t)
	inbox := r.srv.WellKnownID("inbox")
	c := r.srv.CreateFolder("inbox", "C")
	cChild := r.srv.CreateFolder(c, "C1")
	o := r.deliver(c, 1)
	// C listed under the inbox, naming another parent: it moved between
	// the listings' reads.
	r.srv.Respond(graphtest.OpChildFolders, 1, graphtest.Answer{Status: http.StatusOK, Body: []byte(
		`{"value":[{"id":"` + c + `","parentFolderId":"AQMk-elsewhere==","childFolderCount":1}]}`)})
	l := r.folders(r.s)
	if l.ClassOf(c) != providers.ClassUnknown {
		t.Fatalf("C: %d", l.ClassOf(c))
	}
	if _, ok := folderOf(l, cChild); ok {
		t.Fatal("a conflicted folder's children listed")
	}

	if err := r.srv.DeleteFolder(c); err != nil {
		t.Fatal(err)
	}
	l = r.folders(r.s)
	if l.ClassOf(c) != providers.ClassExcluded || l.ClassOf(cChild) != providers.ClassExcluded || l.WellKnownOf(c) != "" {
		t.Fatalf("C under deleted items: %+v", l)
	}
	if ev := r.evidence(r.s, o); ev[0].Fact != providers.FactPresent || ev[0].Parent != c || l.WellKnownOf(ev[0].Parent) != "" {
		t.Fatalf("its message: %+v", ev[0])
	}
	r.srv.EmptyDeletedItems()
	l = r.folders(r.s)
	if _, ok := folderOf(l, c); ok || !l.Complete {
		t.Fatalf("emptied: %+v", l)
	}
	if ev := r.evidence(r.s, o); ev[0].Fact != providers.FactNotFound || ev[0].Proof != providers.ProofNotFound {
		t.Fatalf("its message once emptied: %+v", ev[0])
	}
	_ = inbox
}

// classify, directly: an unlisted parent is unknown unless it is an
// excluded well-known folder; a walk past MaxFolderDepth is unknown; a
// search folder under an excluded one is excluded.
func TestClassify(t *testing.T) {
	top := &listed{id: "top", top: true}
	byID := map[string]*listed{"top": top}
	wk := map[string]string{"junk": "junkemail"}
	if c := classify(&listed{id: "x", parent: "nowhere"}, byID, wk); c != providers.ClassUnknown {
		t.Fatalf("unlisted parent: %d", c)
	}
	if c := classify(&listed{id: "x", parent: "junk"}, byID, wk); c != providers.ClassExcluded {
		t.Fatalf("under an unlisted well-known folder: %d", c)
	}
	if c := classify(&listed{id: "junk", top: true, search: true}, byID, wk); c != providers.ClassExcluded {
		t.Fatalf("exclusion wins: %d", c)
	}
	// A cycle (two folders naming each other) never reaches the root.
	a, b := &listed{id: "a", parent: "b"}, &listed{id: "b", parent: "a"}
	byID["a"], byID["b"] = a, b
	if c := classify(a, byID, wk); c != providers.ClassUnknown {
		t.Fatalf("a cycle: %d", c)
	}
}

// The listings stop at MaxFolders: no page past the bound is asked.
func TestFolderBoundStopsTheListings(t *testing.T) {
	r := newRig(t)
	for i := range 300 {
		r.srv.CreateFolder("inbox", fmt.Sprintf("f%03d", i))
	}
	l := r.folders(r.s)
	if l.Complete || r.srv.Count(graphtest.OpChildFolders) != 2 {
		t.Fatalf("complete %v after %d childFolders pages", l.Complete, r.srv.Count(graphtest.OpChildFolders))
	}
}

// Two listings that disagree on a folder's place leave it unknown, even
// when each place they name is listed and included.
func TestConflictingListings(t *testing.T) {
	r := newRig(t)
	archive := r.srv.WellKnownID("archive")
	c := r.srv.CreateFolder("inbox", "C")
	// The inbox's children name C under the archive; the archive's root
	// entry appears again under the inbox.
	r.srv.Respond(graphtest.OpChildFolders, 1, graphtest.Answer{Status: http.StatusOK, Body: []byte(
		`{"value":[{"id":"` + c + `","parentFolderId":"` + archive + `","childFolderCount":0}]}`)})
	l := r.folders(r.s)
	if l.ClassOf(c) != providers.ClassUnknown {
		t.Fatalf("C named under another listed folder: %d", l.ClassOf(c))
	}
	r = newRig(t)
	inbox := r.srv.WellKnownID("inbox")
	archive = r.srv.WellKnownID("archive")
	r.srv.CreateFolder("inbox", "C")
	r.srv.Respond(graphtest.OpChildFolders, 1, graphtest.Answer{Status: http.StatusOK, Body: []byte(
		`{"value":[{"id":"` + archive + `","parentFolderId":"` + inbox + `","childFolderCount":0}]}`)})
	if l := r.folders(r.s); l.ClassOf(archive) != providers.ClassUnknown {
		t.Fatalf("the archive listed twice in two places: %d", l.ClassOf(archive))
	}
}
