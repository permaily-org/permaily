package providersync_test

import (
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
)

// The simulation's findings, each shrunk to a short life and pinned
// (docs/testing.md, "The simulation"). Each case says which rule of the
// oracle its life breaks today: the test fails when that stops being so,
// and the engine's fix then sets want to "" so the case guards it.
var simPinned = []struct {
	name   string
	defect string
	want   string
	script *simScript
}{
	{
		// D1: a Graph round read again from its first page forgets what an
		// earlier attempt held: an attempt copied f1/sub's mail and its end
		// write did not land; the round read again from its first page lists
		// the folder as it is then, and its delta link starts after message
		// 10 was deleted for good, so its copy is never checked (shrunk from
		// outlook seed 103 at b1a6f0e).
		name: "a Graph round started again keeps the copy of a message deleted for good", defect: "D1", want: "",
		script: &simScript{
			Seed: 103, Kind: "outlook", HistoryDays: 30, RetentionDays: 90, Unlabelled: 0, PassEvery: 36 * time.Second,
			Faults:    simFaultRates{StoreFail: 36, StoreLost: 1, StoreSlow: 17, StoreNever: 2, ProvThrottle: 0, ProvFail: 22, ProvSlow: 26, ProvNever: 1, ProvPage: 0, ProvNone: 5},
			FaultsFor: 168 * time.Minute, Settle: 360 * time.Minute,
			History: []simStep{
				{At: 0, Op: "add", N: 1, S: "deleted", D: 5, F: 2},
				{At: 0, Op: "add", N: 2, S: "f1/sub", D: 5},
				{At: 0, Op: "add", N: 3, S: "f1", D: 1},
				{At: 0, Op: "add", N: 4, S: "archive", D: 5},
				{At: 0, Op: "add", N: 7, S: "archive", D: 1},
			},
			Steps: []simStep{
				{At: time.Duration(285744479162), Op: "crash", S: "A"},
				{At: time.Duration(285744479162), Op: "restart", S: "A"},
				{At: time.Duration(310226567760), Op: "add", N: 10, S: "f1/sub"},
				{At: time.Duration(3667311559936), Op: "reconnect"},
				{At: time.Duration(3708532532010), Op: "move", N: 1, S: "f1"},
				{At: time.Duration(4000729198719), Op: "add", N: 11, S: "f2"},
				{At: time.Duration(4413348957563), Op: "crash", S: "B"},
				{At: time.Duration(4533348957563), Op: "restart", S: "B"},
				{At: time.Duration(9883354424350), Op: "purge", N: 10},
			},
		},
	},
	{
		// D2: a message too large to copy is counted again by every pass
		// that meets it: the backfill, then a reset's enumeration.
		name: "a Gmail message too large is counted twice across a reset", defect: "D2", want: "",
		script: &simScript{
			Seed: 19, Kind: "gmail", HistoryDays: 30, RetentionDays: 90, Unlabelled: 1, PassEvery: 31 * time.Second,
			FaultsFor: 80 * time.Minute, Settle: 360 * time.Minute,
			History: []simStep{
				{At: 0, Op: "add", N: 3, S: "important", D: 5, F: 1},
			},
			Steps: []simStep{
				{At: time.Duration(8050935985744), Op: "lose", S: "archive"},
			},
		},
	},
	{
		// D4: a live IMAP message without a date was copied by a writer
		// that stopped before its mark (the copy published, the claim left
		// importing); the folder's UIDVALIDITY changes; the stale import's
		// takeover reads the body, the server answers the old UID not
		// found, and the takeover ends deleting: the copy G2 retains is
		// deleted, and the new epoch's enumeration does not admit an
		// undated message, so the person loses it (shrunk from imap seed
		// 10564 at b1a6f0e).
		name: "an IMAP reset's stale import deletes a published copy G2 retains", defect: "D4", want: "",
		script: &simScript{
			Seed: 10564, Kind: "imap", HistoryDays: 90, RetentionDays: 90, Unlabelled: 0, PassEvery: 23 * time.Second,
			Faults:    simFaultRates{StoreFail: 28, StoreLost: 10, StoreSlow: 9, StoreNever: 6, ProvThrottle: 8, ProvFail: 26, ProvSlow: 13, ProvNever: 3, ProvPage: 0, ProvNone: 0},
			FaultsFor: 111 * time.Minute, Settle: 360 * time.Minute,
			History: []simStep{
				{At: 0, Op: "add", N: 1, S: "F1", D: 5},
				{At: 0, Op: "add", N: 2, S: "F2", D: 3},
				{At: 0, Op: "add", N: 3, S: "Archive", D: 4},
				{At: 0, Op: "add", N: 4, S: "F1/Sub", D: 5},
				{At: 0, Op: "add", N: 7, S: "F2", D: 3},
			},
			Steps: []simStep{
				{At: time.Duration(128127159273), Op: "add", N: 9, S: "F1"},
				{At: time.Duration(186543363634), Op: "add", N: 10, S: "F1", D: 3},
				{At: time.Duration(646741973836), Op: "lose"},
			},
		},
	},
	{
		// D5: after a reset, a folder becomes excluded (here \Trash): no
		// new epoch's enumeration will read it, so G2's condition never
		// holds; the old epoch's copies are not retained but checked again
		// at every pass, and the reconciliation that owes them never ends
		// (the mailbox stays "Catching up") (shrunk from imap seed 10996).
		name: "an old epoch's copy in a folder no enumeration reads is checked for ever", defect: "D5", want: "",
		script: &simScript{
			Seed: 10996, Kind: "imap", HistoryDays: 30, RetentionDays: 365, Unlabelled: 0, PassEvery: 58 * time.Second,
			Faults:    simFaultRates{StoreFail: 19, StoreLost: 7, StoreSlow: 1, StoreNever: 5, ProvThrottle: 0, ProvFail: 0, ProvSlow: 23, ProvNever: 4, ProvPage: 0, ProvNone: 0},
			FaultsFor: 76 * time.Minute, Settle: 360 * time.Minute,
			History: []simStep{
				{At: 0, Op: "add", N: 1, S: "F2", D: 5},
				{At: 0, Op: "add", N: 2, S: "F1", D: 5},
				{At: 0, Op: "add", N: 3, S: "F1", D: 3},
				{At: 0, Op: "add", N: 4, S: "F2", D: 1},
			},
			Steps: []simStep{
				{At: time.Duration(13795468659), Op: "add", N: 5, S: "F2"},
				{At: time.Duration(135215809546), Op: "lose"},
				{At: time.Duration(158370171011), Op: "revoke"},
				{At: time.Duration(1838370171011), Op: "reconnect"},
				{At: time.Duration(5709191237501), Op: "frole", S: "F1", T: "\\Trash"},
			},
		},
	},
	{
		// D8: an old epoch's copy G2 kept, in a folder now excluded whose
		// fold# stays at the old epoch, was read and written again by each
		// hourly presence pass, though nothing checks it more (found by the
		// long run after D1 to D7; imap seed 60, size 30, as generated).
		name: "a kept old epoch's copy is checked by no presence pass", defect: "D8", want: "",
		script: generate(60, contracts.MailboxIMAP, 30),
	},
	// Found by the long run of 12,000 lives after D1 to D8 (generated
	// lives, size 30, pinned as generated):
	{
		// D10: a stale import whose parent no listing places waited for
		// ever, and held its reconciliation with it. The import stays open
		// ("not terminal"), and the reconciliation passes over it.
		name: "a reconciliation passes over an import no listing places", defect: "D10", want: "",
		script: generate(1674, contracts.MailboxOutlook, 30),
	},
	{
		// D11 (D1's other face): a round read again from its first page,
		// whose step's write was lost, replayed from the page kept in
		// memory: the restart is told by the page's content, kept or read.
		name: "a Graph round restarted is told by its first page's content", defect: "D11", want: "",
		script: generate(2007, contracts.MailboxOutlook, 30),
	},
	{
		// D12: every fold# lost, the resync it started baselined each
		// folder as new, not as a reset's: an old epoch's copy waited for
		// ever for a reset's enumeration that would never come. A lost
		// checkpoint is a reset (G4): its cursors are a reset's.
		name: "a cursor baselined by a lost checkpoint's resync is a reset's", defect: "D12", want: "",
		script: generate(2912, contracts.MailboxIMAP, 30),
	},
	{
		// D13 (the fourth review's round): a copy kept away under junk was
		// handed off, its watcher dropped, on the walk's stale listing of
		// its folder; the folder purged later, the copy of a message gone
		// stayed. A handoff is decided on the place read in its step.
		name: "a kept-away copy's watcher is dropped only on a place read now", defect: "D13", want: "",
		script: generate(1471, contracts.MailboxOutlook, 30),
	},
	{
		// D14 (the fourth review's round): a message dated ahead was
		// refused by its new epoch's enumeration while its date was still
		// ahead; days later the old epoch's copy was judged by today's
		// clock and deleted, its only copy. oldEpoch judges as the
		// enumeration did (EnumBegan).
		name: "an old epoch's copy the enumeration refused as dated ahead is kept", defect: "D14", want: "",
		script: generate(503, contracts.MailboxIMAP, 30),
	},
	{
		// D15 (the fourth review's round): a folder moved back from
		// Deleted Items under the inbox still looked excluded to a step
		// whose discovery was older; its delta's addition was passed over
		// and the cursor moved past it, and the re-inclusion's round later
		// refused the message by its date. An excluded folder's additions
		// are passed over only on its place read in the step.
		name: "an excluded folder's additions are passed over only on its place read now", defect: "D15", want: "",
		script: generate(2590, contracts.MailboxOutlook, 30),
	},
	{
		// D16 (the fourth review's round): a check of a copy whose message
		// was in Deleted Items got no fact; the copy stayed, rightly, but
		// unwatched, and the message only moved among excluded folders
		// after: it was never checked again. A copy that stays keeps its
		// away# watcher, whatever the answer.
		name: "a copy checked with no answer keeps its watcher", defect: "D16", want: "",
		script: generate(3768, contracts.MailboxOutlook, 30),
	},
	{
		// S3, D20, D23 (the fifth review of #310): a slow Outlook life (21
		// seconds a call, store reads slow and some held to their deadline,
		// to its end). Every fold# read once a step for the reset debts
		// left the provider nothing; the reconciliation never had a turn
		// before the deltas; an import deferred for its step's time waited
		// a poll, and the inbox's message hours.
		name: "a slow Outlook mailbox keeps up", defect: "D20", want: "",
		script: generate(14, contracts.MailboxOutlook, 24),
	},
	{
		// D20, D21, D22 (the fifth review of #310): a slow IMAP life (23
		// seconds a call, the login one more), its INBOX's UIDVALIDITY
		// changed. Each step found the reset again with no time for its
		// baseline; the folders' live reads took every visit, so the
		// enumeration and the reconciliation never ended.
		name: "a slow IMAP mailbox resets and keeps up", defect: "D21", want: "",
		script: generate(15, contracts.MailboxIMAP, 24),
	},
	{
		// D21: a slow IMAP life whose presence checks never ran: the copy
		// of a message expunged stayed.
		name: "a slow IMAP mailbox checks its folders' presence", defect: "D21", want: "",
		script: generate(146, contracts.MailboxIMAP, 24),
	},
}

func TestSimPinned(t *testing.T) {
	if raceOn {
		t.Skip("the pinned lives run without -race; TestSim covers the code under it")
	}
	for _, c := range simPinned {
		t.Run(c.defect+" "+c.name, func(t *testing.T) {
			res := runSim(t, c.script, false)
			got := ""
			for _, f := range res.findings {
				if c.want != "" && f.Rule == c.want {
					got = f.Rule
				}
			}
			switch {
			case c.want != "" && got == "":
				t.Errorf("%s no longer breaks %q (fixed? then set want to \"\"): %v", c.defect, c.want, res.findings)
			case c.want == "" && len(res.findings) > 0:
				t.Errorf("%s: %v", c.defect, res.findings)
			}
		})
	}
}
