package contracts

import (
	"regexp"
	"time"
)

// Mailboxes and the inbox (ADR 0018, how in ADR 0026). What the web app's API
// under /api/v1/mailboxes sends and receives, and what the operator's tool
// and the admin panel are shown of a mailbox: never its address, its label or
// the Gmail account behind it.

// The failures of mailboxes and the inbox. Use errors.Is. A mailbox or a
// message of another account is ErrNotFound, as one that does not exist.
var (
	// ErrTooManyMailboxes refuses a mailbox more than an account may have.
	ErrTooManyMailboxes = &Error{"too_many_mailboxes", "this account has as many mailboxes as one can have; disconnect one first"}
	// ErrInvalidLabel refuses a label that is not one printable line of at
	// most 64 characters.
	ErrInvalidLabel = &Error{"invalid_label", "a label is one line of at most 64 characters"}
	// ErrInvalidRetention refuses a period mail is kept for that is not one
	// of MailboxRetentionDays. The code is the one the F1 mailbox API used.
	ErrInvalidRetention = &Error{"invalid_retention", "keep mail for 7, 30, 90, 180 or 365 days"}
	// ErrInvalidQuery refuses a search that is empty or longer than 200
	// characters.
	ErrInvalidQuery = &Error{"invalid_query", "a search is 1 to 200 characters"}
	// ErrTooManyMessages refuses deleting more messages at once than one
	// request deletes.
	ErrTooManyMessages = &Error{"too_many_messages", "delete at most 100 messages at a time"}
	// ErrMailboxUnreadable refuses opening or changing a mailbox whose record
	// cannot be read: its newest version is gone (lost), or its commits were
	// forked (ADR 0026, "An unreadable mailbox"). It accepts no mail. A lost
	// one can be disconnected, which deletes what it holds.
	ErrMailboxUnreadable = &Error{"mailbox_unreadable", "this mailbox can't be read; disconnect it, and write to support@permaily.com"}
	// ErrMailboxForked refuses disconnecting a mailbox whose record was
	// forked: nothing can be written to the record, so it stays in the
	// account's list and counts against the limit, accepting no mail and
	// opened by nobody, for as long as the two commits exist (the lock
	// period). Same code as ErrMailboxUnreadable, other words.
	ErrMailboxForked = &Error{"mailbox_unreadable", "this mailbox can't be disconnected: what Permaily stores for it was changed by someone else. It accepts no mail and nobody can open it. Write to support@permaily.com"}
	// ErrLinkChanged refuses a link of a message's HTML whose token no longer
	// names the link at its number (409): the page was rendered by another
	// release of the sanitiser. The message must be opened again.
	ErrLinkChanged = &Error{"link_changed", "this link changed since the message was opened; open the message again"}
	// ErrBusy says the enclave has no room to render a message's HTML now
	// (503): every render slot is taken and the queue is full or did not move
	// in time. Nothing is wrong with the message.
	ErrBusy = &Error{"busy", "Permaily is busy; try again in a moment"}
)

// MailboxRetentionDays are the periods a mailbox keeps mail for, the default
// first among the choices it is shown with (MailboxRetentionDefault).
var MailboxRetentionDays = []int{7, 30, 90, 180, 365}

// MailboxRetentionDefault is how long a new mailbox keeps mail.
const MailboxRetentionDefault = 90

// MailboxState says what a mailbox does with mail.
type MailboxState string

const (
	// MailboxWaiting is a mailbox that has received nothing but Gmail's
	// forwarding confirmations: forwarding is not on yet.
	MailboxWaiting MailboxState = "waiting"
	// MailboxReceiving is a mailbox that has received mail.
	MailboxReceiving MailboxState = "receiving"
	// MailboxPaused is a mailbox the operator paused: it refuses new mail
	// until the operator resumes it. What it holds stays.
	MailboxPaused MailboxState = "paused"
	// MailboxUnreadable is a mailbox whose record cannot be read
	// (ErrMailboxUnreadable): it refuses mail and shows nothing of itself
	// but its identifier and when it was added. One whose record was lost
	// can be disconnected; one whose record was forked cannot
	// (ErrMailboxForked) and stays, counted, for the lock period.
	MailboxUnreadable MailboxState = "unreadable"
)

