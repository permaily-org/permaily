package providersync_test

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/providerstest"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/services/providersync"
)

// lostMark is the service's Importer whose first Import meets another
// version (I6), the error wrapped as a layer between them would wrap it.
type lostMark struct {
	mailboxes.Importer
	lost atomic.Int32
}

func (l *lostMark) Import(ctx context.Context, b mailboxes.ProviderBox, c *mailboxes.ProviderClaim, m mailboxes.ImportMessage) error {
	if l.lost.Add(1) == 1 {
		return fmt.Errorf("a layer: %w", mailboxes.ErrMarkLost)
	}
	return l.Importer.Import(ctx, b, c, m)
}

// A mark that met another version is matched by identity, not by its text:
// wrapped, it still makes the unit wait for the next step (no fallback, I6),
// never a failed poll, and the message is stored by the next.
func TestAWrappedLostMarkWaits(t *testing.T) {
	w := newWorld(t, contracts.MailboxIMAP)
	w.history = 0
	imp := &lostMark{}
	a := w.enclaveWith(func(c *providersync.Config) { imp.Importer = c.Importer; c.Importer = imp })
	w.fill()
	id := w.connect(a)
	w.settle(a, id, 2)
	o := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	for range 4 {
		w.poll(a, id, providers.OutcomeOK)
		w.clock.Advance(providersync.PollEvery)
	}
	if imp.lost.Load() < 2 || !w.stored(a, id, o) {
		t.Fatalf("imports %d, stored %v", imp.lost.Load(), w.stored(a, id, o))
	}
}
