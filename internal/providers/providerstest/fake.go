// Package providerstest is the played side of internal/providers (ADR 0042,
// pull request 0): Fake, one mailbox at a provider of any of the three
// kinds held in memory and read through a strict providers.Adapter; the
// Contract every adapter keeps, which pull requests 4 to 6 run against
// their played servers (gmailtest, graphtest, imaptest) and this package
// runs against Fake; and fakes of IMAPLogin, Tokens and Budget. The sync
// engine (pull request 7) is built against Fake before the adapters merge.
//
// Fake is strict: it fails the test (through its testing.TB) when its
// caller breaks a rule of the seam that no stored state can excuse: a
// Source used by two calls at once, two IMAP sessions of one
// mailbox at once, a malformed occurrence, Evidence for an occurrence of
// another scope, a Limit out of its range, a Raw with no room. A Source
// used after Close answers ErrClosed, as an adapter does.
// What a replayed or stale cursor can cause (a token or a link it did not
// issue for that scope) is answered as a provider answers it, never failed.
//
// Tests only (depguard no-fakes-in-production).
package providerstest

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
)

// Gmail's costs in units (ADR 0042, "Quotas and backoff"), as the fake
// charges them.
const (
	GmailUnitsProfile = 1
	GmailUnitsHistory = 2
	GmailUnitsList    = 5
	GmailUnitsGet     = 20
	GmailUnitsRaw     = 60
)

// The played mailbox's credentials.
const (
	FakeAccessToken = "ya29.fake-access-token" //nolint:gosec // G101: the played provider's token, for tests
	FakeIMAPHost    = "fastmail"
	FakeIMAPUser    = "me@fastmail.test"
	FakeAppPassword = "fake app password"
)

// Graph's folders of a new played mailbox: their ids, by well-known name.
const (
	GraphInbox   = "AQMkInbox"
	GraphArchive = "AQMkArchive"
	GraphJunk    = "AQMkJunk"
	GraphDeleted = "AQMkDeleted"
	GraphSent    = "AQMkSent"
	GraphDrafts  = "AQMkDrafts"
)

// Call is one call the fake answered, as a test reads it back.
type Call struct {
	Method      string // "open", "folders", "baseline", "live", "enumerate", "evidence", "raw"
	Scope       providers.Scope
	From        providers.Position
	Occurrences []providers.Occurrence
}

type message struct {
	raw     []byte
	date    time.Time
	labels  []string // Gmail
	parent  string   // Graph
	history uint64   // Gmail: the record of its last change
	deleted bool
}

type gmailRecord struct {
	id      uint64
	changes []providers.Change
}

type graphFolder struct {
	parent, wellKnown string
	events            []graphEvent
	minSeq            uint64 // a delta token below it is lost (ErrReset)
	gone              bool
}

type graphEvent struct {
	seq     uint64
	id      string
	removed bool
}

type imapFolder struct {
	validity, next uint32
	roles          []string
	msgs           map[uint32]*message
	gone           bool
}

// listing is a page sequence the fake issued a token or link for.
type listing struct {
	scope   string
	changes []providers.Change
	head    providers.Position
	unitIDs []string
}

// Fake is one mailbox at a played provider of Kind. Its methods change the
// provider's state as its owner would; Adapter reads it. Safe for
// concurrent use.
type Fake struct {
	tb   testing.TB
	kind contracts.MailboxKind
	caps providers.Capabilities

	// Before, when set, is called before every call is answered, after its
	// cost was charged and outside the fake's lock: a test pauses there (a
	// barrier) or returns an error that the call then fails with.
	Before func(Call) error

	mu       sync.Mutex
	calls    []Call
	requests int
	sessions int
	active   *source // the IMAP session open now
	seq      uint64  // every change's sequence number (Gmail's historyId)
	next     int     // message and token numbers

	msgs     map[string]*message // Gmail and Graph, by id
	history  []gmailRecord
	minHist  uint64
	folders  map[string]*graphFolder
	imap     map[string]*imapFolder
	validity uint32
	lists    map[string]*listing

	// unanswered: presence checks complete without their result (Unanswer).
	unanswered bool
}

var _ Unanswering = (*Fake)(nil)

// Unanswer makes every presence check complete without its result until
// restore is called: Evidence then answers no fact, as an adapter must of
// a provider that left the result out (Unanswering).
func (f *Fake) Unanswer(testing.TB) (restore func()) {
	f.mu.Lock()
	f.unanswered = true
	f.mu.Unlock()
	return func() {
		f.mu.Lock()
		f.unanswered = false
		f.mu.Unlock()
	}
}

