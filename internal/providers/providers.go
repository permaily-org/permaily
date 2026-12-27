// Package providers is the seam between the sync engine and the three ways
// Permaily reads a person's mail at their provider (ADR 0042): Gmail's API,
// Microsoft Graph and IMAP. It is pull request 0's: the interfaces and the
// values that cross them, committed before the code on either side, so that
// the adapters (internal/providers/gmail, graph and imap, pull requests 4 to
// 6), the OAuth client (internal/providers/oauth, pull request 3) and the
// engine (internal/services/providersync, pull request 7) are built at the
// same time against it and against providerstest's fake and contract.
//
// The rule that splits the work: adapters translate, providersync decides,
// and the claim orders (ADR 0042, "Matrix of invariants"). An adapter turns
// a provider's wire into the typed facts below and never decides whether a
// message is stored, kept or deleted; it writes nothing, keeps no state
// between calls but its session, and reaches its provider only through the
// provider egress (internal/providers/egress, pull request 2), which pull
// request 9 composes it with. Nothing here imports the network or the store
// (depguard providers-is-pure).
//
// Every value an adapter returns is bounded before it is allocated (the
// bounds below and each adapter's codecs): what a provider answers cannot
// make the enclave hold more than ADR 0042's "Memory" reserves.
package providers

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/permaily-org/permaily/internal/contracts"
)

// The bounds of what crosses this seam. A value past one is refused where it
// is made (Check), never truncated.
const (
	// MaxMessageBytes is the most of a message that is copied (ADR 0042,
	// choice 8): Raw's buffer holds MaxMessageBytes+1 bytes, so one byte
	// more says the message is too large.
	MaxMessageBytes = 25 << 20
	// MaxPageBytes bounds a provider's answer of a page (a Gmail history or
	// list page, a Graph delta or folder page) as read, and again as
	// decoded; MaxIMAPAnswerBytes an IMAP command's non-literal answers.
	MaxPageBytes       = 4 << 20
	MaxIMAPAnswerBytes = 1 << 20
	// MaxIDBytes bounds a Gmail message id or a Graph immutable id: printable
	// ASCII, no space.
	MaxIDBytes = 512
	// MaxFolderBytes bounds an IMAP folder's name (decoded from modified
	// UTF-7) and a Graph folder's id.
	MaxFolderBytes = 1024
	// MaxTokenBytes bounds a Gmail page token; MaxLinkBytes a Graph
	// continuation (@odata.nextLink or @odata.deltaLink), two of which a
	// fold# entry of at most 8 KiB keeps.
	MaxTokenBytes = 1024
	MaxLinkBytes  = 3072
	// MaxLabels bounds the labels of one Gmail message, MaxLabelBytes one
	// label's id.
	MaxLabels     = 256
	MaxLabelBytes = 256
	// MaxFolders and MaxFolderDepth bound folder discovery (ADR 0042,
	// "Folders"): past either it is incomplete (FolderList.Complete false,
	// partial_folders).
	MaxFolders     = 200
	MaxFolderDepth = 8
	// MaxUnitChanges bounds the changes of one unit: a Gmail history record
	// may name thousands of messages; a Graph page names at most
	// GraphPageSize; an IMAP slice at most IMAPSlice.
	MaxUnitChanges = 10_000
	// IMAPSlice is the most UIDs one IMAP unit fetches (ADR 0042, "IMAP,
	// live"); IMAPSearchUIDs the most one UID SEARCH asks.
	IMAPSlice      = 50
	IMAPSearchUIDs = 10_000
	// GmailHistoryMax is the largest maxResults of a Gmail history page;
	// GraphPageSize the odata.maxpagesize a Graph delta asks.
	GmailHistoryMax = 500
	GraphPageSize   = 100
	// UnknownSize is a size the provider did not give (T94: unknown, not
	// zero).
	UnknownSize = -1
)

// ErrInvalid refuses a value that crosses this seam outside its bounds or
// its shape: an adapter that makes one has a bug, or met a hostile answer,
// and the call that made it fails rather than pass it on.
var ErrInvalid = errors.New("providers: a value outside its bounds")

// ---- What a message is at its provider ----

// Occurrence names one message at its provider, which is what its claim is
// named by (ADR 0042, "Records and layout"): Gmail's message id, Graph's
// immutable id, or an IMAP folder, its UIDVALIDITY and a UID. Nothing in it
// is compared with a message's content: a move in IMAP is a new occurrence
// (choice 20), in Gmail and Graph the same one.
type Occurrence struct {
	Kind contracts.MailboxKind
	// ID is Gmail's message id or Graph's immutable id (asked with
	// Prefer: IdType="ImmutableId"); empty for IMAP.
	ID string
	// Folder, UIDValidity and UID name an IMAP message; Folder is the
	// folder's name decoded from modified UTF-7. Empty and zero otherwise.
	Folder      string
	UIDValidity uint32
	UID         uint32
}

// Check says whether o is a well-formed occurrence of its kind.
func (o Occurrence) Check() error {
	switch o.Kind {
	case contracts.MailboxGmail, contracts.MailboxOutlook:
		if token(o.ID, MaxIDBytes) && o.Folder == "" && o.UIDValidity == 0 && o.UID == 0 {
			return nil
		}
	case contracts.MailboxIMAP:
		if o.ID == "" && folderName(o.Folder) && o.UIDValidity != 0 && o.UID != 0 {
			return nil
		}
	}
	return ErrInvalid
}

// Scope is the name of the scope of o's claim (ADR 0042, "The scope of a
// claim's name"): "gmail", "graph", or IMAPScope's, so the claims of one IMAP
// folder under one UIDVALIDITY share a prefix once the claim's writer HMACs
// it.
func (o Occurrence) Scope() string {
	switch o.Kind {
	case contracts.MailboxGmail:
		return "gmail"
	case contracts.MailboxOutlook:
		return "graph"
	}
	return IMAPScope(o.Folder, o.UIDValidity)
}

// IMAPScope is "imap\x00<folder>\x00<uidvalidity>": the claim scope of every
// message of an IMAP folder under one UIDVALIDITY, which the presence check
// and the reconciliation list.
func IMAPScope(folder string, uidValidity uint32) string {
	return "imap\x00" + folder + "\x00" + strconv.FormatUint(uint64(uidValidity), 10)
}

// Identifier is o's identifier within its scope: the id, or the UID in
// decimal.
func (o Occurrence) Identifier() string {
	if o.Kind == contracts.MailboxIMAP {
		return strconv.FormatUint(uint64(o.UID), 10)
	}
	return o.ID
}

