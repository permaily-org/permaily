package providersync_test

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/inbox"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/providerstest"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/services/providersync"
)

// lostMark is the service's Importer whose first Import meets another
// version (I6), the error wrapped as a layer between them would wrap it: as
// played, nobody else wrote, another writer wrote the claim, or this very
// Import's mark landed and its answer was lost.
type lostMark struct {
	mailboxes.Importer
	lost atomic.Int32
	how  string
	bump func(c *mailboxes.ProviderClaim, mailbox string)
}

func (l *lostMark) Import(ctx context.Context, b mailboxes.ProviderBox, c *mailboxes.ProviderClaim, m mailboxes.ImportMessage) error {
	if l.lost.Add(1) == 1 {
		switch l.how {
		case "another":
			l.bump(c, b.Box.MailboxID)
		case "own":
			if err := l.Importer.Import(ctx, b, c, m); err != nil {
				return err
			}
		}
		return fmt.Errorf("a layer: %w", mailboxes.ErrMarkLost)
	}
	return l.Importer.Import(ctx, b, c, m)
}

// A mark that met another version is matched by identity, not by its text,
// and decided by what the claim holds, read again (I6; the ninth review,
// X2): another writer's version is a wait by design, never a failed poll;
// this Import's own mark, its answer lost, is the claim ended; nobody else
// having written, the poll left its work undone and is not OK. Each way the
// message is stored, by the next poll at the latest.
func TestAWrappedLostMarkWaits(t *testing.T) {
	for _, c := range []struct {
		how  string
		want providers.Outcome
	}{
		{"another", providers.OutcomeOK},
		{"own", providers.OutcomeOK},
		{"nobody", providers.OutcomeTimeout},
	} {
		t.Run(c.how, func(t *testing.T) {
			w := newWorld(t, contracts.MailboxIMAP)
			w.history = 0
			imp := &lostMark{how: c.how}
			imp.bump = func(cl *mailboxes.ProviderClaim, mailbox string) {
				ent, err := w.st.Memory.GetEntry(bg, inbox.Partition(mailbox), cl.Key)
				must(t, err)
				must(t, w.st.Memory.PutEntry(bg, ent))
			}
			a := w.enclaveWith(func(cfg *providersync.Config) { imp.Importer = cfg.Importer; cfg.Importer = imp })
			w.fill()
			id := w.connect(a)
			w.settle(a, id, 2)
			o := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
			if got := w.poll(a, id); got != c.want {
				t.Fatalf("the poll whose mark met another version (%s): %q, want %q", c.how, got, c.want)
			}
			for range 3 {
				w.clock.Advance(providersync.PollEvery)
				w.poll(a, id)
			}
			if !w.stored(a, id, o) {
				t.Fatalf("imports %d, stored %v", imp.lost.Load(), w.stored(a, id, o))
			}
		})
	}
}
