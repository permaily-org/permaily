package providersync_test

import (
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
)

// The simulation's findings, each shrunk to a short life and pinned
// (docs/testing.md, "The simulation"). Each case says which rule of the
// oracle its life breaks today: the test fails when that stops being so,
// and the engine's fix then sets want to "" so the case guards it. A case
// with later plays its life with the later models on (an IMAP server past
// its stated pace, many Graph folders), as the long run played it.
var simPinned = []struct {
	name   string
	defect string
	want   string
	script *simScript
	later  bool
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
		// Outlook 3134 (the fifth review of #310): an addition told live,
		// dated three days ahead; a lost checkpoint reset every folder
		// before its import finished, and the round passed it over by its
		// date. The owner keeps the admission rule (choice 36): a claim
		// told live is finished whatever its date
		// (TestALostPositionFinishesAClaimToldLive), and with no claim the
		// loss is choice 36's cost, which the oracle excuses only on its
		// terms. The life as it was generated then; the simulation no
		// longer makes a folder under a purged one, so it now plays clean.
		name: "an addition told live before a lost checkpoint", defect: "3134", want: "",
		script: &simScript{
			Seed: 3134, Kind: "outlook", HistoryDays: 30, RetentionDays: 30, Unlabelled: 0, PassEvery: 45 * time.Second,
			Faults:    simFaultRates{StoreFail: 0, StoreLost: 0, StoreSlow: 0, StoreNever: 0, ProvThrottle: 0, ProvFail: 0, ProvSlow: 0, ProvNever: 0, ProvPage: 0, ProvNone: 0, StoreSlowRead: 0, ProvEpoch: 0},
			FaultsFor: 86 * time.Minute, Settle: 360 * time.Minute,
			History: []simStep{
				{At: 0, Op: "add", N: 1, S: "f1", D: 1},
				{At: 0, Op: "add", N: 2, S: "f1/a/b/c/d/e/f/g", D: 5},
				{At: 0, Op: "add", N: 3, S: "junk", D: 1},
				{At: 0, Op: "add", N: 4, S: "f1", D: 2},
				{At: 0, Op: "add", N: 5, S: "f1/a/b/c/d/e/f/g", D: 5},
				{At: 0, Op: "add", N: 6, S: "f1/sub", D: 3, F: 8},
				{At: 0, Op: "add", N: 7, S: "deleted", D: 5},
				{At: 0, Op: "add", N: 8, S: "f1/sub", D: 2},
				{At: 0, Op: "add", N: 9, S: "f2", D: 1},
				{At: 0, Op: "add", N: 10, S: "f2", D: 5},
				{At: 0, Op: "add", N: 11, S: "f1/sub", D: 5},
			},
			Steps: []simStep{
				{At: time.Duration(34847604658), Op: "move", N: 1, S: "archive"},
				{At: time.Duration(93846245928), Op: "purge", N: 2},
				{At: time.Duration(217360934126), Op: "lose"},
				{At: time.Duration(318609502954), Op: "crash", S: "A"},
				{At: time.Duration(379402572481), Op: "restore", N: 3},
				{At: time.Duration(488732494265), Op: "purge", N: 1},
				{At: time.Duration(505641207191), Op: "crash", S: "A"},
				{At: time.Duration(546657133448), Op: "fdel", S: "f2"},
				{At: time.Duration(575705647268), Op: "outage", D: 1440},
				{At: time.Duration(581530881805), Op: "add", N: 12, S: "f1/a/b/c/d/e/f/g"},
				{At: time.Duration(604135122156), Op: "add", N: 13, S: "sent"},
				{At: time.Duration(697979540252), Op: "pdelete", N: 3},
				{At: time.Duration(743886235577), Op: "purge", N: 7},
				{At: time.Duration(777492733093), Op: "move", N: 13, S: "f1/a/b/c/d/e/f/g"},
				{At: time.Duration(892367112973), Op: "fadd", S: "f1/sub", T: "junk"},
				{At: time.Duration(941321599578), Op: "add", N: 14, S: "inbox"},
				{At: time.Duration(1039041100458), Op: "fpurge", S: "f1/sub"},
				{At: time.Duration(1132039990479), Op: "move", N: 13, S: "junk"},
				{At: time.Duration(1151420174226), Op: "fpurge", S: "f1"},
				{At: time.Duration(1274142624392), Op: "touch", N: 7},
				{At: time.Duration(1351194456635), Op: "restore", N: 13},
				{At: time.Duration(1432163195351), Op: "move", N: 13, S: "f1/a/b/c/d/e/f/g"},
				{At: time.Duration(1504846898563), Op: "fadd", S: "f2", T: "f1"},
				{At: time.Duration(1556029607153), Op: "fadd", S: "f2", T: "deleted"},
				{At: time.Duration(1605147327819), Op: "revoke"},
				{At: time.Duration(3645147327819), Op: "reconnect"},
				{At: time.Duration(3701365830843), Op: "purge", N: 13},
				{At: time.Duration(3714548281851), Op: "purge", N: 13},
				{At: time.Duration(3774461945396), Op: "add", N: 15, S: "f1"},
				{At: time.Duration(3862177389441), Op: "touch", N: 15},
				{At: time.Duration(3950691783110), Op: "add", N: 16, S: "f1", D: 4},
				{At: time.Duration(3990168169319), Op: "purge", N: 13},
				{At: time.Duration(4035019487633), Op: "add", N: 17, S: "f1", F: 4},
				{At: time.Duration(4161443547623), Op: "purge", N: 17},
				{At: time.Duration(4246932365374), Op: "crash", S: "A"},
				{At: time.Duration(4326627090470), Op: "touch", N: 17},
				{At: time.Duration(4385348516102), Op: "pdelete", N: 17},
				{At: time.Duration(5165348516102), Op: "move", N: 17, S: "deleted"},
				{At: time.Duration(6365348516102), Op: "restore", N: 17},
				{At: time.Duration(6490318800344), Op: "pdelete", N: 17},
				{At: time.Duration(7030318800344), Op: "move", N: 17, S: "junk/s/t/u/v/w/x/y"},
				{At: time.Duration(7450318800344), Op: "restore", N: 17},
				{At: time.Duration(7455590925125), Op: "crash", S: "B"},
				{At: time.Duration(7755590925125), Op: "restart", S: "B"},
				{At: time.Duration(7866327191105), Op: "move", N: 14, S: "archive"},
				{At: time.Duration(7870141493932), Op: "crash", S: "B"},
				{At: time.Duration(8230141493932), Op: "restart", S: "B"},
				{At: time.Duration(8252039792206), Op: "add", N: 18, S: "f1/sub"},
				{At: time.Duration(8274372951170), Op: "move", N: 17, S: "f1/sub"},
				{At: time.Duration(8324412399620), Op: "add", N: 19, S: "archive"},
				{At: time.Duration(8407689316401), Op: "move", N: 1, S: "f2"},
				{At: time.Duration(8415688841922), Op: "move", N: 18, S: "f1/a/b/c/d/e/f/g"},
				{At: time.Duration(8432406671030), Op: "move", N: 1, S: "junk"},
				{At: time.Duration(8473601346849), Op: "retention", D: 30},
				{At: time.Duration(8488072178630), Op: "move", N: 19, S: "junk/sub"},
				{At: time.Duration(8581232834902), Op: "add", N: 20, S: "archive", D: 2},
				{At: time.Duration(8605788451138), Op: "add", N: 21, S: "junk/sub"},
				{At: time.Duration(8693954742431), Op: "fadd", S: "f2", T: "inbox"},
				{At: time.Duration(8765668045069), Op: "fadd", S: "junk/sub", T: "f1"},
				{At: time.Duration(8776938480583), Op: "purge", N: 19},
				{At: time.Duration(8870446030351), Op: "touch", N: 19},
				{At: time.Duration(8900042388535), Op: "fpurge", S: "f1"},
				{At: time.Duration(9008043833436), Op: "move", N: 16, S: "archive"},
			},
		},
	},
	{
		// D21: a slow IMAP life whose presence checks never ran: the copy
		// of a message expunged stayed.
		name: "a slow IMAP mailbox checks its folders' presence", defect: "D21", want: "",
		script: generate(146, contracts.MailboxIMAP, 24),
	},
	{
		// D26: a slow life whose enclaves had all crashed settled thirty
		// days with none running; one started after copied what it owed
		// past its retention (the simulation's fault: it now starts one
		// before the probe).
		name: "a slow life settles with an engine running", defect: "D26", want: "",
		script: generate(434, contracts.MailboxOutlook, 30),
	},
	{
		// D27: a slow IMAP import taken over stale whose message was gone
		// read its body first, and the Evidence a gone body needs never fit
		// after it: the claim was written every step for a month.
		name: "a slow IMAP stale import of a gone message ends", defect: "D27", want: "",
		script: generate(1316, contracts.MailboxIMAP, 30),
	},
	{
		// D28: a slow Gmail import taken over stale, its message deleted:
		// the body's 404 asked the Evidence again, which never fit, and
		// the probe waited behind it.
		name: "a slow Gmail stale import's 404 ends it", defect: "D28", want: "",
		script: generate(1890, contracts.MailboxGmail, 30),
	},
	{
		// D29: the hourly pass's looks at copies kept away deep, read
		// before the turns, took a step from a live import.
		name: "the hourly looks leave live work its turns", defect: "D29", want: "",
		script: generate(1303, contracts.MailboxOutlook, 30),
	},
	{
		// D31: a slow Graph reconciliation wrote every claim of its batch
		// checking, then had time for two or three Evidences: the rest
		// stayed checking, each taken over and written again once stale,
		// and the inbox's message waited a day.
		name: "a slow reconciliation writes only the checks that fit", defect: "D31", want: "",
		script: generate(611, contracts.MailboxOutlook, 30),
	},
	{
		// D32: a reset's debt and a folder's absence each restarted the
		// reconciliation the other had begun in the same step, every poll,
		// for a month; none ever ended.
		name: "a reset's debt and a gone folder share one reconciliation", defect: "D32", want: "",
		script: generate(458, contracts.MailboxOutlook, 30),
	},
	{
		// D30: an enclave whose walk the other had outdated forgot it and
		// gave its first step to a whole walk; the inbox's message waited
		// a poll. It now keeps that walk while it is used within KeepFor.
		name: "an enclave back reads on its outdated walk while it walks again", defect: "D30", want: "",
		script: generate(1869, contracts.MailboxOutlook, 30),
	},
	{
		// D30: freezing folder changes on a walk the other enclave had
		// outdated, while the enclaves took turns, kept a new folder from
		// ever being read: its mail was missed (a P1).
		name: "enclaves taking turns still add a new folder", defect: "D30", want: "",
		script: generate(3069, contracts.MailboxOutlook, 30),
	},
	{
		// D33: the world invalidated the access token twice in one poll;
		// the second 401, after a step that had read with the refreshed
		// token, broke a grant whose refresh still worked.
		name: "a token invalidated twice in a poll keeps the grant", defect: "D33", want: "",
		script: generate(833, contracts.MailboxGmail, 30),
	},
	{
		// D33: the world invalidated the token again between its refresh
		// and its first use; one such refusal broke the grant.
		name: "a fresh token refused once keeps the grant", defect: "D33", want: "",
		script: generate(680, contracts.MailboxOutlook, 30),
	},
	{
		// D34: a Graph delta unit waited on another enclave's younger
		// claim and its page was kept, standing for the inbox's live read
		// for an hour: the probe waited behind it.
		name: "a waiting unit does not hide new mail", defect: "D34", want: "",
		script: generate(6284, contracts.MailboxOutlook, 30),
	},
	{
		// The oracle (fresh seeds): an IMAP occurrence expunged in its own
		// epoch, then its folder revalidated, is gone, not an old epoch's
		// copy that must wait for the new one.
		name: "an occurrence expunged before its folder's new epoch is gone", defect: "G2", want: "",
		script: generate(6422, contracts.MailboxIMAP, 30),
	},
	{
		// G2's named cost (fresh seeds): a message that left an IMAP folder
		// and came back after the new epoch's baseline is a live addition;
		// its old epoch's copy may go first, the end's "missed" holding it
		// to its copy.
		name: "a message back after the new epoch's baseline is copied by the live stream", defect: "G2", want: "",
		script: generate(5614, contracts.MailboxIMAP, 30),
	},
	{
		// D35 (fresh seeds): a stale import ended deleting on evidence, its
		// copy deleted and its claim's last write failed; no later event
		// named the message, and the claim stayed deleting.
		name: "a deletion whose last write failed is finished", defect: "D35", want: "",
		script: generate(5885, contracts.MailboxOutlook, 30),
	},
	{
		// The oracle (fresh seeds): a claim made again after its entry
		// expired owes nothing of the old claim's refusal.
		name: "a claim made again after it expired owes no old refusal", defect: "oracle", want: "",
		script: generate(9485, contracts.MailboxGmail, 30),
	},
	{
		// The simulation (fresh seeds): a slow life's probe begins once a
		// poll has succeeded since the faults stopped, not when the
		// schedule merely counts no failure.
		name: "a slow life is probed after a poll succeeds", defect: "oracle", want: "",
		script: generate(10746, contracts.MailboxGmail, 30),
	},
	{
		// D37 (fresh seeds): a slow Gmail life read its history page again
		// for every message, and an effect cut by the step's time ended the
		// poll; behind them and two unreadable messages, the probe waited
		// past a bound that counted neither its backlog nor the unreadable
		// reads' waits.
		name: "a slow Gmail mailbox keeps its history page", defect: "D37", want: "",
		script: generate(15222, contracts.MailboxGmail, 30),
	},
	{
		// D38 (fresh seeds): a slow mailbox's refresh walk spans hours, so
		// a listing hours old still listed a folder deleted for good; the
		// folder was unmarked and marked gone in turn, a reconciliation
		// started each time. Unmarked now only on its own read.
		name: "a deleted folder's mark holds against an old listing", defect: "D38", want: "",
		script: generate(15472, contracts.MailboxOutlook, 30),
	},
	{
		// D39 (fresh seeds, a P1): a message eight links deep, at 21
		// seconds a call, its stale import's body read with no time left
		// for the parent after it while the hourly pass shared the step:
		// it and the message behind it in its unit never copied.
		name: "a deep import fits its step beside the pass", defect: "D39", want: "",
		script: generate(13587, contracts.MailboxOutlook, 30),
	},
	{
		// The stated cost (the owner's ruling, fresh seeds): an import cut
		// by its step's deadline before its body is copied at the first
		// poll past ClaimStale; the probe's longer bound applies to it
		// alone (probe_import_cut_by_time).
		name: "an import cut by time is copied at the next poll", defect: "cost", want: "",
		script: generate(13770, contracts.MailboxOutlook, 30),
	},
	{
		// The simulation (fresh seeds): a message's unreadable reads
		// counted below zero made a slow probe's bound negative.
		name: "a slow probe's bound counts no read below zero", defect: "oracle", want: "",
		script: generate(14619, contracts.MailboxGmail, 30),
	},
	{
		// D40 (fresh seeds, a P1): a folder in Deleted Items had a message's
		// addition passed over and its fold# moved past it; the sync entry
		// never kept the exclusion, so the folder's return under the inbox
		// gave it no round and the message was never copied.
		name: "a folder back from an exclusion gets its round", defect: "D40", want: "",
		script: generate(19190, contracts.MailboxOutlook, 30),
	},
	{
		// D41: an IMAP rotation counted the folders settled among every
		// cursor, gone ones included, and a probe's folder waited past
		// its bound.
		name: "a rotation counts the folders it rotates", defect: "D41", want: "",
		script: generate(17378, contracts.MailboxIMAP, 30),
	},
	{
		// D42: the reconciliation's batch counted a stale import whose
		// parent was kept as one call, not its body and the parent after
		// it: the import was taken over at every poll, never decided, and
		// the reconciliation never ended.
		name: "a batch counts a kept import's body", defect: "D42", want: "",
		script: generate(19936, contracts.MailboxOutlook, 30),
	},
	{
		// D42: the same, a stale import nine links deep.
		name: "a batch counts a deep import's body", defect: "D42", want: "",
		script: generate(17908, contracts.MailboxOutlook, 30),
	},
	{
		// D43: an enclave back hours later baselined again an IMAP folder
		// another had reset, from a reset it had found and owed.
		name: "an owed reset is paid by another's", defect: "D43", want: "",
		script: generate(16067, contracts.MailboxIMAP, 30),
	},
	{
		// The probe's watch read the schedule before its last play, not
		// after: a poll failing during it earned a backoff the bound did
		// not see.
		name: "a slow probe reads the schedule after its last play", defect: "oracle", want: "",
		script: generate(17739, contracts.MailboxIMAP, 30),
	},
	{
		// Fresh seeds on 6a9cde0: an IMAP reconciliation that never ended
		// in thirty days; passes from U3 (fold# entries read by their
		// listing and kept across the poll's steps).
		name: "a slow IMAP reconciliation ends", defect: "U3", want: "",
		script: generate(25198, contracts.MailboxIMAP, 30),
	},
	{
		// D44 (fresh seeds on 6a9cde0): a message in a folder past
		// MaxFolderDepth, its import unplaced at every takeover for a
		// month, held the inbox's unit and three messages behind it.
		name: "a message past the depth bound holds no unit", defect: "D44", want: "",
		script: generate(29985, contracts.MailboxOutlook, 30),
	},
	{
		// U10 (fresh seeds on a Mac, 6a9cde0): a page read again with the
		// same changes resumed its unit and moved the inbox's cursor to
		// the newer reading's link, past a message's return; it passes
		// here on every tree, and is pinned for the architectures it fails on.
		name: "a resumed unit moves where its reading said", defect: "U10", want: "",
		script: generate(35158, contracts.MailboxOutlook, 30),
	},
	{
		// U11 (fresh seeds on 6b): an add-only round blanked the inbox's
		// live position and its unit, and a live addition the snapshot
		// refused by date was never decided.
		name: "an add-only round keeps the live position", defect: "U11", want: "",
		script: generate(40489, contracts.MailboxOutlook, 30),
	},
	{
		// D44 (fresh seeds on 6b): a folder's unit held for a month by an
		// import past MaxFolderDepth, as 29985's; the depth fix alone ends
		// it on 6b.
		name: "a slow outlook life settles its rounds", defect: "D44", want: "",
		script: generate(36206, contracts.MailboxOutlook, 30),
	},
	{
		// Fresh seeds on 6c: a takeover the walk owed, of a claim with no
		// date, stored a message outside the window.
		name: "a walk's takeover is judged by its date", defect: "W-admission", want: "",
		script: generate(44778, contracts.MailboxGmail, 30),
	},
	{
		// Fresh seeds on 6c: a claim the walk owed, forgotten after one
		// try that only ran out of time, its next try a TallyEvery later
		// from nothing, 181 times.
		name: "a claim owed stays owed while it waits", defect: "W-owed", want: "",
		script: generate(45268, contracts.MailboxOutlook, 30),
	},
	{
		name: "a claim owed stays owed while it waits, again", defect: "W-owed", want: "",
		script: generate(49143, contracts.MailboxOutlook, 30),
	},
	{
		// Fresh seeds on 6c: an old message the person deleted, read
		// again after its claim expired, came back from Graph's delta as
		// live; a delta item is added or only changed, and one no claim
		// holds is judged by its date.
		name: "a graph change of an old message is no new mail", defect: "graph-change", want: "",
		script: generate(49293, contracts.MailboxOutlook, 30),
	},
	{
		// D30: an enclave back after seven hours took its old walk for the
		// listing, reset a folder and reconciled every claim again.
		name: "an enclave back changes no folder on its outdated walk", defect: "D30", want: "",
		script: generate(991, contracts.MailboxOutlook, 30),
	},
	{
		// X10 (52001-60000 on 6d): the IMAP server's over-limit ended while
		// every enclave was down, so the check waited for a restart and
		// read the OK of a poll at the stated pace; it now reads the
		// schedule when the server stops being slow.
		name: "an over-limit's OK is judged when it ends", defect: "X10-over-limit", want: "", later: true,
		script: generate(56417, contracts.MailboxIMAP, 30),
	},
	{
		name: "an over-limit's OK is judged when it ends, again", defect: "X10-over-limit", want: "", later: true,
		script: generate(52708, contracts.MailboxIMAP, 30),
	},
	{
		name: "an over-limit's OK is judged when it ends, a third", defect: "X10-over-limit", want: "", later: true,
		script: generate(59113, contracts.MailboxIMAP, 30),
	},
	{
		name: "an over-limit's OK is judged when it ends, a fourth", defect: "X10-over-limit", want: "", later: true,
		script: generate(59611, contracts.MailboxIMAP, 30),
	},
	{
		// X10: two writes in the quiet hour, mended on 6e's base by
		// d2a9c4c (a Graph delta item no claim holds is judged by its date).
		name: "a graph life settles quiet", defect: "X10-not-quiet", want: "", later: true,
		script: generate(53426, contracts.MailboxOutlook, 30),
	},
	{
		name: "a graph life settles quiet, again", defect: "X10-not-quiet", want: "", later: true,
		script: generate(58325, contracts.MailboxOutlook, 30),
	},
	// X10's Outlook 54600, 58650, 58946 and 56511: the take-over of a cut
	// Graph import was cut again, and which of them showed it depended on
	// the architecture's arithmetic (54600, 58650 and 58946 on arm64, 56511
	// on amd64; one arithmetic since d4aab3c); mended by X9 (c974b93: no
	// claim before the place is settled).
	{
		name: "a cut graph import is copied at its take-over", defect: "X10-take-over", want: "", later: true,
		script: generate(54600, contracts.MailboxOutlook, 30),
	},
	{
		name: "a cut graph import is copied at its take-over, again", defect: "X10-take-over", want: "", later: true,
		script: generate(58650, contracts.MailboxOutlook, 30),
	},
	{
		name: "a cut graph import is copied at its take-over, a third", defect: "X10-take-over", want: "", later: true,
		script: generate(58946, contracts.MailboxOutlook, 30),
	},
	{
		name: "a cut graph import is copied at its take-over, a fourth", defect: "X10-take-over", want: "", later: true,
		script: generate(56511, contracts.MailboxOutlook, 30),
	},
	{
		// 6f, family S: a deep pass that ended kept its position, and the
		// next deep pass, an hour later, went on from it: the mailbox's only
		// due minute, passed over under a crashed enclave's lease, was never
		// read again, and no poll ran to the life's end (first bad f7b238c).
		name: "a deep pass begins again at the oldest minute", defect: "6f-deep-position", want: "", later: true,
		script: generate(63644, contracts.MailboxGmail, 30),
	},
	{
		// 6f, the oracle: a Gmail message added in Trash and labelled at
		// once was taken as told live; its date decides (49293's ruling).
		name: "a gmail added record in an excluded place tells nothing live", defect: "6f-gmail-told-live", want: "", later: true,
		script: generate(63455, contracts.MailboxGmail, 30),
	},
	{
		// 6f, the oracle: the probe's first poll walked a hundred folders
		// again (a walk gone stale, D30) before the inbox; the plain bound
		// counts the rotation too (probeRotation).
		name: "a graph probe's bound counts a walk of every folder", defect: "6f-probe-rotation", want: "", later: true,
		script: generate(65997, contracts.MailboxOutlook, 30),
	},
	{
		// 6f, the oracle: an old epoch's copy decided by a step that read the
		// retention before it was lowered a second earlier (G2), the message
		// held still through the folder F1 was renamed to.
		name: "an old epoch is judged with the retention its step read", defect: "6f-g2-retention", want: "", later: true,
		script: generate(63067, contracts.MailboxIMAP, 30),
	},
	{
		// The fresh range on 44b62f1: a claim of a Graph change made while
		// the message was inside the window, cut, then the retention
		// lowered to 7 days; the claims walk's takeover refused it by date
		// (the message 11 days old), as the rule says. The oracle asked a
		// copy of it as told live; it judges such a claim by date now.
		name: "a graph claim never told live is judged by date at its takeover", defect: "70409-retention", want: "", later: true,
		script: generate(70409, contracts.MailboxOutlook, 30),
	},
	{
		// The same family (the fresh range on 44b62f1): the retention
		// lowered to 7 days, a message older than that and never told live
		// taken again (a stale takeover, a change after its copy went),
		// refused by date.
		name: "a graph claim never told live is judged by date, again", defect: "70409-retention", want: "", later: true,
		script: generate(70836, contracts.MailboxOutlook, 30),
	},
	{
		name: "a graph claim never told live is judged by date, a third", defect: "70409-retention", want: "", later: true,
		script: generate(70932, contracts.MailboxOutlook, 30),
	},
	{
		name: "a graph claim never told live is judged by date, a fourth", defect: "70409-retention", want: "", later: true,
		script: generate(73537, contracts.MailboxOutlook, 30),
	},
	{
		// 6h, the oracle: a large UID listed past the bound in a folder
		// that took \Junk a second before the slice is met too large, as
		// its claim counts.
		name: "an imap large listing is met whatever the class a second later", defect: "6h-large-listed", want: "", later: true,
		script: generate(79272, contracts.MailboxIMAP, 30),
	},
	{
		// 6i: a cut Graph import in a mailbox of many folders at 24 s a
		// call waited for its folder's turn in the rotation, longer than its
		// kept page lived; the oldest pending unit's folder now goes first
		// (keptFirst, R15.3).
		name: "a cut graph import's folder goes first", defect: "6i-oldest-unit-first", want: "", later: true,
		script: generate(92082, contracts.MailboxOutlook, 30),
	},
	{
		name: "a cut graph import's folder goes first, again", defect: "6i-oldest-unit-first", want: "", later: true,
		script: generate(94117, contracts.MailboxOutlook, 30),
	},
	{
		// 6j, the oracle: an undated message a folder's live delta served
		// while the folder was under Deleted Items; the engine's claim from
		// that read is told live and copied once the folder is back.
		name: "an undated graph item served live while its folder was out is told live", defect: "6j-live-elsewhere", want: "", later: true,
		script: generate(100168, contracts.MailboxOutlook, 30),
	},
	{
		// 6k, the oracle: at 21 s a call a walk of the folders takes two
		// hours; a folder purged at 02:21 was found gone in the quiet hour.
		// The settle waits for a walk begun after the last folder step.
		name: "a slow graph life settles after a walk begun after its last folder step", defect: "6k-walk-after-folders", want: "", later: true,
		script: generate(102430, contracts.MailboxOutlook, 30),
	},
	{
		// 6k, the oracle: a message that never reads, left importing by an
		// excluded folder's unit with no copy and none due, is the claims'
		// walk's to end; the life plays on to that bound.
		name: "a claim left with no copy is ended by the claims' walk", defect: "6k-walk-owes", want: "", later: true,
		script: generate(106833, contracts.MailboxOutlook, 30),
	},
	{
		// The oracle: an undated message that reached a folder under Deleted
		// Items, passed over with no claim, is only listed once the folder
		// is back: not owed a copy (R11.4).
		name: "an undated graph item passed over while its folder was out is not owed", defect: "6m-undated-elsewhere", want: "", later: true,
		script: generate(109875, contracts.MailboxOutlook, 30),
	},
	{
		name: "an undated graph item passed over while its folder was out is not owed, again", defect: "6m-undated-elsewhere", want: "", later: true,
		script: generate(109937, contracts.MailboxOutlook, 30),
	},
	{
		// An imap folder whose turn always comes in a poll's second step
		// has its passed over additions enumerated: that step knows when
		// the poll's listing began.
		name: "a folder read in a poll's later step has its passed over mail enumerated", defect: "6m-listing-began", want: "", later: true,
		script: generate(112418, contracts.MailboxIMAP, 30),
	},
	{
		// A message stored from a folder just back in an included place and
		// purged before that folder's first round: its copy is watched.
		name: "a copy stored from a folder with no completed round is watched", defect: "6m-import-watched", want: "", later: true,
		script: generate(2169, contracts.MailboxOutlook, 30),
	},
}

func TestSimPinned(t *testing.T) {
	if raceOn {
		t.Skip("the pinned lives run without -race; TestSim covers the code under it")
	}
	for _, c := range simPinned {
		t.Run(c.defect+" "+c.name, func(t *testing.T) {
			// A pinned life plays as it did when pinned: the simulator's
			// later models (an IMAP server's commands) are off for it.
			script := c.script
			if !c.later {
				script = withoutLater(script)
			}
			res := runSim(t, script, false)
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
