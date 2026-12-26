package graph

import (
	"errors"
	"net/http"
	"testing"

	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/graph/graphtest"
)

// The review of #310, F11: a walk of the listings spans sessions, a few
// requests at a time, resumes at a request that failed, and ends with the
// listing Folders gives whole; Parent reads one folder's parent now.
func TestAWalkSpansSessions(t *testing.T) {
	srv := graphtest.New(t)
	r := rigOn(t, srv)
	chain := "msgfolderroot"
	for range 6 {
		chain = srv.CreateFolder(chain, "Deeper")
	}
	under := srv.CreateFolder("junkemail", "Rules")
	srv.SetFolderPage(3)
	whole := r.folders(r.s)

	w := &providers.FolderWalk{}
	if _, err := r.s.(providers.FolderWalker).Listing(bg, w); !errors.Is(err, providers.ErrInvalid) {
		t.Fatalf("a listing of a walk not done: %v", err)
	}
	throttled := false
	for steps := 0; !w.Done; steps++ {
		if steps > 50 {
			t.Fatal("the walk never ended")
		}
		if steps == 2 && !throttled {
			// A throttled request fails the call; the walk resumes there.
			throttled = true
			srv.Respond(graphtest.OpChildFolders, 1, graphtest.Answer{Status: http.StatusTooManyRequests, Code: "TooManyRequests", RetryAfter: "1"})
			before := w.Requests
			if err := r.open().(providers.FolderWalker).Walk(bg, w, 2); !errors.Is(err, providers.ErrThrottled) {
				t.Fatalf("a throttled walk: %v", err)
			}
			if w.Requests != before+1 || w.Done {
				t.Fatalf("after a failure: %+v", w)
			}
			continue
		}
		if err := r.open().(providers.FolderWalker).Walk(bg, w, 2); err != nil {
			t.Fatal(err)
		}
	}
	l, err := r.open().(providers.FolderWalker).Listing(bg, w)
	if err != nil || !w.Complete || !l.Complete || len(l.Folders) != len(whole.Folders) {
		t.Fatalf("the walk's listing: %v, %d folders, want %d", err, len(l.Folders), len(whole.Folders))
	}
	for _, f := range whole.Folders {
		if l.ClassOf(f.ID) != f.Class {
			t.Errorf("folder %s: %d, want %d", f.ID, l.ClassOf(f.ID), f.Class)
		}
	}
	if l.Root() == "" || l.ClassOf(chain) != providers.ClassIncluded || l.ClassOf(under) != providers.ClassExcluded {
		t.Fatalf("root %q, chain %d, under junk %d", l.Root(), l.ClassOf(chain), l.ClassOf(under))
	}

	fw := r.open().(providers.FolderWalker)
	if p, err := fw.Parent(bg, under); err != nil || p != srv.WellKnownID("junkemail") {
		t.Fatalf("parent: %q %v", p, err)
	}
	if _, err := r.open().(providers.FolderWalker).Parent(bg, "AQMk-f99999=="); !errors.Is(err, providers.ErrNotFound) {
		t.Fatalf("a folder gone: %v", err)
	}
	if _, err := r.open().(providers.FolderWalker).Parent(bg, "a/b"); !errors.Is(err, providers.ErrInvalid) {
		t.Fatalf("an id outside its shape: %v", err)
	}
	srv.Respond(graphtest.OpFolder, 1, graphtest.Answer{Status: http.StatusTooManyRequests, Code: "TooManyRequests", RetryAfter: "1"})
	if _, err := r.open().(providers.FolderWalker).Parent(bg, under); !errors.Is(err, providers.ErrThrottled) {
		t.Fatalf("a throttled parent: %v", err)
	}
	// A closed session answers nothing.
	s := r.open()
	_ = s.Close()
	if err := s.(providers.FolderWalker).Walk(bg, &providers.FolderWalk{}, 1); !errors.Is(err, providers.ErrClosed) {
		t.Fatalf("walk on a closed session: %v", err)
	}
	if _, err := s.(providers.FolderWalker).Listing(bg, w); !errors.Is(err, providers.ErrClosed) {
		t.Fatalf("listing on a closed session: %v", err)
	}
	if _, err := s.(providers.FolderWalker).Parent(bg, under); !errors.Is(err, providers.ErrClosed) {
		t.Fatalf("parent on a closed session: %v", err)
	}
}

// The ninth review, X1 (c): a walk given the well-known folders an earlier
// walk found does not look them up again; one that was not found is looked
// up at every walk, and the listing is the same.
func TestAWalkKeepsTheWellKnownFoldersFound(t *testing.T) {
	srv := graphtest.New(t)
	r := rigOn(t, srv)
	srv.CreateFolder("junkemail", "Rules")
	walk := func(known []providers.KnownFolder) (*providers.FolderWalk, providers.FolderList) {
		w := &providers.FolderWalk{Known: known}
		if err := r.open().(providers.FolderWalker).Walk(bg, w, -1); err != nil || !w.Done {
			t.Fatalf("walk: %v %+v", err, w)
		}
		l, err := r.open().(providers.FolderWalker).Listing(bg, w)
		if err != nil {
			t.Fatal(err)
		}
		return w, l
	}
	first, l1 := walk(nil)
	var known []providers.KnownFolder
	for _, f := range l1.Folders {
		if f.WellKnown != "" {
			known = append(known, providers.KnownFolder{Name: f.WellKnown, ID: f.ID, Parent: f.Parent})
		}
	}
	missing := len(providers.GraphExcludedWellKnown) - len(known)
	if len(known) == 0 {
		t.Fatal("setup: no well-known folder found")
	}
	second, l2 := walk(known)
	if second.Requests != first.Requests-len(known) {
		t.Fatalf("a walk with %d well-known folders known sent %d requests, the first %d (%d not found, looked up again)", len(known), second.Requests, first.Requests, missing)
	}
	if len(l2.Folders) != len(l1.Folders) {
		t.Fatalf("listings differ: %d and %d folders", len(l1.Folders), len(l2.Folders))
	}
	for _, f := range l1.Folders {
		if l2.ClassOf(f.ID) != f.Class {
			t.Errorf("folder %s: %d, then %d", f.ID, f.Class, l2.ClassOf(f.ID))
		}
	}
}