// Class is what the precedence tables of ADR 0042 ("Folders") make of a
// message's place: exclusion wins over inclusion.
type Class int

const (
	// ClassUnknown: a place that cannot be classified (a Graph parent the
	// step's listing does not place). Not imported, and never evidence.
	ClassUnknown Class = iota
	// ClassIncluded: read and stored.
	ClassIncluded
	// ClassExcluded: spam, trash, sent (Gmail: without INBOX), drafts, the
	// providers' system folders and their descendants.
	ClassExcluded
	// ClassNotRead: never read at all (Graph's search folders; IMAP's \All,
	// \Flagged, \Noselect and \NonExistent).
	ClassNotRead
)

// gmailExcluded are the Gmail labels that exclude a message whatever else
// it carries.
var gmailExcluded = []string{"SPAM", "TRASH", "DRAFT", "CHAT"}

// GmailClass is Gmail's precedence table over the labels a message carries
// (ADR 0042, "Folders"): SPAM, TRASH, DRAFT and CHAT exclude; SENT without
// INBOX excludes (choice 16); anything else, no label included (archived),
// is included. The one table the adapter and the engine both apply; T28
// checks it through the adapter.
func GmailClass(labels []string) Class {
	for _, l := range labels {
		if slices.Contains(gmailExcluded, l) {
			return ClassExcluded
		}
	}
	if slices.Contains(labels, "SENT") && !slices.Contains(labels, "INBOX") {
		return ClassExcluded
	}
	return ClassIncluded
}

// GraphExcludedWellKnown are the well-known names whose folders, and every
// descendant, Graph excludes (ADR 0042, "Folders"): each looked up by
// GET /me/mailFolders/{name} in the step that lists the folders, by opaque
// id, never by a display name.
var GraphExcludedWellKnown = []string{
	"junkemail", "deleteditems", "sentitems", "drafts", "outbox", "conversationhistory", "syncissues",
	"recoverableitemsdeletions", "scheduled",
}

// The IMAP roles the precedence table reads: RFC 6154's special-use
// attributes that exclude a folder and its children, and the attributes of
// folders never read. An adapter whose host offers no SPECIAL-USE reports
// the roles of its host's pinned names, compared after decoding.
var (
	IMAPExcludedRoles = []string{`\Junk`, `\Trash`, `\Sent`, `\Drafts`}
	IMAPNotReadRoles  = []string{`\All`, `\Flagged`, `\Noselect`, `\NonExistent`}
)

// ---- Folders ----

// Folder is one folder of a Graph or IMAP mailbox as a step's listing found
// it. Gmail has no folders, only labels.
type Folder struct {
	// ID is Graph's opaque folder id, or the IMAP folder's decoded name.
	ID string
	// Parent is Graph's parentFolderId as listed; empty for IMAP, whose
	// hierarchy is its names under Delimiter.
	Parent    string
	Delimiter string
	// WellKnown is the name of GraphExcludedWellKnown whose lookup in this
	// step returned this folder's id; empty for every other folder.
	WellKnown string
	// Roles are an IMAP folder's special-use and LIST attributes as the
	// precedence table reads them.
	Roles []string
	// Class is where the precedence table puts the folder, ancestry
	// included: a descendant of an excluded folder is excluded, a Graph
	// folder whose ancestry is not complete is ClassUnknown.
	Class Class
	// Top says the root's listing gave this Graph folder: its Parent is the
	// mailbox's root.
	Top bool
}

// FolderList is a step's folder discovery: Graph's mailFolders and
// childFolders through checked continuations plus the well-known lookups,
// or IMAP's LIST.
type FolderList struct {
	Folders []Folder
	// Complete is false when discovery stopped short: over MaxFolders or
	// MaxFolderDepth, a listing that failed, or a continuation refused.
	// Folders not listed are not imported, and nothing is deleted because
	// its folder was not listed (partial_folders).
	Complete bool
}

// FolderWalker is a Source whose folder discovery can span steps (Graph;
// the review of #310, F11): a mailbox of many folders needs more listing
// requests than one step may send, so the engine walks the listings a share
// of a step at a time, keeps the walk in its memory, classifies with the
// last walk done and this step's well-known lookups, and reads the place of
// every parent it uses fresh in that step (Parent).
type FolderWalker interface {
	// Walk reads w's listings from where it stopped, at most max requests:
	// w.Done once every listing ran, w.Complete false when one stopped
	// short or a bound passed (as FolderList.Complete). A refused grant,
	// throttling or the context's end fail it, and w resumes at the
	// request that failed.
	Walk(ctx context.Context, w *FolderWalk, max int) error
	// Listing is the FolderList of a done walk, every folder classified
	// with the walk's well-known lookups (GraphExcludedWellKnown), its last
	// requests: it sends none.
	Listing(ctx context.Context, w *FolderWalk) (FolderList, error)
	// Parent reads one folder's parent now: ErrNotFound when it is gone.
	Parent(ctx context.Context, id string) (string, error)
}

// FolderWalk is a discovery in progress: Done and Complete the engine's to
// read; State the adapter's own, opaque.
type FolderWalk struct {
	Done, Complete bool
	// Requests is how many requests the walk has sent; Folders how many
	// folders it has found (what keeping it costs).
	Requests int
	Folders  int
	State    any
	// Known are the well-known folders an earlier walk of the mailbox
	// found, which this one does not look up again (their ids never change,
	// I2). One answered not found, or whose lookup failed, is not here and
	// is looked up at every walk: it may appear later (the ninth review,
	// X1). A known id only says which folder is the junk one, never where a
	// message is.
	Known []KnownFolder
}

// KnownFolder is a well-known folder a walk found: its name, its id and
// its parent.
type KnownFolder struct{ Name, ID, Parent string }

// Root is the parent of the root's listing's folders, as the walk read
// it; empty when none was listed.
func (l FolderList) Root() string {
	for _, f := range l.Folders {
		if f.Top {
			return f.Parent
		}
	}
	return ""
}

// ClassOf is where the listing puts the folder with id: ClassUnknown for an
// id it does not list. A Graph message's parent is classified with the
// listing read in the same step, after that step's claim writes (G6), and
// no folder's ancestry is ever evidence of a deletion (I2).
func (l FolderList) ClassOf(id string) Class {
	for _, f := range l.Folders {
		if f.ID == id {
			return f.Class
		}
	}
	return ClassUnknown
}

// WellKnownOf is the excluded well-known name of the folder with id, or ""
// when the step's lookups did not return that id.
func (l FolderList) WellKnownOf(id string) string {
	for _, f := range l.Folders {
		if f.ID == id {
			return f.WellKnown
		}
	}
	return ""
}

