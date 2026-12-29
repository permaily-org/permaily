// Package providersync is the poller that reads provider mailboxes (ADR
// 0042, "Sync"): the due index, the lease and the repair of ADR 0039, steps
// under IngestDeadline, cursors that are only hints, units whose progress
// lives in their claims, imports and mirrored deletions on fresh evidence,
// resets and reconciliations, quotas, backoff and the memory pool.
//
// This file is pull request 0's seam: the constants, the sealed values the
// engine keeps (the sync state, a folder's cursor, an away# entry, the
// schedule) with their codecs and bounds, and the keys of the poller's
// partitions. Pull request 7 writes the engine against them, against
// providers.Source (providerstest.Fake until the adapters merge),
// mailboxes.Importer and GrantStore, and providersynctest's store with Cut.
// It implements mailboxes.Scheduler. Nothing in the image runs it until
// pull request 9 composes it.
package providersync

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
)

// The poller's times (ADR 0042, "The poller").
const (
	// PollEvery is the interval between two polls' starts; PollJitter the
	// most a mailbox's identifier adds to it.
	PollEvery  = 5 * time.Minute
	PollJitter = 30 * time.Second
	// LeaseFor is how long a poll's lease lasts; a poll is skipped while
	// another holder's lease plus ClockSkew has not passed.
	LeaseFor = 6 * time.Minute
	// PollBudget is how long after a poll began its last step may begin;
	// the step has its own time (IngestDeadline), within the lease.
	PollBudget = 4 * time.Minute
	// StepCutoff: a step starts no effect once less than this is left of
	// its IngestDeadline, so its end write has its time.
	StepCutoff = 10 * time.Second
	// ScanBack is how far behind now the short scan of due minutes reads;
	// DueLife how long a due minute lives; DeepEvery how often an enclave's
	// pass walks every retained minute oldest first; RepairEvery the
	// repair's period.
	ScanBack    = 10 * time.Minute
	DueLife     = 72 * time.Hour
	DeepEvery   = time.Hour
	RepairEvery = time.Hour
	// ScanEntriesMax bounds the entries a pass reads, short or deep.
	ScanEntriesMax = 2 * ReadyMax
	// RetryAfterMax caps a provider's Retry-After (longer is
	// providers.OutcomeLongRetry); Backoff are the waits without one, then
	// hourly, each within BackoffJitter of itself.
	RetryAfterMax = 7 * 24 * time.Hour
	BackoffJitter = 0.2
	// PresenceEvery is how often an IMAP folder's presence is checked;
	// MissingFor how long a folder missing from a complete LIST waits for a
	// second complete LIST; AwayEvery how often a mailbox's copies kept
	// away are checked.
	PresenceEvery = time.Hour
	MissingFor    = time.Hour
	AwayEvery     = time.Hour
	// ConnectMargin is how far before connected_at less the history a
	// listed message may be dated and still be admitted.
	ConnectMargin = 10 * time.Minute
	// NoticeWindow is how long after a break a finder still queues its
	// notice; past it, the grant is written noticed without one.
	NoticeWindow = 23 * time.Hour
	// ReserveWait bounds how long a memory reservation waits before the
	// step ends busy.
	ReserveWait = 10 * time.Second
	// ClaimLifeAfterCopy is how long a provider claim outlives its copy's
	// expiry.
	ClaimLifeAfterCopy = 24 * time.Hour
)

// Backoff are the waits without a Retry-After (ADR 0042, "Quotas and
// backoff"): then hourly.
var Backoff = []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, time.Hour}

// The poller's admission (ADR 0042, "Admission"), per enclave.
const (
	ReadyMax           = 1024
	Polls              = 8
	PollsPerAccount    = 1
	IMAPSessions       = 4
	IMAPPerDomain      = 2
	FoldersPerPoll     = 40
	ClaimPage          = 100
	AwayPage           = 100
	ReconcilePage      = 100
	CursorEveryRecords = 100
)

// The history import's bounds a mailbox (ADR 0042, choice 10).
const (
	HistoryMessagesMax = 20_000
	HistoryBytesMax    = 10 << 30
	HistoryTimeMax     = 24 * time.Hour
)