// NewFake is an empty mailbox at a played provider of kind: Graph's with
// its inbox, archive and four excluded well-known folders; IMAP's with
// INBOX, Archive and the four excluded roles. Its capabilities are all true.
func NewFake(tb testing.TB, kind contracts.MailboxKind) *Fake {
	f := &Fake{
		tb: tb, kind: kind, msgs: map[string]*message{}, folders: map[string]*graphFolder{}, imap: map[string]*imapFolder{},
		lists: map[string]*listing{}, validity: 1_700_000_000,
		caps: providers.Capabilities{NotFoundIsEvidence: true, WellKnownIsEvidence: kind == contracts.MailboxOutlook, CondStore: kind == contracts.MailboxIMAP},
	}
	switch kind {
	case contracts.MailboxGmail:
		f.seq = 1000
	case contracts.MailboxOutlook:
		f.folders[GraphInbox] = &graphFolder{}
		f.folders[GraphArchive] = &graphFolder{}
		f.folders[GraphJunk] = &graphFolder{wellKnown: "junkemail"}
		f.folders[GraphDeleted] = &graphFolder{wellKnown: "deleteditems"}
		f.folders[GraphSent] = &graphFolder{wellKnown: "sentitems"}
		f.folders[GraphDrafts] = &graphFolder{wellKnown: "drafts"}
	case contracts.MailboxIMAP:
		for name, role := range map[string]string{"INBOX": "", "Archive": `\Archive`, "Junk": `\Junk`, "Trash": `\Trash`, "Sent": `\Sent`, "Drafts": `\Drafts`} {
			f.addIMAPFolder(name, role)
		}
	default:
		tb.Fatalf("providerstest: no played provider of kind %q", kind)
	}
	return f
}

// SetCapabilities changes what the adapter says its evidence proves (Graph's
// notFoundIsEvidence and wellKnownIsEvidence switched off, T207).
func (f *Fake) SetCapabilities(c providers.Capabilities) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.caps = c
}

// Calls are the calls answered so far, in order.
func (f *Fake) Calls() []Call {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

// Requests counts what the played provider was sent: each request (a
// Graph folder listing counts one, a well-known lookup one each) and each
// IMAP command after the login.
func (f *Fake) Requests() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests
}

// Scope is the scope of the mailbox's included place: Gmail's whole
// mailbox, Graph's inbox, IMAP's INBOX.
func (f *Fake) Scope() providers.Scope {
	switch f.kind {
	case contracts.MailboxOutlook:
		return providers.Scope{Kind: f.kind, Folder: GraphInbox}
	case contracts.MailboxIMAP:
		return providers.Scope{Kind: f.kind, Folder: "INBOX"}
	}
	return providers.Scope{Kind: f.kind}
}

// Credential is the credential that opens the mailbox.
func (f *Fake) Credential() providers.Credential {
	if f.kind == contracts.MailboxIMAP {
		return providers.Credential{Kind: f.kind, IMAP: providers.IMAPAccount{Host: FakeIMAPHost, Username: FakeIMAPUser, AppPassword: providers.NewSecret(FakeAppPassword)}}
	}
	return providers.Credential{Kind: f.kind, AccessToken: providers.NewSecret(FakeAccessToken)}
}

// ---- Changing the provider's state ----

// Add puts raw as new mail in the included place (Gmail INBOX, Graph's
// inbox, IMAP's INBOX), dated date.
func (f *Fake) Add(_ testing.TB, raw []byte, date time.Time) providers.Occurrence {
	switch f.kind {
	case contracts.MailboxOutlook:
		return f.AddTo(GraphInbox, raw, date)
	case contracts.MailboxIMAP:
		return f.AddTo("INBOX", raw, date)
	}
	return f.AddLabelled(raw, date, "INBOX", "UNREAD")
}

// AddExcluded puts raw as new mail in spam (Gmail SPAM, Graph's junk, IMAP's
// Junk).
func (f *Fake) AddExcluded(_ testing.TB, raw []byte, date time.Time) providers.Occurrence {
	switch f.kind {
	case contracts.MailboxOutlook:
		return f.AddTo(GraphJunk, raw, date)
	case contracts.MailboxIMAP:
		return f.AddTo("Junk", raw, date)
	}
	return f.AddLabelled(raw, date, "SPAM")
}

// AddLabelled adds a Gmail message with labels: a messageAdded record.
func (f *Fake) AddLabelled(raw []byte, date time.Time, labels ...string) providers.Occurrence {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.next++
	id := fmt.Sprintf("18c%013x", f.next)
	f.seq++
	f.msgs[id] = &message{raw: slices.Clone(raw), date: date, labels: slices.Clone(labels), history: f.seq}
	o := providers.Occurrence{Kind: contracts.MailboxGmail, ID: id}
	f.history = append(f.history, gmailRecord{id: f.seq, changes: []providers.Change{f.gmailChange(o, providers.ChangeAdded, labels)}})
	return o
}

// Relabel sets a Gmail message's labels: a labelAdded or labelRemoved
// record.
func (f *Fake) Relabel(o providers.Occurrence, labels ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	m := f.msgs[o.ID]
	f.seq++
	m.labels, m.history = slices.Clone(labels), f.seq
	f.history = append(f.history, gmailRecord{id: f.seq, changes: []providers.Change{f.gmailChange(o, providers.ChangeChanged, labels)}})
}

func (f *Fake) gmailChange(o providers.Occurrence, k providers.ChangeKind, labels []string) providers.Change {
	return providers.Change{Occurrence: o, Kind: k, Labels: slices.Clone(labels), Size: providers.UnknownSize, Class: providers.GmailClass(labels)}
}