// ---- Positions and pages ----

// Scope is what Baseline, Live and Enumerate read: a whole Gmail mailbox,
// one Graph folder by id, or one IMAP folder by name.
type Scope struct {
	Kind   contracts.MailboxKind
	Folder string
}

// Position is where a listing stands at a provider: what a cursor keeps,
// sealed, in sync or fold# (ADR 0042, "Records and layout"). Only the
// fields of its kind are set. No position authorises a deletion.
type Position struct {
	// HistoryID is Gmail's historyId; PageToken a Gmail history or list
	// page's nextPageToken.
	HistoryID uint64
	PageToken string
	// Link is a Graph continuation the adapter checked (ADR 0042,
	// "Continuations": the same host, /v1.0/me, the same operation, the
	// cursor's folder, only $skiptoken, $deltatoken and the $select the
	// request sent). Empty: the first request of a new unfiltered round.
	Link string
	// UIDValidity, UIDNext and ModSeq are an IMAP folder's, from EXAMINE
	// (HIGHESTMODSEQ only with CONDSTORE).
	UIDValidity uint32
	UIDNext     uint32
	ModSeq      uint64
}

// Check says whether p is within its bounds for kind.
func (p Position) Check(kind contracts.MailboxKind) error {
	imap := p.UIDValidity != 0 || p.UIDNext != 0 || p.ModSeq != 0
	switch kind {
	case contracts.MailboxGmail:
		if (p.PageToken == "" || token(p.PageToken, MaxTokenBytes)) && p.Link == "" && !imap {
			return nil
		}
	case contracts.MailboxOutlook:
		if (p.Link == "" || link(p.Link)) && p.HistoryID == 0 && p.PageToken == "" && !imap {
			return nil
		}
	case contracts.MailboxIMAP:
		if p.HistoryID == 0 && p.PageToken == "" && p.Link == "" {
			return nil
		}
	}
	return ErrInvalid
}

// ChangeKind is what a unit says happened to a message.
type ChangeKind int

const (
	// ChangeAdded: Gmail's messageAdded; a new IMAP UID; a message a Graph
	// round, Gmail's messages.list or an IMAP enumeration lists.
	ChangeAdded ChangeKind = iota + 1
	// ChangeChanged: Gmail's labelAdded or labelRemoved; a Graph delta item
	// after the folder's first round (added or changed: Graph does not say
	// which).
	ChangeChanged
	// ChangeRemoved: Gmail's messageDeleted; Graph's @removed. A candidate
	// only, never evidence (ADR 0042, "Deletions").
	ChangeRemoved
)

// Change is one message a unit names, with what the provider said of it in
// that unit. None of it is evidence for a deletion: evidence is read after
// the claim's checking write (Source.Evidence).
type Change struct {
	Occurrence Occurrence
	Kind       ChangeKind
	// Labels are a Gmail history entry's labels for the message, as listed.
	Labels []string
	// Parent is a Graph delta item's parentFolderId, as read.
	Parent string
	// Date is the provider's date when the listing gives one (Graph's
	// receivedDateTime, IMAP's INTERNALDATE); zero when unknown.
	Date time.Time
	// Size is IMAP's RFC822.SIZE, or UnknownSize.
	Size int64
	// Class is the adapter's when the listing alone decides it (Gmail from
	// Labels, IMAP from the folder); ClassUnknown for Graph, whose parent
	// the engine places with the step's FolderList.
	Class Class
}

// Unit is what a cursor moves past at once (ADR 0042, "Units and
// progress"): one Gmail history record, one Graph delta page, one IMAP UID
// slice; one Gmail messages.list page or IMAP enumeration slice when
// enumerating.
type Unit struct {
	// ID is the unit's provider identity, which the engine binds its
	// progress to (sync.unit.id, under an HMAC): Gmail the history record's
	// id in decimal; Graph the continuation the page was read from ("" for
	// a round's first request); IMAP "<uidvalidity>:<first>:<last>".
	ID      string
	Changes []Change
}

// Canonical is u as the bytes its digest is made over (ADR 0042, "Units and
// progress": an HMAC of these under a key of the mailbox): the same unit
// read twice with the same items and changes gives the same bytes; any
// field of any change read otherwise (its date to the nanosecond and its
// offset, its class included) gives other bytes; and no two lists of fields
// give the same bytes.
func (u Unit) Canonical() []byte {
	b := appendField(nil, u.ID)
	for _, c := range u.Changes {
		o := c.Occurrence
		b = appendField(b, string(o.Kind))
		b = appendField(b, o.ID)
		b = appendField(b, o.Folder)
		b = appendField(b, strconv.FormatUint(uint64(o.UIDValidity), 10))
		b = appendField(b, strconv.FormatUint(uint64(o.UID), 10))
		b = appendField(b, strconv.Itoa(int(c.Kind)))
		b = appendField(b, strconv.Itoa(len(c.Labels)))
		for _, l := range c.Labels {
			b = appendField(b, l)
		}
		b = appendField(b, c.Parent)
		date := ""
		if !c.Date.IsZero() {
			// The instant to the nanosecond and its offset, as read.
			date = c.Date.Format("2006-01-02T15:04:05.000000000Z07:00")
		}
		b = appendField(b, date)
		b = appendField(b, strconv.FormatInt(c.Size, 10))
		b = appendField(b, strconv.Itoa(int(c.Class)))
	}
	return b
}

// appendField writes s after its length, so fields never run together.
func appendField(b []byte, s string) []byte {
	b = strconv.AppendInt(b, int64(len(s)), 10)
	b = append(b, ':')
	return append(b, s...)
}

// Page is one answer of a listing.
type Page struct {
	Units []Unit
	// Next is where the following page starts; only while !Done.
	Next Position
	// Done says this was the listing's last page: Gmail's history or list
	// without a nextPageToken, Graph's page with an @odata.deltaLink, an
	// IMAP slice that reached the folder's UIDNEXT or the enumeration's
	// bound.
	Done bool
	// Head is where the live stream stands once Done: Gmail's response
	// historyId, Graph's deltaLink, IMAP's UIDNEXT and HIGHESTMODSEQ.
	Head Position
}

// LiveRequest asks Live for one page of a scope's changes from a position.
type LiveRequest struct {
	Scope Scope
	From  Position
	// Limit bounds the page: Gmail's maxResults (1 to GmailHistoryMax; the
	// engine asks a smaller one when a page passes MaxPageBytes, down to 1,
	// past which the scope is reset); IMAP's slice (1 to IMAPSlice).
	// Graph's page size is GraphPageSize whatever Limit says.
	Limit int
}

