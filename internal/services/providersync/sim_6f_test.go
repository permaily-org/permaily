package providersync_test

import (
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
)

// TestSimGmailAddedInAnExcludedPlaceIsNotToldLive (6f, Gmail 63455): a
// Gmail message added in Trash and labelled at once is told to the engine
// by its added record, whose labels are Trash: gmailUnit skips it, and the
// label's change is judged by the message's date (the eighth round's 49293
// ruling). The oracle took it as told live, since the message was included
// by the time the record was served, and counted it owed.
func TestSimGmailAddedInAnExcludedPlaceIsNotToldLive(t *testing.T) {
	for _, c := range []struct {
		labels []string
		live   bool
	}{
		{[]string{"TRASH"}, false},
		{[]string{"INBOX"}, true},
	} {
		p := newSimProvider(contracts.MailboxGmail, newSimSched())
		id := p.gmailAdd(simNewMsg{n: 1, date: time.Now()}, c.labels, false)
		p.gmailRelabel(id, []string{"Label_7"}, false)
		p.refresh(1)
		p.mu.Lock()
		_, err := p.gmailHistory(providers.LiveRequest{Limit: 10})
		oc := p.occ[simOccKey(providers.Occurrence{Kind: contracts.MailboxGmail, ID: id})]
		p.mu.Unlock()
		must(t, err)
		if oc == nil || oc.servedLive != c.live {
			t.Errorf("added with %v, then labelled: told live %v, want %v", c.labels, oc != nil && oc.servedLive, c.live)
		}
	}
}

// TestSimOldEpochJudgedWithTheStepsRetention (6f, IMAP 63067): a step
// decides an old epoch's copy (G2) on the mailbox it read at its start, so
// the oracle judges the date with the longest retention such a step may
// have read: the one before a change made within IngestDeadline counts; one
// changed earlier does not.
func TestSimOldEpochJudgedWithTheStepsRetention(t *testing.T) {
	box := &mailboxes.ProviderBox{RetentionDays: 30}
	o := newSimOracle(&simRun{script: &simScript{Kind: contracts.MailboxIMAP}})
	o.box = box
	o.retentionBefore = []simRetention{{at: time.Now().Add(-2 * time.Second), days: 90}}
	if got := o.retentionDecided(); got != 90 {
		t.Errorf("a change a second ago: judged with %d days, want 90", got)
	}
	o.retentionBefore = []simRetention{{at: time.Now().Add(-mailboxes.IngestDeadline - time.Second), days: 90}}
	if got := o.retentionDecided(); got != 30 {
		t.Errorf("a change older than a step: judged with %d days, want 30", got)
	}
}