// AddTo adds a message to a Graph folder by id, or an IMAP folder by name.
func (f *Fake) AddTo(folder string, raw []byte, date time.Time) providers.Occurrence {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.kind == contracts.MailboxIMAP {
		return f.appendIMAP(folder, &message{raw: slices.Clone(raw), date: date})
	}
	f.next++
	id := fmt.Sprintf("AAMkImmutable%06d", f.next)
	f.msgs[id] = &message{raw: slices.Clone(raw), date: date, parent: folder}
	f.graphEvent(folder, id, false)
	return providers.Occurrence{Kind: contracts.MailboxOutlook, ID: id}
}

func (f *Fake) graphEvent(folder, id string, removed bool) {
	f.seq++
	gf := f.folders[folder]
	gf.events = append(gf.events, graphEvent{seq: f.seq, id: id, removed: removed})
}

func (f *Fake) appendIMAP(folder string, m *message) providers.Occurrence {
	fl := f.imap[folder]
	uid := fl.next
	fl.next++
	fl.msgs[uid] = m
	return providers.Occurrence{Kind: contracts.MailboxIMAP, Folder: folder, UIDValidity: fl.validity, UID: uid}
}

// Delete deletes a message for good: Gmail's messageDeleted, Graph's
// @removed in its folder, IMAP's expunge.
func (f *Fake) Delete(_ testing.TB, o providers.Occurrence) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch f.kind {
	case contracts.MailboxGmail:
		m := f.msgs[o.ID]
		f.seq++
		m.deleted, m.history = true, f.seq
		f.history = append(f.history, gmailRecord{id: f.seq, changes: []providers.Change{f.gmailChange(o, providers.ChangeRemoved, nil)}})
	case contracts.MailboxOutlook:
		m := f.msgs[o.ID]
		m.deleted = true
		f.graphEvent(m.parent, o.ID, true)
	case contracts.MailboxIMAP:
		fl := f.imap[o.Folder]
		if fl.validity == o.UIDValidity {
			delete(fl.msgs, o.UID)
		}
	}
}

// Exclude moves a message to spam: Gmail's labels become SPAM; Graph moves
// it to its junk folder (its immutable id kept); IMAP moves it to Junk, a
// new occurrence, the old one expunged.
func (f *Fake) Exclude(tb testing.TB, o providers.Occurrence) providers.Occurrence {
	switch f.kind {
	case contracts.MailboxGmail:
		f.Relabel(o, "SPAM")
		return o
	case contracts.MailboxOutlook:
		f.Move(o, GraphJunk)
		return o
	}
	return f.Move(o, "Junk")
}

// Move moves a message: Graph to a folder by id (an @removed in the old
// folder, an item in the new, the same id); IMAP to a folder by name (an
// expunge and a new UID there, the new occurrence answered).
func (f *Fake) Move(o providers.Occurrence, folder string) providers.Occurrence {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.kind == contracts.MailboxIMAP {
		from := f.imap[o.Folder]
		m := from.msgs[o.UID]
		delete(from.msgs, o.UID)
		return f.appendIMAP(folder, m)
	}
	m := f.msgs[o.ID]
	f.graphEvent(m.parent, o.ID, true)
	m.parent = folder
	f.graphEvent(folder, o.ID, false)
	return o
}

// LosePosition makes the provider lose every position: Gmail's history
// before now (a 404 on it), every Graph delta token (syncStateNotFound),
// every IMAP folder's UIDVALIDITY (a greater one, its messages renumbered).
func (f *Fake) LosePosition(testing.TB) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch f.kind {
	case contracts.MailboxGmail:
		f.seq++
		f.minHist = f.seq
	case contracts.MailboxOutlook:
		f.seq++
		for _, gf := range f.folders {
			gf.minSeq = f.seq
		}
	case contracts.MailboxIMAP:
		for _, fl := range f.imap {
			f.revalidate(fl)
		}
	}
}

// ExpireFolder makes one Graph folder's delta tokens unknown
// (syncStateNotFound), the other folders' kept: a reset of that folder alone.
func (f *Fake) ExpireFolder(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seq++
	f.folders[id].minSeq = f.seq
}

// Revalidate gives one IMAP folder a greater UIDVALIDITY, its messages
// renumbered: a folder made again under its name, the others unchanged.
func (f *Fake) Revalidate(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.revalidate(f.imap[name])
}

func (f *Fake) revalidate(fl *imapFolder) {
	f.validity++
	msgs := fl.msgs
	fl.validity, fl.next, fl.msgs = f.validity, 1, map[uint32]*message{}
	for _, uid := range sortedUIDs(msgs) {
		fl.msgs[fl.next] = msgs[uid]
		fl.next++
	}
}

// AddFolder adds a Graph folder under parent (its id answered), or an IMAP
// folder with a role ("" for none).
func (f *Fake) AddFolder(nameOrParent, role string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.kind == contracts.MailboxIMAP {
		f.addIMAPFolder(nameOrParent, role)
		return nameOrParent
	}
	f.next++
	id := fmt.Sprintf("AQMkFolder%04d", f.next)
	f.folders[id] = &graphFolder{parent: nameOrParent}
	return id
}

func (f *Fake) addIMAPFolder(name, role string) {
	f.validity++
	var roles []string
	if role != "" {
		roles = []string{role}
	}
	f.imap[name] = &imapFolder{validity: f.validity, next: 1, roles: roles, msgs: map[uint32]*message{}}
}