// The memory pool (ADR 0042, "Memory"): its size, and each class's
// reservation and how many may be held at once.
const (
	ProviderBytes    = 320 << 20
	RawImportBytes   = 73 << 20
	RawImports       = 2
	PageBytes        = 16 << 20
	PageReservations = Polls
	IMAPSessionBytes = 1<<20 + 256<<10
	ConnectionBytes  = 256 << 10
	Connections      = 16
	ConnectBytes     = 1<<20 + 512<<10
	ConnectRequests  = 4
)

// The buckets (ADR 0042, "Cold starts and calls outside a poll", G16,
// H12): each starts empty, fills at its rate and holds at most fifteen
// seconds of it.
const (
	GmailMailboxPerSecond = 40
	GmailMailboxCap       = 600
	GmailImportPerSecond  = 30
	GmailImportCap        = 450
	GmailProjectPerSecond = 8000
	GmailProjectCap       = 120_000
	GraphMailboxPerMinute = 40
	GraphMailboxCap       = 10
)

// The poller's partitions (ADR 0042, "Records and layout"): a schedule
// entry per mailbox, in Shards shards, and due minutes.
const (
	PartitionSchedule = "providers#sched#"
	PartitionDue      = "providers#due#"
	Shards            = 16
	// PurposeSchedule seals a schedule entry under a key derived from the
	// root secret (nothing of the mail, no secret in it).
	PurposeSchedule = "providers-schedule"
	// PurposeSync, PurposeFold and PurposeAway seal the sync state, a
	// folder's cursor and an away# entry under the mailbox's data key,
	// bound to the mailbox and the entry's key.
	PurposeSync = "mailbox-sync"
	PurposeFold = "mailbox-fold"
	PurposeAway = "mailbox-away"
	// MaxSyncBytes, MaxFoldBytes, MaxAwayBytes and MaxScheduleBytes bound
	// the encodings; a codec refuses a value past its bound rather than
	// write it (T123).
	MaxSyncBytes     = 16 << 10
	MaxFoldBytes     = 4*2*providers.MaxLinkBytes + 2*providers.MaxIDBytes + foldFixedBytes
	MaxAwayBytes     = 512
	MaxScheduleBytes = 1 << 10
	// foldFixedBytes is a fold#'s fields but its links and folder id: its
	// role, unit (id, digest, nonce, times), positions, marks and the
	// JSON around them. MaxFoldBytes is Graph's worst, from it: four
	// links at MaxLinkBytes (the delta, the round's page, the unit's after
	// and the live unit's after, R10.4), every byte of a link and of the folder id at most two once
	// encoded (a quote or a backslash; HTML's characters are not escaped),
	// so it cannot fall behind a link added (the eighth review, W3). An
	// IMAP cursor's name (MaxFolderBytes) and two positions (MaxKeyBytes)
	// are less.
	foldFixedBytes = 2 << 10
)

// ScheduleShard is the shard of a mailbox's schedule entry, from its
// identifier.
func ScheduleShard(mailbox string) string {
	sum := sha256.Sum256([]byte(mailbox))
	return fmt.Sprintf("%02d", int(sum[0])%Shards)
}

// SchedulePartition is the partition of a mailbox's schedule entry, whose
// key is the mailbox's identifier.
func SchedulePartition(mailbox string) string { return PartitionSchedule + ScheduleShard(mailbox) }

// DuePartition is a due minute's partition (UTC, "200601021504", as ADR
// 0039's); its entries' keys are mailbox identifiers, signed and holding
// nothing else.
func DuePartition(minute time.Time) string {
	return PartitionDue + minute.UTC().Truncate(time.Minute).Format("200601021504")
}

// ErrCodec refuses a sealed value outside its shape or bound, written or
// read. Read, it is treated as the entry's loss (ADR 0042, "Resets").
var ErrCodec = errors.New("providersync: a value outside its shape")

// Phase is the sync state's phase (ADR 0042, "States").
type Phase string

const (
	PhaseImporting Phase = "importing"
	PhaseSyncing   Phase = "syncing"
	PhaseResyncing Phase = "resyncing"
)

