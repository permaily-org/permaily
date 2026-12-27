package providersync

import (
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
)

var at = time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

func h(c byte, n int) string { return strings.Repeat(string(c), 2*n) }

func unit() *UnitStart {
	return &UnitStart{ID: h('a', 32), Digest: h('b', 32), Nonce: h('c', 16), StartedAt: at}
}

func goodSync() *SyncState {
	return &SyncState{
		V: 1, Kind: contracts.MailboxOutlook, Phase: PhaseResyncing, PhaseBefore: PhaseSyncing, Unit: unit(),
		Resync:     &Resync{StartedAt: at},
		Reconcile:  &Reconcile{StartedAt: at, Nonce: h('d', 16), After: "seen#p" + h('e', 32)},
		Away:       &AwayPass{StartedAt: at},
		Folders:    []FolderState{{Folder: h('1', FolderHMACBytes), Included: true, Cursor: true, Live: true}, {Folder: h('2', FolderHMACBytes)}},
		NextFolder: 1, Import: ImportCounts{Stored: 2, Bytes: 100, StartedAt: at, StoppedWhy: StoppedTime, Result: &ImportResult{Stored: 2, Bytes: 100, TooLarge: 1, TooComplex: 1}},
		TooLarge: 1, TooComplex: 1, PartialFolders: true, CaughtUp: true,
		Tally: &Tally{After: "seen#p" + h('f', 32), StartedAt: at, Stored: 3, Bytes: 30, TooLarge: 1, TooComplex: 1}, TalliedAt: at,
	}
}