// DeleteFolder deletes a Graph folder or an IMAP folder for good: EXAMINE
// of it answers NO [NONEXISTENT] from then on.
func (f *Fake) DeleteFolder(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.kind == contracts.MailboxIMAP {
		f.imap[id].gone = true
		return
	}
	f.folders[id].gone = true
	for mid, m := range f.msgs {
		if m.parent == id && !m.deleted {
			m.deleted = true
			f.graphEvent(id, mid, true)
		}
	}
}

// MoveFolder reparents a Graph folder.
func (f *Fake) MoveFolder(id, parent string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.folders[id].parent = parent
}

// ---- The adapter ----

// Adapter reads the fake.
func (f *Fake) Adapter() providers.Adapter { return adapter{f} }

type adapter struct{ f *Fake }

func (a adapter) Kind() contracts.MailboxKind { return a.f.kind }

func (a adapter) Capabilities() providers.Capabilities {
	a.f.mu.Lock()
	defer a.f.mu.Unlock()
	return a.f.caps
}

func (a adapter) Open(ctx context.Context, c providers.Credential, b providers.Budget) (providers.Source, error) {
	f := a.f
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if c.Kind != f.kind {
		f.tb.Errorf("providerstest: a %s credential opens a %s mailbox", c.Kind, f.kind)
		return nil, providers.ErrInvalid
	}
	if f.kind == contracts.MailboxIMAP {
		// A session whose opening context ended is closed, whether or not
		// its AfterFunc has run yet.
		f.mu.Lock()
		prev := f.active
		f.mu.Unlock()
		if prev != nil && prev.ctx.Err() != nil {
			_ = prev.Close()
		}
		if err := b.Charge(ctx, 1); err != nil {
			return nil, err
		}
		f.mu.Lock()
		f.requests++
		if c.IMAP.Host != FakeIMAPHost || c.IMAP.Username != FakeIMAPUser || c.IMAP.AppPassword.Reveal() != FakeAppPassword {
			f.mu.Unlock()
			return nil, providers.ErrAuthenticationFailed
		}
		if f.sessions > 0 {
			f.mu.Unlock()
			f.tb.Errorf("providerstest: two IMAP sessions of one mailbox at once")
			return nil, providers.ErrUnavailable
		}
		f.sessions++
		f.calls = append(f.calls, Call{Method: "open"})
		s := &source{f: f, budget: b, ctx: ctx}
		f.active = s
		f.mu.Unlock()
		return opened(s), nil
	} else if c.AccessToken.Reveal() != FakeAccessToken {
		// Nothing is sent at Open; the first request is refused.
		return opened(&source{f: f, budget: b, ctx: ctx, refused: true}), nil
	}
	return opened(&source{f: f, budget: b, ctx: ctx}), nil
}

// opened ties a session to the context it was opened with: once that
// context ends the session is closed (once; Close after it does nothing),
// as an adapter's is, so the next step can open another.
func opened(s *source) *source {
	s.stop = context.AfterFunc(s.ctx, func() { _ = s.Close() })
	return s
}

type source struct {
	f       *Fake
	budget  providers.Budget
	ctx     context.Context
	refused bool

	stop func() bool

	mu     sync.Mutex
	busy   bool
	closed bool
}

// begin admits one call: the session open, its context and the call's
// alive, no other call running, the cost charged, then Before.
func (s *source) begin(ctx context.Context, cost int, c Call) (func(), error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, providers.ErrClosed
	}
	if s.busy {
		s.mu.Unlock()
		s.f.tb.Errorf("providerstest: %s while another call runs", c.Method)
		return nil, providers.ErrInvalid
	}
	s.busy = true
	s.mu.Unlock()
	done := func() {
		s.mu.Lock()
		s.busy = false
		s.mu.Unlock()
	}
	fail := func(err error) (func(), error) { done(); return nil, err }
	if err := s.ctx.Err(); err != nil {
		return fail(err)
	}
	if err := ctx.Err(); err != nil {
		return fail(err)
	}
	if cost > 0 {
		if err := s.budget.Charge(ctx, cost); err != nil {
			return fail(err)
		}
	}
	if s.f.Before != nil {
		if err := s.f.Before(c); err != nil {
			return fail(err)
		}
	}
	if err := ctx.Err(); err != nil {
		return fail(err)
	}
	// Closed during the charge or Before: nothing is sent, and the call
	// answers ErrClosed (review of #304, finding 5).
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return fail(providers.ErrClosed)
	}
	s.f.mu.Lock()
	s.f.calls = append(s.f.calls, c)
	if cost > 0 {
		s.f.requests++
	}
	s.f.mu.Unlock()
	if s.refused {
		return fail(providers.ErrUnauthorized)
	}
	return done, nil
}