// UnitStart is a unit's start, written before its first effect (H3): its
// provider identity (an HMAC of providers.Unit.ID: the Gmail record's id,
// the Graph continuation the page was read from, the IMAP folder's
// UIDVALIDITY and UID range) and the digest of what its page lists (an HMAC
// of providers.Unit.Canonical), each under a key of the mailbox, in hex; a
// fresh nonce; and when. A retry whose unit has the same identity and
// digest skips the items whose terminal claims hold the nonce.
type UnitStart struct {
	ID        string    `json:"id"`
	Digest    string    `json:"digest"`
	Nonce     string    `json:"nonce"`
	StartedAt time.Time `json:"started_at"`
	// After is, for a Graph page's unit, where the reading its decisions
	// come from moves the folder's cursor (its next link, or its head's
	// with AfterDone): a page read again with the same changes resumes the
	// unit and moves to this link, never to the newer reading's, which is
	// past what happened between (the sixth review, U10).
	After     string `json:"after,omitempty"`
	AfterDone bool   `json:"after_done,omitempty"`
	// Prefix is how many of the unit's changes, from its first, needed
	// nothing more when read (no work, or proved under the nonce): a
	// resumed unit does not read them again, so a unit of any size ends in
	// a number of steps its size gives (the tenth review, R10.2). It only
	// says nothing was needed when read: it never removes anything, and
	// what changes later comes in a later unit.
	Prefix int `json:"prefix,omitempty"`
}

// Resync is a reset's own enumeration (ADR 0042, "Resets"): its baseline,
// the page it resumes from, and when it began.
type Resync struct {
	Baseline  providers.Position `json:"baseline"`
	Page      providers.Position `json:"page"`
	StartedAt time.Time          `json:"started_at"`
}

// Backfill is Gmail's history import (ADR 0042, "Bootstrap": messages.list
// with q=after: of connected_at less the history and a day): the window's
// start it asks, fixed when it began, the page it resumes from, and whether
// it ended (listed to its last page, or stopped by a bound, which
// Import.StoppedWhy names). It is apart from the live position
// (GmailHistory) and from a reset's enumeration (Resync, which asks
// q=after: of now less the retention): a reset neither moves nor ends it,
// and a step that is cut resumes it at Page. Graph's and IMAP's backfills
// are per folder, in fold# (FolderCursor).
type Backfill struct {
	After     time.Time          `json:"after"`
	Page      providers.Position `json:"page"`
	StartedAt time.Time          `json:"started_at"`
	Done      bool               `json:"done,omitempty"`
}

// MaxKeyBytes bounds a key sync resumes after (Reconcile.After, a claim's
// key; AwayPass.After, an away# key): printable ASCII without a space.
const MaxKeyBytes = 256

// Reconcile is a reconciliation in progress (G4), cleared only by the write
// that completes it: its start, its nonce (each check's reconciled_in), and
// the claim key it resumes after.
type Reconcile struct {
	StartedAt time.Time `json:"started_at"`
	Nonce     string    `json:"nonce"`
	After     string    `json:"after"`
}

// AwayPass is the hourly pass over copies kept away (J2): when it began and
// the away# key it resumes after.
type AwayPass struct {
	StartedAt time.Time `json:"started_at"`
	After     string    `json:"after"`
}

// FolderState is one folder of sync.folders: its HMAC (FolderHMACBytes
// under a key of the mailbox, in hex, as in its fold# key), whether it is
// included, whether it has a cursor (it was once read, its first fold#
// written before this), and whether its first round completed (Graph, K2).
//
// It is written as one string, "<hex>:<included><cursor><live>" with each
// flag 0 or 1, so that MaxFolders of them fit MaxSyncBytes with room: as an
// object with named fields and a 32-byte HMAC, 200 folders alone take about
// 24 KiB, past the record's 16 KiB.
type FolderState struct {
	Folder   string
	Included bool
	Cursor   bool
	Live     bool
}

// FolderHMACBytes is the length of a folder's HMAC in sync.folders and in
// its fold# key.
const FolderHMACBytes = 16

func flag(b bool) byte {
	if b {
		return '1'
	}
	return '0'
}

// MarshalJSON writes f as its one string.
func (f FolderState) MarshalJSON() ([]byte, error) {
	return json.Marshal(f.Folder + ":" + string([]byte{flag(f.Included), flag(f.Cursor), flag(f.Live)}))
}

// UnmarshalJSON reads f's one string back.
func (f *FolderState) UnmarshalJSON(data []byte) error {
	var v string
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	folder, flags, ok := strings.Cut(v, ":")
	if !ok || len(flags) != 3 || strings.Trim(flags, "01") != "" {
		return ErrCodec
	}
	*f = FolderState{Folder: folder, Included: flags[0] == '1', Cursor: flags[1] == '1', Live: flags[2] == '1'}
	return nil
}

