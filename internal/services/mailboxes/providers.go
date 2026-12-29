package mailboxes

// The seam of mailboxes read from a provider (ADR 0042), pull request 0's:
// the types and interfaces only. Pull request 1 implements them on *Service
// (provisioning, the grant entry, Import with the provider ingress, the
// provider claims, the access table's column); pull request 3's connect
// routes call Provisioner; pull request 7's engine (providersync) calls
// Importer and GrantStore and implements Scheduler. Nothing here changes
// what the service does today: AccessModel is refused by the access table
// until pull request 1 adds its column.

import (
	"encoding/hex"

	"crypto/rand"

	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/inbox"
	"github.com/permaily-org/permaily/internal/providers"
)

// AccessModel is every person's request that may ask the model about a
// mailbox's mail (ADR 0042, "The owner's legal gate"): a search or the
// matches route with about or mentions, rules' criteria preview, the
// removal preview. For a provider mailbox it is refused with
// contracts.ErrSourceClosed when the image's providers.uses[kind].model is
// closed; for forwarding it is AccessSearch's row (pull request 1).
const AccessModel Access = AccessConnection + 1

// The entries of a provider mailbox's partition (pk=inbox.Partition(id)),
// besides ADR 0026's (ADR 0042, "Records and layout"). The sweep deletes
// every one with the partition (partitionPrefixes gains KeyGrant, KeySync,
// KeyFold and KeyAway in pull request 1).
const (
	// KeyGrant is the grant: sealed under the mailbox's data key, bound to
	// its identifier (PurposeGrant).
	KeyGrant = "grant"
	// KeySync is the sync state (providersync's, sealed "mailbox-sync").
	KeySync = "sync"
	// KeyDeletions holds the shared rolling allowance. The sync prefix
	// also makes an older image sweep it on disconnect.
	KeyDeletions = KeySync + "#deletions"
	// KeyFold + the hex HMAC of a folder is its cursor (providersync's,
	// sealed "mailbox-fold"); at most 200 a mailbox.
	KeyFold = "fold#"
	// KeyAway + the claim's key after "seen#" watches a Graph copy kept
	// away (providersync's, sealed "mailbox-away").
	KeyAway = "away#"
	// KeyProviderSeen + hex HMAC of the scope + "." + hex HMAC of the
	// identifier is a provider message's claim, an inbox.KeySeen entry the
	// sweep deletes already. Forwarded claims' keys are KeySeen and a hex
	// digest, so never start with "p".
	KeyProviderSeen = inbox.KeySeen + "p"
	// PurposeGrant seals the grant with envelope.SealText, bound to the
	// mailbox and KeyGrant.
	PurposeGrant = "mailbox-grant"
	// MaxGrantBytes bounds a grant's encoding; Marshal refuses one past it.
	MaxGrantBytes = 8 << 10
)

// Where a provider message came from (inbox.StoredMeta.Origin, pull request
// 1; ADR 0042, "Storing"): webhooks select only OriginLive (choice 7).
const (
	// OriginLive: new mail. A Gmail messageAdded is an arrival. A new
	// IMAP UID or a Graph delta item may be a move, so the provider date
	// decides whether the message predates the connection.
	OriginLive = "live"
	// OriginHistory: anything else a listing admitted from the past.
	OriginHistory = "history"
)

// The failures of the provider seam. Use errors.Is.
var (
	// ErrProviderPaused: the record is paused (ADR 0026); not polled.
	ErrProviderPaused = errors.New("mailboxes: the provider mailbox is paused")
	// ErrProviderEnded: the record is not active, is not a provider kind,
	// cannot be read, or its account's list is closed or does not name it
	// (listed, G11): no step starts, and the poller drops its schedule.
	ErrProviderEnded = errors.New("mailboxes: the provider mailbox does not take mail")
	// ErrNoGrant: the mailbox has no grant entry (needs_reauth, "Connect
	// again"); also a grant that does not open under the mailbox's key, or
	// whose subject is not the record's (T14).
	ErrNoGrant = errors.New("mailboxes: no usable grant")
	// ErrTooComplex: Import's preflight refused the message (ADR 0042, "Too
	// complex", H7); its claim was written excluded with the reason and the
	// unit's nonce, which is terminal.
	ErrTooComplex = errors.New("mailboxes: the message is past the preflight's bounds")
	// ErrClaimTooOld: the claim was read less than IngestDeadline plus
	// ClockSkew before its expiry: no transition is written (H2).
	ErrClaimTooOld = errors.New("mailboxes: the claim is too near its expiry to change")
	// ErrDeletionLimited leaves the claim untouched. Check the provider
	// again before trying to commit this deletion in another poll.
	ErrDeletionLimited = errors.New("mailboxes: provider deletion deferred")
	// ErrTransition: a claim write that ADR 0042's transitions do not allow.
	ErrTransition = errors.New("mailboxes: that claim transition is not allowed")
)