// EnumerateRequest asks Enumerate for one page of what a scope holds, for
// the backfill and a resync's add-only enumeration.
type EnumerateRequest struct {
	Scope Scope
	From  Position
	// After is Gmail's q=after: (the engine's window, less a day); the
	// others ignore it, and the engine's admission rule filters by date.
	After time.Time
	// Below bounds an IMAP enumeration to the UIDs under it: the folder's
	// baseline UIDNEXT for the backfill, zero for every UID (a resync's
	// UID SEARCH ALL).
	Below uint32
	Limit int
}

// ---- Evidence ----

// Fact is what a provider said of one message when asked after its claim's
// checking write.
type Fact int

const (
	// FactNone: no evidence either way (a Graph 404 with another code, a
	// 403, an IMAP command that failed or was cut, a smaller UIDVALIDITY,
	// NO without NONEXISTENT, BAD, BYE, a timeout). The copy stays.
	FactNone Fact = iota
	// FactPresent: the message is there, with Labels or at Parent.
	FactPresent
	// FactNotFound: the provider says the message does not exist; Proof
	// says how. Whether that proves a deletion is Capabilities' to say.
	FactNotFound
)

// The proofs of a FactNotFound, and the reason of a FactNone the engine
// logs.
const (
	// ProofNotFound: Gmail's 404, Graph's 404 ErrorItemNotFound.
	ProofNotFound = "not_found"
	// ProofAbsent: a UID absent from a UID SEARCH completed with its tagged
	// OK under the claim's UIDVALIDITY.
	ProofAbsent = "absent"
	// ProofGreaterValidity: EXAMINE of the claim's exact folder answered a
	// greater UIDVALIDITY.
	ProofGreaterValidity = "greater_validity"
	// ProofNonexistent: EXAMINE of the claim's exact folder answered
	// NO [NONEXISTENT].
	ProofNonexistent = "nonexistent"
	// ReasonValidityDecreased: EXAMINE answered a smaller UIDVALIDITY: no
	// evidence, logged as uidvalidity_decreased.
	ReasonValidityDecreased = "uidvalidity_decreased"
)

// Evidence is the fact about one occurrence, read in the step that may
// delete its copy (ADR 0042, "Deletions").
type Evidence struct {
	Occurrence Occurrence
	Fact       Fact
	// Proof is one of the Proof constants with FactNotFound, or
	// ReasonValidityDecreased with FactNone; empty otherwise.
	Proof string
	// Labels are a Gmail message's labelIds now; Parent a Graph message's
	// parentFolderId now, one read at one instant; with FactPresent.
	Labels []string
	Parent string
	// Class is Gmail's from Labels and IMAP's from its folder; ClassUnknown
	// for Graph, whose Parent the engine places with its step's FolderList.
	Class Class
	// UIDValidity is IMAP's: the UIDVALIDITY the folder's EXAMINE answered
	// for this evidence (with ProofGreaterValidity, the epoch observed, so
	// an old epoch's copy goes only once that very epoch is enumerated:
	// the fourth review of #310, R1); zero when no EXAMINE answered.
	UIDValidity uint32
}

// Capabilities are an adapter's compiled answers to what its evidence
// proves (ADR 0042, "Deletions"): the engine decides with them.
type Capabilities struct {
	// NotFoundIsEvidence: a FactNotFound proves the message gone. Gmail and
	// IMAP: true. Graph: its compiled notFoundIsEvidence, set by pull
	// request 11 from T201's answers; while false a Graph 404 deletes
	// nothing, and a folder no longer listed starts no reconciliation.
	NotFoundIsEvidence bool
	// WellKnownIsEvidence (Graph only): a message whose own Parent is one of
	// GraphExcludedWellKnown's folders is gone from the included ones.
	// Graph's compiled wellKnownIsEvidence; while false such a copy is kept
	// away and deleted only on a FactNotFound (T207).
	WellKnownIsEvidence bool
	// CondStore (IMAP only): positions carry HIGHESTMODSEQ, CONDSTORE
	// enabled by EXAMINE's (CONDSTORE) parameter.
	CondStore bool
}

// ---- Reading a message ----

// Fetched is a message's bytes and what the provider said of it in the same
// answer.
type Fetched struct {
	// Body is the message, in Raw's buffer: Gmail's format=raw decoded from
	// base64url as it streams, Graph's $value, IMAP's BODY.PEEK[] literal.
	Body []byte
	// Labels are Gmail's labelIds in the same answer; Class Gmail's from
	// them, IMAP's from the folder, ClassUnknown for Graph (whose parent
	// the engine reads before and after the body).
	Labels []string
	Class  Class
	// Date is Gmail's internalDate or IMAP's INTERNALDATE; zero when the
	// answer has none, and for Graph, whose date the delta gave.
	Date time.Time
	// HistoryID is Gmail's historyId of the message: above the mailbox's
	// baseline, the live stream decides it (ADR 0042, "Bootstrap").
	HistoryID uint64
}

// ---- The adapters ----

// Credential is what a step opens a Source with. A token or a password in it
// is a Secret.
type Credential struct {
	Kind contracts.MailboxKind
	// AccessToken is Gmail's or Graph's, held in memory only and never
	// written anywhere (ADR 0042, "Tokens").
	AccessToken Secret
	// IMAP is an IMAP mailbox's login, opened from its grant for the step.
	IMAP IMAPAccount
}

// Budget charges a call's cost before it is sent (ADR 0042, "Quotas and
// backoff", G16): every outbound call, each retry and each continuation
// included, to the bucket of what it reaches. Gmail's cost is its units by
// method; Graph's and IMAP's one a request or command.
type Budget interface {
	// Charge returns once cost is spent, or the context's error, having
	// spent nothing, when the context ends first. An adapter that cannot
	// charge sends nothing.
	Charge(ctx context.Context, cost int) error
}

// Adapter reaches one kind of provider. It is safe for concurrent use and
// holds nothing of any mailbox.
type Adapter interface {
	Kind() contracts.MailboxKind
	Capabilities() Capabilities
	// Open starts a step's session. IMAP dials through the egress, checks
	// TLS against the listed name and logs in (ErrAuthenticationFailed,
	// ErrLoginDisabled); Gmail and Graph send nothing. One session a
	// mailbox at a time, held only within a step: ctx's end closes it.
	Open(ctx context.Context, c Credential, b Budget) (Source, error)
}