// ImportCounts is the history import (choice 10): the history copied and
// its bytes, when it began, the bound that stopped it ("" while none did),
// and its result once it ended. Stored and Bytes, with SyncState's
// TooLarge and TooComplex, are a running estimate of what the claims
// contribute (mailboxes.ClaimCounts, the one durable truth: the third
// review of #310, the counts' ruling), for the person's screen and the
// history bounds. Each step adds what its own claim writes changed, after
// each write succeeded, in its end write, and a walk of the claims (Tally)
// replaces it. Result is the walk taken when the import ended, frozen: the
// person is shown it (SyncView), so claims that expire later (an excluded
// one after SeenFor) never make what they were told shrink.
type ImportCounts struct {
	Stored     int           `json:"stored"`
	Bytes      int64         `json:"bytes"`
	StartedAt  time.Time     `json:"started_at"`
	StoppedWhy string        `json:"stopped_why,omitempty"`
	Result     *ImportResult `json:"result,omitempty"`
}

// ImportResult is what the claims counted when the import ended, as of
// the last walk completed within ResultFor of At, when it was first taken.
type ImportResult struct {
	Stored     int       `json:"stored"`
	Bytes      int64     `json:"bytes"`
	TooLarge   int       `json:"too_large,omitempty"`
	TooComplex int       `json:"too_complex,omitempty"`
	At         time.Time `json:"at"`
}

// Tally is a walk of the mailbox's claims under way, in key order, a few
// pages a step, with no body read: the last key it read, and what the
// claims it read contribute. A claim write a step makes behind After is
// added to it as to the estimate; one ahead of it the walk reads.
type Tally struct {
	After      string    `json:"after,omitempty"`
	StartedAt  time.Time `json:"started_at"`
	Stored     int       `json:"stored,omitempty"`
	Bytes      int64     `json:"bytes,omitempty"`
	TooLarge   int       `json:"too_large,omitempty"`
	TooComplex int       `json:"too_complex,omitempty"`
}

func (t *Tally) counts() mailboxes.ClaimCounts {
	return mailboxes.ClaimCounts{Stored: t.Stored, Bytes: t.Bytes, TooLarge: t.TooLarge, TooComplex: t.TooComplex}
}

func (t *Tally) add(d mailboxes.ClaimCounts) {
	t.Stored, t.Bytes, t.TooLarge, t.TooComplex = t.Stored+d.Stored, t.Bytes+d.Bytes, t.TooLarge+d.TooLarge, t.TooComplex+d.TooComplex
}

// The bounds that stop a history import.
const (
	StoppedMessages = "messages"
	StoppedBytes    = "bytes"
	StoppedTime     = "time"
)

// SyncState is a provider mailbox's sync entry (KeySync, ADR 0042,
// "Records and layout"), sealed under PurposeSync, at most MaxSyncBytes,
// written at the version read, never with an expiry, deleted only by ADR
// 0026's sweep of an ended mailbox. Nothing in it authorises a deletion.
type SyncState struct {
	V int `json:"v"`
	// Kind is the mailbox's, which every position in the state is checked
	// against, written and read (UnmarshalSyncOf).
	Kind  contracts.MailboxKind `json:"kind"`
	Phase Phase                 `json:"phase"`
	// PhaseBefore is the phase a resync returns to.
	PhaseBefore Phase `json:"phase_before,omitempty"`
	// GmailHistory is Gmail's live position.
	GmailHistory uint64     `json:"gmail_history,omitempty"`
	Unit         *UnitStart `json:"unit,omitempty"`
	// Resync is a reset's own enumeration: Gmail's positions; for Graph and
	// IMAP, whose resets are per folder in fold#, only when it began.
	Resync *Resync `json:"resync,omitempty"`
	// Backfill is Gmail's history import; nil for Graph and IMAP.
	Backfill  *Backfill     `json:"backfill,omitempty"`
	Reconcile *Reconcile    `json:"reconcile,omitempty"`
	Away      *AwayPass     `json:"away,omitempty"`
	Folders   []FolderState `json:"folders,omitempty"`
	// NextFolder is where an IMAP poll's rotation of FoldersPerPoll
	// folders resumes.
	NextFolder int          `json:"next_folder,omitempty"`
	Import     ImportCounts `json:"import"`
	// TooLarge, TooComplex and PartialFolders are what the person is shown
	// (contracts.MailboxSync); CaughtUp says a reset ran (choice 36).
	TooLarge       int  `json:"too_large,omitempty"`
	TooComplex     int  `json:"too_complex,omitempty"`
	PartialFolders bool `json:"partial_folders,omitempty"`
	CaughtUp       bool `json:"caught_up,omitempty"`
	// Tally is a walk of the claims under way (ImportCounts); TalliedAt
	// when the last one ended.
	Tally     *Tally    `json:"tally,omitempty"`
	TalliedAt time.Time `json:"tallied_at,omitzero"`
	// Rebuild says the state was made again after it was lost (G4) and
	// its reset is still owed: written in the same write as the state made
	// again (Gmail's new baseline in it), cleared only by the write that
	// starts the reset, so a cut between the two never loses the reset
	// (the review of #310, F3).
	Rebuild bool `json:"rebuild,omitempty"`
}