// The states only a mailbox read from a provider is in (ADR 0042,
// "States"), each read from its record, its grant, its sync state and its
// schedule. MailboxPaused and MailboxUnreadable are a provider mailbox's
// too; MailboxWaiting and MailboxReceiving never are. Precedence, the first
// that holds: unreadable, paused, provider_off, needs_reauth, backoff, then
// the sync state's phase (importing, syncing, resyncing).
const (
	// MailboxImporting: the live stream is followed and the history window
	// is being read too (the sync state's phase "importing").
	MailboxImporting MailboxState = "importing"
	// MailboxSyncing: polled every five minutes.
	MailboxSyncing MailboxState = "syncing"
	// MailboxBackoff: the provider answered 429 or 5xx, or did not answer;
	// MailboxSync.BackoffUntil says until when.
	MailboxBackoff MailboxState = "backoff"
	// MailboxResyncing: the provider lost Permaily's place, or a local
	// checkpoint was lost ("Catching up").
	MailboxResyncing MailboxState = "resyncing"
	// MailboxNeedsReauth: no grant, or a grant that stopped working
	// (MailboxSync.ReauthWhy says why); not polled; keeps what it holds.
	MailboxNeedsReauth MailboxState = "needs_reauth"
	// MailboxProviderOff: the operator removed the provider's secret, the
	// provider left the closed list, or the image has the kind switched off
	// (Outlook while it is off); not polled, no notice.
	MailboxProviderOff MailboxState = "provider_off"
)

// MailboxKind is where a mailbox's mail comes from (ADR 0042, "Decision in
// short"): fixed when the mailbox is made and signed in its record. A
// record written before the kind existed is MailboxForwarding.
type MailboxKind string

const (
	// MailboxForwarding receives what the person forwards to its address at
	// inbox.permaily.com (ADR 0026): every mailbox before ADR 0042.
	MailboxForwarding MailboxKind = "forwarding"
	// MailboxGmail reads a Gmail account through Gmail's API.
	MailboxGmail MailboxKind = "gmail"
	// MailboxOutlook reads an Outlook or Microsoft 365 account through
	// Microsoft Graph. Off until the image compiles providers.outlook_open
	// (ADR 0042, decision 18).
	MailboxOutlook MailboxKind = "outlook"
	// MailboxIMAP reads an account of a host on the image's closed list over
	// IMAP with an app password.
	MailboxIMAP MailboxKind = "imap"
)

// MailboxProviderKinds are the kinds read from a provider, in the order
// the app offers them.
var MailboxProviderKinds = []MailboxKind{MailboxGmail, MailboxOutlook, MailboxIMAP}

// FromProvider says whether k is a kind read from a provider.
func (k MailboxKind) FromProvider() bool {
	return k == MailboxGmail || k == MailboxOutlook || k == MailboxIMAP
}

// ProviderHistoryDays are how far back a provider mailbox copies mail on
// connecting (ADR 0042, decision 4); ProviderHistoryDefault is the one
// chosen unless the person picks another. A choice longer than the
// mailbox's retention is not offered (choice 5).
var ProviderHistoryDays = []int{0, 30, 90}

// ProviderHistoryDefault is the history a connection asks for by default.
const ProviderHistoryDefault = 30

// The failures of connecting a mailbox to a provider (ADR 0042, "The trip",
// step 7). The callback ends at /mailboxes#connect_error=<code> with one of
// ConnectReasons, never a word of the provider's; the IMAP routes answer
// these errors as JSON. Use errors.Is.
var (
	// ErrConnectCancelled: the person said no at the provider's screen.
	ErrConnectCancelled = &Error{"cancelled", "connecting was cancelled at the provider"}
	// ErrAdminApprovalNeeded: Microsoft said a work or school
	// organisation's administrator must approve Permaily first. Best
	// effort (ADR 0042, "admin_approval_needed is best effort"): when
	// unsure, the reason is ErrConnectFailed.
	ErrAdminApprovalNeeded = &Error{"admin_approval_needed", "your organisation's administrator needs to approve Permaily first"}
	// ErrScopeNotGranted: the provider granted less than Permaily asked
	// (reading mail), or more than it may hold; nothing was stored.
	ErrScopeNotGranted = &Error{"scope_not_granted", "Permaily needs permission to read your mail; connect again and allow it"}
	// ErrProviderAccountInUse: that provider account is connected to
	// another mailbox of this Permaily account already (best effort).
	ErrProviderAccountInUse = &Error{"provider_account_in_use", "that account is connected to another of your mailboxes already"}
	// ErrProviderAccountMismatch: connecting again signed in to another
	// provider account than the mailbox's.
	ErrProviderAccountMismatch = &Error{"provider_account_mismatch", "that is another account than the one this mailbox reads; connect again with the same account"}
	// ErrTooManyReconnects: a mailbox connected again more than
	// MaxReconnects times in thirty days.
	ErrTooManyReconnects = &Error{"too_many_reconnects", "this mailbox was connected again too many times lately; try again later"}
	// ErrSignedOut: the session that started connecting was signed out, or
	// the account stopped being able to connect, before the mailbox was
	// made.
	ErrSignedOut = &Error{"signed_out", "you were signed out while connecting; sign in and connect again"}
	// ErrProvidersClosed: this release does not connect that kind of
	// mailbox (providers dormant, not ready, or the kind switched off).
	ErrProvidersClosed = &Error{"providers_closed", "connecting that kind of mailbox is not available"}
	// ErrConnectFailed is every other failure of connecting: a trip that
	// ended, was started in another browser or was refused, an answer that
	// does not check, a provider that could not be reached. It has the code
	// of ErrProviderFailed, with words for a mailbox; for Outlook the app
	// adds that an organisation's administrator may need to approve
	// Permaily.
	ErrConnectFailed = &Error{"provider_failed", "connecting that mailbox did not work; try again"}
	// ErrInvalidHistory refuses a history that is not one of
	// ProviderHistoryDays, or is longer than the retention.
	ErrInvalidHistory = &Error{"invalid_history", "copy mail from 0, 30 or 90 days back, at most as long as mail is kept"}
	// ErrIMAPHostUnknown refuses an IMAP host that is not on the image's
	// closed list (ADR 0042, decision 7).
	ErrIMAPHostUnknown = &Error{"imap_host_unknown", "that provider is not one Permaily connects to"}
	// ErrIMAPLoginFailed: the IMAP host refused the username and app
	// password (AUTHENTICATIONFAILED); nothing was made.
	ErrIMAPLoginFailed = &Error{"imap_login_failed", "the provider refused that username and app password"}
	// ErrIMAPDisabled: the IMAP host says IMAP is off for the account
	// (LOGINDISABLED); turn it on at the provider.
	ErrIMAPDisabled = &Error{"imap_disabled", "IMAP access is off for that account; turn it on at your provider"}
	// ErrSourceClosed refuses opening a provider mailbox for a use the
	// image closes for its kind (ADR 0042, "The owner's legal gate"):
	// asking the model, or a connection's read. The person's own list,
	// read, download, plain search and delete are never refused for it.
	ErrSourceClosed = &Error{"source_closed", "this mailbox's mail can't be used for that"}
)

