package graph

import (
	"context"
	"errors"
	"net/http"
	"net/url"

	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/jsonscan"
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
	w := &providers.FolderWalk{}
	if err := s.walk(ctx, w, -1); err != nil {
		return providers.FolderList{}, err
	}
	l, err := s.listing(ctx, w)
	return l, s.settle(err)
}

// walkState is a walk's own state: the folders found, the next listing to
// read (-1 the root's), and the request of the listing in progress.
type walkState struct {
	found    []*listed
	byID     map[string]*listed
	next     int
	req      request
	reading  bool
	parent   string
	depth    int
	complete bool
	// looked is how many of GraphExcludedWellKnown were looked up once
	// every listing ran, and what they found: the walk's last requests, a
	// request each, so a walk of very slow answers resumes them too (the
	// second review of #310, G3; the folders' ids never change, I2).
	looked    int
	wellKnown map[string]string
	parents   map[string]string
	order     []string
}

// Walk implements providers.FolderWalker.
func (s *source) Walk(ctx context.Context, w *providers.FolderWalk, max int) error {
	done, err := s.enter()
	if err != nil {
		return err
	}
	defer done()
	return s.settle(s.walk(ctx, w, max))
}

// knownFolder is a well-known folder an earlier walk found (I2): no
// request; one not there is looked up.
func knownFolder(known []providers.KnownFolder, name string) (id, parent string, ok bool, err error) {
	for _, k := range known {
		if k.Name == name && k.ID != "" {
			return k.ID, k.Parent, true, nil
		}
	}
	return "", "", false, nil
}

// Listing implements providers.FolderWalker.
func (s *source) Listing(ctx context.Context, w *providers.FolderWalk) (providers.FolderList, error) {
	done, err := s.enter()
	if err != nil {
		return providers.FolderList{}, err
	}
	defer done()
	l, err := s.listing(ctx, w)
	return l, s.settle(err)
}

// Parent implements providers.FolderWalker: GET /me/mailFolders/{id}, as a
// well-known lookup is, by the folder's id.
func (s *source) Parent(ctx context.Context, id string) (string, error) {
	if !segment(id, providers.MaxFolderBytes) {
		return "", providers.ErrInvalid
	}
	done, err := s.enter()
	if err != nil {
		return "", err
	}
	defer done()
	_, parent, ok, err := s.lookup(ctx, id)
	switch {
	case err != nil:
		return "", s.settle(err)
	case !ok:
		return "", s.settle(providers.ErrNotFound)
	}
	return parent, s.settle(nil)
}

// walk runs w's listings, breadth first, at most max requests (max < 0:
// to its end): the root's, then each found folder's childFolders, page by
// page through bound continuations, at most MaxFolders to MaxFolderDepth.
// A listing that fails, a continuation refused or a bound passed leaves the
// walk incomplete; a refused grant, throttling or the context's end fail
// it, the walk resuming at that request.
func (s *source) walk(ctx context.Context, w *providers.FolderWalk, max int) error {
	st, _ := w.State.(*walkState)
	if st == nil {
		st = &walkState{byID: map[string]*listed{}, next: -1, complete: true, wellKnown: map[string]string{}, parents: map[string]string{}}
		w.State = st
	}
	for sent := 0; !w.Done && (max < 0 || sent < max); {
		if !st.reading && !st.start() {
			if st.looked < len(providers.GraphExcludedWellKnown) {
				name := providers.GraphExcludedWellKnown[st.looked]
				id, parent, ok, err := knownFolder(w.Known, name)
				if !ok {
					id, parent, ok, err = s.lookup(ctx, name)
					sent++
					w.Requests++
				}
				if err != nil {
					return err
				}
				if _, dup := st.wellKnown[id]; ok && !dup {
					st.wellKnown[id], st.parents[id] = name, parent
					st.order = append(st.order, id)
				}
				st.looked++
				continue
			}
			w.Done, w.Complete = true, st.complete
			break
		}
		page, err := s.folderPage(ctx, st.req)
		sent++
		w.Requests++
		if err != nil {
			if stopsDiscovery(err) {
				return err
			}
			st.complete = false
			st.end()
			continue
		}
		ok := st.take(page)
		w.Folders = len(st.found)
		if !ok || !page.whole {
			st.complete = false
			st.end()
			continue
		}
		if !page.gotNext {
			st.end()
			continue
		}
		r, err := bindFolders(page.next, st.parent)
		if err != nil {
			st.complete = false
			st.end()
			continue
		}
		st.req = r
	}
	return nil
}