func (s *source) Close() error {
	if s.stop != nil {
		s.stop()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closed && s.f.kind == contracts.MailboxIMAP {
		s.f.mu.Lock()
		s.f.sessions--
		if s.f.active == s {
			s.f.active = nil
		}
		s.f.mu.Unlock()
	}
	s.closed = true
	return nil
}

func (s *source) checkScope(sc providers.Scope) error {
	if sc.Kind != s.f.kind || (s.f.kind == contracts.MailboxGmail) != (sc.Folder == "") {
		s.f.tb.Errorf("providerstest: scope %+v of a %s mailbox", sc, s.f.kind)
		return providers.ErrInvalid
	}
	return nil
}

func (s *source) Folders(ctx context.Context) (providers.FolderList, error) {
	cost := 1
	switch s.f.kind {
	case contracts.MailboxGmail:
		cost = 0
	case contracts.MailboxOutlook:
		cost = 1 + len(providers.GraphExcludedWellKnown)
	}
	done, err := s.begin(ctx, cost, Call{Method: "folders"})
	if err != nil {
		return providers.FolderList{}, err
	}
	defer done()
	f := s.f
	f.mu.Lock()
	defer f.mu.Unlock()
	l := providers.FolderList{Complete: true}
	switch f.kind {
	case contracts.MailboxOutlook:
		for _, id := range sortedKeys(f.folders) {
			gf := f.folders[id]
			if gf.gone {
				continue
			}
			l.Folders = append(l.Folders, providers.Folder{ID: id, Parent: gf.parent, WellKnown: gf.wellKnown, Class: f.graphClass(id)})
		}
		f.requests += len(providers.GraphExcludedWellKnown) // the lookups, charged above
	case contracts.MailboxIMAP:
		for _, name := range sortedKeys(f.imap) {
			fl := f.imap[name]
			if fl.gone {
				continue
			}
			l.Folders = append(l.Folders, providers.Folder{ID: name, Delimiter: "/", Roles: slices.Clone(fl.roles), Class: f.imapClass(name)})
		}
	}
	if len(l.Folders) > providers.MaxFolders {
		l.Folders, l.Complete = l.Folders[:providers.MaxFolders], false
	}
	return l, nil
}

// graphClass walks a folder's ancestry: excluded under an excluded
// well-known folder, unknown when a parent is not there, included at the
// root.
func (f *Fake) graphClass(id string) providers.Class {
	for depth := 0; depth <= providers.MaxFolderDepth; depth++ {
		gf, ok := f.folders[id]
		if !ok || gf.gone {
			return providers.ClassUnknown
		}
		if gf.wellKnown != "" {
			return providers.ClassExcluded
		}
		if gf.parent == "" {
			return providers.ClassIncluded
		}
		id = gf.parent
	}
	return providers.ClassUnknown
}

func (f *Fake) imapClass(name string) providers.Class {
	for n, fl := range f.imap {
		if n != name && !strings.HasPrefix(name, n+"/") {
			continue
		}
		for _, r := range fl.roles {
			if slices.Contains(providers.IMAPExcludedRoles, r) {
				return providers.ClassExcluded
			}
			if n == name && slices.Contains(providers.IMAPNotReadRoles, r) {
				return providers.ClassNotRead
			}
		}
	}
	return providers.ClassIncluded
}

func (s *source) Baseline(ctx context.Context, sc providers.Scope) (providers.Position, error) {
	if err := s.checkScope(sc); err != nil {
		return providers.Position{}, err
	}
	cost := map[contracts.MailboxKind]int{contracts.MailboxGmail: GmailUnitsProfile, contracts.MailboxOutlook: 0, contracts.MailboxIMAP: 1}[s.f.kind]
	done, err := s.begin(ctx, cost, Call{Method: "baseline", Scope: sc})
	if err != nil {
		return providers.Position{}, err
	}
	defer done()
	f := s.f
	f.mu.Lock()
	defer f.mu.Unlock()
	switch f.kind {
	case contracts.MailboxGmail:
		return providers.Position{HistoryID: f.seq}, nil
	case contracts.MailboxIMAP:
		fl, ok := f.imap[sc.Folder]
		if !ok || fl.gone {
			return providers.Position{}, providers.ErrNotFound
		}
		return providers.Position{UIDValidity: fl.validity, UIDNext: fl.next, ModSeq: f.seq}, nil
	}
	return providers.Position{}, nil
}

func (s *source) checkLimit(limit, most int) error {
	if limit < 1 || limit > most {
		s.f.tb.Errorf("providerstest: a page's limit %d out of 1 to %d", limit, most)
		return providers.ErrInvalid
	}
	return nil
}

func (s *source) Live(ctx context.Context, r providers.LiveRequest) (providers.Page, error) {
	if err := s.checkScope(r.Scope); err != nil {
		return providers.Page{}, err
	}
	switch s.f.kind {
	case contracts.MailboxGmail:
		if err := s.checkLimit(r.Limit, providers.GmailHistoryMax); err != nil {
			return providers.Page{}, err
		}
	case contracts.MailboxIMAP:
		if err := s.checkLimit(r.Limit, providers.IMAPSlice); err != nil {
			return providers.Page{}, err
		}
	}
	cost := 1
	if s.f.kind == contracts.MailboxGmail {
		cost = GmailUnitsHistory
	}
	done, err := s.begin(ctx, cost, Call{Method: "live", Scope: r.Scope, From: r.From})
	if err != nil {
		return providers.Page{}, err
	}
	defer done()
	f := s.f
	f.mu.Lock()
	defer f.mu.Unlock()
	switch f.kind {
	case contracts.MailboxGmail:
		return f.gmailHistory(r)
	case contracts.MailboxOutlook:
		return f.graphDelta(r.Scope.Folder, r.From, true)
	}
	return f.imapSlice(r.Scope.Folder, r.From, 0, r.Limit, true)
}

func (f *Fake) gmailHistory(r providers.LiveRequest) (providers.Page, error) {
	if r.From.HistoryID < f.minHist {
		return providers.Page{}, providers.ErrReset
	}
	key := "h" + strconv.FormatUint(r.From.HistoryID, 10)
	offset := 0
	if r.From.PageToken != "" {
		var ok bool
		if key, offset, ok = f.token(r.From.PageToken, "gmail"); !ok {
			return providers.Page{}, providers.ErrInvalid
		}
	} else {
		l := &listing{scope: "gmail", head: providers.Position{HistoryID: f.seq}}
		for _, rec := range f.history {
			if rec.id > r.From.HistoryID {
				l.changes = append(l.changes, rec.changes...)
				l.unitIDs = append(l.unitIDs, strconv.FormatUint(rec.id, 10))
			}
		}
		f.next++
		key = key + "." + strconv.Itoa(f.next)
		f.lists[key] = l
	}
	l := f.lists[key]
	// One unit a record; a record here holds one change.
	end := min(offset+r.Limit, len(l.changes))
	p := providers.Page{}
	for i := offset; i < end; i++ {
		p.Units = append(p.Units, providers.Unit{ID: l.unitIDs[i], Changes: []providers.Change{l.changes[i]}})
	}
	if end == len(l.changes) {
		p.Done, p.Head = true, l.head
	} else {
		p.Next = providers.Position{HistoryID: r.From.HistoryID, PageToken: key + "~" + strconv.Itoa(end)}
	}
	return p, nil
}

// token reads a page token or a link's skip token the fake issued for
// scope: its listing's key and the offset.
func (f *Fake) token(tok, scope string) (string, int, bool) {
	key, off, ok := strings.Cut(tok, "~")
	n, err := strconv.Atoi(off)
	l, found := f.lists[key]
	if !ok || err != nil || !found || l.scope != scope || n < 0 || n > len(l.changes) {
		return "", 0, false
	}
	return key, n, true
}

const graphBase = "https://graph.microsoft.com/v1.0/me/mailFolders('"

func graphLink(folder, param, tok string) string {
	return graphBase + folder + "')/messages/delta?$" + param + "=" + tok
}

func (f *Fake) graphDelta(folder string, from providers.Position, live bool) (providers.Page, error) {
	gf, ok := f.folders[folder]
	if !ok || gf.gone {
		return providers.Page{}, providers.ErrNotFound
	}
	var key string
	offset := 0
	switch {
	case from.Link == "":
		// A new unfiltered round: what the folder holds now.
		l := &listing{scope: folder, head: providers.Position{Link: graphLink(folder, "deltatoken", strconv.FormatUint(f.seq, 10))}}
		for _, id := range sortedKeys(f.msgs) {
			if m := f.msgs[id]; m.parent == folder && !m.deleted {
				l.changes = append(l.changes, f.graphItem(id, m, providers.ChangeAdded))
			}
		}
		f.next++
		key = "r" + strconv.Itoa(f.next)
		f.lists[key] = l
	case strings.HasPrefix(from.Link, graphBase+folder+"')/messages/delta?$deltatoken="):
		since, err := strconv.ParseUint(strings.TrimPrefix(from.Link, graphBase+folder+"')/messages/delta?$deltatoken="), 10, 64)
		if err != nil || since > f.seq {
			return providers.Page{}, providers.ErrContinuationRefused
		}
		if since < gf.minSeq {
			return providers.Page{}, providers.ErrReset
		}
		l := &listing{scope: folder, head: providers.Position{Link: graphLink(folder, "deltatoken", strconv.FormatUint(f.seq, 10))}}
		latest := map[string]graphEvent{}
		var order []string
		for _, e := range gf.events {
			if e.seq > since {
				if _, ok := latest[e.id]; !ok {
					order = append(order, e.id)
				}
				latest[e.id] = e
			}
		}
		for _, id := range order {
			e, m := latest[id], f.msgs[id]
			if e.removed || m.parent != folder || m.deleted {
				l.changes = append(l.changes, providers.Change{Occurrence: providers.Occurrence{Kind: contracts.MailboxOutlook, ID: id}, Kind: providers.ChangeRemoved, Size: providers.UnknownSize})
				continue
			}
			kind := providers.ChangeChanged
			if !live {
				kind = providers.ChangeAdded
			}
			l.changes = append(l.changes, f.graphItem(id, m, kind))
		}
		f.next++
		key = "d" + strconv.Itoa(f.next)
		f.lists[key] = l
	case strings.HasPrefix(from.Link, graphBase+folder+"')/messages/delta?$skiptoken="):
		var ok bool
		if key, offset, ok = f.token(strings.TrimPrefix(from.Link, graphBase+folder+"')/messages/delta?$skiptoken="), folder); !ok {
			return providers.Page{}, providers.ErrContinuationRefused
		}
	default:
		return providers.Page{}, providers.ErrContinuationRefused
	}
	l := f.lists[key]
	end := min(offset+providers.GraphPageSize, len(l.changes))
	p := providers.Page{Units: []providers.Unit{{ID: from.Link, Changes: slices.Clone(l.changes[offset:end])}}}
	if end == len(l.changes) {
		p.Done, p.Head = true, l.head
	} else {
		p.Next = providers.Position{Link: graphLink(folder, "skiptoken", key+"~"+strconv.Itoa(end))}
	}
	return p, nil
}

func (f *Fake) graphItem(id string, m *message, kind providers.ChangeKind) providers.Change {
	return providers.Change{Occurrence: providers.Occurrence{Kind: contracts.MailboxOutlook, ID: id}, Kind: kind, Parent: m.parent, Date: m.date, Size: providers.UnknownSize}
}

// imapSlice answers one slice of UIDs from from.UIDNext: the live stream up
// to the folder's UIDNEXT, or an enumeration below below (0: every UID).
func (f *Fake) imapSlice(name string, from providers.Position, below uint32, limit int, live bool) (providers.Page, error) {
	fl, ok := f.imap[name]
	if !ok || fl.gone {
		return providers.Page{}, providers.ErrNotFound
	}
	if from.UIDValidity != fl.validity {
		return providers.Page{}, providers.ErrReset
	}
	first := max(from.UIDNext, 1)
	end := fl.next
	if !live && below != 0 {
		end = min(end, below)
	}
	head := providers.Position{UIDValidity: fl.validity, UIDNext: fl.next, ModSeq: f.seq}
	if first >= end {
		return providers.Page{Done: true, Head: head, Next: providers.Position{UIDValidity: fl.validity, UIDNext: first}}, nil
	}
	last := min(first+uint32(limit)-1, end-1) //nolint:gosec // G115: limit is 1 to IMAPSlice (checkLimit)
	u := providers.Unit{ID: fmt.Sprintf("%d:%d:%d", fl.validity, first, last)}
	for uid := first; uid <= last; uid++ {
		if m, ok := fl.msgs[uid]; ok {
			u.Changes = append(u.Changes, providers.Change{
				Occurrence: providers.Occurrence{Kind: contracts.MailboxIMAP, Folder: name, UIDValidity: fl.validity, UID: uid},
				Kind:       providers.ChangeAdded, Date: m.date, Size: int64(len(m.raw)), Class: f.imapClass(name),
			})
		}
	}
	p := providers.Page{Units: []providers.Unit{u}, Next: providers.Position{UIDValidity: fl.validity, UIDNext: last + 1}}
	if last+1 >= end {
		p.Done, p.Head = true, head
	}
	return p, nil
}

func (s *source) Enumerate(ctx context.Context, r providers.EnumerateRequest) (providers.Page, error) {
	if err := s.checkScope(r.Scope); err != nil {
		return providers.Page{}, err
	}
	most := map[contracts.MailboxKind]int{contracts.MailboxGmail: providers.GmailHistoryMax, contracts.MailboxOutlook: providers.GraphPageSize, contracts.MailboxIMAP: providers.IMAPSlice}[s.f.kind]
	if s.f.kind != contracts.MailboxOutlook {
		if err := s.checkLimit(r.Limit, most); err != nil {
			return providers.Page{}, err
		}
	}
	cost := 1
	if s.f.kind == contracts.MailboxGmail {
		cost = GmailUnitsList
	}
	done, err := s.begin(ctx, cost, Call{Method: "enumerate", Scope: r.Scope, From: r.From})
	if err != nil {
		return providers.Page{}, err
	}
	defer done()
	f := s.f
	f.mu.Lock()
	defer f.mu.Unlock()
	switch f.kind {
	case contracts.MailboxOutlook:
		return f.graphDelta(r.Scope.Folder, r.From, false)
	case contracts.MailboxIMAP:
		return f.imapSlice(r.Scope.Folder, r.From, r.Below, r.Limit, false)
	}
	key, offset := "", 0
	if r.From.PageToken != "" {
		var ok bool
		if key, offset, ok = f.token(r.From.PageToken, "gmail-list"); !ok {
			return providers.Page{}, providers.ErrInvalid
		}
	} else {
		l := &listing{scope: "gmail-list"}
		ids := sortedKeys(f.msgs)
		slices.Reverse(ids)
		for _, id := range ids {
			m := f.msgs[id]
			if m.deleted || slices.Contains(m.labels, "SPAM") || slices.Contains(m.labels, "TRASH") || m.date.Before(r.After) {
				continue
			}
			l.changes = append(l.changes, providers.Change{Occurrence: providers.Occurrence{Kind: contracts.MailboxGmail, ID: id}, Kind: providers.ChangeAdded, Size: providers.UnknownSize})
		}
		f.next++
		key = "l" + strconv.Itoa(f.next)
		f.lists[key] = l
	}
	l := f.lists[key]
	end := min(offset+r.Limit, len(l.changes))
	p := providers.Page{Units: []providers.Unit{{ID: r.From.PageToken, Changes: slices.Clone(l.changes[offset:end])}}}
	if end == len(l.changes) {
		p.Done = true
	} else {
		p.Next = providers.Position{PageToken: key + "~" + strconv.Itoa(end)}
	}
	return p, nil
}

func (s *source) Evidence(ctx context.Context, sc providers.Scope, occs []providers.Occurrence) ([]providers.Evidence, error) {
	if err := s.checkScope(sc); err != nil {
		return nil, err
	}
	for _, o := range occs {
		if o.Check() != nil || o.Kind != s.f.kind || (o.Kind == contracts.MailboxIMAP && o.Folder != sc.Folder) {
			s.f.tb.Errorf("providerstest: evidence for %+v in scope %+v", o, sc)
			return nil, providers.ErrInvalid
		}
	}
	cost := len(occs)
	switch s.f.kind {
	case contracts.MailboxGmail:
		cost = GmailUnitsGet * len(occs)
	case contracts.MailboxIMAP:
		cost = 1 + (len(occs)+providers.IMAPSearchUIDs-1)/providers.IMAPSearchUIDs
	}
	done, err := s.begin(ctx, cost, Call{Method: "evidence", Scope: sc, Occurrences: slices.Clone(occs)})
	if err != nil {
		return nil, err
	}
	defer done()
	f := s.f
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]providers.Evidence, 0, len(occs))
	for _, o := range occs {
		e := providers.Evidence{Occurrence: o}
		switch f.kind {
		case contracts.MailboxGmail:
			if m, ok := f.msgs[o.ID]; !ok || m.deleted {
				e.Fact, e.Proof = providers.FactNotFound, providers.ProofNotFound
			} else {
				e.Fact, e.Labels, e.Class = providers.FactPresent, slices.Clone(m.labels), providers.GmailClass(m.labels)
			}
		case contracts.MailboxOutlook:
			if m, ok := f.msgs[o.ID]; !ok || m.deleted {
				e.Fact, e.Proof = providers.FactNotFound, providers.ProofNotFound
			} else {
				e.Fact, e.Parent = providers.FactPresent, m.parent
			}
		case contracts.MailboxIMAP:
			fl, ok := f.imap[o.Folder]
			switch {
			case !ok || fl.gone:
				e.Fact, e.Proof = providers.FactNotFound, providers.ProofNonexistent
			case fl.validity > o.UIDValidity:
				e.Fact, e.Proof, e.UIDValidity = providers.FactNotFound, providers.ProofGreaterValidity, fl.validity
			case fl.validity < o.UIDValidity:
				e.Proof = providers.ReasonValidityDecreased
			case fl.msgs[o.UID] == nil:
				e.Fact, e.Proof = providers.FactNotFound, providers.ProofAbsent
			default:
				e.Fact, e.Class = providers.FactPresent, f.imapClass(o.Folder)
			}
		}
		if f.unanswered {
			e = providers.Evidence{Occurrence: o}
		}
		out = append(out, e)
	}
	return out, nil
}