// The codecs' bounds (ADR 0042, "Memory", T123): each value reads back as
// written; each one outside its shape or past its bound is refused, both
// ways, never written cut.
func TestTheSyncStatesCodec(t *testing.T) {
	data, err := MarshalSync(goodSync())
	if err != nil {
		t.Fatal(err)
	}
	back, err := UnmarshalSync(data)
	if err != nil || back.Phase != PhaseResyncing || back.Reconcile.Nonce != h('d', 16) || len(back.Folders) != 2 || !back.Folders[0].Live {
		t.Fatalf("%+v %v", back, err)
	}
	if !strings.Contains(string(data), `"folders":["`+h('1', FolderHMACBytes)+`:111","`+h('2', FolderHMACBytes)+`:000"]`) {
		t.Fatalf("folders written as %s", data)
	}
	// 200 folders fit in 16 KiB with room for the rest.
	full := goodSync()
	full.Folders = nil
	for i := range providers.MaxFolders {
		f := strings.Repeat("0", 2*FolderHMACBytes-len(itoa(i))) + itoa(i)
		full.Folders = append(full.Folders, FolderState{Folder: f, Included: true, Cursor: true, Live: true})
	}
	if _, err := MarshalSync(full); err != nil {
		t.Fatalf("200 folders: %v", err)
	}
	bad := map[string]func(s *SyncState){
		"another version":            func(s *SyncState) { s.V = 2 },
		"no phase":                   func(s *SyncState) { s.Phase = "" },
		"a phase before of resync":   func(s *SyncState) { s.PhaseBefore = PhaseResyncing },
		"a unit without a nonce":     func(s *SyncState) { s.Unit.Nonce = "" },
		"a unit's identity in clear": func(s *SyncState) { s.Unit.ID = "1234" },
		"a unit without a time":      func(s *SyncState) { s.Unit.StartedAt = time.Time{} },
		"an upper-case digest":       func(s *SyncState) { s.Unit.Digest = strings.ToUpper(h('b', 32)) },
		"a reconcile without nonce":  func(s *SyncState) { s.Reconcile.Nonce = "" },
		"a reconcile without start":  func(s *SyncState) { s.Reconcile.StartedAt = time.Time{} },
		"a resync without start":     func(s *SyncState) { s.Resync.StartedAt = time.Time{} },
		"a folder in clear":          func(s *SyncState) { s.Folders[0].Folder = "INBOX" },
		"a folder twice":             func(s *SyncState) { s.Folders[1].Folder = s.Folders[0].Folder },
		"live without a cursor":      func(s *SyncState) { s.Folders[0].Cursor = false },
		"201 folders":                func(s *SyncState) { s.Folders = make([]FolderState, providers.MaxFolders+1) },
		"the rotation past the end":  func(s *SyncState) { s.NextFolder = 3 },
		"a negative count":           func(s *SyncState) { s.Import.Stored = -1 },
		"an unknown stop":            func(s *SyncState) { s.Import.StoppedWhy = "tired" },
		"negative too large":         func(s *SyncState) { s.TooLarge = -1 },
		"a walk never begun":         func(s *SyncState) { s.Tally.StartedAt = time.Time{} },
		"a walk's key outside":       func(s *SyncState) { s.Tally.After = "a b" },
		"a walk's negative count":    func(s *SyncState) { s.Tally.Bytes = -1 },
		"a negative result":          func(s *SyncState) { s.Import.Result.TooLarge = -1 },
		"past 16 KiB": func(s *SyncState) {
			s.Reconcile.After = strings.Repeat("<", MaxSyncBytes/6+1)
		},
	}
	for name, change := range bad {
		s := goodSync()
		change(s)
		if _, err := MarshalSync(s); !errors.Is(err, ErrCodec) {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, data := range map[string]string{
		"past its bound":         strings.Repeat(" ", MaxSyncBytes+1),
		"not JSON":               "{",
		"a folder's flags":       `{"v":1,"phase":"syncing","folders":["` + h('1', FolderHMACBytes) + `:12"],"import":{"examined":0,"stored":0,"skipped":0,"bytes":0,"started_at":"0001-01-01T00:00:00Z"}}`,
		"a folder object":        `{"v":1,"phase":"syncing","folders":[{"folder":"x"}],"import":{"examined":0,"stored":0,"skipped":0,"bytes":0,"started_at":"0001-01-01T00:00:00Z"}}`,
		"a folder without flags": `{"v":1,"phase":"syncing","folders":["` + h('1', FolderHMACBytes) + `"],"import":{"examined":0,"stored":0,"skipped":0,"bytes":0,"started_at":"0001-01-01T00:00:00Z"}}`,
		"an unknown field":       `{"v":1,"phase":"syncing","import":{"examined":0,"stored":0,"skipped":0,"bytes":0,"started_at":"0001-01-01T00:00:00Z"},"cursor":1}`,
		"trailing data":          `{"v":1,"phase":"syncing","import":{"examined":0,"stored":0,"skipped":0,"bytes":0,"started_at":"0001-01-01T00:00:00Z"}} {}`,
		"another version":        `{"v":2,"phase":"syncing","import":{"examined":0,"stored":0,"skipped":0,"bytes":0,"started_at":"0001-01-01T00:00:00Z"}}`,
	} {
		if s, err := UnmarshalSync([]byte(data)); !errors.Is(err, ErrCodec) {
			t.Errorf("%s: read as %+v", name, s)
		}
	}
}

func itoa(i int) string { return strconv.Itoa(i) }

func graphCursor() *FolderCursor {
	return &FolderCursor{
		V: 1, FolderID: "AQMkInbox", Role: "inbox",
		Delta:    "https://graph.microsoft.com/v1.0/me/mailFolders('AQMkInbox')/messages/delta?$deltatoken=x",
		Backfill: "https://graph.microsoft.com/v1.0/me/mailFolders('AQMkInbox')/messages/delta?$skiptoken=y",
		Unit:     unit(),
	}
}

func imapCursor() *FolderCursor {
	return &FolderCursor{
		V: 1, Name: "Archive/2026", UIDValidity: 7, BaselineUIDNext: 100, UIDNext: 150, HighestModSeq: 9,
		MissingSince: at, PresenceCheckedAt: at, Backlog: 50, Unit: unit(),
	}
}

func TestTheFolderCursorsCodec(t *testing.T) {
	for name, c := range map[string]*FolderCursor{"graph": graphCursor(), "imap": imapCursor()} {
		data, err := MarshalFold(c)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		back, err := UnmarshalFold(data)
		if err != nil || back.FolderID != c.FolderID || back.Name != c.Name || back.UIDNext != c.UIDNext || back.Delta != c.Delta {
			t.Fatalf("%s: %+v %v", name, back, err)
		}
	}
	long := "https://graph.microsoft.com/v1.0/me/mailFolders('AQMkInbox')/messages/delta?$deltatoken="
	long += strings.Repeat("a", providers.MaxLinkBytes-len(long))
	both := graphCursor()
	both.Delta, both.Backfill = long, long
	if _, err := MarshalFold(both); err != nil {
		t.Fatalf("two links at their bound fit: %v", err)
	}
	badGraph := map[string]func(c *FolderCursor){
		"imap's fields too":     func(c *FolderCursor) { c.UIDNext = 1 },
		"a link elsewhere":      func(c *FolderCursor) { c.Delta = "https://evil.example/" },
		"a link past its bound": func(c *FolderCursor) { c.Backfill = long + "a" },
		"a malformed folder id": func(c *FolderCursor) { c.FolderID = "a b" },
		"a unit in clear":       func(c *FolderCursor) { c.Unit.ID = "x" },
		"another version":       func(c *FolderCursor) { c.V = 0 },
	}
	for name, change := range badGraph {
		c := graphCursor()
		change(c)
		if _, err := MarshalFold(c); !errors.Is(err, ErrCodec) {
			t.Errorf("graph, %s: %v", name, err)
		}
	}
	badIMAP := map[string]func(c *FolderCursor){
		"a name past its bound":        func(c *FolderCursor) { c.Name = strings.Repeat("n", providers.MaxFolderBytes+1) },
		"no UIDVALIDITY":               func(c *FolderCursor) { c.UIDValidity = 0 },
		"read below its baseline":      func(c *FolderCursor) { c.UIDNext = 99 },
		"a backlog above the baseline": func(c *FolderCursor) { c.Backlog = 101 },
		"graph's fields too":           func(c *FolderCursor) { c.Role = "inbox" },
		"neither":                      func(c *FolderCursor) { *c = FolderCursor{V: 1} },
	}
	for name, change := range badIMAP {
		c := imapCursor()
		change(c)
		if _, err := MarshalFold(c); !errors.Is(err, ErrCodec) {
			t.Errorf("imap, %s: %v", name, err)
		}
	}
	// Each field within its bound, every byte of its links one JSON writes
	// as two: still within MaxFoldBytes, which is derived from the fields'
	// bounds (the eighth review, W3: a round's three valid links passed
	// the old 8 KiB).
	angled := "https://graph.microsoft.com/v1.0/me/mailFolders('AQMkInbox')/messages/delta?$deltatoken="
	angled += strings.Repeat(`"`, providers.MaxLinkBytes-len(angled))
	worst := graphCursor()
	worst.Delta, worst.Backfill = angled, angled
	worst.Unit = &UnitStart{ID: strings.Repeat("a", 64), Digest: strings.Repeat("b", 64), Nonce: strings.Repeat("c", 32), StartedAt: time.Unix(1_800_000_000, 0), After: angled, AfterDone: true}
	if _, err := MarshalFold(worst); err != nil {
		t.Errorf("three worst links within their bounds: %v", err)
	}
	if c, err := UnmarshalFold([]byte(strings.Repeat(" ", MaxFoldBytes+1))); err == nil {
		t.Errorf("read past its bound: %+v", c)
	}
	c := graphCursor()
	if c.Complete("AQMkInbox") {
		t.Error("a round pending is complete")
	}
	c.Backfill = ""
	if !c.Complete("AQMkInbox") || c.Complete("AQMkOther") {
		t.Error("a completed round, of its own folder only")
	}
	c.Delta = ""
	if c.Complete("AQMkInbox") {
		t.Error("no link is complete")
	}
}

func TestTheAwayAndScheduleCodecs(t *testing.T) {
	a := &Away{Message: h('0', 16), Generation: h('f', 16)}
	data, err := MarshalAway(a)
	if err != nil {
		t.Fatal(err)
	}
	if back, err := UnmarshalAway(data); err != nil || *back != *a {
		t.Fatalf("%+v %v", back, err)
	}
	for _, bad := range []*Away{{Message: "m1", Generation: h('f', 16)}, {Message: h('0', 16), Generation: "g"}, {}} {
		if _, err := MarshalAway(bad); !errors.Is(err, ErrCodec) {
			t.Errorf("%+v written", bad)
		}
	}
	s := &Schedule{
		V: 1, Kind: contracts.MailboxGmail, NextDue: at, Lease: &Lease{Holder: "enclave-a", Until: at.Add(LeaseFor)},
		BackoffUntil: at, Failures: 2, LastOK: at, LastOutcome: providers.OutcomeThrottled,
	}
	data, err = MarshalSchedule(s)
	if err != nil {
		t.Fatal(err)
	}
	if back, err := UnmarshalSchedule(data); err != nil || back.Lease.Holder != "enclave-a" || back.LastOutcome != providers.OutcomeThrottled {
		t.Fatalf("%+v %v", back, err)
	}
	if strings.Contains(string(data), "mbx_") {
		t.Error("a schedule names a mailbox")
	}
	badSchedule := map[string]func(s *Schedule){
		"forwarding":         func(s *Schedule) { s.Kind = contracts.MailboxForwarding },
		"no due":             func(s *Schedule) { s.NextDue = time.Time{} },
		"an unknown outcome": func(s *Schedule) { s.LastOutcome = "tired" },
		"a lease of nobody":  func(s *Schedule) { s.Lease.Holder = "" },
		"a lease forever":    func(s *Schedule) { s.Lease.Until = time.Time{} },
		"negative failures":  func(s *Schedule) { s.Failures = -1 },
		"a holder past 64":   func(s *Schedule) { s.Lease.Holder = strings.Repeat("e", 65) },
	}
	for name, change := range badSchedule {
		s := &Schedule{V: 1, Kind: contracts.MailboxIMAP, NextDue: at, Lease: &Lease{Holder: "e", Until: at}}
		change(s)
		if _, err := MarshalSchedule(s); !errors.Is(err, ErrCodec) {
			t.Errorf("%s: %v", name, err)
		}
	}
	for _, data := range []string{`{"v":1}`, strings.Repeat(" ", MaxScheduleBytes+1)} {
		if s, err := UnmarshalSchedule([]byte(data)); err == nil {
			t.Errorf("read as %+v", s)
		}
	}
	if s, err := UnmarshalSchedule([]byte(`{"v":1,"kind":"gmail","next_due":"2026-12-24T10:00:00Z","x":1}`)); err == nil {
		t.Errorf("read as %+v", s)
	}
	if a, err := UnmarshalAway([]byte(strings.Repeat(" ", MaxAwayBytes+1))); err == nil {
		t.Errorf("read as %+v", a)
	}
	if a, err := UnmarshalAway([]byte(`{"message":"x"}`)); err == nil {
		t.Errorf("read as %+v", a)
	}
}

// The poller's partitions and its constants hold together.
func TestThePollersShape(t *testing.T) {
	if p := SchedulePartition("mbx_x"); !strings.HasPrefix(p, PartitionSchedule) || p != SchedulePartition("mbx_x") || len(ScheduleShard("mbx_x")) != 2 {
		t.Fatalf("%s", p)
	}
	shards := map[string]bool{}
	for i := range 1000 {
		shards[ScheduleShard("mbx_"+itoa(i+1))] = true
	}
	if len(shards) != Shards {
		t.Errorf("%d shards used", len(shards))
	}
	if d := DuePartition(time.Date(2026, 12, 24, 10, 7, 59, 0, time.FixedZone("x", 3600))); d != "providers#due#202612240907" {
		t.Errorf("%s", d)
	}
	if RawImportBytes*RawImports+PageBytes*PageReservations+IMAPSessionBytes*IMAPSessions+ConnectionBytes*Connections+ConnectBytes*ConnectRequests > ProviderBytes {
		t.Error("the classes do not fit the pool")
	}
	if StepCutoff >= 60*time.Second || PollBudget >= LeaseFor || DeepScanFor != passEvery || ScanEntriesMax != 2048 {
		t.Error("the poller's times")
	}
	if GmailMailboxCap != 15*GmailMailboxPerSecond || GmailImportCap != 15*GmailImportPerSecond || GmailProjectCap != 15*GmailProjectPerSecond {
		t.Error("a bucket holds fifteen seconds")
	}
	if GmailMailboxCap+60*GmailMailboxPerSecond > 3000 || 2*(GmailMailboxCap+60*GmailMailboxPerSecond) > 6000 ||
		2*(GmailProjectCap+60*GmailProjectPerSecond) > 1_200_000 || 2*(GraphMailboxCap+10*GraphMailboxPerMinute) > 10_000 {
		t.Error("two enclaves pass a provider's limit")
	}
}