// ConnectReasons are the fixed reasons a connect callback ends with
// (/mailboxes#connect_error=<reason>, ADR 0042, "The trip", step 7). The
// app shows each in its own words, and any other value as
// "provider_failed".
var ConnectReasons = []string{
	ErrConnectCancelled.Code, ErrAdminApprovalNeeded.Code, ErrScopeNotGranted.Code, ErrProviderAccountInUse.Code,
	ErrProviderAccountMismatch.Code, ErrTooManyMailboxes.Code, ErrTooManyReconnects.Code, ErrSignedOut.Code,
	ErrProvidersClosed.Code, ErrConnectFailed.Code,
}

// The bounds of what a connection request carries.
const (
	// MaxReconnects is how many times one mailbox may be connected again in
	// any MaxReconnectsPeriod, counted in its grant (ADR 0042, "Kinds and
	// the five"): Google's testing mode needs about four.
	MaxReconnects       = 10
	MaxReconnectsPeriod = 30 * 24 * time.Hour
	// MaxIMAPUsername bounds an IMAP username, and MaxIMAPAppPassword an
	// app password, each printable ASCII without spaces at the ends.
	MaxIMAPUsername    = 254
	MaxIMAPAppPassword = 128
)

// ConnectStart starts connecting a Gmail or Outlook mailbox
// (POST /api/v1/mailboxes/connect/start, ADR 0042, "The trip", step 1): a
// new mailbox with HistoryDays and Label, or, with Mailbox, the mailbox
// connected again (HistoryDays and Label are then ignored, and no free slot
// is needed).
type ConnectStart struct {
	Provider    MailboxKind `json:"provider"`
	HistoryDays int         `json:"history_days"`
	Label       string      `json:"label"`
	Mailbox     string      `json:"mailbox,omitempty"`
}

// ConnectStarted answers ConnectStart: the provider's address, where the
// browser goes, and for how many seconds the trip is kept (ten minutes).
type ConnectStarted struct {
	URL       string `json:"url"`
	ExpiresIn int    `json:"expires_in"`
}

// ConnectIMAP connects a mailbox of a host on the closed list
// (POST /api/v1/mailboxes/connect/imap, ADR 0042, "The connection"). Host
// is the list's identifier (MailboxProviders.IMAP), not a host name. The
// app password is tried once before anything is made and never answered
// back, logged or kept outside the sealed grant. Answered with the
// Mailbox made.
type ConnectIMAP struct {
	Host        string `json:"host"`
	Username    string `json:"username"`
	AppPassword string `json:"app_password"`
	HistoryDays int    `json:"history_days"`
	Label       string `json:"label"`
}

// ReconnectIMAP replaces an IMAP mailbox's app password
// (POST /api/v1/mailboxes/{id}/reconnect/imap): the same host and username,
// the cursors kept. Answered with the Mailbox.
type ReconnectIMAP struct {
	AppPassword string `json:"app_password"`
}

