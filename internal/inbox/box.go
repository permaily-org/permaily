package inbox

import (
	"context"
	"encoding/json"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
)

// The seam of ADR 0026 between delivery (pull request 1, which writes
// messages in the format below) and reading (pull request 2, which
// implements Reader on it). The F1 service in inbox.go and messages.go is
// deleted by pull request 1; nothing below depends on it.

// Box is one mailbox opened for one request: its identifier and its data key,
// unwrapped from the record that request just read. mailboxes.Service.Open
// makes it after checking the owner, the mailbox's state and what the
// account may do now. It lives as long as the request and is never kept: no
// enclave holds a key another may have taken out of the record.
type Box struct {
	MailboxID string
	Key       []byte
	// ModelClosed says the image closes the model's use of this mailbox's
	// mail (ADR 0042, "The two bits are independent", G7): set by
	// mailboxes.Service.Open and OpenForConnection from the record's signed
	// kind and the compiled providers.uses[kind].model, true only for a
	// provider mailbox whose model use is closed. The discloser asks the
	// model for a message of a box only while it is false, and behaves for a
	// closed box as it does without an Asker in its context.
	ModelClosed bool
}

// Reader is what the inbox's routes do with an opened mailbox; pull request 2
// implements it on the store (store.Store for messages and raw objects,
// store.Entries and store.Scanner for txt# entries). Every method fails with
// contracts.ErrNotFound for a message that is not in the box, has expired, or
// does not open under its key. It checks nothing of who asks: Open did.
//
// Every method runs under the request's context, which ends
// mailboxes.RequestDeadline after the request started, and checks it
// between items. What reads a raw message (Get, Raw, Attachment) reads it
// with store.MessageParts.ReadRaw bounded by the size the caller took from
// the budget of mail open for reading, which the adapter takes before the
// call and gives back when the response's buffer is released; a message
// larger than the bound is ErrTooLarge, never read further. List and Search
// read message items with store.Scanner and store.MessageParts.Item, never
// a raw object (ADR 0026, "The inbox").
type Reader interface {
	// List is a page of the box's messages, the newest first, of at most
	// limit (1 to 100) below the message before ("" for the newest). It reads
	// at most ListMaxRead message items: a page may hold fewer than limit,
	// or none, and still have Next (contracts.MessagePage). Next is the last
	// message it put on the page when it stopped inside a scan's batch, and
	// the scan's Last otherwise; it is absent only when the scan said no
	// More.
	List(ctx context.Context, b Box, before string, limit int) (*contracts.MessagePage, error)
	// Search is a page of what q finds (ADR 0026, "Searching"): it opens the
	// box's search entries from below before, the newest first, until it has
	// limit matches or has read SearchMaxRead entries, and says how far it
	// looked (SearchedTo) and where to go on (Next).
	Search(ctx context.Context, b Box, q, before string, limit int) (*contracts.MessagePage, error)
	// Get is one message: its meta, its text (at most MessageTextMax), and
	// what the frame needs of its HTML (Message.HTML: its status and counts,
	// rendered once admitted through WithRenderAdmission, under the render's
	// deadline; absent when it has no HTML part). The text needs no slot.
	Get(ctx context.Context, b Box, id string) (*contracts.Message, error)
	// Raw is the message as it was received, unsealed.
	Raw(ctx context.Context, b Box, id string) ([]byte, error)
	// Attachment is the attachment at index, its name as the message gave it
	// (the adapter cleans it with domain.AttachmentFilename) and its decoded
	// bytes. contracts.ErrNotFound for an index that is not one.
	Attachment(ctx context.Context, b Box, id string, index int) (name string, data []byte, err error)
	// Delete deletes the messages named, at most MaxDelete, and says how many
	// were there: for each the raw object, the message item, its txt# and
	// its confirm# entry. One that is not there counts as nothing.
	Delete(ctx context.Context, b Box, ids []string) (int, error)
	// Gone reports whether the deletion mark of the message (ADR 0028's, in
	// GonePartition, which Delete writes before it deletes anything) is
	// there: a person's delete is committed from its mark, before the item
	// goes (ADR 0042, J1). A failed read of the mark is an error, never an
	// answer; an identifier that is not one is contracts.ErrNotFound.
	Gone(ctx context.Context, b Box, id string) (bool, error)
	// Mirrored reports whether a mirrored deletion of the message is
	// committed (ADR 0042, K3): it reads the message's item, then the
	// provider claim its StoredMeta.Claim names (a key under KeySeenProvider)
	// and answers true when that claim is deleting, gone or excluded, names
	// another message (a later copy took a gone claim over), or is not
	// there. A forwarded message (no claim, or a claim that is not a
	// provider's) reads no claim and answers false. contracts.ErrNotFound
	// when the item is not there or does not open under the box's key; a
	// failed read of the claim, or a claim that does not open, is an error,
	// never an answer.
	Mirrored(ctx context.Context, b Box, id string) (bool, error)
	// History reports whether the message is a provider's past (ADR 0042,
	// "Storing", choice 7): its item's StoredMeta.Origin is "history", which
	// webhooks never notify. Forwarded mail, and a provider message from the
	// live stream, answer false; a meta written before Origin existed
	// answers false (forwarded mail is the only mail stored before it).
	// contracts.ErrNotFound when the item is not there or does not open
	// under the box's key; a failed read is an error, never an answer.
	History(ctx context.Context, b Box, id string) (bool, error)
}

