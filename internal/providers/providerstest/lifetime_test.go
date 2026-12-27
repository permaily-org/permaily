package providerstest

import (
	"context"
	"testing"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
)

// Re-review of #294, finding D: an IMAP session lives as long as the
// context it was opened with: once that context ends the session is
// closed, once, and the next step opens another; a call's own context
// ending fails that call and leaves the session open.
func TestAnIMAPSessionEndsWithItsOpeningContext(t *testing.T) {
	r := &recorder{TB: t}
	f := NewFake(r, contracts.MailboxIMAP)
	step, end := context.WithCancel(context.Background())
	s, err := f.Adapter().Open(step, f.Credential(), &Budget{})
	if err != nil {
		t.Fatal(err)
	}
	// A call's own context ends: that call fails, the session stays.
	call, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.Folders(call); err == nil {
		t.Fatal("a call with an ended context answered")
	}
	if _, err := s.Folders(context.Background()); err != nil {
		t.Fatalf("the session ended with a call's context: %v", err)
	}
	// The step's context ends: the session is closed, and the next opens.
	end()
	next, err := f.Adapter().Open(context.Background(), f.Credential(), &Budget{})
	if err != nil || r.failed() != 0 {
		t.Fatalf("the next session: %v, %d failures", err, r.failed())
	}
	if _, err := s.Folders(context.Background()); err == nil {
		t.Fatal("the ended session answered")
	}
	_ = s.Close() // closing again does nothing
	if _, err := next.Folders(context.Background()); err != nil {
		t.Fatalf("the next session after the old one's close: %v", err)
	}
	_ = next.Close()
	third, err := f.Adapter().Open(context.Background(), f.Credential(), &Budget{})
	if err != nil || r.failed() != 0 {
		t.Fatalf("a third session: %v, %d failures", err, r.failed())
	}
	_ = third.Close()
	_ = providers.ErrClosed
}