// MailboxProviders is what the app offers when a person adds a mailbox
// (GET /api/v1/mailboxes/providers, ADR 0042, "Screens"): the provider
// kinds that can be connected now, and nothing while providers are dormant
// or not ready. Outlook is in Kinds only in an image that switched it on,
// while its secret is set.
type MailboxProviders struct {
	// Kinds are the provider kinds offered, in MailboxProviderKinds' order;
	// empty while none is. Forwarding is always offered and not listed.
	Kinds []MailboxKind `json:"kinds"`
	// IMAP is the closed list's hosts, when MailboxIMAP is offered; empty
	// otherwise.
	IMAP []IMAPProvider `json:"imap"`
	// HistoryDays are the history choices (ProviderHistoryDays) and
	// HistoryDefault the one chosen first.
	HistoryDays    []int `json:"history_days"`
	HistoryDefault int   `json:"history_default"`
	// GmailWeekly says Google's testing mode holds: a Gmail mailbox must be
	// connected again every seven days.
	GmailWeekly bool `json:"gmail_weekly"`
}

// IMAPProvider is one host of the closed list, as the app offers it.
type IMAPProvider struct {
	// ID is what ConnectIMAP names it by: "yahoo", "icloud", "zoho-eu".
	ID string `json:"id"`
	// Brand is the provider's name, Host the server Permaily reads.
	Brand string `json:"brand"`
	Host  string `json:"host"`
	// AppPasswords is the provider's own page about app passwords, shown as
	// text to copy, never as a link.
	AppPasswords string `json:"app_passwords"`
}

// The reasons a provider mailbox's grant stopped working
// (MailboxSync.ReauthWhy, ADR 0042, "States"). The app has words for each;
// another value is shown as ReauthBroken.
const (
	// ReauthMissing: the mailbox has no grant (its connection did not
	// finish).
	ReauthMissing = "missing"
	// ReauthBroken: the provider stopped accepting Permaily's access
	// (invalid_grant, a 401 after a refresh, a grant outside the allowed
	// scopes, an identity that does not check, repeated 403s).
	ReauthBroken = "broken"
	// ReauthLoginFailed: an IMAP host refused the app password in two
	// polls in a row.
	ReauthLoginFailed = "login_failed"
	// ReauthIMAPDisabled: an IMAP host said IMAP is off (LOGINDISABLED).
	ReauthIMAPDisabled = "imap_disabled"
)

// MailboxSync is what a person sees of a provider mailbox's reading (ADR
// 0042, "Screens"): never a folder name, a provider error's text or a
// count of anything but what was copied.
type MailboxSync struct {
	// Display is the provider account's address as the provider gave it:
	// untrusted, shown to the person only, never matched; empty when it
	// gave none ("Gmail account").
	Display string `json:"display,omitempty"`
	// ConnectedAt is when the mailbox was connected: new mail from then on.
	ConnectedAt time.Time `json:"connected_at"`
	// HistoryDays is how far back from ConnectedAt mail was copied.
	HistoryDays int `json:"history_days"`
	// IMAPHost is an IMAP mailbox's IMAPProvider.ID; empty for other kinds.
	IMAPHost string `json:"imap_host,omitempty"`
	// CheckedAt is the last poll that read the provider without a failure;
	// absent before the first.
	CheckedAt time.Time `json:"checked_at,omitzero"`
	// BackoffUntil is when the next poll may run, while in backoff.
	BackoffUntil time.Time `json:"backoff_until,omitzero"`
	// ReauthWhy is one of the Reauth reasons while needs_reauth.
	ReauthWhy string `json:"reauth_why,omitempty"`
	// Imported counts the history copied, and says when a bound stopped it.
	Imported MailboxImported `json:"imported"`
	// TooLarge and TooComplex count messages that were not copied: over 25
	// MiB, or past the bounds of headers or structure.
	TooLarge   int `json:"too_large"`
	TooComplex int `json:"too_complex"`
	// PartialFolders says folder discovery did not list everything: folders
	// not listed are not copied, and nothing is deleted for them.
	PartialFolders bool `json:"partial_folders"`
	// DeletionsDeferred says a poll held back provider deletions and
	// no later successful poll has cleared the notice.
	DeletionsDeferred bool `json:"deletions_deferred,omitempty"`
	// CaughtUp says a reset ran (the provider lost Permaily's place): mail
	// added meanwhile and dated before the history window may not have been
	// copied (ADR 0042, choice 36).
	CaughtUp bool `json:"caught_up"`
}

// MailboxImported is the history import's progress: messages copied, and
// whether a bound (20,000 messages, 10 GiB, 24 hours) ended it before the
// window did; never which messages were left.
type MailboxImported struct {
	Stored  int  `json:"stored"`
	Bounded bool `json:"bounded"`
}