// What reading is bounded by (ADR 0026, "The inbox").
const (
	// ListMaxRead is how many message items a page of the list reads at most.
	ListMaxRead = 500
	// SearchMaxRead is how many search entries a page of a search reads at
	// most, expired ones and ones that do not open included.
	SearchMaxRead = 2000
	// SearchItemsAtOnce is how many message items a page of a search reads
	// at once, for the matches it found.
	SearchItemsAtOnce = 8
	// SearchTextMax is how much of a message's text its search entry keeps.
	SearchTextMax = 16 << 10
	// MessageTextMax is how much text Get returns (TextTruncated past it).
	MessageTextMax = 256 << 10
	// MaxDelete is how many messages one request deletes.
	MaxDelete = 100
)

// The stored format of a message (ADR 0026, "Records and layout"). Every
// sealed value is bound to its mailbox and message with envelope.AAD(purpose,
// mailbox id, message id); the purposes below are part of the format.
const (
	// PurposeMeta seals StoredMeta, the message item's meta (as F1).
	PurposeMeta = "message-meta"
	// PurposeRaw seals the raw message in the bucket (as F1).
	PurposeRaw = "message-raw"
	// PurposeSearch seals a SearchEntry with envelope.SealText.
	PurposeSearch = "message-search"
	// PurposeConfirm seals a ConfirmEntry with envelope.SealText.
	PurposeConfirm = "message-confirm"
	// PurposeSeen seals a SeenEntry with envelope.SealText, bound to the
	// mailbox and the entry's whole key (seen# and the digest) instead of a
	// message.
	PurposeSeen = "message-seen"
)

// The keys derived from a mailbox's key, each for one purpose: the names of
// its seen# entries (seenPurpose, "permaily seen v1", deliver.go) and the
// tags of its links (LinkPurpose, "permaily link v1", htmlpart.go).

// The keys of a mailbox's partition (pk=mailbox#<id>) besides its messages
// (sk=msg#<id>, written with store.Store.PutMessage).
const (
	KeySearch   = "txt#"     // + message id: SearchEntry
	KeyConfirm  = "confirm#" // + message id: ConfirmEntry
	KeySeen     = "seen#"    // + hex digest: SeenEntry
	KeySettings = "settings" // the mailbox's label and retention
)

// StoredMeta is what a message item's meta holds, sealed.
type StoredMeta struct {
	EnvelopeFrom string                  `json:"envelope_from"`
	MessageID    string                  `json:"message_id,omitempty"`
	From         []contracts.MailAddress `json:"from"`
	To           []contracts.MailAddress `json:"to"`
	Cc           []contracts.MailAddress `json:"cc"`
	ReplyTo      []contracts.MailAddress `json:"reply_to"`
	Subject      string                  `json:"subject"`
	Date         string                  `json:"date"`
	Snippet      string                  `json:"snippet"`
	// Attachments lists at most MaxAttachmentsListed, by index.
	Attachments  []contracts.MessageAttachment `json:"attachments"`
	Auth         []contracts.AuthCheck         `json:"auth"`
	Confirmation bool                          `json:"confirmation,omitempty"`
	// Unparsed: the header could not be read as mail; only Raw has it.
	Unparsed bool `json:"unparsed,omitempty"`
	// Partial: a parse limit was reached (ADR 0026, "What a message may
	// hold"); what is here is what was read before it.
	Partial bool `json:"partial,omitempty"`

	// What delivery records for the query language (ADR 0027, "What
	// delivery adds"). Format is MetaFormat for a meta written since; a meta
	// without it was written before, recorded neither List nor Size, and
	// every list and size condition on it is unknown (a size is then known
	// only from its raw message, when that is read for its body anyway).
	Format int `json:"format,omitempty"`
	// List is the identifier of the message's first List-Id header (RFC
	// 2919): what is inside its angle brackets, in lower case; "" when it has
	// none. ListUnknown says the message has a List-Id that is not one RFC
	// 2919 reads (listID): whether it is on a list, and which, is unknown,
	// never a known absence.
	List        string `json:"list,omitempty"`
	ListUnknown bool   `json:"list_unknown,omitempty"`
	// Size is the size of the message as delivered, in bytes: the length of
	// the raw message sealed with it. The size stored beside the item is
	// whoever writes the table's to set, and is never read for a condition.
	Size int64 `json:"size,omitempty"`

	// What the ingress records of where the message came from (ADR 0042,
	// "Storing"), from pull request 1 on. Source is the provider kind of a
	// message read from a provider ("gmail", "outlook", "imap"), empty for
	// forwarded mail; Origin is "live" or "history" for a provider message
	// (webhooks select only live ones, choice 7), empty for forwarded mail;
	// Claim is the key of the seen# entry that fixed the message, for every
	// ingress, which a person's delete reads (G1) and the webhook check of
	// a mirrored deletion reads for a provider message (K3). A meta written
	// before has none of them.
	Source string `json:"source,omitempty"`
	Origin string `json:"origin,omitempty"`
	Claim  string `json:"claim,omitempty"`
}