// ProviderBox is a provider mailbox opened for one step of the poller
// (Importer.OpenProvider): its record read strictly and found active, not
// paused, of a provider kind, and its account's list read strictly with
// forwarding's own check (listed). Box holds the mailbox's data key: the
// step seals its sync state, cursors and away# entries under it.
type ProviderBox struct {
	Box     inbox.Box
	Account string
	Kind    contracts.MailboxKind
	// ConnectedAt and HistoryDays are the record's, fixed at its creation;
	// RetentionDays the settings' (retention counts from the copy).
	ConnectedAt   time.Time
	HistoryDays   int
	RetentionDays int
	// Subject is the provider account's identity, sealed in the record.
	Subject providers.Subject
	// GmailBaseline is the historyId read in the trip before connected_at
	// and sealed in the record (H6); zero for other kinds.
	GmailBaseline uint64
	// ReadAt is when the step's strict reads began: its work ends within
	// IngestDeadline of it (on the step's own monotonic clock).
	ReadAt time.Time
}

const redactedBox = "[provider mailbox]"

// String, GoString, Format, LogValue and MarshalJSON keep a box's key, its
// identifiers and its subject out of every print, log line and JSON, in
// exported fields of other values too. The limit, which no method can lift: fmt and slog
// reach a value held in an unexported field by reflection, which calls
// none of these methods and prints its fields. Never keep one in an
// unexported field of anything that is printed or logged.
func (ProviderBox) String() string                { return redactedBox }
func (ProviderBox) GoString() string              { return redactedBox }
func (ProviderBox) Format(f fmt.State, verb rune) { _, _ = io.WriteString(f, redactedBox) }
func (ProviderBox) LogValue() slog.Value          { return slog.StringValue(redactedBox) }
func (ProviderBox) MarshalJSON() ([]byte, error)  { return []byte(`"` + redactedBox + `"`), nil }

// ClaimState orders every effect on one provider message (ADR 0042,
// "Effect boundaries", "The claim orders one message's effects"). Forwarded
// claims keep only ClaimImporting and ClaimStored.
type ClaimState string

const (
	// ClaimImporting: ADR 0026's claim not yet marked.
	ClaimImporting ClaimState = "importing"
	// ClaimStored: ADR 0026's mark; the copy is there.
	ClaimStored ClaimState = "stored"
	// ClaimExcluded: read and not stored (an excluded place, or a bound);
	// ExcludedWhy says which. An import takes it over at once.
	ClaimExcluded ClaimState = "excluded"
	// ClaimChecking: a deletion's evidence is being read.
	ClaimChecking ClaimState = "checking"
	// ClaimDeleting: the deletion is committed; its finish is owed.
	ClaimDeleting ClaimState = "deleting"
	// ClaimGone: the deletion finished, or the provider answered that the
	// message does not exist; nothing held. An import takes it over at once.
	ClaimGone ClaimState = "gone"
)

// Acquisition is what Claim found and did, decided in the same write as the
// acquisition (the PutEntry at the version read that made or took the
// claim), so it is never inferred from a version or a state afterwards.
// It decides how the claim may end (ProviderClaim.Allows):
//
//	AcquiredNew    made at version 0             import; may end stored, excluded, gone or deleting
//	AcquiredFresh  taken over gone or excluded   a fresh Message and ReceivedAt, nothing published
//	                                             under them: as AcquiredNew
//	AcquiredStale  taken over an importing older than ClaimStale, keeping its
//	               Message: the earlier writer may have staged or published
//	               parts under it. When the evidence excludes the message or
//	               finds it gone, the claim is written deleting and Finish
//	               removes those parts; it is never written excluded or gone
//	               from importing (ADR 0042, "Effect boundaries", I6)
//	AcquiredCheck  taken over a checking older than ClaimStale (written
//	               checking at the new version): the deletion's evidence is
//	               read again, then stored or deleting
//	HeldStored     found stored, or marked stored at a takeover because the
//	               message's deletion mark was there: nothing written, nothing
//	               to do
//	HeldDeleted    the person deleted the copy (ProviderClaim.Deleted), in
//	               any state: nothing written, nothing to do; the claim is
//	               not checked at the provider, imported or ended by
//	               anything but its expiry (choice 11)
//	HeldDeleting   found deleting older than ClaimStale: nothing written;
//	               the caller calls Finish
//
// A claim from Read or List has none ("") and is decided by its state
// alone: an importing one read that way is never ended excluded or gone.
type Acquisition string

const (
	AcquiredNew   Acquisition = "new"
	AcquiredFresh Acquisition = "fresh"
	AcquiredStale Acquisition = "stale"
	AcquiredCheck Acquisition = "check"
	HeldStored    Acquisition = "held_stored"
	HeldDeleting  Acquisition = "held_deleting"
	HeldDeleted   Acquisition = "held_deleted"
)

// MayImport says Claim left the caller an importing claim to read the
// provider about and then Import, exclude or delete.
func (c *ProviderClaim) MayImport() bool {
	return c.Acquired == AcquiredNew || c.Acquired == AcquiredFresh || c.Acquired == AcquiredStale
}