// Source is one step's reading of one mailbox (ADR 0042, "Per provider").
// Its methods are called one at a time; each reads, under ctx, only what it
// is asked, charges the Budget before every request, never writes at the
// provider (IMAP's command writer allows only the commands of ADR 0042, "The
// connection"), and returns values within the bounds above, or an error of
// this package (a Failure, ErrNotFound, ErrTooLarge, ErrInvalid, ErrClosed)
// or ctx's. Once Close is called, or ctx ends, every method fails.
type Source interface {
	// Folders lists the mailbox's folders: Graph mailFolders and
	// childFolders with includeHiddenFolders=false through checked
	// continuations, at most MaxFolders to MaxFolderDepth, with the lookups
	// of GraphExcludedWellKnown; IMAP LIST, with SPECIAL-USE when offered.
	// Gmail: an empty, complete list.
	Folders(ctx context.Context) (FolderList, error)
	// Baseline reads where a scope's live stream starts now: Gmail
	// getProfile's historyId; IMAP EXAMINE's UIDVALIDITY, UIDNEXT and
	// HIGHESTMODSEQ. Graph sends nothing and answers the zero Position: a
	// round starts with Live from it, and its last page's Head is the
	// folder's live position.
	Baseline(ctx context.Context, s Scope) (Position, error)
	// Live reads one page of changes from a position: Gmail history.list
	// (messageAdded, messageDeleted, labelAdded, labelRemoved), one Unit a
	// history record; Graph the folder's delta with
	// Prefer: odata.maxpagesize and IdType="ImmutableId" and
	// $select=id,receivedDateTime,parentFolderId, one Unit a page; IMAP
	// EXAMINE, then UID FETCH of the next slice from From.UIDNext (sizes
	// and dates only, a response outside the slice refused), one Unit a
	// slice, nothing fetched for an empty interval. ErrReset when the
	// provider lost the position (Gmail 404; Graph syncStateNotFound,
	// resyncRequired or 410; a UIDVALIDITY other than From's);
	// ErrPageTooLarge past MaxPageBytes; ErrContinuationRefused for a
	// continuation that does not bind.
	Live(ctx context.Context, r LiveRequest) (Page, error)
	// Enumerate reads one page of what a scope holds now: Gmail
	// messages.list with q=after:, spam and trash left out; Graph as Live
	// from the zero Position (a new unfiltered round); IMAP the UIDs below
	// Below, then their sizes and dates a slice at a time. Add-only: what
	// it lists, or leaves out, decides no deletion.
	Enumerate(ctx context.Context, r EnumerateRequest) (Page, error)
	// Evidence reads, now, the fact about each occurrence, all in s: Gmail
	// messages.get?format=metadata with no headers, or its 404; Graph
	// GET /me/messages/{id}?$select=parentFolderId with
	// IdType="ImmutableId", or its 404's code; IMAP EXAMINE of the
	// occurrences' exact folder, then UID SEARCH UID in commands of at most
	// IMAPSearchUIDs, each a fact only once completed with its tagged OK.
	// One Evidence an occurrence, in their order. The engine calls it only
	// after each claim's checking write.
	Evidence(ctx context.Context, s Scope, occurrences []Occurrence) ([]Evidence, error)
	// Raw reads one message into buf without growing it: Gmail
	// messages.get?format=raw through a streaming decoder; Graph $value;
	// IMAP UID FETCH BODY.PEEK[], its literal's announced length checked
	// before it is read. ErrTooLarge once the body would pass
	// MaxMessageBytes or len(buf), what was read dropped; ErrNotFound when
	// the provider answers that the message does not exist (Gmail 404,
	// Graph 404 ErrorItemNotFound, a UID absent from the FETCH).
	Raw(ctx context.Context, o Occurrence, buf []byte) (Fetched, error)
	// Close ends the session (IMAP LOGOUT, then the connection), however
	// the step ends; again, it does nothing.
	Close() error
}

// ---- Tokens ----

// Tokens refreshes a Gmail or Outlook grant's access token (ADR 0042,
// "Tokens", "Scopes"); internal/providers/oauth implements it (pull request
// 3). The engine re-reads the grant first, refreshes when the access token
// it holds is missing or within five minutes of its end, and writes a
// rotated refresh token to the grant at the version read before it uses the
// access token.
type Tokens interface {
	// Refresh exchanges the grant's refresh token: Google at its token
	// endpoint; Microsoft at /<tenant>/oauth2/v2.0/token, never common,
	// asking openid profile offline_access Mail.Read, its answer used only
	// when its ID token passes the trip's checks but the nonce and names
	// r.Tenant and r.Object. The granted scopes are canonicalised and
	// compared with the allowlist; an omitted scope means r.Scopes for
	// Google and the requested set for Microsoft.
	//
	// ErrInvalidGrant, ErrScopeRefused and ErrIdentityMismatch: the grant is
	// written broken at once. ErrIdentity (no ID token, or one that fails):
	// the step ends in backoff with OutcomeIdentity, and the third in a row
	// breaks the grant. A throttling or unavailable Failure: backoff.
	// Nothing of a failed answer is used or stored.
	Refresh(ctx context.Context, r Refresh, b Budget) (Refreshed, error)
}

// Refresh is what a refresh needs of the grant and the record.
type Refresh struct {
	Kind         contracts.MailboxKind
	RefreshToken Secret
	// Scopes are the grant's stored canonical scopes.
	Scopes []string
	// Tenant and Object are Microsoft's tid and oid from the record's sealed
	// subject; empty for Google.
	Tenant, Object string
}

// Refreshed is a refresh's answer, already checked.
type Refreshed struct {
	AccessToken Secret
	ExpiresAt   time.Time
	// RefreshToken is the rotated refresh token; zero when the answer
	// carried none, and the stored one stays.
	RefreshToken Secret
	// Scopes are the granted scopes, canonical and inside the allowlist.
	Scopes []string
}

// ---- IMAP ----

// IMAPHost is one host of the image's closed list (internal/providers/imap,
// hosts.go, pull request 6; ADR 0042, "The closed list"): port 993,
// implicit TLS, its name verified against the image's roots.
type IMAPHost struct {
	// ID names it in a grant and a connect request: "yahoo", "zoho-eu".
	ID string
	// Brand and Host are what the app shows; FailureDomain groups the hosts
	// that share connection limits (two sessions to one, per enclave).
	Brand, Host, FailureDomain string
	// AppPasswords is the provider's page about app passwords.
	AppPasswords string
}