func (s *source) Raw(ctx context.Context, o providers.Occurrence, buf []byte) (providers.Fetched, error) {
	if o.Check() != nil || o.Kind != s.f.kind {
		s.f.tb.Errorf("providerstest: Raw of %+v from a %s mailbox", o, s.f.kind)
		return providers.Fetched{}, providers.ErrInvalid
	}
	if len(buf) == 0 {
		s.f.tb.Errorf("providerstest: Raw with no room")
		return providers.Fetched{}, providers.ErrInvalid
	}
	cost := 1
	if s.f.kind == contracts.MailboxGmail {
		cost = GmailUnitsRaw
	}
	done, err := s.begin(ctx, cost, Call{Method: "raw", Occurrences: []providers.Occurrence{o}})
	if err != nil {
		return providers.Fetched{}, err
	}
	defer done()
	f := s.f
	f.mu.Lock()
	defer f.mu.Unlock()
	var m *message
	fetched := providers.Fetched{}
	switch f.kind {
	case contracts.MailboxIMAP:
		fl := f.imap[o.Folder]
		if fl != nil && !fl.gone && fl.validity == o.UIDValidity {
			m = fl.msgs[o.UID]
		}
		if m != nil {
			fetched.Class, fetched.Date = f.imapClass(o.Folder), m.date
		}
	default:
		if mm, ok := f.msgs[o.ID]; ok && !mm.deleted {
			m = mm
		}
		if m != nil && f.kind == contracts.MailboxGmail {
			fetched.Labels, fetched.Class, fetched.Date, fetched.HistoryID = slices.Clone(m.labels), providers.GmailClass(m.labels), m.date, m.history
		}
	}
	if m == nil {
		return providers.Fetched{}, providers.ErrNotFound
	}
	if len(m.raw) > len(buf) || len(m.raw) > providers.MaxMessageBytes {
		return providers.Fetched{}, providers.ErrTooLarge
	}
	n := copy(buf, m.raw)
	fetched.Body = buf[:n:n]
	return fetched, nil
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func sortedUIDs(m map[uint32]*message) []uint32 {
	uids := make([]uint32, 0, len(m))
	for k := range m {
		uids = append(uids, k)
	}
	slices.Sort(uids)
	return uids
}

// Message is a small well-formed message for a test, whose body names n.
func Message(n int) []byte {
	var b bytes.Buffer
	fmt.Fprintf(&b, "From: sender%d@example.org\r\nTo: me@example.org\r\nSubject: message %d\r\nMessage-ID: <m%d@example.org>\r\n\r\nbody %d\r\n", n, n, n, n)
	return b.Bytes()
}