// Allows says whether Transit may write w on c (ErrTransition otherwise),
// ADR 0042's order with what Claim acquired:
//
//	importing → excluded, gone   only AcquiredNew or AcquiredFresh
//	importing → deleting         always (AcquiredStale's only end but Import)
//	stored    → checking         a claim read by Read or List, unless retained
//	stored    → deleting         IMAP only, unless retained
//	checking  → stored, deleting
//
// Every other write is refused: importing ends stored only through Import,
// deleting ends gone only through Finish, and gone and excluded are taken
// over only by Claim. ExcludedWhy is one of the Excluded reasons with
// excluded, and empty otherwise.
func (c *ProviderClaim) Allows(w ClaimWrite) error {
	if c.Deleted {
		return ErrTransition // the person's deletion holds until the claim expires
	}
	reasons := []string{ExcludedPlace, ExcludedTooLarge, ExcludedTooComplex}
	if w.To == ClaimExcluded && !slices.Contains(reasons, w.ExcludedWhy) ||
		w.To != ClaimExcluded && w.ExcludedWhy != "" ||
		w.Refused != "" && (w.To != ClaimDeleting || c.State != ClaimImporting || !contentReason(w.Refused)) {
		return ErrTransition
	}
	ok := false
	switch c.State {
	case ClaimImporting:
		fresh := c.Acquired == AcquiredNew || c.Acquired == AcquiredFresh
		ok = w.To == ClaimDeleting || ((w.To == ClaimExcluded || w.To == ClaimGone) && fresh)
	case ClaimStored:
		ok = !c.Kept && c.Acquired == "" && (w.To == ClaimChecking || (w.To == ClaimDeleting && c.Occurrence.Kind == contracts.MailboxIMAP))
	case ClaimChecking:
		ok = w.To == ClaimStored || w.To == ClaimDeleting
	}
	if !ok {
		return ErrTransition
	}
	return nil
}

// Rejection is the write that ends c when the message it reads is refused:
// excluded with why (its place, too_large from Raw's ErrTooLarge,
// too_complex from Import's preflight), or gone (Raw's ErrNotFound). A
// claim acquired new or fresh holds nothing published and is written that
// end; a stale importing takeover may hold an earlier writer's staged or
// published parts, so it is written deleting, and Finish removes them: it
// is never left terminal over a readable item. A claim not acquired by
// Claim for import (MayImport false) is refused, as is an end other than
// excluded or gone (ErrTransition). The write it answers always Allows.
func (c *ProviderClaim) Rejection(to ClaimState, why string) (ClaimWrite, error) {
	if !c.MayImport() || c.State != ClaimImporting || (to != ClaimExcluded && to != ClaimGone) {
		return ClaimWrite{}, ErrTransition
	}
	w := ClaimWrite{To: to, ExcludedWhy: why}
	if c.Acquired == AcquiredStale {
		w = ClaimWrite{To: ClaimDeleting}
		if to == ClaimExcluded && contentReason(why) {
			w.Refused = why
		}
		if to == ClaimExcluded && !slices.Contains([]string{ExcludedPlace, ExcludedTooLarge, ExcludedTooComplex}, why) || to == ClaimGone && why != "" {
			return ClaimWrite{}, ErrTransition
		}
	}
	if err := c.Allows(w); err != nil {
		return ClaimWrite{}, err
	}
	return w, nil
}

// Why a claim is ClaimExcluded.
const (
	ExcludedPlace      = "excluded"    // found in an excluded folder or with excluded labels
	ExcludedTooLarge   = "too_large"   // bytes read past MaxMessageBytes (choice 8)
	ExcludedTooComplex = "too_complex" // past the preflight's bounds (choice 43)
)

// ProviderClaim is a provider message's claim as read or last written (ADR
// 0042, "Records and layout"): ADR 0026's SeenEntry, plus the occurrence it
// names, its state and its proof slots. Every transition is one PutEntry
// at Version (ADR 0026's putSeen), and writes Version back.
type ProviderClaim struct {
	Occurrence providers.Occurrence
	// Key is the claim's key in the partition (KeyProviderSeen...).
	Key string
	// Message, ReceivedAt, ExpiresAt and RetentionDays are what the claim
	// fixed: a takeover of ClaimImporting keeps them; a takeover of
	// ClaimGone or ClaimExcluded draws a fresh Message and ReceivedAt (I6).
	Message       string
	ReceivedAt    time.Time
	ExpiresAt     time.Time
	RetentionDays int
	ClaimedAt     time.Time
	State         ClaimState
	// ExcludedWhy is one of the Excluded reasons with ClaimExcluded.
	ExcludedWhy string
	// CheckedAt is the time of the last evidence a write of it followed.
	CheckedAt time.Time
	// CheckedIn is the nonce of the unit whose write made the claim
	// terminal; ReconciledIn the reconciliation's (J3). Each holds a nonce
	// only while the claim is the terminal state, with the copy, its pass
	// proved.
	CheckedIn    string
	ReconciledIn string
	// Version is the entry's, at which the next transition is written.
	Version uint64
	// Deleted says the person deleted the copy (inbox.SeenEntry.Deleted):
	// whatever State says, the claim is held until it expires. Claim
	// answers it HeldDeleted and writes nothing; List and Read show it, so
	// the engine asks the provider nothing about it; Allows refuses every
	// write; Terminal is true.
	Deleted bool
	// Origin and Date are what the poller stored of the message (G8): its
	// origin (OriginLive or OriginHistory, with an arrival recorded live
	// from its first write) and its provider date; written
	// when the claim is made or taken over (ClaimAs) and at its mark
	// (ImportMessage), kept through every transition. Empty in a claim
	// written before they were.
	Origin string
	Date   time.Time
	// Kept says an old IMAP epoch's copy that a reset could not judge stays
	// until its retention or the person's delete, checked by nothing (G2;
	// Retain).
	Kept bool
	// Size is the length of the copy the import's mark stored, kept through
	// every transition; zero before it, and for a copy marked stored by
	// another path (Keep, a person's delete), whose size the writer does
	// not know.
	Size int64
	// Refused is the content reason (too large, too complex) an import of
	// this message was refused for: written by a stale takeover's
	// Rejection, and kept by a takeover of a claim refused so (the fourth
	// review of #310, R6); kept through every transition, cleared only by
	// the stored mark. It counts only in excluded, deleting and gone, so an
	// open import does not count it (Counts).
	Refused string
	// Acquired is what Claim found and did; empty from Read and List.
	Acquired Acquisition
	// Replaced is what the claim a takeover overwrote (AcquiredFresh)
	// contributed to the totals (Counts); zero otherwise, and from Read
	// and List.
	Replaced ClaimCounts
	// sealed is the claim's value as read, whose members a later release
	// wrote are kept through the service's writes of it (inbox.SeenEntry's
	// Kept).
	sealed inbox.SeenEntry
}

