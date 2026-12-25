package mailboxes_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/inbox"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/store"
)

func TestFifthReviewKeepDoesNotClearContentRefusal(t *testing.T) {
	c := newClaims(t)
	bad := c.floor.enclaveWith(func(cfg *mailboxes.Config) {
		cfg.ImportAuth = func(
			context.Context, []byte,
		) ([]inbox.AuthResult, error) {
			return nil, errors.New("temporary DNS failure")
		}
	})
	b := bad.box(t, c.id)
	o := gmailMsg("18f1")
	cl, err := bad.Importer().ClaimAs(
		ctx, b, o, mailboxes.OriginLive, time.Time{},
	)
	if err != nil {
		t.Fatal(err)
	}
	raw := message("one")
	err = bad.Importer().Import(ctx, b, cl, mailboxes.ImportMessage{
		Raw: raw, Origin: mailboxes.OriginLive,
	})
	if !errors.Is(err, mailboxes.ErrTooComplex) {
		t.Fatalf("first refusal: %v", err)
	}

	imp := c.e.Importer()
	b = c.step(t)
	cl, err = imp.ClaimAs(ctx, b, o, mailboxes.OriginLive, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	stop := c.failing(store.StepEntry, cl.Key, errStopped)
	err = imp.Import(ctx, b, cl, mailboxes.ImportMessage{
		Raw: raw, Origin: mailboxes.OriginLive,
	})
	stop()
	if !errors.Is(err, errStopped) {
		t.Fatalf("mark should fail: %v", err)
	}

	c.clock.add(mailboxes.ClaimStale)
	b = c.step(t)
	cl, err = imp.Claim(ctx, b, o)
	if err != nil {
		t.Fatal(err)
	}
	kept, err := imp.Keep(ctx, b, cl, "kept")
	if err != nil || !kept {
		t.Fatalf("keep: %v %v", kept, err)
	}
	cl = c.claimState(t, o)
	for _, to := range []mailboxes.ClaimState{
		mailboxes.ClaimChecking, mailboxes.ClaimDeleting,
	} {
		if err := imp.Transit(ctx, b, cl, mailboxes.ClaimWrite{
			To: to,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := imp.Finish(ctx, b, cl); err != nil {
		t.Fatal(err)
	}
	if n := cl.Counts(); n.TooComplex != 0 {
		t.Fatalf("a copied message counts as never copied after mirrored deletion: %+v; refused=%s",
			n, cl.Refused)
	}
}
