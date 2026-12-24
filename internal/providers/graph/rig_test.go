package graph

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/graph/graphtest"
	"github.com/permaily-org/permaily/internal/providers/providerstest"
)

var (
	bg = context.Background()
	at = time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
)

// rig is one played mailbox and one open session of the adapter on it.
type rig struct {
	t   *testing.T
	srv *graphtest.Server
	a   *Adapter
	b   *providerstest.Budget
	s   providers.Source
}

func newRig(t *testing.T) *rig {
	t.Helper()
	return rigOn(t, graphtest.New(t))
}

func rigOn(t *testing.T, srv *graphtest.Server) *rig {
	t.Helper()
	r := &rig{t: t, srv: srv, a: New(srv.Transport()), b: &providerstest.Budget{}}
	r.s = r.open()
	return r
}

// open opens another session: the next step, or the next poll.
func (r *rig) open() providers.Source {
	r.t.Helper()
	s, err := r.a.Open(bg, r.srv.Credential(), r.b)
	if err != nil {
		r.t.Fatalf("open: %v", err)
	}
	r.t.Cleanup(func() { _ = s.Close() })
	return s
}

func (r *rig) scope(name string) providers.Scope {
	return providers.Scope{Kind: contracts.MailboxOutlook, Folder: r.srv.WellKnownID(name)}
}

func folderScope(id string) providers.Scope {
	return providers.Scope{Kind: contracts.MailboxOutlook, Folder: id}
}

func (r *rig) occ(id string) providers.Occurrence {
	return providers.Occurrence{Kind: contracts.MailboxOutlook, ID: id}
}

// deliver puts a message into a folder and answers its occurrence.
func (r *rig) deliver(into string, n int) providers.Occurrence {
	return r.occ(r.srv.Deliver(into, at, providerstest.Message(n)))
}

// drain reads sc's live stream from p to its head: every change, and the
// head.
func (r *rig) drain(s providers.Source, sc providers.Scope, p providers.Position) ([]providers.Change, providers.Position) {
	r.t.Helper()
	var all []providers.Change
	for range 1000 {
		page, err := s.Live(bg, providers.LiveRequest{Scope: sc, From: p})
		if err != nil {
			r.t.Fatalf("live: %v", err)
		}
		checkPage(r.t, page)
		for _, u := range page.Units {
			all = append(all, u.Changes...)
		}
		if page.Done {
			return all, page.Head
		}
		p = page.Next
	}
	r.t.Fatal("never reached the head")
	return nil, providers.Position{}
}

func (r *rig) head(sc providers.Scope) providers.Position {
	r.t.Helper()
	_, h := r.drain(r.s, sc, providers.Position{})
	return h
}

func (r *rig) folders(s providers.Source) providers.FolderList {
	r.t.Helper()
	l, err := s.Folders(bg)
	if err != nil {
		r.t.Fatalf("folders: %v", err)
	}
	return l
}

func (r *rig) evidence(s providers.Source, os ...providers.Occurrence) []providers.Evidence {
	r.t.Helper()
	ev, err := s.Evidence(bg, r.scope("inbox"), os)
	if err != nil || len(ev) != len(os) {
		r.t.Fatalf("evidence: %+v %v", ev, err)
	}
	return ev
}

// checkPage fails a page with a value outside its bounds.
func checkPage(t *testing.T, p providers.Page) {
	t.Helper()
	if p.Done && p.Head.Check(contracts.MailboxOutlook) != nil || !p.Done && p.Next.Check(contracts.MailboxOutlook) != nil {
		t.Fatalf("a page's position: %+v", p)
	}
	for _, u := range p.Units {
		if len(u.Changes) > providers.GraphPageSize {
			t.Fatalf("a unit of %d changes", len(u.Changes))
		}
		for _, c := range u.Changes {
			if c.Occurrence.Check() != nil || c.Class != providers.ClassUnknown || c.Size != providers.UnknownSize {
				t.Fatalf("a change: %+v", c)
			}
		}
	}
}

func find(cs []providers.Change, o providers.Occurrence) []providers.Change {
	var out []providers.Change
	for _, c := range cs {
		if c.Occurrence == o {
			out = append(out, c)
		}
	}
	return out
}

func folderOf(l providers.FolderList, id string) (providers.Folder, bool) {
	for _, f := range l.Folders {
		if f.ID == id {
			return f, true
		}
	}
	return providers.Folder{}, false
}

// noSecrets fails an error that names the token, an id or a folder.
func noSecrets(t *testing.T, err error, words ...string) {
	t.Helper()
	if err == nil {
		return
	}
	for _, w := range append(words, graphtest.AccessToken, "AAMk", "AQMk", "graph.microsoft.com") {
		if strings.Contains(err.Error(), w) {
			t.Fatalf("an error names %q: %v", w, err)
		}
	}
}

func isFailure(err error, target error) bool { return errors.Is(err, target) }

func asFailure(err error, f **providers.Failure) bool { return errors.As(err, f) }
