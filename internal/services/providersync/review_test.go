package providersync

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/providerstest"
)

// Review of #294, finding 1: Gmail's history import keeps its own position
// and completion in sync, apart from the live position and from a reset's
// enumeration. A backfill read a page a step, its sync state written and
// read back between steps (a restart each time), with a reset midway that
// starts its own enumeration, lists every message of the window exactly
// once and ends Done; the reset changes nothing of it.
func TestGmailsBackfillSurvivesARestartAndAReset(t *testing.T) {
	ctx := context.Background()
	f := providerstest.NewFake(t, contracts.MailboxGmail)
	connected := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	for i := range 7 {
		f.Add(t, providerstest.Message(i), connected.Add(-time.Duration(i+1)*24*time.Hour))
	}
	src, err := f.Adapter().Open(ctx, f.Credential(), &providerstest.Budget{})
	if err != nil {
		t.Fatal(err)
	}
	base, _ := src.Baseline(ctx, f.Scope())
	window := connected.Add(-30*24*time.Hour - 24*time.Hour)
	s := &SyncState{V: 1, Kind: contracts.MailboxGmail, Phase: PhaseImporting, GmailHistory: base.HistoryID,
		Backfill: &Backfill{After: window, StartedAt: connected}}
	persist := func() {
		t.Helper()
		data, err := MarshalSync(s)
		if err != nil {
			t.Fatal(err)
		}
		if s, err = UnmarshalSyncOf(data, contracts.MailboxGmail); err != nil {
			t.Fatal(err)
		}
	}
	seen := map[string]int{}
	for step := 0; !s.Backfill.Done; step++ {
		if step > 20 {
			t.Fatal("the backfill never ended")
		}
		p, err := src.Enumerate(ctx, providers.EnumerateRequest{Scope: f.Scope(), From: s.Backfill.Page, After: s.Backfill.After, Limit: 2})
		if err != nil {
			t.Fatal(err)
		}
		for _, u := range p.Units {
			for _, c := range u.Changes {
				seen[c.Occurrence.ID]++
			}
		}
		s.Backfill.Page, s.Backfill.Done = p.Next, p.Done
		persist()
		if step == 1 {
			// A reset midway: the provider lost the live position; the reset
			// writes its baseline and its own enumeration, and nothing of
			// the backfill.
			f.LosePosition(t)
			nb, _ := src.Baseline(ctx, f.Scope())
			before := *s.Backfill
			s.PhaseBefore, s.Phase, s.GmailHistory = s.Phase, PhaseResyncing, nb.HistoryID
			s.Resync = &Resync{Baseline: nb, StartedAt: connected.Add(time.Hour)}
			persist()
			if s.Backfill.Page != before.Page || s.Backfill.Done != before.Done || !s.Backfill.After.Equal(before.After) {
				t.Fatalf("the reset changed the backfill: %+v, was %+v", s.Backfill, before)
			}
		}
	}
	if len(seen) != 7 {
		t.Fatalf("%d messages listed", len(seen))
	}
	for id, n := range seen {
		if n != 1 {
			t.Errorf("%s listed %d times", id, n)
		}
	}
	if s.Resync == nil || s.Phase != PhaseResyncing {
		t.Fatal("the reset was lost")
	}
}

// Review of #294, finding 1: IMAP's backfill below its baseline says where
// it resumes and that it completed, in the folder's cursor; Graph's is its
// folder's first round, complete once it holds a delta link and no round
// link.
func TestAFoldersBackfillSaysWhereItIsAndWhetherItEnded(t *testing.T) {
	c := &FolderCursor{V: 1, Name: "INBOX", UIDValidity: 7, BaselineUIDNext: 100, UIDNext: 100, Backlog: 51}
	data, err := MarshalFold(c)
	if err != nil {
		t.Fatal(err)
	}
	back, err := UnmarshalFold(data)
	if err != nil || back.Backlog != 51 || back.BackfillDone {
		t.Fatalf("%+v %v", back, err)
	}
	c.BackfillDone = true
	if data, err = MarshalFold(c); err != nil {
		t.Fatal(err)
	}
	if back, _ = UnmarshalFold(data); !back.BackfillDone {
		t.Fatal("completion lost")
	}
	g := &FolderCursor{V: 1, FolderID: "AQMkInbox", BackfillDone: true}
	if _, err := MarshalFold(g); !errors.Is(err, ErrCodec) {
		t.Error("a Graph cursor's completion is its round's, not a flag")
	}
}