// ClaimCounts is what claims contribute to their mailbox's totals, the
// one durable truth of its counts (ADR 0042, the third review of #310, the
// counts' ruling): history copied (Stored, its Bytes), and messages that
// could not be copied (TooLarge, TooComplex).
type ClaimCounts struct {
	Stored     int
	Bytes      int64
	TooLarge   int
	TooComplex int
}

// Add is c and d together.
func (c ClaimCounts) Add(d ClaimCounts) ClaimCounts {
	return ClaimCounts{c.Stored + d.Stored, c.Bytes + d.Bytes, c.TooLarge + d.TooLarge, c.TooComplex + d.TooComplex}
}

// Less is c without d.
func (c ClaimCounts) Less(d ClaimCounts) ClaimCounts {
	return ClaimCounts{c.Stored - d.Stored, c.Bytes - d.Bytes, c.TooLarge - d.TooLarge, c.TooComplex - d.TooComplex}
}

// Counts is what c contributes, from what its own writes hold: a history
// copy its mark stored (whatever became of it since: checked, deleted by
// the provider or the person), or an exclusion as too large or too
// complex. Nothing is read but the claim.
func (c *ProviderClaim) Counts() ClaimCounts {
	var n ClaimCounts
	if c.Origin == OriginHistory && c.Size > 0 {
		n.Stored, n.Bytes = 1, c.Size
	}
	if c.State == ClaimExcluded || c.State == ClaimDeleting || c.State == ClaimGone {
		switch c.refusedFor() {
		case ExcludedTooLarge:
			n.TooLarge = 1
		case ExcludedTooComplex:
			n.TooComplex = 1
		}
	}
	return n
}

// markStored makes an importing claim stored (the import's mark, Keep, a
// takeover finding the person's delete). Its refusal's reason goes when it
// is written: inbox.SealSeen drops it from every stored claim, the person's
// delete's included, and putClaim reads it back (the fifth review of #310,
// S4).
func (c *ProviderClaim) markStored(checkedIn string) {
	c.State, c.ExcludedWhy, c.CheckedIn, c.ReconciledIn = ClaimStored, "", checkedIn, ""
}

// contentReason says why is a refusal for the message's bytes, which do
// not change: too large or too complex.
func contentReason(why string) bool {
	return why == ExcludedTooLarge || why == ExcludedTooComplex
}

// refusedFor is the content reason the claim holds: an exclusion's own, or
// the one an earlier refusal left (Refused).
func (c *ProviderClaim) refusedFor() string {
	if c.State == ClaimExcluded && contentReason(c.ExcludedWhy) {
		return c.ExcludedWhy
	}
	return c.Refused
}

// Terminal says the claim's effect is done (ADR 0042, "Units and
// progress"): stored, excluded or gone.
func (c *ProviderClaim) Terminal() bool {
	return c.Deleted || c.State == ClaimStored || c.State == ClaimExcluded || c.State == ClaimGone
}

// ClaimWrite is one transition of a claim (Importer.Transit): its new state
// and what that write sets. The slots are the engine's to say (ADR 0042,
// "Effect boundaries": each pass's own slot cleared by its opening write and
// set by its terminal one; the other pass's carried by a deletion check's
// checking write and its return to stored with the same message; both
// carried by the hourly away check's; every other write clears them).
type ClaimWrite struct {
	To          ClaimState
	ExcludedWhy string
	// Refused is set only by a stale takeover's Rejection, on its write
	// to deleting: why the import was refused (ProviderClaim.Refused).
	Refused      string
	CheckedAt    time.Time
	CheckedIn    string
	ReconciledIn string
}