// start begins the next listing: false when none is left.
func (st *walkState) start() bool {
	if st.next < 0 {
		st.req, st.parent, st.depth, st.reading = folderList(""), "", 1, true
		return true
	}
	for ; st.next < len(st.found); st.next++ {
		f := st.found[st.next]
		if f.children == 0 || f.search || f.conflict {
			continue
		}
		if f.depth >= providers.MaxFolderDepth {
			st.complete = false
			continue
		}
		st.req, st.parent, st.depth, st.reading = folderList(f.id), f.id, f.depth+1, true
		return true
	}
	return false
}

// end ends the listing in progress.
func (st *walkState) end() {
	st.reading = false
	st.next++
}

// take adds a page's folders: false when MaxFolders stopped it.
func (st *walkState) take(page folderAnswer) bool {
	for _, v := range page.folders {
		f := &listed{id: v.id, parent: v.parent, depth: st.depth, search: v.typ == searchFolderType, top: st.parent == "", children: v.children}
		if st.parent != "" && v.parent != st.parent {
			// Listed under parent but naming another: it moved while the
			// listings were read.
			f.conflict = true
		}
		if prev, ok := st.byID[f.id]; ok {
			if prev.parent != f.parent || prev.top != f.top {
				prev.conflict = true
			}
			continue
		}
		if len(st.found) == providers.MaxFolders {
			return false
		}
		st.byID[f.id] = f
		st.found = append(st.found, f)
	}
	return true
}

// listing is the FolderList of a done walk with this call's well-known
// lookups.
func (s *source) listing(ctx context.Context, w *providers.FolderWalk) (providers.FolderList, error) {
	st, _ := w.State.(*walkState)
	if st == nil || !w.Done {
		return providers.FolderList{}, providers.ErrInvalid
	}
	return assemble(st.found, st.wellKnown, st.parents, st.order, w.Complete), nil
}

// errFolderPage is a listing's page that cannot be read as one: the
// listing stops short, and discovery is incomplete.
var errFolderPage = errors.New("graph: a folder page of another shape")

// folderPage sends one listing request and reads its page as it streams.
// A page past its bound is ErrPageTooLarge, one of another shape
// errFolderPage, a read that failed the read's failure.
func (s *source) folderPage(ctx context.Context, r request) (folderAnswer, error) {
	resp, cancel, a, err := s.send(ctx, r)
	if err != nil {
		return folderAnswer{}, err
	}
	if a != nil {
		if a.status == http.StatusNotFound {
			// The folder went while it was being listed.
			return folderAnswer{}, providers.ErrNotFound
		}
		return folderAnswer{}, failure(a)
	}
	body, done, err := s.body(resp, cancel, providers.MaxPageBytes)
	if err != nil {
		return folderAnswer{}, err
	}
	defer done()
	page, err := decodeFolders(body)
	switch {
	case err == nil:
		return page, nil
	case errors.Is(err, errPage):
		return folderAnswer{}, providers.ErrPageTooLarge
	case errors.Is(err, errItems), errors.Is(err, errLink), errors.Is(err, jsonscan.ErrBound), errors.Is(err, jsonscan.ErrShape):
		return folderAnswer{}, errFolderPage
	}
	return folderAnswer{}, s.readErr(ctx, err)
}

// stopsDiscovery says whether a listing's error fails the whole call rather
// than leaving the list incomplete: anything but a folder gone, a page past
// its bound, or an answer of the wrong shape.
func stopsDiscovery(err error) bool {
	return !errors.Is(err, providers.ErrNotFound) && !errors.Is(err, providers.ErrPageTooLarge) && !errors.Is(err, providers.ErrUnavailable) &&
		!errors.Is(err, errFolderPage)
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
	body, done, err := s.body(resp, cancel, errorBodyBytes)
	if err != nil {
		return "", "", false, err
	}
	defer done()
	id, parent, err := decodeOne(body, errorBodyBytes)
	switch {
	case errors.Is(err, errSmall):
		return "", "", false, providers.ErrPageTooLarge
	case errors.Is(err, jsonscan.ErrBound), errors.Is(err, jsonscan.ErrShape):
		return "", "", false, providers.ErrInvalid
	case err != nil:
		return "", "", false, s.readErr(ctx, err)
	case !segment(id, providers.MaxFolderBytes) || (parent != "" && !segment(parent, providers.MaxFolderBytes)):
		return "", "", false, providers.ErrInvalid
	}
	return id, parent, true, nil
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
		l.Folders = append(l.Folders, providers.Folder{ID: f.id, Parent: f.parent, WellKnown: wellKnown[f.id], Class: classify(f, byID, wellKnown), Top: f.top})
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