// IMAPAccount is an IMAP mailbox's login, sealed in its grant (ADR 0042,
// "The connection").
type IMAPAccount struct {
	// Host is an IMAPHost.ID of the closed list, never a name a person typed.
	Host string
	// Username is as the person typed it; the subject keeps it lowercased.
	Username    string
	AppPassword Secret
}

const redactedAccount = "[imap account]"

// String, GoString, Format, LogValue and MarshalJSON keep an IMAP login's
// username and password out of every print, log line and JSON, in exported
// fields of other values too: only the code that seals it or logs in reads
// its fields (its password is a Secret, safe anywhere). The limit, which no method can lift: fmt and slog
// reach a value held in an unexported field by reflection, which calls
// none of these methods and prints its fields. Never keep one in an
// unexported field of anything that is printed or logged.
func (IMAPAccount) String() string                { return redactedAccount }
func (IMAPAccount) GoString() string              { return redactedAccount }
func (IMAPAccount) Format(f fmt.State, verb rune) { _, _ = io.WriteString(f, redactedAccount) }
func (IMAPAccount) LogValue() slog.Value          { return slog.StringValue(redactedAccount) }
func (IMAPAccount) MarshalJSON() ([]byte, error) {
	return []byte(`"` + redactedAccount + `"`), nil
}

// UnmarshalStrict reads exactly one JSON value from data into v: no field v
// does not know, and nothing after the value but white space, which a
// second read must find as io.EOF (Decoder.More would let a closing
// bracket through). Every codec of this seam reads with it.
func UnmarshalStrict(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errTrailing
	}
	return nil
}

var errTrailing = errors.New("providers: data after the JSON value")

// IMAPLogin is what the IMAP connect and reconnect routes (pull request 3)
// ask of the IMAP adapter (pull request 6): the closed list, and one login
// tried before anything is made. Until pull request 6 merges, a fake
// (providerstest.IMAPLogin).
type IMAPLogin interface {
	// Hosts is the closed list, in the order the app offers it; empty
	// leaves IMAP not ready (ADR 0042, "Joint readiness").
	Hosts() []IMAPHost
	// Login dials a.Host's listed name on 993 through the egress, checks
	// TLS, authenticates once (AUTHENTICATE PLAIN, or LOGIN without
	// AUTH=PLAIN) and logs out: ErrAuthenticationFailed, ErrLoginDisabled,
	// ErrInvalid for a host not on the list, a Failure when the host could
	// not be reached. Nothing of a is logged, kept or answered.
	Login(ctx context.Context, a IMAPAccount, b Budget) error
}

// ---- Who the provider account is ----

// Subject is a provider account's stable identity, sealed in the mailbox's
// record and its grant (ADR 0042, "Records and layout"): Google's sub;
// Microsoft's tid and oid, both; for IMAP the host's identifier and the
// username, lowercased. Never an address, never shown or logged.
type Subject struct {
	Kind contracts.MailboxKind
	// ID is Google's sub, or the IMAP username lowercased.
	ID string
	// Tenant and Object are Microsoft's tid and oid.
	Tenant, Object string
	// Host is the IMAP host's identifier.
	Host string
}

// Canonical is s's one serialisation, which ParseSubject reads back and
// the sealed record, the grant and staging's test subjects are written
// with: "gmail:<sub>", "outlook:<tid>:<oid>", "imap:<host>:<username>".
// Nothing else shows a subject: String, every fmt verb, JSON and slog write
// "[subject]", in exported fields of other values too. The limit, which no method can lift: fmt and slog
// reach a value held in an unexported field by reflection, which calls
// none of these methods and prints its fields. Never keep one in an
// unexported field of anything that is printed or logged.
func (s Subject) Canonical() string {
	switch s.Kind {
	case contracts.MailboxOutlook:
		return "outlook:" + s.Tenant + ":" + s.Object
	case contracts.MailboxIMAP:
		return "imap:" + s.Host + ":" + s.ID
	}
	return string(s.Kind) + ":" + s.ID
}

const redactedSubject = "[subject]"

// String, GoString and Format write "[subject]" whatever the verb.
func (Subject) String() string                { return redactedSubject }
func (Subject) GoString() string              { return redactedSubject }
func (Subject) Format(f fmt.State, verb rune) { _, _ = io.WriteString(f, redactedSubject) }

// LogValue keeps a subject out of every log line.
func (Subject) LogValue() slog.Value { return slog.StringValue(redactedSubject) }

// MarshalJSON writes "[subject]": a value that holds a subject can be
// logged or answered without it. The sealed codecs write Canonical.
func (Subject) MarshalJSON() ([]byte, error) { return []byte(`"` + redactedSubject + `"`), nil }

// Check says whether s is a well-formed subject of its kind: each part
// printable ASCII without ':' or a space, at most 255 bytes; an IMAP
// username lowercased.
func (s Subject) Check() error {
	part := func(v string) bool { return token(v, 255) && !strings.Contains(v, ":") }
	ok := false
	switch s.Kind {
	case contracts.MailboxGmail:
		ok = part(s.ID) && s.Tenant == "" && s.Object == "" && s.Host == ""
	case contracts.MailboxOutlook:
		ok = part(s.Tenant) && part(s.Object) && s.ID == "" && s.Host == ""
	case contracts.MailboxIMAP:
		ok = part(s.Host) && part(s.ID) && s.ID == strings.ToLower(s.ID) && s.Tenant == "" && s.Object == ""
	}
	if !ok {
		return ErrInvalid
	}
	return nil
}

// ParseSubject reads Canonical's form back, and checks it.
func ParseSubject(v string) (Subject, error) {
	kind, rest, _ := strings.Cut(v, ":")
	var s Subject
	switch contracts.MailboxKind(kind) {
	case contracts.MailboxGmail:
		s = Subject{Kind: contracts.MailboxGmail, ID: rest}
	case contracts.MailboxOutlook:
		tid, oid, _ := strings.Cut(rest, ":")
		s = Subject{Kind: contracts.MailboxOutlook, Tenant: tid, Object: oid}
	case contracts.MailboxIMAP:
		host, user, _ := strings.Cut(rest, ":")
		s = Subject{Kind: contracts.MailboxIMAP, Host: host, ID: user}
	default:
		return Subject{}, ErrInvalid
	}
	if err := s.Check(); err != nil {
		return Subject{}, err
	}
	return s, nil
}

// ---- Secrets ----

// Secret is a refresh token, an access token or an app password. It prints
// as "[secret]" whatever the verb, logs as "[secret]" and refuses to be
// marshalled, so it reaches no log line, error, answer or stored value but
// through Reveal, which only the code that seals it or sends it to its
// provider calls (ADR 0042, "The threat model"; T46, T105). Its value is
// behind an unexported pointer, so even reflection, which reaches a Secret
// held in an unexported field without calling its methods, prints only an
// address. Compare two with Equal, never ==.
type Secret struct{ v *string }