// ImportMessage is a provider message to store, read after its claim's
// importing write (Importer.Import).
type ImportMessage struct {
	// Raw is the message's bytes, in the import's reservation.
	Raw []byte
	// Origin is OriginLive or OriginHistory; Date the provider's date of
	// the message, when the poller knows it. Both are written in the
	// claim's mark (G8).
	Origin string
	Date   time.Time
	// CheckedIn is the unit's nonce, carried by the claim's terminal write
	// (stored, or excluded too_complex).
	CheckedIn string
}

// Importer is what the poller needs of the mailboxes service to store and
// mirror provider messages (ADR 0042, "Storing", "Deletions"); *Service
// implements it from pull request 1. Every method works under the step's
// context, whose deadline is IngestDeadline from ProviderBox.ReadAt, and
// writes nothing once it has passed.
type Importer interface {
	// OpenProvider is a step's strict reads: the record (active, not
	// paused, a provider kind), then the account's list (listed); then the
	// mailbox's key. ErrProviderPaused, ErrProviderEnded, or a temporary
	// error.
	OpenProvider(ctx context.Context, mailbox string) (ProviderBox, error)
	// Claim reads the claim of o, or makes one, and says in Acquired what it
	// did, decided with the write that acquired it (Acquisition): new
	// (AcquiredNew, version 0); taken over at the version read from
	// ClaimGone or ClaimExcluded at once (AcquiredFresh: a fresh Message and
	// ReceivedAt); from a ClaimImporting older than ClaimStale
	// (AcquiredStale: what it fixed kept, its deletion mark read first, and
	// when the mark is there the claim marked ClaimStored and answered
	// HeldStored); from a ClaimChecking older than ClaimStale (AcquiredCheck,
	// written checking again). A claim found ClaimStored is answered
	// HeldStored, one found ClaimDeleting older than ClaimStale
	// HeldDeleting, neither written. One found importing, checking or
	// deleting and younger than ClaimStale is inbox.ErrClaimed, which is not
	// terminal. Its lifetime is the copy's expiry plus a day (an excluded
	// one: SeenFor). The cleanup an acquisition owes is Allows'.
	Claim(ctx context.Context, b ProviderBox, o providers.Occurrence) (*ProviderClaim, error)
	// ClaimAs is Claim writing what the poller knows of the message when it
	// claims it (G8): origin ("" when not known yet) and the provider's date
	// (zero when not known), into a claim it makes or takes over from gone
	// or excluded; a stale takeover keeps what its first writer wrote,
	// filling only what was empty.
	ClaimAs(ctx context.Context, b ProviderBox, o providers.Occurrence, origin string, date time.Time) (*ProviderClaim, error)
	// Retain marks a stored claim Kept (G2): an old IMAP epoch's copy that
	// stays, checked by nothing, until its retention or the person's
	// delete; at c.Version, ErrTransition for a claim not stored.
	Retain(ctx context.Context, b ProviderBox, c *ProviderClaim) error
	// Read reads the claim of o as it is, without writing:
	// store.ErrNotFound when there is none.
	Read(ctx context.Context, b ProviderBox, o providers.Occurrence) (*ProviderClaim, error)
	// List lists the provider claims whose key starts with the scope's
	// prefix (all of them for ""), in key order after the key after, at
	// most limit (100 at most): the presence check's and the
	// reconciliation's walk.
	List(ctx context.Context, b ProviderBox, scope, after string, limit int) ([]ProviderClaim, error)
	// Transit writes c's next state at c.Version and sets c.Version and its
	// fields; store.ErrConflict when another wrote first, which discards
	// the caller's observation; ErrTransition for a write c.Allows refuses,
	// before anything is written; ErrClaimTooOld near its expiry. Every
	// transition to deleting reserves a slot or returns ErrDeletionLimited
	// or a storage error. Finishing it never needs another slot.
	Transit(ctx context.Context, b ProviderBox, c *ProviderClaim, w ClaimWrite) error
	// Import stores m under c, which Claim acquired for import
	// (c.MayImport) and is ClaimImporting at c.Version: ADR 0026's sequence
	// from its parts on, with the provider ingress (no SMTP quota, no
	// forwarding confirmation, the envelope sender empty, StoredMeta.Source
	// the kind and Origin m.Origin, DKIM by the image's uses[kind].dkim),
	// then the item's deletion mark read again, then the claim marked
	// ClaimStored with m.CheckedIn at c.Version. A provider mark that meets
	// another version fails and writes nothing (no fallback, I6). It applies
	// Allows as Transit does.
	//
	// When the preflight refuses m, Import writes c.Rejection(ClaimExcluded,
	// ExcludedTooComplex) with m.CheckedIn: excluded (terminal) for a claim
	// acquired new or fresh; a stale takeover over an earlier writer's
	// published copy is kept (Keep: stored over that copy); any other stale
	// takeover is written deleting, then Finish, and only once Finish has
	// removed the earlier writer's parts does it return ErrTooComplex (and
	// ErrTooComplex after a Keep too, c then ClaimStored). When Finish fails, it returns Finish's error:
	// the claim is deleting, its finish owed to whoever finds it stale
	// (HeldDeleting), never terminal over a readable item. The engine ends
	// Raw's ErrTooLarge (ExcludedTooLarge) and ErrNotFound (ClaimGone) the
	// same way, with Rejection, Transit and, for deleting, Finish.
	Import(ctx context.Context, b ProviderBox, c *ProviderClaim, m ImportMessage) error
	// Keep ends a stale importing takeover (c ClaimImporting, acquired
	// AcquiredStale, at c.Version) whose message was refused for a reason
	// that is no evidence it is gone: too large, too complex, unreadable,
	// its date, a place that is not evidence (the review of #310, F1). When
	// the earlier writer's item is there (every part and the item written,
	// no deletion mark), the copy stands: the claim is marked ClaimStored
	// over it with checkedIn, and Keep answers true; later evidence may
	// still remove it. Otherwise it writes nothing and answers false, and
	// the claim is ended by its Rejection (deleting, then Finish, which
	// removes the staged parts). A mark that meets another version is
	// ErrMarkLost; a claim that is not such a takeover ErrTransition.
	Keep(ctx context.Context, b ProviderBox, c *ProviderClaim, checkedIn string) (bool, error)
	// Finish ends a deletion committed at ClaimDeleting: inbox's Delete
	// (the mark first, then the raw object, the item, txt#, confirm# and
	// dec#), then the claim written ClaimGone at its deleting version,
	// never deleted (H2). Asked again, it finishes what a stopped one left.
	Finish(ctx context.Context, b ProviderBox, c *ProviderClaim) error
	// FinishIn is Finish whose gone write carries the proof of the pass
	// that decided the deletion: checkedIn a unit's nonce, reconciledIn a
	// reconciliation's, so that pass's replay after a cut asks nothing more
	// about the message (the review of #310's flake, T155). Empty slots are
	// Finish's.
	FinishIn(ctx context.Context, b ProviderBox, c *ProviderClaim, checkedIn, reconciledIn string) error
}