// Mailbox is what a person sees of one of their mailboxes.
type Mailbox struct {
	ID string `json:"id"`
	// Kind is where its mail comes from; absent for a forwarding mailbox,
	// as every mailbox was before ADR 0042. A provider mailbox has no
	// Address, Source or Confirmations, and has Sync.
	Kind MailboxKind `json:"kind,omitempty"`
	// Address is where the person forwards their mail: random, at
	// inbox.permaily.com. Empty for a mailbox that is MailboxUnreadable, as
	// are the label, the retention's choices and every date but CreatedAt
	// (when it was added to the account).
	Address string `json:"address"`
	// Label is the person's own name for the mailbox; empty when they gave
	// none.
	Label     string       `json:"label"`
	State     MailboxState `json:"state"`
	CreatedAt time.Time    `json:"created_at"`
	// RetentionDays is how long mail received from now on is kept;
	// RetentionOptions are the choices, MailboxRetentionDays.
	RetentionDays    int   `json:"retention_days"`
	RetentionOptions []int `json:"retention_options"`
	// ReceivingSince is when the first message that was not a forwarding
	// confirmation arrived: nothing from before it is here. Absent while
	// waiting.
	ReceivingSince time.Time `json:"receiving_since,omitzero"`
	// PausedAt is when the operator paused the mailbox; absent otherwise.
	PausedAt time.Time `json:"paused_at,omitzero"`
	// Source is the first Gmail account Google confirmed asked to forward to
	// this mailbox, while it was waiting; absent when none did. Without it
	// the app shows the mailbox as not verified.
	Source *MailboxSource `json:"source,omitempty"`
	// Confirmations are the forwarding confirmations received, the newest
	// first, ten at most, for thirty days each. Always a list.
	Confirmations []ForwardingConfirmation `json:"confirmations"`
	// Sync is a provider mailbox's reading; absent for forwarding and for
	// one that is MailboxUnreadable.
	Sync *MailboxSync `json:"sync,omitempty"`
}

// MailboxSource is what a provider confirmed in a message it signed: that
// this account asked to forward its mail to the mailbox. Not that forwarding
// is on, and not that later mail comes from it.
type MailboxSource struct {
	// Provider is "gmail", the only one that says so in a signed message.
	Provider string `json:"provider"`
	// Address is the account at the provider that asked to forward here.
	Address    string    `json:"address"`
	VerifiedAt time.Time `json:"verified_at"`
}

// MailboxSourceGmail is the provider of a source vouched for by Google.
const MailboxSourceGmail = "gmail"

// ForwardingConfirmation is a message Gmail sends to a forwarding address
// when an account asks to forward to it, with the code that turns forwarding
// on. Anyone can send a message that looks like one.
type ForwardingConfirmation struct {
	// Code is empty when ForAnotherAddress: it confirms nothing here.
	Code string `json:"code"`
	// Requester is the Gmail account that asked, as the message says.
	Requester  string    `json:"requester,omitempty"`
	ReceivedAt time.Time `json:"received_at"`
	// Verified is true only when every check of ADR 0026 ("Gmail's
	// forwarding confirmation") holds: one From, To and Subject each; From
	// exactly Gmail's forwarding service; a passing DKIM signature of
	// google.com over From, To and Subject and the whole body; To this
	// mailbox's address; and a body in Gmail's template that names it. Then
	// Google confirms that Requester asked to forward to this mailbox. It is
	// false for every confirmation until a release turns the check on, once
	// a real confirmation captured in staging passes it.
	Verified bool `json:"verified"`
	// ForAnotherAddress is a message Google signed for another forwarding
	// address, sent here by someone else: it says nothing of this mailbox.
	ForAnotherAddress bool `json:"for_another_address,omitempty"`
	// Message is the message that carried it, in the mailbox's inbox.
	Message string `json:"message,omitempty"`
	// Link is the confirmation link the message carries: only an https URL
	// on mail-settings.google.com under /mail/vf-, read from its text, and
	// absent when it carries none or when ForAnotherAddress. The app shows
	// it as text to copy, never as a link (ADR 0026).
	Link string `json:"link,omitempty"`
}

// MailboxList is the mailboxes of an account, the oldest first, and how many
// it may have.
type MailboxList struct {
	Mailboxes []Mailbox `json:"mailboxes"`
	Limit     int       `json:"limit"`
}

// MailboxCreate makes a mailbox. Label may be empty.
type MailboxCreate struct {
	Label string `json:"label"`
}

// MailboxUpdate changes what a person may change of a mailbox. What is
// absent stays as it is. A new period applies to mail received afterwards.
type MailboxUpdate struct {
	Label         *string `json:"label"`
	RetentionDays *int    `json:"retention_days"`
}

// MailAddress is an address of a message, with the name it was given there.
type MailAddress struct {
	Name    string `json:"name,omitempty"`
	Address string `json:"address"`
}

