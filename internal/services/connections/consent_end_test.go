package connections

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
)

// N5: the end a new connection or a replacement commits is the one the
// screen showed, however long the person took between the preview and the
// commit (a step-up by mail takes minutes), never a later one; an end the
// server cannot have answered for this request is consent_changed.
func TestN5ApprovalCommitsTheEndShownAfterAStepUp(t *testing.T) {
	ctx := context.Background()
	month := func(w *world, req *contracts.AuthorizationRequest) contracts.ConsentDraft {
		d := req.Draft
		d.Since = contracts.MailSince{At: w.clock.now().Add(-30 * 24 * time.Hour).UTC().Truncate(time.Second)}
		return d
	}

	t.Run("new", func(t *testing.T) {
		w := newWorld(t)
		s := w.enclave()
		req := w.start(s, w.person(accountA), w.ask(claudeCode))
		d := month(w, req)
		shown := w.preview(s, w.person(accountA), req, d).Snapshot
		if shown.Change != contracts.ChangeNew {
			t.Fatal(shown)
		}
		// Allow, "Email me a code", the code read and typed: minutes.
		w.clock.add(3 * time.Minute)
		w.allowDraft(s, w.person(accountA), req, d, shown)
		if got := w.connectionOf(s, accountA, claudeCode); !got.EndsAt.Equal(shown.EndsAt) {
			t.Fatalf("committed end %s, shown %s", got.EndsAt, shown.EndsAt)
		}
	})

	t.Run("replace", func(t *testing.T) {
		w := newWorld(t)
		s := w.enclave()
		_, _ = w.connect(s, w.person(accountA), w.ask(claudeCode))
		w.clock.add(time.Hour)
		req := w.start(s, w.person(accountA), w.ask(claudeCode))
		d := month(w, req)
		shown := w.preview(s, w.person(accountA), req, d).Snapshot
		if shown.Change != contracts.ChangeReplace {
			t.Fatal(shown)
		}
		w.clock.add(10 * time.Minute)
		w.allowDraft(s, w.person(accountA), req, d, shown)
		if got := w.connectionOf(s, accountA, claudeCode); !got.EndsAt.Equal(shown.EndsAt) || got.ID == shown.Connection {
			t.Fatalf("committed %s ending %s, shown %s", got.ID, got.EndsAt, shown.EndsAt)
		}
	})

	t.Run("before the request", func(t *testing.T) {
		w := newWorld(t)
		s := w.enclave()
		p := w.person(accountA)
		req := w.start(s, p, w.ask(claudeCode))
		forged := req.Snapshot
		forged.EndsAt = forged.EndsAt.Add(-20 * time.Minute)
		d := req.Draft
		if _, err := s.Decide(ctx, p, req.ID, contracts.AuthorizationDecision{Allow: true, Draft: &d, ModelNotice: req.ModelNotice, Snapshot: &forged}); !errors.Is(err, contracts.ErrConsentChanged) {
			t.Fatal(err)
		}
	})

	t.Run("later by another enclave's clock", func(t *testing.T) {
		w := newWorld(t)
		s := w.enclave()
		req := w.start(s, w.person(accountA), w.ask(claudeCode))
		shown := req.Snapshot
		shown.EndsAt = shown.EndsAt.Add(30 * time.Second)
		w.allowDraft(s, w.person(accountA), req, req.Draft, shown)
		if got := w.connectionOf(s, accountA, claudeCode); !got.EndsAt.Equal(req.Snapshot.EndsAt) {
			t.Fatalf("committed end %s, now %s", got.EndsAt, req.Snapshot.EndsAt)
		}
	})
}