// MetaFormat is the format of StoredMeta that delivery writes: 2 since ADR
// 0027 (List, Size). A meta without a format is of format 1.
const MetaFormat = 2

// SearchEntry is what search reads of a message, sealed in its txt# entry.
type SearchEntry struct {
	From    []contracts.MailAddress `json:"from"`
	Subject string                  `json:"subject"`
	// Text is the start of the message's text, at most SearchTextMax bytes.
	Text string `json:"text"`
	// ReceivedAt is the message's: what SearchedTo says.
	ReceivedAt time.Time `json:"received_at"`
	// Cut says the message's text was longer than the SearchTextMax bytes
	// kept in Text (ADR 0027, "What delivery adds"). An entry written before
	// does not say: it is taken as cut when its text ends within
	// searchCutSlack bytes of SearchTextMax, where a cut text ends.
	Cut bool `json:"cut,omitempty"`
}

// ConfirmEntry is a Gmail forwarding confirmation, sealed in its confirm#
// entry. Verified and ForAnotherAddress are what ADR 0026 ("Gmail's
// forwarding confirmation") lets the enclave say of it.
type ConfirmEntry struct {
	// Code is empty when the message carries none, as Gmail's does since
	// 2026, and when ForAnotherAddress.
	Code      string `json:"code"`
	Requester string `json:"requester,omitempty"`
	// Link is the confirmation link the message carries (Confirmation.Link),
	// empty when it carries none and when ForAnotherAddress.
	Link              string    `json:"link,omitempty"`
	ReceivedAt        time.Time `json:"received_at"`
	Verified          bool      `json:"verified"`
	ForAnotherAddress bool      `json:"for_another_address,omitempty"`
	// Ends is when it stops being shown: read from here, never from the
	// entry's own expiry, so one put back after it ended shows nothing.
	Ends time.Time `json:"ends"`
}

