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

// TestSimFindingGraphRoundsBeginAgainInASettledMailbox (6g, Outlook 67628,
// for the engine's author). The cause:
// graph.go's listed item whose kept place is excluded is placed again with
// readPlace since st.began, links read in this step only; its chain of
// three links never fits a step at 20 s a call (two reads), so the unit is
// cut at every step, and the other enclave reads the round's first page
// again over it (again, RoundOwed). After the
// faults stop, folder f3's round begins from its first page again and again
// (3 times on 44b62f1, 7 on 6g's head), each time with its messages'
// parents read anew (96 and 262 parent reads at 21 s a call), and a round
// read again from its first page owes a reconciliation of every claim (D1,
// owedResets): the 19 writes in the quiet hour. A healthy mailbox finishes
// a folder's round once.
func TestSimFindingGraphRoundsBeginAgainInASettledMailbox(t *testing.T) {
	if raceOn {
		t.Skip("a life of the simulation; run without -race")
	}
	// At 20 s a call and faster the row must progress (ADR 0042, the stated
	// limits). Measured on 5d8e41c and on graph.go with links since the
	// unit's start accepted there: at 20 s, not-quiet (21 writes) and 36
	// steps with a place unsettled, against none and 17; at 12 s, 505
	// against 43. The other enclave's reading of a round's first page (its
	// own kept pages only) stays, the record's cost.
	for _, c := range []struct {
		pace      time.Duration
		unsettled int
	}{{20 * time.Second, 30}, {12 * time.Second, 100}} {
		t.Run(c.pace.String(), func(t *testing.T) {
			sc := generate(67628, contracts.MailboxOutlook, 30)
			sc.Slow.Pace = c.pace
			res := runSim(t, sc, false)
			if len(res.findings) > 0 || res.stats["engine_place_unsettled"] > c.unsettled {
				t.Errorf("a place read again from nothing at every step: %d steps unsettled (want at most %d), rounds begun from the first page %d; findings %v",
					res.stats["engine_place_unsettled"], c.unsettled, res.stats["rounds_from_start_max"], res.findings)
			}
		})
	}
}

// TestSimIMAPLargeListingIsMetWhateverTheClassNow (6h, IMAP 79272): the
// engine enumerates only folders its step's listing includes, and refuses a
// UID listed past MaxMessageBytes by its size, no body read, its claim
// counting it ("for IMAP, listed past the bound"). The folder may have
// taken \Junk a second before the slice was served: the simulator counted
// the message met too large only when its folder was included at that very
// instant, and the claims then counted one more than it met.
func TestSimIMAPLargeListingIsMetWhateverTheClassNow(t *testing.T) {
	p := newSimProvider(contracts.MailboxIMAP, newSimSched())
	p.imapFolderAdd("F2", "")
	p.imapAdd(simNewMsg{n: 1, date: time.Now(), large: true}, "F2")
	p.imapRole("F2", `\Junk`)
	p.mu.Lock()
	validity := p.ifold["F2"].validity
	_, err := p.imapSlice("F2", providers.Position{UIDValidity: validity, UIDNext: 1}, 0, 10, false)
	met := len(p.metLarge)
	p.mu.Unlock()
	must(t, err)
	if met != 1 {
		t.Errorf("a large UID listed to the engine in a folder junk since its listing: met too large %d times, want 1", met)
	}
}
