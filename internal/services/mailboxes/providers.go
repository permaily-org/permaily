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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
// closed; for forwarding it is AccessSearch's row. Until pull request 1
// moves those routes to it, nothing opens with it, and the table refuses
// it.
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
	// OriginLive: the live stream's new mail (Gmail's messageAdded after the
	// baseline, an IMAP UID at or above the folder's baseline, a Graph
	// delta change after the folder's first round), or a provider date at
	// or after connected_at.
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
}

// Terminal says the claim's effect is done (ADR 0042, "Units and
// progress"): stored, excluded or gone.
func (c *ProviderClaim) Terminal() bool {
	return c.State == ClaimStored || c.State == ClaimExcluded || c.State == ClaimGone
}

// ClaimWrite is one transition of a claim (Importer.Transit): its new state
// and what that write sets. The slots are the engine's to say (ADR 0042,
// "Effect boundaries": each pass's own slot cleared by its opening write and
// set by its terminal one; the other pass's carried by a deletion check's
// checking write and its return to stored with the same message; both
// carried by the hourly away check's; every other write clears them).
type ClaimWrite struct {
	To           ClaimState
	ExcludedWhy  string
	CheckedAt    time.Time
	CheckedIn    string
	ReconciledIn string
}

// ImportMessage is a provider message to store, read after its claim's
// importing write (Importer.Import).
type ImportMessage struct {
	// Raw is the message's bytes, in the import's reservation.
	Raw []byte
	// Origin is OriginLive or OriginHistory.
	Origin string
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
	// Claim reads the claim of o, or makes one: ClaimImporting, new (version
	// 0), or taken over at the version read from ClaimGone or ClaimExcluded
	// at once (a fresh Message and ReceivedAt), or from a ClaimImporting or
	// ClaimChecking older than ClaimStale (an importing one keeps what it
	// fixed and first reads its deletion mark: when there, it is marked
	// ClaimStored and nothing is written). A claim found ClaimStored is
	// answered as it is, for nothing to be done; one found importing,
	// checking or deleting and younger than ClaimStale is inbox.ErrClaimed,
	// which is not terminal; a ClaimDeleting older than ClaimStale is
	// answered as it is, for the caller to Finish. Its lifetime is the
	// copy's expiry plus a day (an excluded one: SeenFor).
	Claim(ctx context.Context, b ProviderBox, o providers.Occurrence) (*ProviderClaim, error)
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
	// the caller's observation; ErrTransition for a write the states do not
	// allow; ErrClaimTooOld near its expiry.
	Transit(ctx context.Context, b ProviderBox, c *ProviderClaim, w ClaimWrite) error
	// Import stores m under c, which is ClaimImporting at c.Version: ADR
	// 0026's sequence from its parts on, with the provider ingress (no SMTP
	// quota, no forwarding confirmation, the envelope sender empty,
	// StoredMeta.Source the kind and Origin m.Origin, DKIM by the image's
	// uses[kind].dkim), then the item's deletion mark read again, then the
	// claim marked ClaimStored with m.CheckedIn at c.Version. A provider
	// mark that meets another version fails and writes nothing (no
	// fallback, I6). ErrTooComplex after writing the claim excluded.
	Import(ctx context.Context, b ProviderBox, c *ProviderClaim, m ImportMessage) error
	// Finish ends a deletion committed at ClaimDeleting: inbox's Delete
	// (the mark first, then the raw object, the item, txt#, confirm# and
	// dec#), then the claim written ClaimGone at its deleting version,
	// never deleted (H2). Asked again, it finishes what a stopped one left.
	Finish(ctx context.Context, b ProviderBox, c *ProviderClaim) error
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
	// Version is the entry's.
	Version uint64
}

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
	if !g.Kind.FromProvider() || g.Subject.Kind != g.Kind || g.Subject.Check() != nil || g.GrantedAt.IsZero() || len(g.Scopes) > 8 || len(g.Reconnects) > contracts.MaxReconnects {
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
		V: 1, Provider: g.Kind, Subject: g.Subject.String(), RefreshToken: g.RefreshToken.Reveal(), Scopes: g.Scopes,
		GrantedAt: g.GrantedAt.UTC(), State: g.State, BrokenAt: g.BrokenAt.UTC(), BreakID: g.BreakID, BrokenWhy: g.BrokenWhy,
		Noticed: g.Noticed, Reconnects: g.Reconnects,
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
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var d grantDoc
	if err := dec.Decode(&d); err != nil || dec.More() || d.V != 1 {
		return nil, errGrant
	}
	subject, err := providers.ParseSubject(d.Subject)
	if err != nil {
		return nil, errGrant
	}
	g := &Grant{
		Kind: d.Provider, Subject: subject, RefreshToken: providers.NewSecret(d.RefreshToken), Scopes: d.Scopes,
		GrantedAt: d.GrantedAt, State: d.State, BrokenAt: d.BrokenAt, BreakID: d.BreakID, BrokenWhy: d.BrokenWhy,
		Noticed: d.Noticed, Reconnects: d.Reconnects,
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