// GrantState is a grant's state.
type GrantState string

const (
	GrantOK     GrantState = "ok"
	GrantBroken GrantState = "broken"
)

// Grant is a provider mailbox's one grant entry (ADR 0042, "Records and
// layout"): sealed under the mailbox's data key and bound to its
// identifier, changed only at the version read. Connecting again, a rotated
// refresh token and a grant that stopped working are all writes of it.
type Grant struct {
	Kind    contracts.MailboxKind
	Subject providers.Subject
	// RefreshToken is Gmail's or Outlook's; IMAP the login. Exactly one.
	RefreshToken providers.Secret
	IMAP         *providers.IMAPAccount
	// Scopes are the granted scopes, canonical; none for IMAP.
	Scopes    []string
	GrantedAt time.Time
	State     GrantState
	// BrokenAt, BreakID (16 random bytes in hex, drawn at each write to
	// broken), BrokenWhy (one of providers' Why reasons) and Noticed (the
	// break's notice was queued, or its window passed) are set only while
	// broken (ADR 0042, "Notices by mail", G15).
	BrokenAt  time.Time
	BreakID   string
	BrokenWhy string
	Noticed   bool
	// Reconnects are when it was connected again, the last
	// contracts.MaxReconnects within contracts.MaxReconnectsPeriod.
	Reconnects []time.Time
	// AuthID names the authorisation: 16 random bytes in hex, drawn by
	// each connection and reconnection, kept by a refresh's rotation, so
	// two connections in one instant are told apart (what a refusal, a
	// held token and a streak count against; the seventh review, V3).
	// Empty in a grant written before it: GrantedAt names it then.
	AuthID string
	// Version is the entry's.
	Version uint64
}

const redactedGrant = "[grant]"

// String, GoString, Format, LogValue and MarshalJSON keep a grant's
// subject, token, username and password out of every print, log line and
// JSON, in exported fields of other values too; MarshalGrant is its one
// encoding. The limit, which no method can lift: fmt and slog
// reach a value held in an unexported field by reflection, which calls
// none of these methods and prints its fields. Never keep one in an
// unexported field of anything that is printed or logged.
func (Grant) String() string                { return redactedGrant }
func (Grant) GoString() string              { return redactedGrant }
func (Grant) Format(f fmt.State, verb rune) { _, _ = io.WriteString(f, redactedGrant) }
func (Grant) LogValue() slog.Value          { return slog.StringValue(redactedGrant) }
func (Grant) MarshalJSON() ([]byte, error)  { return []byte(`"` + redactedGrant + `"`), nil }

// GrantStore reads and writes a provider mailbox's grant; *Service
// implements it from pull request 1, for provisioning, connecting again and
// the poller.
type GrantStore interface {
	// Grant opens the grant of b: ErrNoGrant when there is none, it does
	// not open under b's key, or its subject is not b's.
	Grant(ctx context.Context, b ProviderBox) (*Grant, error)
	// PutGrant writes g at g.Version (0: a new entry) and sets g.Version:
	// store.ErrConflict or store.ErrExists when another wrote first, and
	// then nothing of g is used (a rotated token dropped, a break not
	// written). Never an access token.
	PutGrant(ctx context.Context, b ProviderBox, g *Grant) error
}

var (
	breakIDShape = regexp.MustCompile(`^[0-9a-f]{32}$`)
	brokenWhys   = []string{
		providers.WhyInvalidGrant, providers.WhyUnauthorized, providers.WhyScope, providers.WhyIdentity, providers.WhyIdentityMismatch,
		providers.WhyForbidden, providers.WhyLoginFailed, providers.WhyLoginDisabled,
	}
)