// SeenEntry is a delivery's claim on a message for one mailbox, and then the
// mark that it is stored, sealed in its seen# entry (ADR 0026, "The claim").
// The entry's key is the hex HMAC, under a key derived from the mailbox's,
// of the envelope sender and the SHA-256 of the raw message. The entry
// expires mailboxes.SeenFor after ReceivedAt, and nothing renews it.
type SeenEntry struct {
	// Stored is false while a delivery is storing it (a claim), true once
	// every part of it is stored.
	Stored bool `json:"stored"`
	// Message, ReceivedAt, ExpiresAt and RetentionDays are fixed by the
	// delivery that first claims the message, from the settings it read
	// then, and every later try writes under them, whatever the settings say
	// by then: the same keys, the same received time, the same expiry for
	// the item, its search entry and the raw object's tag.
	Message       string    `json:"message"`
	ReceivedAt    time.Time `json:"received_at"`
	ExpiresAt     time.Time `json:"expires_at"`
	RetentionDays int       `json:"retention_days"`
	// ClaimedAt is when the claim was made or last taken over (on the wall
	// clock of the enclave that did it): a claim not stored whose ClaimedAt
	// is more than mailboxes.ClaimStale ago is taken over by the next
	// delivery, at the version read, which sets ClaimedAt and nothing else.
	ClaimedAt time.Time `json:"claimed_at"`
	// StoredAt is when it was marked stored; zero while it is a claim.
	StoredAt time.Time `json:"stored_at,omitzero"`

	// A provider message's claim (ADR 0042, "Records and layout"; its key
	// starts with KeySeenProvider) carries the rest; a forwarded claim has
	// none of it. State orders every effect on the message (one of the
	// Seen states: importing, stored, excluded, checking, deleting, gone),
	// and Stored is true exactly while it is stored; Provider names the
	// occurrence; ExcludedWhy says why a claim is excluded; CheckedAt is
	// the time of the last evidence a write of it followed; CheckedIn and
	// ReconciledIn are the proof slots (J3). Every transition is a write at
	// the version read; mailboxes.Service makes them.
	State        string        `json:"state,omitempty"`
	Provider     *SeenProvider `json:"provider,omitempty"`
	ExcludedWhy  string        `json:"excluded_why,omitempty"`
	CheckedAt    time.Time     `json:"checked_at,omitzero"`
	CheckedIn    string        `json:"checked_in,omitempty"`
	ReconciledIn string        `json:"reconciled_in,omitempty"`
	// Deleted says the person deleted the copy the claim names (ADR 0042,
	// choice 11, "Changed while building pull request 1"): written by
	// Reader.Delete in the claim's write that comes before anything of the
	// message is deleted, whatever the claim's state, and ended by nothing
	// but the claim's expiry. A claim that holds it is held: no import, no
	// evidence, no transition; the message is not copied again while the
	// claim lives, whatever the provider does with it.
	Deleted bool `json:"deleted,omitempty"`

	// extra is what a later release wrote that this one does not know
	// (seen_keep.go).
	extra map[string]json.RawMessage
}

// SeenProvider is the occurrence a provider claim names, so a claim names
// its own scope (ADR 0042, G4, G5): the provider kind, Gmail's message id or
// Graph's immutable id, or IMAP's folder, UIDVALIDITY and UID.
type SeenProvider struct {
	Kind        string `json:"kind"`
	ID          string `json:"id,omitempty"`
	Folder      string `json:"folder,omitempty"`
	UIDValidity uint32 `json:"uidvalidity,omitempty"`
	UID         uint32 `json:"uid,omitempty"`
	// Origin and Date are what the poller knew of the message when it
	// claimed it and when it stored it: live or history (as StoredMeta's
	// Origin), and the provider's date (Gmail's internalDate, Graph's
	// receivedDateTime, IMAP's INTERNALDATE); stored, never inferred later
	// (ADR 0042, the second review of #310, G8). Kept says an old IMAP
	// epoch's copy a reset could not judge stays until its retention or the
	// person's delete, and nothing checks it again (G2). Size is the
	// length of the copy stored, written by the import's mark and kept
	// through every transition: what the claim contributes to its
	// mailbox's totals (the third review of #310, the counts' ruling).
	Origin string    `json:"origin,omitempty"`
	Date   time.Time `json:"date,omitzero"`
	Kept   bool      `json:"kept,omitempty"`
	Size   int64     `json:"size,omitempty"`
	// Refused is why an import a stale takeover ended (deleting, then
	// gone) was refused, so the claim still counts it.
	Refused string `json:"refused,omitempty"`

	// extra is what a later release wrote that this one does not know
	// (seen_keep.go).
	extra map[string]json.RawMessage
}

// The states of a provider claim (SeenEntry.State), mailboxes.ClaimState's
// values. Forwarded claims have no state, only Stored.
const (
	SeenImporting = "importing"
	SeenStored    = "stored"
	SeenExcluded  = "excluded"
	SeenChecking  = "checking"
	SeenDeleting  = "deleting"
	SeenGone      = "gone"
)

// KeySeenProvider starts the key of every provider message's claim (ADR
// 0042, "Records and layout"): seen#p, the hex HMAC of the scope, a dot, the
// hex HMAC of the identifier (ProviderSeenKey). A forwarded claim's key is
// KeySeen and a hex digest, so it never starts with it.
const KeySeenProvider = KeySeen + "p"

// What a message may hold before parsing stops reading it (ADR 0026, "What a
// message may hold"). Past one, the message is still stored whole, with
// StoredMeta.Partial.
const (
	MaxHeaderBytes       = 256 << 10
	MaxHeaderFieldBytes  = 16 << 10
	MaxAddressesPerField = 100
	MaxSubjectBytes      = 2 << 10
	MaxMIMEDepth         = 16
	MaxMIMEParts         = 500
	MaxAttachmentsListed = 100
	MaxAttachmentName    = 255
)
