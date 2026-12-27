package providersync_test

import (
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
)

func TestEleventhOracleUndatedListingAndLabelAreDifferent(t *testing.T) {
	for _, labelled := range []bool{false, true} {
		t.Run(map[bool]string{false: "listing_only", true: "included_label_served"}[labelled], func(t *testing.T) {
			p := newSimProvider(contracts.MailboxGmail, newSimSched())
			labels := []string{"INBOX"}
			if labelled {
				labels = []string{"TRASH"}
			}
			id := p.gmailAdd(simNewMsg{n: 1, date: time.Time{}}, labels, false)
			p.mu.Lock()
			baseline := p.seq
			p.mu.Unlock()
			box := &mailboxes.ProviderBox{ConnectedAt: time.Now().Add(-time.Hour), HistoryDays: 30, RetentionDays: 90}
			p.mu.Lock()
			p.occ[simOccKey(providers.Occurrence{Kind: contracts.MailboxGmail, ID: id})].arrived = time.Now().Add(-24 * time.Hour)
			p.mu.Unlock()
			// The message existed before connection. Only the second case has
			// an included label change delivered after connection.
			if labelled {
				p.gmailRelabel(id, []string{"INBOX"}, false)
				p.refresh(1)
				p.mu.Lock()
				_, err := p.gmailHistory(providers.LiveRequest{From: providers.Position{HistoryID: baseline}, Limit: 10})
				p.mu.Unlock()
				must(t, err)
			}
			r := &simRun{script: &simScript{Kind: contracts.MailboxGmail, RetentionDays: 90}, prov: p}
			o := newSimOracle(r)
			o.box = box
			oc := p.occOf(simOccKey(providers.Occurrence{Kind: contracts.MailboxGmail, ID: id}))
			want := expMustNot
			if labelled {
				want = expMust
			}
			got, why := o.admissionByDate(oc, mailboxes.ProviderClaim{}, contracts.MailboxSync{})
			if got != want {
				t.Fatalf("labelled=%v: oracle expectation %v (%s), want %v", labelled, got, why, want)
			}
		})
	}
}
