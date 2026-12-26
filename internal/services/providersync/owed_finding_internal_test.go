package providersync

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
)

// owedWrites counts the claim writes an owed takeover makes.
type owedWrites struct {
	*stubImporter
	writes int
}

var errOwedWrote = errors.New("the owed takeover wrote the claim")

func (s *owedWrites) Transit(context.Context, mailboxes.ProviderBox, *mailboxes.ProviderClaim, mailboxes.ClaimWrite) error {
	s.writes++
	return errOwedWrote
}

// TestOwedTakeoverOfAClaimFinishedSinceWritesNothing (6g, Gmail 69978, for
// the engine's author; run with PROVIDERSYNC_SIM_FINDINGS=1): an enclave's
// walk of the claims noted a claim left importing past TallyEvery and owed
// it a takeover (oweFinish, D35, U6); the other enclave took it over and
// stored it, and checked it again in a reconciliation; the first enclave's
// next poll came hours later (the other polled every time), and its
// finishOwed (units.go) checked the stored claim all the same: a checking
// and a stored write in a settled mailbox's quiet hour. The owed memory has
// no bound in time (only OwedTriesMax tries, one a poll of that enclave) and
// is not judged again by the claim read now (leftOver).
func TestOwedTakeoverOfAClaimFinishedSinceWritesNothing(t *testing.T) {
	if os.Getenv("PROVIDERSYNC_SIM_FINDINGS") == "" {
		t.Skip("an open finding of the engine's: PROVIDERSYNC_SIM_FINDINGS=1 runs it")
	}
	st, _ := boxStep(t, contracts.MailboxGmail)
	o := providers.Occurrence{Kind: contracts.MailboxGmail, ID: "m1"}
	stored := &mailboxes.ProviderClaim{Occurrence: o, State: mailboxes.ClaimStored, Message: "msg", ClaimedAt: st.e.now().Add(-9 * time.Hour), CheckedAt: st.e.now().Add(-3 * time.Hour)}
	imp := &owedWrites{stubImporter: &stubImporter{read: func() (*mailboxes.ProviderClaim, error) { c := *stored; return &c, nil }}}
	st.e.cfg.Importer = imp
	st.e.oweFinish(st.id(), o)
	if err := st.finishOwed(); err != nil && !errors.Is(err, errOwedWrote) {
		t.Fatal(err)
	}
	if imp.writes != 0 {
		t.Errorf("an owed takeover of a claim stored since wrote it %d times", imp.writes)
	}
}