// errGrant refuses a grant outside its shape.
var errGrant = errors.New("mailboxes: a grant outside its shape")

// Check says whether g is a grant its codec writes: a provider kind; a
// subject of it; a refresh token (printable ASCII, at most 4 KiB) for Gmail
// and Outlook, a login of the subject's host and username for IMAP; at most
// eight scopes; the broken fields set exactly while broken; at most
// contracts.MaxReconnects reconnections.
func (g *Grant) Check() error {
	if !g.Kind.FromProvider() || g.Subject.Kind != g.Kind || g.Subject.Check() != nil || g.GrantedAt.IsZero() || len(g.Scopes) > 8 || len(g.Reconnects) > contracts.MaxReconnects ||
		g.AuthID != "" && !lowerHex(g.AuthID, 32) {
		return errGrant
	}
	for _, s := range g.Scopes {
		if !printable(s, 256) {
			return errGrant
		}
	}
	if g.Kind == contracts.MailboxIMAP {
		a := g.IMAP
		if a == nil || !g.RefreshToken.IsZero() || a.Host != g.Subject.Host || strings.ToLower(a.Username) != g.Subject.ID ||
			!printable(a.Username, contracts.MaxIMAPUsername) || a.AppPassword.IsZero() || len(a.AppPassword.Reveal()) > contracts.MaxIMAPAppPassword {
			return errGrant
		}
	} else if g.IMAP != nil || !printable(g.RefreshToken.Reveal(), 4096) {
		return errGrant
	}
	switch g.State {
	case GrantOK:
		if !g.BrokenAt.IsZero() || g.BreakID != "" || g.BrokenWhy != "" || g.Noticed {
			return errGrant
		}
	case GrantBroken:
		if g.BrokenAt.IsZero() || !breakIDShape.MatchString(g.BreakID) || !slices.Contains(brokenWhys, g.BrokenWhy) {
			return errGrant
		}
	default:
		return errGrant
	}
	return nil
}

// printable is printable ASCII and spaces, 1 to max bytes.
func printable(v string, max int) bool {
	if v == "" || len(v) > max {
		return false
	}
	for i := 0; i < len(v); i++ {
		if v[i] < 0x20 || v[i] > 0x7e {
			return false
		}
	}
	return true
}

// grantDoc is a grant as its sealed value holds it (version 1): the one
// place its secrets are revealed, to be sealed.
type grantDoc struct {
	V            int                   `json:"v"`
	Provider     contracts.MailboxKind `json:"provider"`
	Subject      string                `json:"subject"`
	RefreshToken string                `json:"refresh_token,omitempty"`
	IMAP         *grantIMAP            `json:"imap,omitempty"`
	Scopes       []string              `json:"scopes"`
	GrantedAt    time.Time             `json:"granted_at"`
	State        GrantState            `json:"state"`
	BrokenAt     time.Time             `json:"broken_at,omitzero"`
	BreakID      string                `json:"break_id,omitempty"`
	BrokenWhy    string                `json:"broken_why,omitempty"`
	Noticed      bool                  `json:"noticed,omitempty"`
	Reconnects   []time.Time           `json:"reconnects,omitempty"`
	AuthID       string                `json:"auth_id,omitempty"`
}

type grantIMAP struct {
	Host        string `json:"host"`
	Username    string `json:"username"`
	AppPassword string `json:"app_password"`
}

// MarshalGrant is g's encoding, to be sealed under PurposeGrant: refused
// when g fails Check or the encoding passes MaxGrantBytes, never written
// cut.
func MarshalGrant(g *Grant) ([]byte, error) {
	if err := g.Check(); err != nil {
		return nil, err
	}
	d := grantDoc{
		V: 1, Provider: g.Kind, Subject: g.Subject.Canonical(), RefreshToken: g.RefreshToken.Reveal(), Scopes: g.Scopes,
		GrantedAt: g.GrantedAt.UTC(), State: g.State, BrokenAt: g.BrokenAt.UTC(), BreakID: g.BreakID, BrokenWhy: g.BrokenWhy,
		Noticed: g.Noticed, Reconnects: g.Reconnects, AuthID: g.AuthID,
	}
	if d.Scopes == nil {
		d.Scopes = []string{}
	}
	if g.IMAP != nil {
		d.IMAP = &grantIMAP{Host: g.IMAP.Host, Username: g.IMAP.Username, AppPassword: g.IMAP.AppPassword.Reveal()}
	}
	// The one place a grant's secrets are written: to be sealed under the
	// mailbox's key (PurposeGrant), never stored or sent as they are.
	out, err := json.Marshal(d) //nolint:gosec // G117: sealed by the caller under PurposeGrant
	if err != nil || len(out) > MaxGrantBytes {
		return nil, errors.Join(fmt.Errorf("%w: %d bytes", errGrant, len(out)), err)
	}
	return out, nil
}

