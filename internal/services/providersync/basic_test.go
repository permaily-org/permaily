package providersync_test

import (
	"testing"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/providerstest"
	"github.com/permaily-org/permaily/internal/services/providersync"
)

func TestBasicIMAPAndGraph(t *testing.T) {
	for _, kind := range []contracts.MailboxKind{contracts.MailboxIMAP, contracts.MailboxOutlook} {
		t.Run(string(kind), func(t *testing.T) {
			w := newWorld(t, kind)
			w.history = 0
			a := w.enclave()
			w.fill()
			id := w.connect(a)
			w.settle(a, id, 2)
			o := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
			w.settle(a, id, 2)
			if !w.stored(a, id, o) {
				for _, c := range w.fake.Calls() {
					t.Logf("%s %+v %+v", c.Method, c.Scope, c.From)
				}
				t.Fatalf("not stored: %+v %+v", readSync(w, a, id), readFolds(w, a, id))
			}
			w.fake.Delete(t, o)
			w.clock.Advance(providersync.PresenceEvery)
			w.settle(a, id, 3)
			if w.stored(a, id, o) {
				t.Fatalf("deleted at the provider, still stored")
			}
			_ = providers.OutcomeOK
		})
	}
}