// FolderCursor is a folder's cursor entry (KeyFold + its HMAC), sealed
// under PurposeFold, at most MaxFoldBytes; Graph's or IMAP's fields only.
type FolderCursor struct {
	V int `json:"v"`
	// Graph: the folder's id and role, its live delta link, and the round
	// in progress (its backfill link): a completed round is a delta link
	// and no backfill link (L1, O1). The first round is the folder's
	// backfill; a reset's round replaces it and lists the folder whole
	// under the same admission rule, so nothing of the window is lost.
	FolderID string `json:"folder_id,omitempty"`
	Role     string `json:"role,omitempty"`
	Delta    string `json:"delta,omitempty"`
	Backfill string `json:"backfill,omitempty"`
	// Round says an add-only round is under way over a live position kept
	// (Delta): its snapshot is paged in Backfill, and its own delta link
	// is thrown away at its end, so what the old delta served and a unit
	// had not yet decided is served again by it (the sixth review's U11).
	Round bool `json:"round,omitempty"`
	// IMAP: the folder's name, its UIDVALIDITY, the baseline UIDNEXT (the
	// live stream from it, the backfill below), the UIDNEXT read up to, the
	// HIGHESTMODSEQ, when a complete LIST first missed it, and when its
	// presence was last checked.
	Name              string    `json:"name,omitempty"`
	UIDValidity       uint32    `json:"uidvalidity,omitempty"`
	BaselineUIDNext   uint32    `json:"baseline_uidnext,omitempty"`
	UIDNext           uint32    `json:"uidnext,omitempty"`
	HighestModSeq     uint64    `json:"highestmodseq,omitempty"`
	MissingSince      time.Time `json:"missing_since,omitzero"`
	PresenceCheckedAt time.Time `json:"presence_checked_at,omitzero"`
	// Backlog is where an IMAP backfill resumes (the next UID below the
	// baseline to enumerate); zero before it starts. BackfillDone says it
	// reached the baseline, or a bound stopped it. A reset of the folder (a
	// new UIDVALIDITY) starts a new cursor whose enumeration lists the new
	// epoch whole under the same admission rule, which an unfinished
	// backfill of the old epoch is part of. Graph's backfill is the
	// folder's first round (Backfill below), done once Complete.
	Backlog      uint32 `json:"backlog,omitempty"`
	BackfillDone bool   `json:"backfill_done,omitempty"`
	// EnumBegan is when the epoch's enumeration began, EnumRetention the
	// retention then: what every page of it admitted (oldEpoch, the fifth
	// review of #310, S1).
	EnumBegan     time.Time `json:"enum_began,omitzero"`
	EnumRetention int       `json:"enum_retention,omitempty"`
	// Reset says the epoch's enumeration is a reset's: it copies again
	// what the reset's reconciliation deletes, admitted by date alone,
	// never stopped by the history bounds (T36).
	Reset bool       `json:"reset,omitempty"`
	Unit  *UnitStart `json:"unit,omitempty"`
	// LiveUnit is a Graph folder's live unit read during its add-only
	// round, apart from the round's own (Unit): every poll reads the live
	// delta first, a round unit pending or not, and neither resumption
	// takes the other's start (the tenth review, R10.4).
	LiveUnit *UnitStart `json:"live_unit,omitempty"`
	// PresenceAfter is where an IMAP presence pass cut by time resumes,
	// and MissingAfter a vanished folder's walk of its claims, MissingHeld
	// whether that walk has met a held claim: a folder is dropped only
	// after a whole walk met none (F9).
	PresenceAfter string `json:"presence_after,omitempty"`
	MissingAfter  string `json:"missing_after,omitempty"`
	MissingHeld   bool   `json:"missing_held,omitempty"`
	// GoneIn is, on a Graph folder marked gone, the nonce of the
	// reconciliation the mark was written for: a marked folder whose
	// reconciliation is not the one running (a cut between the mark and
	// the write that starts it) starts it again (F3).
	GoneIn string `json:"gone_in,omitempty"`
	// RoundOwed says a Graph round was read again from its first page
	// over a unit an earlier attempt had begun (its end write lost): the
	// new snapshot's delta begins after what happened between, so the
	// round's end owes a reconciliation of the claims (D1).
	RoundOwed bool `json:"round_owed,omitempty"`
	// PassedOver is when a unit of this folder last passed over an
	// addition for its place (the folder's, or the message's parent's,
	// read then): the folder that a listing begun after it finds included
	// gets its add-only round, whatever discovery's flags said meanwhile,
	// and the round clears it (D40, the sixth review's U2).
	PassedOver time.Time `json:"passed_over,omitzero"`
	// ResetIn is, on a Graph folder whose position a reset blanked, the
	// nonce of the reconciliation that reset owes, written with the blank
	// and cleared once that reconciliation has completed (G4).
	ResetIn string `json:"reset_in,omitempty"`
	// OwedAt is when the debt GoneIn or ResetIn names was written: a
	// reconciliation running is adopted for it only if it began after,
	// by more than ClockSkew (the third review of #310, H3).
	OwedAt time.Time `json:"owed_at,omitzero"`
}

