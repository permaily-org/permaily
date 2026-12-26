package providersync

import (
	"context"

	"github.com/permaily-org/permaily/internal/providers"
)

// A poll's progress (the seventh review, V2): a provider call that read
// mail or folders completed, or a cursor, a unit or a claim moved. A poll
// with none of it read nothing, whatever its steps returned, and ends as a
// timeout (poll_no_progress), backed off from and shown.

// progressSource marks the poll's progress at each call that completes.
type progressSource struct {
	providers.Source
	ps *pollState
}

func (p progressSource) mark(err error) {
	if err == nil {
		p.ps.progressed.Store(true)
	}
}

// Folders is no progress by itself: a whole listing read again each poll
// moves nothing durable (an IMAP session that only opens and lists, and is
// cut there every step, reads no mail for ever).
func (p progressSource) Folders(ctx context.Context) (providers.FolderList, error) {
	return p.Source.Folders(ctx)
}

func (p progressSource) Baseline(ctx context.Context, s providers.Scope) (providers.Position, error) {
	b, err := p.Source.Baseline(ctx, s)
	p.mark(err)
	return b, err
}

func (p progressSource) Live(ctx context.Context, r providers.LiveRequest) (providers.Page, error) {
	pg, err := p.Source.Live(ctx, r)
	p.mark(err)
	return pg, err
}

func (p progressSource) Enumerate(ctx context.Context, r providers.EnumerateRequest) (providers.Page, error) {
	pg, err := p.Source.Enumerate(ctx, r)
	p.mark(err)
	return pg, err
}

func (p progressSource) Evidence(ctx context.Context, s providers.Scope, os []providers.Occurrence) ([]providers.Evidence, error) {
	ev, err := p.Source.Evidence(ctx, s, os)
	p.mark(err)
	return ev, err
}

func (p progressSource) Raw(ctx context.Context, o providers.Occurrence, buf []byte) (providers.Fetched, error) {
	f, err := p.Source.Raw(ctx, o, buf)
	p.mark(err)
	return f, err
}

// progressWalker is a progressSource over a FolderWalker.
type progressWalker struct {
	progressSource
	w providers.FolderWalker
}

func (p progressWalker) Walk(ctx context.Context, fw *providers.FolderWalk, max int) error {
	err := p.w.Walk(ctx, fw, max)
	p.mark(err)
	return err
}

func (p progressWalker) Listing(ctx context.Context, fw *providers.FolderWalk) (providers.FolderList, error) {
	return p.w.Listing(ctx, fw)
}

func (p progressWalker) Parent(ctx context.Context, id string) (string, error) {
	parent, err := p.w.Parent(ctx, id)
	p.mark(err)
	return parent, err
}

// withProgress is src marking ps's progress.
func withProgress(src providers.Source, ps *pollState) providers.Source {
	p := progressSource{Source: src, ps: ps}
	if w, ok := src.(providers.FolderWalker); ok {
		return progressWalker{progressSource: p, w: w}
	}
	return p
}