// UnmarshalGrant reads a grant's opened value back: refused past
// MaxGrantBytes, with a field or a version it does not know, or when the
// grant fails Check.
func UnmarshalGrant(data []byte) (*Grant, error) {
	if len(data) > MaxGrantBytes {
		return nil, errGrant
	}
	var d grantDoc
	if err := providers.UnmarshalStrict(data, &d); err != nil || d.V != 1 {
		return nil, errGrant
	}
	subject, err := providers.ParseSubject(d.Subject)
	if err != nil {
		return nil, errGrant
	}
	g := &Grant{
		Kind: d.Provider, Subject: subject, RefreshToken: providers.NewSecret(d.RefreshToken), Scopes: d.Scopes,
		GrantedAt: d.GrantedAt, State: d.State, BrokenAt: d.BrokenAt, BreakID: d.BreakID, BrokenWhy: d.BrokenWhy,
		Noticed: d.Noticed, Reconnects: d.Reconnects, AuthID: d.AuthID,
	}
	if d.IMAP != nil {
		g.IMAP = &providers.IMAPAccount{Host: d.IMAP.Host, Username: d.IMAP.Username, AppPassword: providers.NewSecret(d.IMAP.AppPassword)}
	}
	if err := g.Check(); err != nil {
		return nil, err
	}
	return g, nil
}

// NewProvider is a provider mailbox to make (ADR 0042, "Provisioning"),
// once the trip's checks passed (or, for IMAP, the login was tried).
type NewProvider struct {
	Kind    contracts.MailboxKind
	Subject providers.Subject
	// Display is the provider's display address: untrusted, optional,
	// sealed beside the subject, shown to the person only.
	Display     string
	HistoryDays int
	Label       string
	// Grant is the grant written at version 0 after the record's commit
	// (its Version, State and broken fields ignored: written GrantOK).
	Grant Grant
	// Baseline, for Gmail only, reads users.getProfile's historyId with the
	// exchange's access token (charged to the project bucket): called after
	// the reservation in the account's list and before Standing; its
	// failure makes nothing (contracts.ErrConnectFailed).
	Baseline func(ctx context.Context) (uint64, error)
	// Standing is the trip's final check (step 6), called immediately
	// before the record's commit: the session still open with the same
	// sign-out generation; contracts.ErrSignedOut otherwise. connected_at
	// is taken after it.
	Standing func(ctx context.Context) error
}

// Reconnection connects a provider mailbox again with the same provider
// account (ADR 0042, "Tokens": the grant written at the version read,
// GrantOK, the cursors kept; no free slot needed; at most
// contracts.MaxReconnects in thirty days).
type Reconnection struct {
	Subject      providers.Subject
	RefreshToken providers.Secret
	// AppPassword is IMAP's new app password (the same host and username).
	AppPassword providers.Secret
	Scopes      []string
	Standing    func(ctx context.Context) error
}

// Provisioner is what the connect routes (pull request 3) ask of the
// mailboxes service (pull request 1). Each checks the account's standing
// (open, terms agreed) and, at the end, calls Standing immediately before
// its commit. Both answer the mailbox as the person sees it.
type Provisioner interface {
	// ConnectProvider makes a provider mailbox through ADR 0026's creation
	// without an address: the reservation in the account's list (the five
	// and the ten, contracts.ErrTooManyMailboxes), the best-effort check
	// that no other live mailbox of the account has n.Subject
	// (contracts.ErrProviderAccountInUse), Baseline for Gmail, Standing,
	// then the record made with CreateNew holding the kind, connected_at,
	// history_days and, sealed, the subject, the display address and Gmail's
	// baseline; then the settings, the index entry and the notice; then,
	// under IngestDeadline from a strict read of the record and the list,
	// the grant at version 0 and Scheduler.Schedule.
	ConnectProvider(ctx context.Context, c Caller, n NewProvider) (contracts.Mailbox, error)
	// ReconnectProvider writes the grant of the caller's active provider
	// mailbox again: contracts.ErrProviderAccountMismatch for another
	// subject, contracts.ErrTooManyReconnects past the bound.
	ReconnectProvider(ctx context.Context, c Caller, mailbox string, r Reconnection) (contracts.Mailbox, error)
}

// Scheduler is the poller's schedule as the mailboxes service writes it
// (provisioning's step 6, the person's list remaking a missing one, G13,
// and the sweep of an ended mailbox's partition); providersync implements
// it (pull request 7).
type Scheduler interface {
	// Schedule writes the mailbox's schedule entry and a due minute of now
	// when there is none; a no-op when there is.
	Schedule(ctx context.Context, mailbox string, kind contracts.MailboxKind) error
	// Unschedule deletes the mailbox's schedule entry; its due minutes
	// expire.
	Unschedule(ctx context.Context, mailbox string) error
}

// lowerHex says v is n lowercase hexadecimal characters.
func lowerHex(v string, n int) bool {
	if len(v) != n {
		return false
	}
	for i := range len(v) {
		if c := v[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// NewAuthID draws a new authorisation's id (Grant.AuthID).
func NewAuthID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b) // crypto/rand does not fail
	return hex.EncodeToString(b)
}

// AuthOf names g's authorisation: its AuthID, or its GrantedAt in a grant
// written before AuthID.
func AuthOf(g *Grant) string {
	if g.AuthID != "" {
		return g.AuthID
	}
	return g.GrantedAt.UTC().Format(time.RFC3339Nano)
}