// Complete says a Graph cursor holds a completed round of folder: a delta
// link and no backfill link, for that folder's identifier (O1).
func (c *FolderCursor) Complete(folder string) bool {
	return c.FolderID == folder && c.Delta != "" && c.Backfill == ""
}

// Away is an away# entry's value (J2, K1), sealed under PurposeAway: the
// copy it watches (its message identifier, inbox.NewMessageID's 32 hex
// characters) and 16 random bytes in hex drawn afresh for every write, so
// no two writes have the same value.
type Away struct {
	Message    string `json:"message"`
	Generation string `json:"generation"`
}

// Lease is a schedule's lease: a hint that saves work and quota, fencing
// nothing.
type Lease struct {
	Holder string    `json:"holder"`
	Until  time.Time `json:"until"`
}

// Schedule is a mailbox's schedule entry (ADR 0042, "Records and layout"),
// sealed under PurposeSchedule: when it is due, its lease, its backoff,
// its failures in a row, its last good poll and its last outcome. Nothing
// of the mail, no secret; a hint that decides nothing.
type Schedule struct {
	V            int                   `json:"v"`
	Kind         contracts.MailboxKind `json:"kind"`
	NextDue      time.Time             `json:"next_due"`
	Lease        *Lease                `json:"lease,omitempty"`
	BackoffUntil time.Time             `json:"backoff_until,omitzero"`
	Failures     int                   `json:"failures,omitempty"`
	LastOK       time.Time             `json:"last_ok,omitzero"`
	LastOutcome  providers.Outcome     `json:"last_outcome,omitempty"`
	// A hint for the person, never used to grant or refuse a deletion.
	DeletionsDeferred bool `json:"deletions_deferred,omitempty"`
	// Streak is how many polls in a row ended with LastOutcome: the
	// thresholds of three count one outcome, never a mix (F14), under one
	// authorisation, Auth (mailboxes.AuthOf then): a reconnection begins
	// again (the sixth review, U5; the seventh, V3).
	Streak int    `json:"streak,omitempty"`
	Auth   string `json:"auth,omitempty"`
}

// hexOf says v is lowercase hex of n bytes.
func hexOf(v string, n int) bool {
	b, err := hex.DecodeString(v)
	return err == nil && len(b) == n && hex.EncodeToString(b) == v
}

func (u *UnitStart) check() bool {
	return u == nil || (hexOf(u.ID, 32) && hexOf(u.Digest, 32) && hexOf(u.Nonce, 16) && !u.StartedAt.IsZero() &&
		(u.After == "" || (providers.Position{Link: u.After}).Check(contracts.MailboxOutlook) == nil) && (u.After != "" || !u.AfterDone))
}

