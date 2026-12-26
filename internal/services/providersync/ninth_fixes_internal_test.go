package providersync

import (
	"testing"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
)

// TestAResumedUnitJudgesARefusalAgain (the ninth review, X8; Outlook
// 57384): under a unit's nonce a stored copy, a gone message and a refusal
// for a bound (the message's own) are proved to its resumption; a refusal
// for place is proved only while the scope's mark of it is there (the
// fold#'s passed_over, which gives the folder its round once included
// again). One whose mark was lost with the end write of the step that
// refused it is judged again: its place may be back.
func TestAResumedUnitJudgesARefusalAgain(t *testing.T) {
	for _, c := range []struct {
		state  mailboxes.ClaimState
		why    string
		marked bool
		judged bool
	}{
		{mailboxes.ClaimExcluded, mailboxes.ExcludedPlace, false, true},
		{mailboxes.ClaimExcluded, mailboxes.ExcludedPlace, true, false},
		{mailboxes.ClaimExcluded, mailboxes.ExcludedTooLarge, false, false},
		{mailboxes.ClaimStored, "", false, false},
		{mailboxes.ClaimGone, "", false, false},
		{mailboxes.ClaimImporting, "", true, true},
	} {
		st, _ := boxStep(t, contracts.MailboxOutlook)
		o := providers.Occurrence{Kind: contracts.MailboxOutlook, ID: "m1"}
		claim := &mailboxes.ProviderClaim{Occurrence: o, State: c.state, ExcludedWhy: c.why, CheckedIn: "nonce"}
		st.e.cfg.Importer = &stubImporter{read: func() (*mailboxes.ProviderClaim, error) { return claim, nil }}
		u := providers.Unit{Changes: []providers.Change{{Occurrence: o}}}
		scope := "test\x00scope"
		start := &UnitStart{ID: st.unitID(scope, u), Digest: st.unitDigest(u), Nonce: "nonce"}
		judged := false
		_, err := st.runUnit(unitRun{scope: scope, u: u, start: start, placeMarked: c.marked,
			write: func(*UnitStart) error { return nil },
			items: func(providers.Change, *mailboxes.ProviderClaim, bool) *work {
				judged = true
				return nil
			},
		})
		must(t, err)
		if judged != c.judged {
			t.Errorf("%s %q, marked %v, under its unit's nonce: judged again %v", c.state, c.why, c.marked, judged)
		}
	}
}