// MessageSummary is a message in a list.
type MessageSummary struct {
	// ID is time-ordered: a later message has a greater one.
	ID         string        `json:"id"`
	ReceivedAt time.Time     `json:"received_at"`
	ExpiresAt  time.Time     `json:"expires_at"`
	Size       int           `json:"size"`
	From       []MailAddress `json:"from"`
	Subject    string        `json:"subject"`
	// Snippet is the start of the message's text, at most 200 characters.
	Snippet string `json:"snippet"`
	// Attachments is how many attachments the message has.
	Attachments int `json:"attachments"`
	// Confirmation says the message is a forwarding confirmation.
	Confirmation bool `json:"confirmation"`
}

// MessagePage is a page of a mailbox's messages, the newest first, or of the
// ones a search found. A page reads a bounded number of stored items (500
// for a list, 2,000 for a search, expired ones included), so it may hold
// fewer messages than were asked for, or none, and still have a Next.
type MessagePage struct {
	Messages []MessageSummary `json:"messages"`
	// Next is what to ask the following page with (after): the identifier of
	// the last item the page read, found or not. Absent when nothing older
	// is left to list or to search.
	Next string `json:"next,omitempty"`
	// SearchedTo is, for a search, when the oldest message this page looked
	// at arrived; absent when it looked at none.
	SearchedTo time.Time `json:"searched_to,omitzero"`
}

// The parts a message's text can come from (Message.TextFrom).
const (
	// TextFromPlain is the message's text/plain part.
	TextFromPlain = "plain"
	// TextFromHTML is text the enclave took out of its text/html part, for
	// a message with no text/plain part. The HTML itself is shown only
	// through the frame (Message.HTML).
	TextFromHTML = "html"
	// TextFromNone is a message with no text to show.
	TextFromNone = "none"
)

// MessageAttachment is an attachment of a message, as the message names it.
// Index is where it is among the message's attachments, from 0: what it is
// downloaded by.
type MessageAttachment struct {
	Index int    `json:"index"`
	Name  string `json:"name"`
	Type  string `json:"type"`
	Size  int64  `json:"size"`
}

// AuthCheck is the outcome of one check of who sent a message: a DKIM
// signature, with its domain, and "pass" or "fail: <reason>".
type AuthCheck struct {
	Method string `json:"method"`
	Domain string `json:"domain"`
	Result string `json:"result"`
}

// Message is one message, as the inbox shows it: its text always, and what
// the formatted view needs to know of its HTML.
type Message struct {
	ID         string        `json:"id"`
	ReceivedAt time.Time     `json:"received_at"`
	ExpiresAt  time.Time     `json:"expires_at"`
	Size       int           `json:"size"`
	From       []MailAddress `json:"from"`
	To         []MailAddress `json:"to"`
	Cc         []MailAddress `json:"cc"`
	ReplyTo    []MailAddress `json:"reply_to"`
	Subject    string        `json:"subject"`
	// Date is the Date header as the sender wrote it.
	Date string `json:"date"`
	// Text is the message's text, 256 KiB at most (TextTruncated when there
	// was more), from TextFrom.
	Text          string              `json:"text"`
	TextFrom      string              `json:"text_from"`
	TextTruncated bool                `json:"text_truncated"`
	Attachments   []MessageAttachment `json:"attachments"`
	Auth          []AuthCheck         `json:"auth"`
	Confirmation  bool                `json:"confirmation"`
	// Unparsed says the message could not be read as mail: only the raw
	// message can be downloaded.
	Unparsed bool `json:"unparsed"`
	// HTML says whether the message is shown formatted and what was taken
	// out of it. Absent when it has no text/html part (or is unparsed): the
	// app shows the text and no switch.
	HTML *MessageHTML `json:"html,omitempty"`
}

// The states of a message's HTML (MessageHTML.Status).
const (
	// HTMLShown is HTML the frame shows: GET .../messages/{message}/html
	// answers the cleaned document.
	HTMLShown = "shown"
	// HTMLTooLarge is HTML over one of the limits below: the text is shown,
	// and the original can be downloaded.
	HTMLTooLarge = "too_large"
	// HTMLUnreadable is HTML whose charset cannot be decoded, or that the
	// sanitiser could not make into a document that parses back to itself:
	// the text is shown.
	HTMLUnreadable = "unreadable"
	// HTMLUnavailable is HTML the enclave could not render now: no render
	// slot came in time, or the render passed its deadline. The text is
	// shown, with a way to try again.
	HTMLUnavailable = "unavailable"
)