// keyShape is a key sync resumes after: empty, or printable ASCII without a
// space, at most MaxKeyBytes.
func keyShape(v string) bool {
	if len(v) > MaxKeyBytes {
		return false
	}
	for i := 0; i < len(v); i++ {
		if v[i] < 0x21 || v[i] > 0x7e {
			return false
		}
	}
	return true
}

// positionsOf checks the positions of a sync state by its kind: Gmail's
// within Gmail's bounds; Graph's and IMAP's none (theirs are per folder).
func (s *SyncState) positionsOf() bool {
	zero := providers.Position{}
	switch s.Kind {
	case contracts.MailboxGmail:
		if s.Resync != nil && (s.Resync.Baseline.Check(s.Kind) != nil || s.Resync.Page.Check(s.Kind) != nil) {
			return false
		}
		return s.Backfill == nil || (s.Backfill.Page.Check(s.Kind) == nil && !s.Backfill.After.IsZero() && !s.Backfill.StartedAt.IsZero())
	case contracts.MailboxOutlook, contracts.MailboxIMAP:
		return s.GmailHistory == 0 && s.Backfill == nil && (s.Resync == nil || (s.Resync.Baseline == zero && s.Resync.Page == zero))
	}
	return false
}

// Check says whether s is a sync state its codec writes: every field within
// its shape, and every position its kind's (positionsOf).
func (s *SyncState) Check() error {
	ok := s.V == 1 && s.positionsOf() && (s.Kind != contracts.MailboxGmail || len(s.Folders) == 0) && slices.Contains([]Phase{PhaseImporting, PhaseSyncing, PhaseResyncing}, s.Phase) &&
		(s.PhaseBefore == "" || s.PhaseBefore == PhaseImporting || s.PhaseBefore == PhaseSyncing) &&
		s.Unit.check() && len(s.Folders) <= providers.MaxFolders && s.NextFolder >= 0 && s.NextFolder <= len(s.Folders) &&
		s.Import.Stored >= 0 && s.Import.Bytes >= 0 &&
		(s.Import.Result == nil || s.Import.Result.Stored >= 0 && s.Import.Result.Bytes >= 0 && s.Import.Result.TooLarge >= 0 && s.Import.Result.TooComplex >= 0) &&
		slices.Contains([]string{"", StoppedMessages, StoppedBytes, StoppedTime}, s.Import.StoppedWhy) && s.TooLarge >= 0 && s.TooComplex >= 0
	if s.Reconcile != nil {
		ok = ok && hexOf(s.Reconcile.Nonce, 16) && !s.Reconcile.StartedAt.IsZero() && keyShape(s.Reconcile.After)
	}
	if s.Away != nil {
		ok = ok && !s.Away.StartedAt.IsZero() && keyShape(s.Away.After)
	}
	if s.Resync != nil {
		ok = ok && !s.Resync.StartedAt.IsZero()
	}
	if t := s.Tally; t != nil {
		ok = ok && !t.StartedAt.IsZero() && keyShape(t.After) && t.Stored >= 0 && t.Bytes >= 0 && t.TooLarge >= 0 && t.TooComplex >= 0
	}
	seen := map[string]bool{}
	for _, f := range s.Folders {
		ok = ok && hexOf(f.Folder, FolderHMACBytes) && !seen[f.Folder] && (!f.Live || f.Cursor)
		seen[f.Folder] = true
	}
	if !ok {
		return ErrCodec
	}
	return nil
}