// NewSecret holds a copy of v.
func NewSecret(v string) Secret { return Secret{&v} }

// Reveal is the secret itself.
func (s Secret) Reveal() string {
	if s.v == nil {
		return ""
	}
	return *s.v
}

// IsZero says the secret is empty.
func (s Secret) IsZero() bool { return s.Reveal() == "" }

// Equal says two secrets hold the same value, in constant time.
func (s Secret) Equal(o Secret) bool {
	return subtle.ConstantTimeCompare([]byte(s.Reveal()), []byte(o.Reveal())) == 1
}

// String, GoString and Format write "[secret]" whatever the verb: a
// struct's fields printed with %d or %x included.
func (Secret) String() string                { return "[secret]" }
func (Secret) GoString() string              { return "[secret]" }
func (Secret) Format(f fmt.State, verb rune) { _, _ = io.WriteString(f, "[secret]") }

// LogValue keeps a secret out of every log line.
func (Secret) LogValue() slog.Value { return slog.StringValue("[secret]") }

// errSecretMarshalled refuses to write a secret as JSON or text: a grant is
// written by its own codec, which reveals what it seals.
var errSecretMarshalled = errors.New("providers: a secret is never marshalled")

// MarshalJSON and MarshalText refuse.
func (Secret) MarshalJSON() ([]byte, error) { return nil, errSecretMarshalled }
func (Secret) MarshalText() ([]byte, error) { return nil, errSecretMarshalled }

// ---- Failures ----

// Outcome is how a step or a poll ended: the schedule's last_outcome, and
// what the hourly log line counts by kind (ADR 0042, "Public telemetry").
// Fixed words, never a provider's text.
type Outcome string

const (
	OutcomeOK Outcome = "ok"
	// OutcomeThrottled: 429, Gmail's 403 rateLimitExceeded or
	// userRateLimitExceeded, Graph's 429, 503 or 504; Failure.RetryAfter is
	// the provider's Retry-After as given (zero: none).
	OutcomeThrottled Outcome = "throttled"
	// OutcomeLongRetry: a Retry-After past seven days, waited seven (the
	// engine's).
	OutcomeLongRetry Outcome = "long_retry"
	// OutcomeDailyLimit: Gmail's 403 dailyLimitExceeded; every Gmail poll of
	// the enclave waits for the next hour.
	OutcomeDailyLimit Outcome = "daily_limit"
	// OutcomeUnavailable: a 5xx, a reset, IMAP BYE or UNAVAILABLE, no
	// answer.
	OutcomeUnavailable Outcome = "unavailable"
	// OutcomeTimeout: a call past its 30 seconds, or the step's deadline.
	OutcomeTimeout Outcome = "timeout"
	// OutcomeUnauthorized: a 401: refreshed once; a fresh token refused at
	// its first call in two polls in a row breaks the grant.
	OutcomeUnauthorized Outcome = "unauthorized"
	// OutcomeForbidden: a Graph 403 or conditional-access challenge; three
	// in a row break the grant.
	OutcomeForbidden Outcome = "forbidden"
	// OutcomeIdentity: a Microsoft refresh without an ID token, or with one
	// that fails; three in a row break the grant.
	OutcomeIdentity Outcome = "identity"
	// OutcomeAuthenticationFailed: IMAP AUTHENTICATIONFAILED; in two
	// consecutive polls it breaks the grant.
	OutcomeAuthenticationFailed Outcome = "authentication_failed"
	// OutcomeBroken: the grant is broken; Failure.Why is one of the Why
	// reasons.
	OutcomeBroken Outcome = "broken"
	// OutcomeReset: the provider lost the position; that scope resyncs.
	OutcomeReset Outcome = "reset"
	// OutcomeBounds: an answer passed a bound; the step ends.
	OutcomeBounds Outcome = "bounds"
	// OutcomeBusy: a memory reservation waited past ten seconds.
	OutcomeBusy Outcome = "busy"
	// OutcomeEgressRefused: the egress refused a request, or a Graph
	// continuation did not bind (that folder starts again).
	OutcomeEgressRefused Outcome = "egress_refused"
	// OutcomeOff: the kind's provider is off (provider_off); nothing read.
	OutcomeOff Outcome = "off"
	// OutcomePaused and OutcomeEnded: the record is paused, or not active,
	// or its account's list no longer names it; nothing read.
	OutcomePaused Outcome = "paused"
	OutcomeEnded  Outcome = "ended"
)

// Outcomes are every outcome, in the order the log line counts them.
var Outcomes = []Outcome{
	OutcomeOK, OutcomeThrottled, OutcomeLongRetry, OutcomeDailyLimit, OutcomeUnavailable, OutcomeTimeout,
	OutcomeUnauthorized, OutcomeForbidden, OutcomeIdentity, OutcomeAuthenticationFailed, OutcomeBroken,
	OutcomeReset, OutcomeBounds, OutcomeBusy, OutcomeEgressRefused, OutcomeOff, OutcomePaused, OutcomeEnded,
}

// The reasons a grant is broken (Failure.Why with OutcomeBroken, the grant's
// broken_why), and WhyPage and WhyContinuation, which tell two bounds
// apart.
const (
	WhyInvalidGrant     = "invalid_grant"
	WhyUnauthorized     = "unauthorized"
	WhyScope            = "scope"
	WhyIdentity         = "identity"
	WhyIdentityMismatch = "identity_mismatch"
	WhyForbidden        = "forbidden"
	WhyLoginFailed      = "login_failed"
	WhyLoginDisabled    = "login_disabled"
	// WhyPage: a page past MaxPageBytes; the engine asks again smaller.
	WhyPage = "page"
	// WhyContinuation: a Graph continuation that does not bind.
	WhyContinuation = "continuation"
)

// Failure is an adapter's or a refresh's failure, by fixed outcome: never a
// provider's text, an address or a token. errors.Is matches a Failure with
// one of the same Outcome and, when the target has one, the same Why.
type Failure struct {
	Outcome Outcome
	Why     string
	// RetryAfter is the provider's Retry-After as given; zero when none.
	RetryAfter time.Duration
}

func (f *Failure) Error() string {
	if f.Why != "" {
		return "providers: " + string(f.Outcome) + " (" + f.Why + ")"
	}
	return "providers: " + string(f.Outcome)
}

