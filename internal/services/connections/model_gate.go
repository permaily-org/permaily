package connections

import (
	"context"

	"github.com/permaily-org/permaily/internal/inbox"
)

// modelGated is the discloser every path of the service reads through (ADR
// 0042, "The two bits are independent", G7): for a box the image closes to
// the model (inbox.Box.ModelClosed, set by every opening from the mailbox's
// signed kind), it calls the discloser exactly as without an Asker on the
// context, so every message the default rule, a rule or a formula needs the
// model for is held, and nothing of it reaches the model. Every path that
// installs an Asker (a connection's search, read and attachments, the
// consent preview, webhook evaluation) asks through here.
type modelGated struct{ inbox.Discloser }

// unasked is ctx with no Asker: inbox.AskerFrom finds none.
func unasked(ctx context.Context, b inbox.Box) context.Context {
	if !modelClosed(b) {
		return ctx
	}
	if _, ok := inbox.AskerFrom(ctx); !ok {
		return ctx
	}
	return inbox.WithAsker(ctx, inbox.Asking{})
}

func (g modelGated) Page(ctx context.Context, b inbox.Box, d inbox.Disclosure, before string, limit int) (*inbox.DisclosePage, error) {
	return g.Discloser.Page(unasked(ctx, b), b, d, before, limit)
}

func (g modelGated) Message(ctx context.Context, b inbox.Box, d inbox.Disclosure, id string) (inbox.Outcome, error) {
	return g.Discloser.Message(unasked(ctx, b), b, d, id)
}

func (g modelGated) Attachment(ctx context.Context, b inbox.Box, d inbox.Disclosure, id string, index int) (inbox.Outcome, *inbox.Attachment, error) {
	return g.Discloser.Attachment(unasked(ctx, b), b, d, id, index)
}

// modelClosed says the image closes b's mail to the model.
func modelClosed(b inbox.Box) bool { return b.ModelClosed }