// Review of #294, finding 6: every position in sync (the reset's baseline
// and page, the backfill's page, Gmail's live position) is checked by the
// mailbox's kind, written and read; a sync read for another kind is
// refused.
func TestSyncsPositionsAreCheckedByKind(t *testing.T) {
	at := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	graphLink := providers.Position{Link: "https://graph.microsoft.com/v1.0/me/mailFolders('x')/messages/delta?$deltatoken=1"}
	cases := map[string]*SyncState{
		"no kind":                          {V: 1, Phase: PhaseSyncing},
		"forwarding":                       {V: 1, Kind: contracts.MailboxForwarding, Phase: PhaseSyncing},
		"gmail, a reset's Graph page":      {V: 1, Kind: contracts.MailboxGmail, Phase: PhaseResyncing, Resync: &Resync{Page: graphLink, StartedAt: at}},
		"gmail, a reset's IMAP base":       {V: 1, Kind: contracts.MailboxGmail, Phase: PhaseResyncing, Resync: &Resync{Baseline: providers.Position{UIDNext: 3}, StartedAt: at}},
		"gmail, an oversized token":        {V: 1, Kind: contracts.MailboxGmail, Phase: PhaseResyncing, Resync: &Resync{Page: providers.Position{PageToken: strings.Repeat("t", providers.MaxTokenBytes+1)}, StartedAt: at}},
		"gmail, a backfill's link":         {V: 1, Kind: contracts.MailboxGmail, Phase: PhaseImporting, Backfill: &Backfill{Page: graphLink, After: at, StartedAt: at}},
		"gmail, a backfill with no window": {V: 1, Kind: contracts.MailboxGmail, Phase: PhaseImporting, Backfill: &Backfill{StartedAt: at}},
		"gmail, folders":                   {V: 1, Kind: contracts.MailboxGmail, Phase: PhaseSyncing, Folders: []FolderState{{Folder: strings.Repeat("ab", FolderHMACBytes)}}},
		"graph, a reset's position":        {V: 1, Kind: contracts.MailboxOutlook, Phase: PhaseResyncing, Resync: &Resync{Baseline: graphLink, StartedAt: at}},
		"graph, a mailbox backfill":        {V: 1, Kind: contracts.MailboxOutlook, Phase: PhaseImporting, Backfill: &Backfill{After: at, StartedAt: at}},
		"graph, Gmail's live position":     {V: 1, Kind: contracts.MailboxOutlook, Phase: PhaseSyncing, GmailHistory: 9},
		"imap, a reset's position":         {V: 1, Kind: contracts.MailboxIMAP, Phase: PhaseResyncing, Resync: &Resync{Page: providers.Position{UIDNext: 9}, StartedAt: at}},
		"a reconcile key past its bound":   {V: 1, Kind: contracts.MailboxIMAP, Phase: PhaseResyncing, Reconcile: &Reconcile{StartedAt: at, Nonce: strings.Repeat("ab", 16), After: strings.Repeat("k", MaxKeyBytes+1)}},
		"an away key with a space":         {V: 1, Kind: contracts.MailboxIMAP, Phase: PhaseSyncing, Away: &AwayPass{StartedAt: at, After: "away# x"}},
	}
	for name, s := range cases {
		if _, err := MarshalSync(s); !errors.Is(err, ErrCodec) {
			t.Errorf("%s: written: %v", name, err)
		}
	}
	gm := &SyncState{V: 1, Kind: contracts.MailboxGmail, Phase: PhaseSyncing, GmailHistory: 9}
	data, err := MarshalSync(gm)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := UnmarshalSyncOf(data, contracts.MailboxIMAP); !errors.Is(err, ErrCodec) {
		t.Error("a Gmail sync read as an IMAP one")
	}
	// Read: a value written by hand with a Graph link in a Gmail reset.
	bad := strings.Replace(string(data), `"gmail_history":9`, `"gmail_history":9,"resync":{"baseline":{"Link":"https://graph.microsoft.com/v1.0/me/x"},"page":{},"started_at":"2026-12-24T10:00:00Z"}`, 1)
	if s, err := UnmarshalSync([]byte(bad)); !errors.Is(err, ErrCodec) {
		t.Errorf("read: %+v %v", s, err)
	}
}

