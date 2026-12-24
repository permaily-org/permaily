package graph

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"

	"github.com/permaily-org/permaily/internal/providers"
)

// searchFolderType is the @odata.type of a search folder, which a listing
// includes (https://learn.microsoft.com/en-us/graph/api/user-list-mailfolders):
// never read (ADR 0042, "Folders").
const searchFolderType = "#microsoft.graph.mailSearchFolder"

// listed is one folder as a listing gave it.
type listed struct {
	id, parent string
	depth      int
	children   int
	search     bool
	// top: the root's listing gave it, so its ancestry ends there.
	top bool
	// conflict: two listings placed it under different parents (it moved
	// during discovery), so its ancestry is not known.
	conflict bool
}

// folderPage is a listing's page.
type folderPage struct {
	Next  *string `json:"@odata.nextLink"`
	Value []struct {
		Type     string `json:"@odata.type"`
		ID       string `json:"id"`
		Parent   string `json:"parentFolderId"`
		Children *int   `json:"childFolderCount"`
	} `json:"value"`
}

// Folders lists the mailbox's folders (ADR 0042, "Per provider", "Folders"):
// GET /me/mailFolders?includeHiddenFolders=false and each listed folder's
// childFolders, page by page through bound continuations, breadth first, at
// most MaxFolders to MaxFolderDepth; then GET /me/mailFolders/{name} for each
// of GraphExcludedWellKnown, which alone give the excluded folders, by
// opaque id. A folder's class is read from its ancestry in this listing:
// excluded under an excluded well-known folder; unknown when a parent is not
// listed or the listings disagree; a search folder not read; otherwise
// included. A listing that fails, a continuation refused or a bound passed
// leaves the list incomplete (partial_folders); a refused grant, throttling,
// a well-known lookup that fails or the context's end fails the call, since
// nothing could be classified with it.
func (s *source) Folders(ctx context.Context) (providers.FolderList, error) {
	done, err := s.enter()
	if err != nil {
		return providers.FolderList{}, err
	}
	defer done()
	found, complete, err := s.discover(ctx)
	if err != nil {
		return providers.FolderList{}, err
	}
	wellKnown := map[string]string{}
	parents := map[string]string{}
	var order []string
	for _, name := range providers.GraphExcludedWellKnown {
		id, parent, ok, err := s.lookup(ctx, name)
		if err != nil {
			return providers.FolderList{}, err
		}
		if ok {
			if _, dup := wellKnown[id]; !dup {
				wellKnown[id], parents[id] = name, parent
				order = append(order, id)
			}
		}
	}
	return assemble(found, wellKnown, parents, order, complete), nil
}

// discover runs the listings: what they found, and whether every one ran to
// its end within the bounds.
func (s *source) discover(ctx context.Context) ([]*listed, bool, error) {
	var found []*listed
	byID := map[string]*listed{}
	complete := true
	add := func(f *listed) bool {
		if prev, ok := byID[f.id]; ok {
			if prev.parent != f.parent || prev.top != f.top {
				prev.conflict = true
			}
			return true
		}
		if len(found) == providers.MaxFolders {
			return false
		}
		byID[f.id] = f
		found = append(found, f)
		return true
	}
	ok, err := s.listing(ctx, "", 1, add)
	if err != nil {
		return nil, false, err
	}
	complete = complete && ok
	for i := 0; i < len(found); i++ {
		f := found[i]
		if f.children == 0 || f.search || f.conflict {
			continue
		}
		if f.depth >= providers.MaxFolderDepth {
			complete = false
			continue
		}
		ok, err := s.listing(ctx, f.id, f.depth+1, add)
		if err != nil {
			return nil, false, err
		}
		complete = complete && ok
	}
	return found, complete, nil
}

// listing reads one listing to its end: the root's (parent "") or parent's
// childFolders. It answers false when the listing stopped short.
func (s *source) listing(ctx context.Context, parent string, depth int, add func(*listed) bool) (bool, error) {
	r := folderList(parent)
	for {
		body, err := s.folderPage(ctx, r)
		if err != nil {
			if stopsDiscovery(err) {
				return false, err
			}
			return false, nil
		}
		var page folderPage
		if json.Unmarshal(body, &page) != nil || page.Value == nil {
			return false, nil
		}
		whole := true
		for _, v := range page.Value {
			f := &listed{id: v.ID, parent: v.Parent, depth: depth, search: v.Type == searchFolderType, top: parent == ""}
			if !segment(v.ID, providers.MaxFolderBytes) || (v.Parent != "" && !segment(v.Parent, providers.MaxFolderBytes)) ||
				v.Children == nil || *v.Children < 0 {
				whole = false
				continue
			}
			f.children = *v.Children
			if parent != "" && v.Parent != parent {
				// Listed under parent but naming another: it moved while
				// the listings were read.
				f.conflict = true
			}
			if !add(f) {
				return false, nil
			}
		}
		if !whole {
			return false, nil
		}
		if page.Next == nil {
			return true, nil
		}
		if r, err = bindFolders(*page.Next, parent); err != nil {
			return false, nil
		}
	}
}