// Is matches by outcome, and by Why when the target names one.
func (f *Failure) Is(target error) bool {
	t, ok := target.(*Failure)
	return ok && t.Outcome == f.Outcome && (t.Why == "" || t.Why == f.Why)
}

// The failures, to match with errors.Is.
var (
	ErrThrottled            = &Failure{Outcome: OutcomeThrottled}
	ErrDailyLimit           = &Failure{Outcome: OutcomeDailyLimit}
	ErrUnavailable          = &Failure{Outcome: OutcomeUnavailable}
	ErrTimeout              = &Failure{Outcome: OutcomeTimeout}
	ErrUnauthorized         = &Failure{Outcome: OutcomeUnauthorized}
	ErrForbidden            = &Failure{Outcome: OutcomeForbidden}
	ErrIdentity             = &Failure{Outcome: OutcomeIdentity}
	ErrAuthenticationFailed = &Failure{Outcome: OutcomeAuthenticationFailed}
	ErrInvalidGrant         = &Failure{Outcome: OutcomeBroken, Why: WhyInvalidGrant}
	ErrScopeRefused         = &Failure{Outcome: OutcomeBroken, Why: WhyScope}
	ErrIdentityMismatch     = &Failure{Outcome: OutcomeBroken, Why: WhyIdentityMismatch}
	ErrLoginDisabled        = &Failure{Outcome: OutcomeBroken, Why: WhyLoginDisabled}
	ErrReset                = &Failure{Outcome: OutcomeReset}
	ErrBounds               = &Failure{Outcome: OutcomeBounds}
	ErrPageTooLarge         = &Failure{Outcome: OutcomeBounds, Why: WhyPage}
	ErrBusy                 = &Failure{Outcome: OutcomeBusy}
	ErrEgressRefused        = &Failure{Outcome: OutcomeEgressRefused}
	ErrContinuationRefused  = &Failure{Outcome: OutcomeEgressRefused, Why: WhyContinuation}
)

// The answers about one message that are not a step's failure.
var (
	// ErrNotFound: the provider answered that the message does not exist
	// (Gmail 404, Graph 404 ErrorItemNotFound, a UID absent from its FETCH).
	// At an import the claim is written gone, which is terminal.
	ErrNotFound = errors.New("providers: the message does not exist at the provider")
	// ErrTooLarge: the body passed MaxMessageBytes; its claim is written
	// excluded (too_large), which is terminal.
	ErrTooLarge = errors.New("providers: the message is over its bound")
	// ErrClosed: a Source used after Close.
	ErrClosed = errors.New("providers: the session is closed")
)

// Throttled is a throttling failure with the provider's Retry-After.
func Throttled(retryAfter time.Duration) *Failure {
	return &Failure{Outcome: OutcomeThrottled, RetryAfter: retryAfter}
}

// OutcomeOf is the outcome err ends a step with: a Failure's, OutcomeTimeout
// for a deadline, OutcomeUnavailable for anything else (a transient error
// the engine backs off from), OutcomeOK for nil.
func OutcomeOf(err error) Outcome {
	if err == nil {
		return OutcomeOK
	}
	var f *Failure
	if errors.As(err, &f) {
		return f.Outcome
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return OutcomeTimeout
	}
	return OutcomeUnavailable
}

// ---- Shapes ----

// token is printable ASCII without a space, 1 to max bytes.
func token(v string, max int) bool {
	if v == "" || len(v) > max {
		return false
	}
	for i := 0; i < len(v); i++ {
		if v[i] < 0x21 || v[i] > 0x7e {
			return false
		}
	}
	return true
}

// link is a Graph continuation's shape: printable ASCII under
// https://graph.microsoft.com/v1.0/me/, at most MaxLinkBytes. What it may
// name is the adapter's check (ADR 0042, "Continuations"); this is its
// bound.
func link(v string) bool {
	return token(v, MaxLinkBytes) && strings.HasPrefix(v, "https://graph.microsoft.com/v1.0/me/")
}

// folderName is an IMAP folder's decoded name: valid UTF-8 without control
// characters, 1 to MaxFolderBytes bytes.
func folderName(v string) bool {
	if v == "" || len(v) > MaxFolderBytes || !utf8.ValidString(v) {
		return false
	}
	for _, r := range v {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) {
			return false
		}
	}
	return true
}

// CallTimeout bounds every provider call, its answer included: half of the
// time a step may spend on effects (mailboxes.IngestDeadline less
// providersync.StepCutoff, which providersync's tests tie to it), since
// an effect makes at most two calls one after the other (Graph's body and
// the parent after it; IMAP's EXAMINE and UID SEARCH). A slower call is a
// timeout, a failure the poll backs off from and the mailbox's state
// shows, never a call the next step tries again for ever (the fourth
// review of #310, R3). The egress's own bound is the outer one.
const CallTimeout = 25 * time.Second

// callClockKey names, in a call's context, the step's way of bounding a
// call on its own clock (CallContext).
type callClockKey struct{}

// CallClock is how a step bounds a call on its clock: the engine's, real
// in the enclave and played in its tests.
type CallClock func(parent context.Context, d time.Duration) (context.Context, context.CancelFunc)

// WithCallClock gives ctx's calls the step's clock.
func WithCallClock(ctx context.Context, c CallClock) context.Context {
	return context.WithValue(ctx, callClockKey{}, c)
}

// CallContext is one call's context, bounded at d on the step's clock when
// ctx carries one (WithCallClock), on the wall clock otherwise. Its own
// bound ends it with ErrTimeout as its cause (context.Cause), an end of ctx
// with ctx's: TimedOut tells them apart.
func CallContext(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if c, ok := ctx.Value(callClockKey{}).(CallClock); ok && c != nil {
		return c(ctx, d)
	}
	return context.WithTimeoutCause(ctx, d, ErrTimeout)
}

// TimedOut says a context of CallContext ended at its own bound, before
// its parent did.
func TimedOut(ctx context.Context) bool {
	return ctx.Err() != nil && errors.Is(context.Cause(ctx), ErrTimeout)
}

// OwnBound says a call's context cctx, made from parent by CallContext,
// ends at its own bound rather than at parent's end: by their causes once
// one has ended, else by their deadlines (the call's earlier than
// parent's, or parent with none), never by which timer has run, since a
// connection's deadline may be met an instant before either.
func OwnBound(parent, cctx context.Context) bool {
	if TimedOut(cctx) {
		return true
	}
	if cctx.Err() != nil || parent.Err() != nil {
		return false
	}
	cd, ok := cctx.Deadline()
	if !ok {
		return false
	}
	pd, ok := parent.Deadline()
	return !ok || cd.Before(pd)
}