// The limits of showing a message's HTML (ADR 0026, "Showing a message's
// HTML", "Limits", where each has its reason). Past the ones of the part,
// the tokens, the tree and the output the HTML is HTMLTooLarge; past the
// others what is over is left out and the rest is shown. The render budgets
// were checked against what the sanitiser measured in an enclave's size
// (ADR 0026, "Limits").
const (
	// MessageHTMLMaxBytes bounds the HTML part, before and after it is
	// transcoded to UTF-8.
	MessageHTMLMaxBytes = 2 << 20
	// MessageHTMLMaxStartTags bounds the start tags the tokeniser pass
	// counts, before any tree is built.
	MessageHTMLMaxStartTags = 50_000
	// MessageHTMLMaxAttributesPerElement and MessageHTMLMaxAttributes bound
	// the attributes of one element and of the part.
	MessageHTMLMaxAttributesPerElement = 64
	MessageHTMLMaxAttributes           = 200_000
	// MessageHTMLMaxAttributeBytes bounds one attribute's value, except an
	// img src, which the inline image limits bound.
	MessageHTMLMaxAttributeBytes = 8 << 10
	// MessageHTMLMaxTreeBound bounds the tokeniser pass's upper bound of the
	// tree the parser would build (amplification by reconstructed formatting
	// elements included).
	MessageHTMLMaxTreeBound = 200_000
	// MessageHTMLMaxElements and MessageHTMLMaxDepth bound the output's
	// elements and how deep they nest.
	MessageHTMLMaxElements = 50_000
	MessageHTMLMaxDepth    = 256
	// MessageHTMLMaxMarkupBytes bounds the output without its images,
	// counted as it is written.
	MessageHTMLMaxMarkupBytes = 4 << 20
	// MessageHTMLMaxStyleBytes and MessageHTMLMaxStyleAttributeBytes bound
	// the CSS of the <style> blocks together and of one style attribute.
	MessageHTMLMaxStyleBytes          = 256 << 10
	MessageHTMLMaxStyleAttributeBytes = 8 << 10
	// MessageHTMLMaxCSSRules, MessageHTMLMaxCSSDeclarations and
	// MessageHTMLMaxSelectorBytes bound the message's CSS rules, its
	// declarations in all, and one selector.
	MessageHTMLMaxCSSRules        = 5_000
	MessageHTMLMaxCSSDeclarations = 20_000
	MessageHTMLMaxSelectorBytes   = 1 << 10
	// MessageHTMLMaxLinks is how many links are numbered; the rest are text.
	// MessageHTMLMaxURLBytes bounds one link's URL; a longer one is text.
	MessageHTMLMaxLinks    = 1000
	MessageHTMLMaxURLBytes = 4096
	// MessageInlineImagesMax, MessageInlineImageMaxBytes and
	// MessageInlineImagesMaxBytes bound the images that travel in the
	// message (cid: parts and data: URIs), decoded.
	MessageInlineImagesMax      = 50
	MessageInlineImageMaxBytes  = 2 << 20
	MessageInlineImagesMaxBytes = 5 << 20
	// MessageInlineImageMaxSide, MessageInlineImageMaxPixels and
	// MessageInlineImagesMaxPixels bound what an image costs the browser to
	// decode, read from its header without decoding it: a side, one image's
	// pixels (64 MiB at four bytes a pixel), all of a message's (128 MiB).
	MessageInlineImageMaxSide    = 8192
	MessageInlineImageMaxPixels  = 1 << 24
	MessageInlineImagesMaxPixels = 1 << 25
	// MessageHTMLRenders is how many renders run at once in one enclave;
	// MessageHTMLRenderQueue how many may wait, for at most
	// MessageHTMLRenderWait.
	MessageHTMLRenders     = 2
	MessageHTMLRenderQueue = 16
	MessageHTMLRenderWait  = 5 * time.Second
	// MessageHTMLRendersPerAccount and MessageHTMLQueuedPerAccount are one
	// account's share: past it, too_many_requests.
	MessageHTMLRendersPerAccount = 1
	MessageHTMLQueuedPerAccount  = 2
	// MessageHTMLRenderDeadline stops a render that runs longer: the
	// slowest input measured took 0.2 s (ADR 0026, "Limits").
	MessageHTMLRenderDeadline = 2 * time.Second
	// MessageHTMLRenderMemory is the most one render holds at its peak, the
	// heap above where it started, garbage not yet collected included: the
	// largest sample measured is 110.6 MiB on one CPU, where the collector
	// runs late behind a render that allocates 532 MB (ADR 0026, "Limits");
	// 64 MiB until the second review of pull request 5 added the prepared
	// stream and the plain parse of the output after the bounded one.
	MessageHTMLRenderMemory = 128 << 20
)