// folderPage sends one listing request and reads its page.
func (s *source) folderPage(ctx context.Context, r request) ([]byte, error) {
	resp, cancel, a, err := s.send(ctx, r)
	if err != nil {
		return nil, err
	}
	if a != nil {
		if a.status == http.StatusNotFound {
			// The folder went while it was being listed.
			return nil, providers.ErrNotFound
		}
		return nil, failure(a)
	}
	return s.readJSON(ctx, resp, cancel, providers.MaxPageBytes)
}

// stopsDiscovery says whether a listing's error fails the whole call rather
// than leaving the list incomplete: anything but a folder gone, a page past
// its bound, or an answer of the wrong shape.
func stopsDiscovery(err error) bool {
	return !errors.Is(err, providers.ErrNotFound) && !errors.Is(err, providers.ErrPageTooLarge) && !errors.Is(err, providers.ErrUnavailable)
}

// lookup reads one well-known folder by name: its id and parent, or not
// there when Graph answers 404 ErrorItemNotFound (a mailbox without that
// folder). Every other failure fails the discovery.
func (s *source) lookup(ctx context.Context, name string) (string, string, bool, error) {
	resp, cancel, a, err := s.send(ctx, request{rawPath: "/v1.0/me/mailFolders/" + url.PathEscape(name), json: true})
	if err != nil {
		return "", "", false, err
	}
	if a != nil {
		if a.status == http.StatusNotFound && a.code == codeItemNotFound {
			return "", "", false, nil
		}
		if a.status == http.StatusNotFound {
			return "", "", false, providers.ErrUnavailable
		}
		return "", "", false, failure(a)
	}
	body, err := s.readJSON(ctx, resp, cancel, errorBodyBytes)
	if err != nil {
		return "", "", false, err
	}
	var f struct {
		ID     string `json:"id"`
		Parent string `json:"parentFolderId"`
	}
	if json.Unmarshal(body, &f) != nil || !segment(f.ID, providers.MaxFolderBytes) ||
		(f.Parent != "" && !segment(f.Parent, providers.MaxFolderBytes)) {
		return "", "", false, providers.ErrInvalid
	}
	return f.ID, f.Parent, true, nil
}

// assemble classifies what the listings found against the well-known
// lookups, and adds each excluded well-known folder the listings did not
// give (a hidden one), so a message whose own parent is one of them is
// placed. At most MaxFolders in all: past it, listed folders are dropped
// from the end and the list is incomplete.
func assemble(found []*listed, wellKnown, parents map[string]string, order []string, complete bool) providers.FolderList {
	byID := make(map[string]*listed, len(found))
	for _, f := range found {
		byID[f.id] = f
	}
	l := providers.FolderList{Complete: complete}
	for _, f := range found {
		l.Folders = append(l.Folders, providers.Folder{ID: f.id, Parent: f.parent, WellKnown: wellKnown[f.id], Class: classify(f, byID, wellKnown)})
	}
	var extra []providers.Folder
	for _, id := range order {
		if _, ok := byID[id]; !ok {
			extra = append(extra, providers.Folder{ID: id, Parent: parents[id], WellKnown: wellKnown[id], Class: providers.ClassExcluded})
		}
	}
	if over := len(l.Folders) + len(extra) - providers.MaxFolders; over > 0 {
		kept := l.Folders[:0]
		drop := over
		for i := len(l.Folders) - 1; i >= 0 && drop > 0; i-- {
			if l.Folders[i].WellKnown == "" {
				l.Folders[i].ID = ""
				drop--
			}
		}
		for _, f := range l.Folders {
			if f.ID != "" {
				kept = append(kept, f)
			}
		}
		l.Folders, l.Complete = kept, false
	}
	l.Folders = append(l.Folders, extra...)
	return l
}

// classify walks f's ancestry in this listing: excluded when it or an
// ancestor is an excluded well-known folder (exclusion wins); unknown when
// an ancestor is not listed, the listings disagree on one, or the walk passes
// MaxFolderDepth; a search folder not read; included when the walk reaches
// a folder of the root's listing.
func classify(f *listed, byID map[string]*listed, wellKnown map[string]string) providers.Class {
	cur := f
	for range providers.MaxFolderDepth + 1 {
		if _, ok := wellKnown[cur.id]; ok {
			return providers.ClassExcluded
		}
		if cur.conflict {
			return providers.ClassUnknown
		}
		if cur.top {
			if f.search {
				return providers.ClassNotRead
			}
			return providers.ClassIncluded
		}
		next, ok := byID[cur.parent]
		if !ok {
			if _, ok := wellKnown[cur.parent]; ok {
				return providers.ClassExcluded
			}
			return providers.ClassUnknown
		}
		cur = next
	}
	return providers.ClassUnknown
}
