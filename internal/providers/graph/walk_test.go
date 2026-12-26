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