// MessageHTML is what the app is told of a message's HTML. The HTML itself
// is never in it: the frame loads it from its own route, sanitised on read.
type MessageHTML struct {
	// Status is HTMLShown, HTMLTooLarge or HTMLUnreadable.
	Status string `json:"status"`
	// RemoteImages counts the images the message would have fetched from
	// elsewhere (img, background, CSS url() in image properties), none of
	// which is ever loaded: "3 remote images were not loaded".
	RemoteImages int `json:"remote_images"`
	// RemoteOther counts the other remote references taken out: stylesheets,
	// @import, fonts, frames, objects, media, prefetch hints.
	RemoteOther int `json:"remote_other"`
	// InlineImages counts the images in the message that are shown (PNG,
	// JPEG, GIF or WebP by their bytes, static, within the limits);
	// InlineImagesOmitted the ones that are not, and InlineImagesOmittedBy
	// why, so the app can say it. Remote images are RemoteImages, never
	// omitted ones.
	InlineImages          int                  `json:"inline_images"`
	InlineImagesOmitted   int                  `json:"inline_images_omitted"`
	InlineImagesOmittedBy MessageImagesOmitted `json:"inline_images_omitted_by"`
	// Links counts the links that open the link page, at most
	// MessageHTMLMaxLinks.
	Links int `json:"links"`
}

// MessageImagesOmitted says why images that travel in a message were not
// shown; the three add up to MessageHTML.InlineImagesOmitted.
type MessageImagesOmitted struct {
	// TooLarge is over a limit of bytes, of a side, of pixels, or of how
	// many a message shows.
	TooLarge int `json:"too_large"`
	// Animated is an animated GIF, PNG (APNG) or WebP: none is shown in
	// this version.
	Animated int `json:"animated"`
	// Unsupported is not PNG, JPEG, GIF or WebP by its bytes (SVG
	// included), a cid: that names no part, or a structure that does not
	// read.
	Unsupported int `json:"unsupported"`
}

// MessageLink is where a link of a message's HTML leads, for the page the
// app shows before the person follows it (GET .../links/{link}). The page
// parses URL with the browser's own URL parser, shows and goes where that
// parse says, and offers nothing when its host is not Host.
type MessageLink struct {
	// Link is the link's token as the route names it, "<n>.<tag>": its
	// number in the message and a tag bound to its address
	// (MessageLinkToken), so a link renumbered by another release answers
	// ErrLinkChanged instead of another address.
	Link string `json:"link"`
	// URL is the link's address, http or https, as the server wrote it
	// again: ASCII, its host a DNS name in ASCII (xn-- for other
	// characters, so a look-alike is seen), no userinfo, no default port.
	URL string `json:"url"`
	// Host is its host and, when it is not the scheme's default, ":port",
	// as the WHATWG URL's host attribute writes it.
	Host string `json:"host"`
	// Shown is the host the link's text named when it named another one
	// (the text says one address and the link leads to another); absent
	// otherwise.
	Shown string `json:"shown,omitempty"`
}

// MessagesDelete deletes messages of a mailbox, 100 at most.
type MessagesDelete struct {
	IDs []string `json:"ids"`
}

// MessagesDeleted says how many of them were there and are deleted.
type MessagesDeleted struct {
	Deleted int `json:"deleted"`
}

// MailboxRecord is what the operator's tool and the admin panel show of a
// mailbox: what the enclave vouches for, read from its signed record (the
// retention from its signed settings). Never its address, its label or the
// account at the provider behind it. State is the one the person sees,
// MailboxUnreadable included (then only ID, Account and CreatedAt are set).
type MailboxRecord struct {
	ID             string       `json:"id"`
	Account        string       `json:"account"`
	State          MailboxState `json:"state"`
	CreatedAt      time.Time    `json:"created_at"`
	RetentionDays  int          `json:"retention_days"`
	ReceivingSince time.Time    `json:"receiving_since,omitzero"`
	PausedAt       time.Time    `json:"paused_at,omitzero"`
	// Verified says a provider vouched for the account that forwards here.
	Verified bool `json:"verified"`
}

// MailboxChange answers a pause or a resume: the mailbox's record after it,
// and whether this call changed it. Only a call that changed it told its
// person, and was counted and logged; one that found it paused already, or
// not paused, did none of that (ADR 0026, "Pause and resume").
type MailboxChange struct {
	MailboxRecord
	Changed bool `json:"changed"`
}

// MailboxRecordList is mailboxes as the operator sees them.
type MailboxRecordList struct {
	Mailboxes []MailboxRecord `json:"mailboxes"`
}

// MailboxCounts counts the mailboxes for the admin panel's first page.
type MailboxCounts struct {
	Total int `json:"total"`
}

// The token of a link of a message's HTML: its number, a dot, and a tag of
// MessageLinkTagBytes bytes in unpadded base64url (an HMAC under a key of
// the mailbox, ADR 0026, "The link's token").
const MessageLinkTagBytes = 12

var messageLinkToken = regexp.MustCompile(`^(0|[1-9][0-9]{0,2})\.[A-Za-z0-9_-]{16}$`)

// MessageLinkToken says whether s has the shape of a link's token: a number
// below MessageHTMLMaxLinks without leading zeros, a dot, and 16 base64url
// characters. One that does not is not_found; one that does but no longer
// names the link is ErrLinkChanged.
func MessageLinkToken(s string) bool {
	return messageLinkToken.MatchString(s)
}