// Review of #294, findings 1 and 6: sync stays within its 16 KiB in the
// worst case of each kind, every bounded field at its bound and written
// with the characters JSON writes longest.
func TestSyncsWorstCaseFits(t *testing.T) {
	at := time.Date(2026, 12, 24, 10, 0, 0, 999_999_999, time.FixedZone("x", -12*3600-45*60))
	worstToken := strings.Repeat(`"`, providers.MaxTokenBytes)
	worstKey := strings.Repeat(`\`, MaxKeyBytes)
	unit := &UnitStart{ID: strings.Repeat("a", 64), Digest: strings.Repeat("b", 64), Nonce: strings.Repeat("c", 32), StartedAt: at}
	common := func(k contracts.MailboxKind) *SyncState {
		return &SyncState{
			V: 1, Kind: k, Phase: PhaseResyncing, PhaseBefore: PhaseImporting, Unit: unit,
			Reconcile: &Reconcile{StartedAt: at, Nonce: strings.Repeat("d", 32), After: worstKey},
			Away:      &AwayPass{StartedAt: at, After: worstKey},
			Import:    ImportCounts{Examined: 1<<62 - 1, Stored: 1<<62 - 1, Skipped: 1<<62 - 1, Bytes: 1<<62 - 1, StartedAt: at, StoppedWhy: StoppedMessages},
			TooLarge:  1<<62 - 1, TooComplex: 1<<62 - 1, PartialFolders: true, CaughtUp: true,
		}
	}
	gm := common(contracts.MailboxGmail)
	gm.GmailHistory = 1<<64 - 1
	gm.Resync = &Resync{Baseline: providers.Position{HistoryID: 1<<64 - 1}, Page: providers.Position{HistoryID: 1<<64 - 1, PageToken: worstToken}, StartedAt: at}
	gm.Backfill = &Backfill{After: at, Page: providers.Position{HistoryID: 1<<64 - 1, PageToken: worstToken}, StartedAt: at, Done: true}
	folders := func(k contracts.MailboxKind) *SyncState {
		s := common(k)
		s.Resync = &Resync{StartedAt: at}
		for i := range providers.MaxFolders {
			h := strings.Repeat("f", 2*FolderHMACBytes-3) + strings.Repeat("0", 3-len(itoa(i))) + itoa(i)
			s.Folders = append(s.Folders, FolderState{Folder: h, Included: true, Cursor: true, Live: true})
		}
		s.NextFolder = providers.MaxFolders
		return s
	}
	for name, s := range map[string]*SyncState{"gmail": gm, "outlook": folders(contracts.MailboxOutlook), "imap": folders(contracts.MailboxIMAP)} {
		data, err := MarshalSync(s)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		t.Logf("%s: the worst case is %d bytes of %d", name, len(data), MaxSyncBytes)
		if len(data) > MaxSyncBytes*3/4 {
			t.Errorf("%s: %d bytes leaves less than a quarter of the bound", name, len(data))
		}
		if _, err := UnmarshalSyncOf(data, s.Kind); err != nil {
			t.Fatalf("%s read back: %v", name, err)
		}
	}
}

// Review of #294, finding 5: every codec reads one value and nothing after
// it: a trailing bracket, a second value or garbage is refused.
func TestEveryCodecRefusesWhatFollows(t *testing.T) {
	at := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	sync, _ := MarshalSync(&SyncState{V: 1, Kind: contracts.MailboxIMAP, Phase: PhaseSyncing})
	fold, _ := MarshalFold(&FolderCursor{V: 1, Name: "INBOX", UIDValidity: 1})
	away, _ := MarshalAway(&Away{Message: strings.Repeat("0", 32), Generation: strings.Repeat("1", 32)})
	sched, _ := MarshalSchedule(&Schedule{V: 1, Kind: contracts.MailboxGmail, NextDue: at})
	read := map[string]struct {
		data []byte
		read func([]byte) error
	}{
		"sync":     {sync, func(d []byte) error { _, err := UnmarshalSync(d); return err }},
		"fold":     {fold, func(d []byte) error { _, err := UnmarshalFold(d); return err }},
		"away":     {away, func(d []byte) error { _, err := UnmarshalAway(d); return err }},
		"schedule": {sched, func(d []byte) error { _, err := UnmarshalSchedule(d); return err }},
	}
	for name, c := range read {
		if err := c.read(append(append([]byte(nil), c.data...), " \n"...)); err != nil {
			t.Errorf("%s with white space after: %v", name, err)
		}
		for _, tail := range []string{"}", "]", "{}", `"x"`, "x", "1"} {
			if err := c.read(append(append([]byte(nil), c.data...), tail...)); !errors.Is(err, ErrCodec) {
				t.Errorf("%s with %q after: %v", name, tail, err)
			}
		}
	}
}