// Check says whether c is a folder cursor its codec writes: Graph's fields
// or IMAP's, never both.
func (c *FolderCursor) Check() error {
	graph := c.FolderID != "" || c.Role != "" || c.Delta != "" || c.Backfill != ""
	imap := c.Name != "" || c.UIDValidity != 0 || c.BaselineUIDNext != 0 || c.UIDNext != 0 || c.HighestModSeq != 0 ||
		!c.MissingSince.IsZero() || !c.PresenceCheckedAt.IsZero() || c.Backlog != 0
	ok := c.V == 1 && graph != imap && c.Unit.check()
	if graph {
		ok = ok && (providers.Position{Link: c.Delta}).Check(contracts.MailboxOutlook) == nil &&
			(providers.Position{Link: c.Backfill}).Check(contracts.MailboxOutlook) == nil &&
			(providers.Occurrence{Kind: contracts.MailboxOutlook, ID: c.FolderID}).Check() == nil && !c.BackfillDone && !c.Reset &&
			(c.GoneIn == "" || (c.Role == "gone" && hexOf(c.GoneIn, 16))) && (c.ResetIn == "" || hexOf(c.ResetIn, 16)) &&
			c.PresenceAfter == "" && c.MissingAfter == "" && !c.MissingHeld
	} else {
		ok = ok && (providers.Occurrence{Kind: contracts.MailboxIMAP, Folder: c.Name, UIDValidity: c.UIDValidity, UID: 1}).Check() == nil &&
			c.UIDNext >= c.BaselineUIDNext && c.Backlog <= c.BaselineUIDNext && c.GoneIn == "" && c.ResetIn == "" &&
			keyShape(c.PresenceAfter) && keyShape(c.MissingAfter)
	}
	if !ok {
		return ErrCodec
	}
	return nil
}

// Check says whether a is an away# value its codec writes.
func (a *Away) Check() error {
	if !hexOf(a.Message, 16) || !hexOf(a.Generation, 16) {
		return ErrCodec
	}
	return nil
}

// Check says whether s is a schedule its codec writes.
func (s *Schedule) Check() error {
	ok := s.V == 1 && s.Kind.FromProvider() && !s.NextDue.IsZero() && s.Failures >= 0 && s.Streak >= 0 &&
		(s.LastOutcome == "" || slices.Contains(providers.Outcomes, s.LastOutcome)) && keyShape(s.Auth) && len(s.Auth) <= 64
	if s.Lease != nil {
		ok = ok && s.Lease.Holder != "" && len(s.Lease.Holder) <= 64 && !s.Lease.Until.IsZero()
	}
	if !ok {
		return ErrCodec
	}
	return nil
}

type checker interface{ Check() error }

// encode is v's JSON, refused when v fails its check or passes max.
func encode(v checker, max int) ([]byte, error) {
	if err := v.Check(); err != nil {
		return nil, err
	}
	// Written as it is: HTML's characters are not escaped, so no byte of a
	// bounded field takes more than two (a quote or a backslash).
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	err := enc.Encode(v)
	out := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	if err != nil || len(out) > max {
		return nil, errors.Join(fmt.Errorf("%w: %d bytes, past %d", ErrCodec, len(out), max), err)
	}
	return out, nil
}

// decode reads exactly one value from data into v (no unknown field,
// nothing after it but white space, within max), then checks it.
func decode(data []byte, v checker, max int) error {
	if len(data) > max || providers.UnmarshalStrict(data, v) != nil {
		return ErrCodec
	}
	return v.Check()
}

// MarshalSync, MarshalFold, MarshalAway and MarshalSchedule encode a value
// to be sealed; each refuses one outside its shape or past its bound.
func MarshalSync(s *SyncState) ([]byte, error)    { return encode(s, MaxSyncBytes) }
func MarshalFold(c *FolderCursor) ([]byte, error) { return encode(c, MaxFoldBytes) }
func MarshalAway(a *Away) ([]byte, error)         { return encode(a, MaxAwayBytes) }
func MarshalSchedule(s *Schedule) ([]byte, error) { return encode(s, MaxScheduleBytes) }

// UnmarshalSync, UnmarshalFold, UnmarshalAway and UnmarshalSchedule read an
// opened value back, strictly; ErrCodec otherwise.
func UnmarshalSync(data []byte) (*SyncState, error) {
	s := new(SyncState)
	return s, decode(data, s, MaxSyncBytes)
}

// UnmarshalSyncOf reads a sync state that must be of kind: the mailbox's
// signed kind, which the step read from its record.
func UnmarshalSyncOf(data []byte, kind contracts.MailboxKind) (*SyncState, error) {
	s, err := UnmarshalSync(data)
	if err == nil && s.Kind != kind {
		err = ErrCodec
	}
	return s, err
}

func UnmarshalFold(data []byte) (*FolderCursor, error) {
	c := new(FolderCursor)
	return c, decode(data, c, MaxFoldBytes)
}

func UnmarshalAway(data []byte) (*Away, error) {
	a := new(Away)
	return a, decode(data, a, MaxAwayBytes)
}

func UnmarshalSchedule(data []byte) (*Schedule, error) {
	s := new(Schedule)
	return s, decode(data, s, MaxScheduleBytes)
}
