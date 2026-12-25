package mailboxes

// The floor of ADR 0042 (pull request 1): a provider mailbox made by ADR
// 0026's creation without an address, its grant, and what the poller asks of
// the mailboxes service to store and mirror its messages (Importer). The
// poller itself is internal/services/providersync's.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/domain"
	"github.com/permaily-org/permaily/internal/envelope"
	"github.com/permaily-org/permaily/internal/inbox"
	"github.com/permaily-org/permaily/internal/msgauth"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/store"
)

var (
	_ Provisioner = (*Service)(nil)
	_ GrantStore  = (*Service)(nil)
	_ Importer    = importer{}
)

// importer is the Service as the poller's Importer: its own List is the
// person's list of mailboxes, so the claims' List is on this.
type importer struct{ *Service }

// Importer is the Service's Importer (ADR 0042, pull request 1), for the
// poller (providersync).
func (s *Service) Importer() Importer { return importer{s} }

// More failures of the provider seam (pull request 1, additive). Use
// errors.Is.
var (
	// ErrProviderOff: the image has the mailbox's kind switched off
	// (providers.open false, or Outlook while providers.outlook_open is
	// false): no step starts and the grant is never opened, but the
	// mailbox has not ended, so the poller keeps its schedule (ADR 0042,
	// T198).
	ErrProviderOff = errors.New("mailboxes: the image does not read this kind of mailbox")
	// ErrImportBusy: no room for another raw import in this enclave within
	// ImportWait (ADR 0042, "Memory"): the step ends busy, nothing written.
	ErrImportBusy = errors.New("mailboxes: no room for another import now")
)

// The bounds of a raw import (ADR 0042, "Memory"), providersync's values:
// at most ImportsAtOnce imports hold their class's ImportBytes at once in an
// enclave, from before the body is read (the poller's reservation) until
// Store returns; Import itself waits at most ImportWait for its slot, so
// whatever the poller does, no more than that run the seal, the parse and
// DKIM at once.
const (
	ImportsAtOnce = 2
	ImportBytes   = 73 << 20
	ImportWait    = 10 * time.Second
	// ClaimLifeAfterCopy is how long a provider claim outlives its copy's
	// expiry, so a message held is never copied twice (ADR 0042, "Storing").
	ClaimLifeAfterCopy = 24 * time.Hour
)

// ---- provisioning (ADR 0042, "Provisioning") ----

// errProvisioning is a NewProvider or a Reconnection outside its shape.
var errProvisioning = errors.New("mailboxes: a provider connection outside its shape")

// ConnectProvider implements Provisioner.
func (s *Service) ConnectProvider(ctx context.Context, c Caller, n NewProvider) (contracts.Mailbox, error) {
	if !n.Kind.FromProvider() || !s.kindOpen(n.Kind) {
		return contracts.Mailbox{}, contracts.ErrProvidersClosed
	}
	st, err := s.standing(ctx, c.Account)
	if err != nil {
		return contracts.Mailbox{}, err
	}
	if err := refuse(st); err != nil {
		return contracts.Mailbox{}, err
	}
	if !domain.MailboxLabel(n.Label) {
		return contracts.Mailbox{}, contracts.ErrInvalidLabel
	}
	if !slices.Contains(contracts.ProviderHistoryDays, n.HistoryDays) || n.HistoryDays > contracts.MailboxRetentionDefault {
		return contracts.Mailbox{}, contracts.ErrInvalidHistory
	}
	g := n.Grant
	g.Kind, g.Subject, g.State, g.BrokenAt, g.BreakID, g.BrokenWhy, g.Noticed, g.Reconnects, g.Version = n.Kind, n.Subject, GrantOK, time.Time{}, "", "", false, nil, 0
	if g.GrantedAt.IsZero() {
		g.GrantedAt = s.now()
	}
	if n.Subject.Kind != n.Kind || n.Subject.Check() != nil || g.Check() != nil || n.Standing == nil ||
		(n.Kind == contracts.MailboxGmail) != (n.Baseline != nil) || len(n.Display) > 320 || !utf8Printable(n.Display) {
		return contracts.Mailbox{}, errProvisioning
	}
	for range maxTries {
		// 1. ADR 0026's steps 1 to 3: the list at its version, the five and
		// the ten, then the reservation.
		list, at, err := s.loadList(ctx, c.Account)
		if errors.Is(err, store.ErrNotFound) {
			err = s.createList(ctx, &listDoc{Account: c.Account, State: listOpen})
			if err != nil && !errors.Is(err, store.ErrExists) {
				return contracts.Mailbox{}, err
			}
			continue
		}
		if err != nil {
			return contracts.Mailbox{}, err
		}
		if list.State != listOpen {
			return contracts.Mailbox{}, contracts.ErrAccountClosing
		}
		slots, _, err := s.settle(ctx, list)
		if err != nil {
			return contracts.Mailbox{}, err
		}
		now := s.now()
		recent := 0
		for _, t := range list.Made {
			if now.Sub(t) < Period {
				recent++
			}
		}
		if recent >= MaxMadePerPeriod {
			return contracts.Mailbox{}, contracts.ErrTooManyRequests
		}
		if len(slots) >= MaxMailboxes {
			return contracts.Mailbox{}, contracts.ErrTooManyMailboxes
		}
		// One provider account, one mailbox per account: best effort, from
		// the account's other provider mailboxes, read while the list is
		// settled (ADR 0042, choice 3).
		if inUse, err := s.subjectInUse(ctx, slots, n.Subject); err != nil {
			return contracts.Mailbox{}, err
		} else if inUse {
			return contracts.Mailbox{}, contracts.ErrProviderAccountInUse
		}
		id := newMailboxID()
		next := *list
		next.Mailboxes = append(entries(slots), listEntry{ID: id, AddedAt: now.Truncate(time.Second)})
		next.Made = append(slices.Clone(list.Made), now)
		if len(next.Made) > MaxMadePerPeriod {
			next.Made = next.Made[len(next.Made)-MaxMadePerPeriod:]
		}
		if err := s.putList(ctx, &next, at); errors.Is(err, store.ErrChanged) {
			continue
		} else if err != nil {
			return contracts.Mailbox{}, err
		}
		return s.makeProvider(ctx, c, id, n, g)
	}
	return contracts.Mailbox{}, errors.New("mailboxes: an account's list keeps changing")
}

// utf8Printable says a display address holds no control character.
func utf8Printable(v string) bool {
	for _, r := range v {
		if r < 0x20 || r == 0x7f || r == '\uFFFD' {
			return false
		}
	}
	return true
}

// subjectInUse says whether another live provider mailbox of the slots reads
// the same provider account.
func (s *Service) subjectInUse(ctx context.Context, slots []slot, subject providers.Subject) (bool, error) {
	for _, sl := range slots {
		if sl.l.state != stActive || sl.l.doc.kind() != subject.Kind {
			continue
		}
		key, err := s.mailboxKey(ctx, sl.l)
		if err != nil {
			return false, err
		}
		p, err := s.private(key, sl.l)
		if err != nil {
			return false, err
		}
		if p.Subject == subject.Canonical() {
			return true, nil
		}
	}
	return false, nil
}

// makeProvider does the rest of a provider mailbox's creation, its
// identifier reserved: no address and no pointer (ADR 0026's step 4
// skipped), Gmail's baseline, the trip's standing and the account's read
// again, then the record with CreateNew (the commit), the settings, the
// index entry and the notice, then the grant and the schedule. A failure
// before the commit gives the reservation up; one after it leaves an active
// mailbox that shows "Connect again" until its grant is written (T64).
func (s *Service) makeProvider(ctx context.Context, c Caller, id string, n NewProvider, g Grant) (contracts.Mailbox, error) {
	fail := func(err error) (contracts.Mailbox, error) {
		s.giveUp(ctx, c.Account, id)
		return contracts.Mailbox{}, err
	}
	var baseline uint64
	if n.Baseline != nil {
		b, err := n.Baseline(ctx)
		if err != nil || b == 0 {
			return fail(errors.Join(contracts.ErrConnectFailed, err))
		}
		baseline = b
	}
	if err := n.Standing(ctx); err != nil {
		return fail(err)
	}
	if st, err := s.standing(ctx, c.Account); err != nil || refuse(st) != nil {
		return fail(errors.Join(contracts.ErrConnectFailed, err))
	}
	connected := s.now().Truncate(time.Second)
	dk, err := s.cfg.Keys.NewDataKey(ctx, keyContext(id))
	if err != nil {
		return fail(err)
	}
	sealed, err := sealPrivate(dk.Plaintext, id, &privateDoc{Subject: n.Subject.Canonical(), Display: n.Display, GmailBaseline: baseline})
	if err != nil {
		return fail(err)
	}
	doc := &mailboxDoc{
		ID: id, Account: c.Account, State: stateActive, Kind: n.Kind, ConnectedAt: connected, HistoryDays: n.HistoryDays,
		CreatedAt: connected, Sealed: sealed,
	}
	rec, err := s.signedRecord(ctx, doc, dk.Wrapped)
	if err != nil {
		return fail(err)
	}
	if err := s.cfg.Records.CreateNew(ctx, rec); err != nil {
		if errors.Is(err, store.ErrExists) {
			// A reader of the list fenced the reservation meanwhile.
			return contracts.Mailbox{}, errors.Join(contracts.ErrConnectFailed, err)
		}
		return contracts.Mailbox{}, err
	}
	// Published. ADR 0026's settings, index entry and notice.
	errSettings := s.writeSettings(ctx, id, dk.Plaintext, 0, contracts.MailboxRetentionDefault, n.Label)
	errIndex := s.putSigned(ctx, indexPartition, id, indexDoc{Account: c.Account})
	s.notify(ctx, c.Account, NoticeAdded, connected)
	// The grant and the schedule, under IngestDeadline from a strict read of
	// the record and of the list made after the commit (G11).
	errGrant := s.firstGrant(ctx, id, g)
	for _, err := range []error{errSettings, errIndex} {
		if err != nil && !errors.Is(err, store.ErrExists) {
			return contracts.Mailbox{}, err
		}
	}
	if errGrant != nil {
		return contracts.Mailbox{}, errGrant
	}
	l, err := s.load(ctx, id)
	if err != nil {
		return contracts.Mailbox{}, err
	}
	return s.view(ctx, slot{entry: listEntry{ID: id, AddedAt: connected}, l: l})
}

// firstGrant is provisioning's step 6: within IngestDeadline of the strict
// reads of the record (active) and of the list (open, naming it), the grant
// at version 0, then the schedule entry. A list that is closed or does not
// name the mailbox writes nothing.
func (s *Service) firstGrant(ctx context.Context, id string, g Grant) error {
	ctx, cancel := context.WithTimeout(ctx, IngestDeadline)
	defer cancel()
	readAt := s.now()
	l, err := s.load(ctx, id)
	if err != nil {
		return err
	}
	if l.state != stActive {
		return errNotAccepting
	}
	if err := s.listed(ctx, l); err != nil {
		return err
	}
	key, err := s.mailboxKey(ctx, l)
	if err != nil {
		return err
	}
	b := ProviderBox{Box: inbox.Box{MailboxID: id, Key: key}, Account: l.doc.Account, Kind: l.doc.kind(), Subject: g.Subject, ReadAt: readAt}
	if err := s.PutGrant(ctx, b, &g); err != nil && !errors.Is(err, store.ErrExists) {
		return err
	}
	if s.cfg.Scheduler != nil {
		return s.cfg.Scheduler.Schedule(ctx, id, b.Kind)
	}
	return nil
}

// ReconnectProvider implements Provisioner (ADR 0042, "Tokens": connecting
// again writes the grant at the version read, ok, with the new token or app
// password; the cursors are kept, no free slot is needed, and at most
// contracts.MaxReconnects in contracts.MaxReconnectsPeriod).
func (s *Service) ReconnectProvider(ctx context.Context, c Caller, id string, r Reconnection) (contracts.Mailbox, error) {
	st, err := s.standing(ctx, c.Account)
	if err != nil {
		return contracts.Mailbox{}, err
	}
	sl, err := s.own(ctx, c, id)
	if err != nil {
		return contracts.Mailbox{}, err
	}
	if err := refuse(st); err != nil {
		return contracts.Mailbox{}, err
	}
	if sl.l.state != stActive {
		return contracts.Mailbox{}, contracts.ErrMailboxUnreadable
	}
	kind := sl.l.doc.kind()
	if !kind.FromProvider() {
		return contracts.Mailbox{}, contracts.ErrNotFound
	}
	if !s.kindOpen(kind) {
		return contracts.Mailbox{}, contracts.ErrProvidersClosed
	}
	if r.Standing == nil || (kind == contracts.MailboxIMAP) == r.AppPassword.IsZero() || (kind == contracts.MailboxIMAP) != r.RefreshToken.IsZero() {
		return contracts.Mailbox{}, errProvisioning
	}
	key, err := s.mailboxKey(ctx, sl.l)
	if err != nil {
		return contracts.Mailbox{}, err
	}
	p, err := s.private(key, sl.l)
	if err != nil {
		return contracts.Mailbox{}, err
	}
	subject, err := providers.ParseSubject(p.Subject)
	if err != nil || subject.Kind != kind {
		return contracts.Mailbox{}, errors.New("mailboxes: a provider mailbox's subject does not read")
	}
	if r.Subject != subject {
		return contracts.Mailbox{}, contracts.ErrProviderAccountMismatch
	}
	b := ProviderBox{Box: inbox.Box{MailboxID: id, Key: key}, Account: c.Account, Kind: kind, Subject: subject, ReadAt: s.now()}
	for range maxTries {
		old, version, err := s.grantEntry(ctx, b)
		if err != nil && !errors.Is(err, ErrNoGrant) {
			return contracts.Mailbox{}, err
		}
		now := s.now()
		var recent []time.Time
		if old != nil {
			for _, t := range old.Reconnects {
				if now.Sub(t) < contracts.MaxReconnectsPeriod {
					recent = append(recent, t)
				}
			}
		}
		if len(recent) >= contracts.MaxReconnects {
			return contracts.Mailbox{}, contracts.ErrTooManyReconnects
		}
		g := Grant{Kind: kind, Subject: subject, Scopes: r.Scopes, GrantedAt: now, State: GrantOK, Reconnects: append(recent, now), Version: version}
		if kind == contracts.MailboxIMAP {
			username := subject.ID
			if old != nil && old.IMAP != nil {
				username = old.IMAP.Username
			}
			g.Scopes, g.IMAP = nil, &providers.IMAPAccount{Host: subject.Host, Username: username, AppPassword: r.AppPassword}
		} else {
			g.RefreshToken = r.RefreshToken
		}
		if err := g.Check(); err != nil {
			return contracts.Mailbox{}, errProvisioning
		}
		if err := r.Standing(ctx); err != nil {
			return contracts.Mailbox{}, err
		}
		if st, err := s.standing(ctx, c.Account); err != nil || refuse(st) != nil {
			return contracts.Mailbox{}, errors.Join(contracts.ErrConnectFailed, err)
		}
		if err := s.PutGrant(ctx, b, &g); errors.Is(err, store.ErrConflict) || errors.Is(err, store.ErrExists) {
			continue
		} else if err != nil {
			return contracts.Mailbox{}, err
		}
		return s.view(ctx, sl)
	}
	return contracts.Mailbox{}, errors.New("mailboxes: a mailbox's grant keeps changing")
}

// ---- the grant (ADR 0042, "Records and layout") ----

func grantAAD(mailbox string) []byte { return envelope.AAD(PurposeGrant, mailbox, KeyGrant) }

// grantEntry reads the grant of b and the version it is at: ErrNoGrant, with
// the version of an entry that does not open (0 when there is none), for a
// grant that cannot be used.
func (s *Service) grantEntry(ctx context.Context, b ProviderBox) (*Grant, uint64, error) {
	e, err := s.cfg.Storage.GetEntry(ctx, inbox.Partition(b.Box.MailboxID), KeyGrant)
	if errors.Is(err, store.ErrNotFound) {
		return nil, 0, ErrNoGrant
	}
	if err != nil {
		return nil, 0, err
	}
	plain, err := envelope.OpenText(b.Box.Key, e.Value, grantAAD(b.Box.MailboxID))
	if err != nil {
		return nil, e.Version, ErrNoGrant
	}
	g, err := UnmarshalGrant(plain)
	if err != nil || g.Kind != b.Kind || g.Subject != b.Subject {
		return nil, e.Version, ErrNoGrant
	}
	g.Version = e.Version
	return g, e.Version, nil
}

// Grant implements GrantStore.
func (s *Service) Grant(ctx context.Context, b ProviderBox) (*Grant, error) {
	g, _, err := s.grantEntry(ctx, b)
	return g, err
}

// PutGrant implements GrantStore.
func (s *Service) PutGrant(ctx context.Context, b ProviderBox, g *Grant) error {
	if g.Kind != b.Kind || g.Subject != b.Subject {
		return errGrant
	}
	plain, err := MarshalGrant(g)
	if err != nil {
		return err
	}
	sealed, err := envelope.SealText(b.Box.Key, plain, grantAAD(b.Box.MailboxID))
	if err != nil {
		return err
	}
	e := &store.Entry{Partition: inbox.Partition(b.Box.MailboxID), Key: KeyGrant, Value: sealed, Version: g.Version, UpdatedAt: s.now()}
	if err := s.cfg.Storage.PutEntry(ctx, e); err != nil {
		return err
	}
	g.Version = e.Version
	return nil
}

// ---- a step's box (Importer.OpenProvider) ----

// OpenProvider implements Importer: the record strictly (active, a provider
// kind, not paused, its kind open in the image), then the account's list
// strictly (listed), then the mailbox's key, its sealed subject and its
// settings.
func (s importer) OpenProvider(ctx context.Context, mailbox string) (ProviderBox, error) {
	readAt := s.now()
	if !validMailboxID(mailbox) {
		return ProviderBox{}, ErrProviderEnded
	}
	l, err := s.load(ctx, mailbox)
	if err != nil {
		return ProviderBox{}, err
	}
	if l.state != stActive || !l.doc.kind().FromProvider() {
		return ProviderBox{}, ErrProviderEnded
	}
	if !l.doc.PausedAt.IsZero() {
		return ProviderBox{}, ErrProviderPaused
	}
	kind := l.doc.kind()
	if !s.kindOpen(kind) {
		return ProviderBox{}, ErrProviderOff
	}
	if err := s.listed(ctx, l); errors.Is(err, errNotAccepting) {
		return ProviderBox{}, ErrProviderEnded
	} else if err != nil {
		return ProviderBox{}, err
	}
	key, err := s.mailboxKey(ctx, l)
	if err != nil {
		return ProviderBox{}, err
	}
	p, err := s.private(key, l)
	if err != nil {
		return ProviderBox{}, err
	}
	subject, err := providers.ParseSubject(p.Subject)
	if err != nil || subject.Kind != kind {
		return ProviderBox{}, errors.New("mailboxes: a provider mailbox's subject does not read")
	}
	set, err := s.readSettings(ctx, mailbox, nil)
	if err != nil {
		return ProviderBox{}, err
	}
	return ProviderBox{
		Box: inbox.Box{MailboxID: mailbox, Key: key, ModelClosed: s.modelClosed(l.doc)}, Account: l.doc.Account, Kind: kind,
		ConnectedAt: l.doc.ConnectedAt, HistoryDays: l.doc.HistoryDays, RetentionDays: set.retentionDays,
		Subject: subject, GmailBaseline: p.GmailBaseline, ReadAt: readAt,
	}, nil
}

// inStep refuses a write once the step's IngestDeadline from its reads has
// passed, on this service's clock as well as the step's context (T6).
func (s *Service) inStep(ctx context.Context, b ProviderBox) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if b.ReadAt.IsZero() || s.now().Sub(b.ReadAt) >= IngestDeadline {
		return context.DeadlineExceeded
	}
	return nil
}

// ---- provider claims (ADR 0042, "The claim orders one message's effects") ----

// errNotProviderClaim is a claim whose sealed occurrence is not the one its
// key was computed from, or that is not a provider's.
var errNotProviderClaim = errors.New("mailboxes: a claim that is not this occurrence's")

// ErrMarkLost is a provider mark that met another version: nothing is
// written, and the unit is taken again (I6).
var ErrMarkLost = errors.New("mailboxes: the claim changed before its mark")

func (s *Service) claimKey(b ProviderBox, o providers.Occurrence) (string, error) {
	if err := o.Check(); err != nil || o.Kind != b.Kind {
		return "", fmt.Errorf("%w: %w", errNotProviderClaim, err)
	}
	k, err := inbox.ProviderSeenKey(b.Box.Key, o.Scope(), o.Identifier())
	if err != nil {
		return "", err
	}
	return inbox.KeySeen + k, nil
}

func seenProvider(c *ProviderClaim) *inbox.SeenProvider {
	o := c.Occurrence
	return &inbox.SeenProvider{Kind: string(o.Kind), ID: o.ID, Folder: o.Folder, UIDValidity: o.UIDValidity, UID: o.UID, Origin: c.Origin, Date: c.Date, Kept: c.Kept, Size: c.Size, Refused: c.Refused}
}

func occurrenceOf(p *inbox.SeenProvider) providers.Occurrence {
	return providers.Occurrence{Kind: contracts.MailboxKind(p.Kind), ID: p.ID, Folder: p.Folder, UIDValidity: p.UIDValidity, UID: p.UID}
}

// claimOf is a provider claim as its entry holds it.
func claimOf(e *store.Entry, seen *inbox.SeenEntry) (*ProviderClaim, error) {
	if seen.Provider == nil || seen.State == "" {
		return nil, errNotProviderClaim
	}
	o := occurrenceOf(seen.Provider)
	if o.Check() != nil {
		return nil, errNotProviderClaim
	}
	return &ProviderClaim{
		Occurrence: o, Key: e.Key, Message: seen.Message, ReceivedAt: seen.ReceivedAt, ExpiresAt: seen.ExpiresAt,
		RetentionDays: seen.RetentionDays, ClaimedAt: seen.ClaimedAt, State: ClaimState(seen.State), ExcludedWhy: seen.ExcludedWhy,
		CheckedAt: seen.CheckedAt, CheckedIn: seen.CheckedIn, ReconciledIn: seen.ReconciledIn, Deleted: seen.Deleted, Version: e.Version,
		Origin: seen.Provider.Origin, Date: seen.Provider.Date, Kept: seen.Provider.Kept, Size: seen.Provider.Size, Refused: seen.Provider.Refused,
		sealed: *seen,
	}, nil
}

// seenOf is the sealed value of c.
func seenOf(c *ProviderClaim, storedAt time.Time) inbox.SeenEntry {
	return c.sealed.Kept(inbox.SeenEntry{
		Stored: c.State == ClaimStored, Message: c.Message, ReceivedAt: c.ReceivedAt, ExpiresAt: c.ExpiresAt,
		RetentionDays: c.RetentionDays, ClaimedAt: c.ClaimedAt, StoredAt: storedAt, State: string(c.State),
		Provider: seenProvider(c), ExcludedWhy: c.ExcludedWhy, CheckedAt: c.CheckedAt, CheckedIn: c.CheckedIn,
		ReconciledIn: c.ReconciledIn, Deleted: c.Deleted,
	})
}

// claimExpiry is when a claim's entry expires: its copy's expiry plus a day,
// and SeenFor from when it was claimed for an excluded one, which holds no
// copy (ADR 0042, "Records and layout").
func claimExpiry(c *ProviderClaim) time.Time {
	if c.State == ClaimExcluded {
		return c.ReceivedAt.Add(SeenFor)
	}
	return c.ExpiresAt.Add(ClaimLifeAfterCopy)
}

// nearExpiry is ErrClaimTooOld for a claim read less than IngestDeadline
// plus ClockSkew before its expiry: no transition is written to it, so no
// delayed write lands on an incarnation made after it (H2).
func (s *Service) nearExpiry(expires time.Time) error {
	if expires.Sub(s.now()) < IngestDeadline+ClockSkew {
		return ErrClaimTooOld
	}
	return nil
}

// putClaim writes c at version, with its expiry, and sets c.Version and
// c.Refused as written.
func (s *Service) putClaim(ctx context.Context, b ProviderBox, c *ProviderClaim, version uint64, storedAt time.Time) error {
	seen := seenOf(c, storedAt)
	sealed, err := inbox.SealSeen(b.Box, c.Key, &seen)
	if err != nil {
		return err
	}
	e := &store.Entry{Partition: inbox.Partition(b.Box.MailboxID), Key: c.Key, Value: sealed, Version: version, ExpiresAt: claimExpiry(c), UpdatedAt: s.now()}
	if err := s.cfg.Storage.PutEntry(ctx, e); err != nil {
		return err
	}
	c.Version, c.Refused = e.Version, seen.Provider.Refused // the reason as sealed (S4)
	return nil
}

// readClaim reads the claim at key: store.ErrNotFound when there is none.
func (s *Service) readClaim(ctx context.Context, b ProviderBox, key string) (*ProviderClaim, *store.Entry, error) {
	e, err := s.cfg.Storage.GetEntry(ctx, inbox.Partition(b.Box.MailboxID), key)
	if err != nil {
		return nil, nil, err
	}
	seen, err := inbox.OpenSeen(b.Box, e)
	if err != nil {
		return nil, nil, fmt.Errorf("mailboxes: a claim that does not open: %w", err)
	}
	c, err := claimOf(e, seen)
	if err != nil {
		return nil, nil, err
	}
	return c, e, nil
}

// Claim implements Importer.
func (s importer) Claim(ctx context.Context, b ProviderBox, o providers.Occurrence) (*ProviderClaim, error) {
	return s.ClaimAs(ctx, b, o, "", time.Time{})
}

// ClaimAs implements Importer.
func (s importer) ClaimAs(ctx context.Context, b ProviderBox, o providers.Occurrence, origin string, date time.Time) (*ProviderClaim, error) {
	if origin != "" && origin != OriginLive && origin != OriginHistory {
		return nil, fmt.Errorf("mailboxes: a claim of origin %q", origin)
	}
	if err := s.inStep(ctx, b); err != nil {
		return nil, err
	}
	key, err := s.claimKey(b, o)
	if err != nil {
		return nil, err
	}
	for range 2 {
		c, e, err := s.readClaim(ctx, b, key)
		if errors.Is(err, store.ErrNotFound) {
			now := s.now()
			c = &ProviderClaim{Occurrence: o, Key: key, State: ClaimImporting, Origin: origin, Date: date}
			fresh(c, now, b.RetentionDays)
			// The write within the step's deadline, whatever the reads
			// before it took (T196).
			if err := s.inStep(ctx, b); err != nil {
				return nil, err
			}
			if err := s.putClaim(ctx, b, c, 0, time.Time{}); err == nil {
				c.Acquired = AcquiredNew
				return c, nil
			} else if !errors.Is(err, store.ErrExists) && !errors.Is(err, store.ErrConflict) {
				return nil, err
			}
			continue
		}
		if err != nil {
			return nil, err
		}
		if c.Occurrence != o {
			return nil, errNotProviderClaim
		}
		if c.Deleted {
			// The person deleted the copy (choice 11): held in any state
			// until the claim expires; nothing fetched, imported or written.
			c.Acquired = HeldDeleted
			return c, nil
		}
		now := s.now()
		// Stale, or written last by a step of the caller's own that has
		// ended since (EndedAt): no writer of it is in flight either way.
		stale := now.Sub(c.ClaimedAt) >= ClaimStale || endedAt(ctx) == c.Version && c.Version != 0
		var storedAt time.Time
		switch c.State {
		case ClaimStored:
			c.Acquired = HeldStored
			return c, nil
		case ClaimGone, ClaimExcluded:
			if err := s.nearExpiry(e.ExpiresAt); err != nil {
				return nil, err
			}
			// A fresh identifier and received time (I6): no deletion mark or
			// sweep pass an earlier copy left names the new one.
			// What the claim taken over contributed goes with it.
			// A content reason stays with the claim until a copy is stored
			// (R6): a refusal for the place that follows still counts it.
			replaced, reason := c.Counts(), c.refusedFor()
			c.State = ClaimImporting
			fresh(c, now, b.RetentionDays)
			c.Replaced, c.Refused = replaced, reason
			c.Origin, c.Date, c.Kept = origin, date, false
			c.Acquired = AcquiredFresh
		case ClaimImporting:
			if !stale {
				return nil, inbox.ErrClaimed
			}
			if err := s.nearExpiry(e.ExpiresAt); err != nil {
				return nil, err
			}
			gone, err := s.writer.Gone(ctx, b.Box, c.Message)
			if err != nil {
				return nil, err
			}
			if gone {
				// The person deleted the copy while its first writer was
				// stopped (a delete that did not write the claim, as one
				// before the floor): marked stored and the person's
				// deletion, nothing of the message written (T121).
				c.markStored("")
				c.Deleted, storedAt = true, now
				c.Acquired = HeldDeleted
			} else {
				c.ClaimedAt = now
				c.Acquired = AcquiredStale
				if c.Origin == "" {
					c.Origin = origin
				}
				if c.Date.IsZero() {
					c.Date = date
				}
			}
		case ClaimChecking:
			if !stale {
				return nil, inbox.ErrClaimed
			}
			if err := s.nearExpiry(e.ExpiresAt); err != nil {
				return nil, err
			}
			c.ClaimedAt = now
			c.Acquired = AcquiredCheck
		case ClaimDeleting:
			if !stale {
				return nil, inbox.ErrClaimed
			}
			c.Acquired = HeldDeleting
			return c, nil
		default:
			return nil, errNotProviderClaim
		}
		acquired := c.Acquired
		if err := s.inStep(ctx, b); err != nil {
			return nil, err
		}
		if err := s.putClaim(ctx, b, c, e.Version, storedAt); err == nil {
			c.Acquired = acquired
			return c, nil
		} else if !errors.Is(err, store.ErrExists) && !errors.Is(err, store.ErrConflict) {
			return nil, err
		}
	}
	return nil, inbox.ErrClaimed
}

// fresh gives c a new copy's identity: a new message identifier, now as
// when it was received and claimed, and the expiry the retention makes; no
// proof, no evidence.
func fresh(c *ProviderClaim, now time.Time, retentionDays int) {
	if !store.ValidRetention(retentionDays) {
		retentionDays = contracts.MailboxRetentionDefault
	}
	c.Message, c.ReceivedAt, c.ClaimedAt = inbox.NewMessageID(now), now, now
	c.ExpiresAt, c.RetentionDays = now.AddDate(0, 0, retentionDays), retentionDays
	c.ExcludedWhy, c.CheckedAt, c.CheckedIn, c.ReconciledIn = "", time.Time{}, "", ""
	c.Size, c.Refused = 0, ""
}

// Read implements Importer.
func (s importer) Read(ctx context.Context, b ProviderBox, o providers.Occurrence) (*ProviderClaim, error) {
	key, err := s.claimKey(b, o)
	if err != nil {
		return nil, err
	}
	c, _, err := s.readClaim(ctx, b, key)
	if err != nil {
		return nil, err
	}
	if c.Occurrence != o {
		return nil, errNotProviderClaim
	}
	return c, nil
}

// List implements Importer. A claim that does not open under the box's key,
// or holds no occurrence, is left out: nothing can be decided of it.
func (s importer) List(ctx context.Context, b ProviderBox, scope, after string, limit int) ([]ProviderClaim, error) {
	if limit < 1 || limit > 100 {
		return nil, fmt.Errorf("mailboxes: a claim page of %d", limit)
	}
	prefix := inbox.KeySeenProvider
	if scope != "" {
		p, err := inbox.ProviderSeenPrefix(b.Box.Key, scope)
		if err != nil {
			return nil, err
		}
		prefix = inbox.KeySeen + p
	}
	page, err := s.cfg.Storage.ListEntries(ctx, inbox.Partition(b.Box.MailboxID), prefix, after, limit)
	if err != nil {
		return nil, err
	}
	out := make([]ProviderClaim, 0, len(page))
	for i := range page {
		seen, err := inbox.OpenSeen(b.Box, &page[i])
		if err != nil {
			continue
		}
		if c, err := claimOf(&page[i], seen); err == nil {
			out = append(out, *c)
		}
	}
	return out, nil
}

// Transit implements Importer.
func (s importer) Transit(ctx context.Context, b ProviderBox, c *ProviderClaim, w ClaimWrite) error {
	if err := c.Allows(w); err != nil {
		return err
	}
	// Every write that opens an effect clears the proof slots (ADR 0042,
	// "Effect boundaries"); a deletion's check may carry the other pass's.
	if w.To == ClaimDeleting && (w.CheckedIn != "" || w.ReconciledIn != "") {
		return ErrTransition
	}
	if err := s.inStep(ctx, b); err != nil {
		return err
	}
	if err := s.nearExpiry(claimExpiry(c)); err != nil {
		return err
	}
	next := *c
	next.State, next.ExcludedWhy, next.CheckedAt, next.CheckedIn, next.ReconciledIn = w.To, w.ExcludedWhy, w.CheckedAt, w.CheckedIn, w.ReconciledIn
	if w.Refused != "" {
		next.Refused = w.Refused
	}
	if w.To == ClaimChecking || w.To == ClaimDeleting {
		next.ClaimedAt = s.now()
	}
	var storedAt time.Time
	if w.To == ClaimStored {
		storedAt = s.now()
	}
	if err := s.putClaim(ctx, b, &next, c.Version, storedAt); err != nil {
		return err
	}
	*c = next
	return nil
}

// Import implements Importer.
func (s importer) Import(ctx context.Context, b ProviderBox, c *ProviderClaim, m ImportMessage) error {
	if !s.kindOpen(b.Kind) {
		return contracts.ErrProvidersClosed
	}
	if c.State != ClaimImporting || !c.MayImport() || c.Occurrence.Kind != b.Kind {
		return ErrTransition
	}
	if m.Origin != OriginLive && m.Origin != OriginHistory {
		return fmt.Errorf("mailboxes: an import of origin %q", m.Origin)
	}
	if err := s.inStep(ctx, b); err != nil {
		return err
	}
	if err := s.nearExpiry(claimExpiry(c)); err != nil {
		return err
	}
	release, err := s.importSlot(ctx)
	if err != nil {
		return err
	}
	defer release()
	if len(m.Raw) > providers.MaxMessageBytes {
		if err := s.notStored(ctx, b, c, ExcludedTooLarge, m.CheckedIn); err != nil {
			return err
		}
		return providers.ErrTooLarge
	}
	// The preflight runs here, before DKIM and the parser, whether or not
	// DKIM is approved (ADR 0042, "Too complex").
	auth, complex := s.importAuth(ctx, b.Kind, m.Raw)
	if complex {
		if err := s.notStored(ctx, b, c, ExcludedTooComplex, m.CheckedIn); err != nil {
			return err
		}
		return ErrTooComplex
	}
	p := inbox.Parse(ctx, m.Raw)
	// The provider ingress: no envelope sender, and no forwarding
	// confirmation is read (T85), whatever the message looks like.
	p.Meta.EnvelopeFrom = ""
	p.Confirmation, p.Meta.Confirmation = nil, false
	p.Meta.Auth = nil
	for _, a := range auth {
		p.Meta.Auth = append(p.Meta.Auth, contracts.AuthCheck{Method: a.Method, Domain: a.Domain, Result: a.Result})
	}
	p.Meta.Source, p.Meta.Origin = string(b.Kind), m.Origin
	claim := inbox.ClaimAt(c.Key, seenOf(c, time.Time{}), c.Version, claimExpiry(c))
	if err := s.writer.Store(ctx, b.Box, claim, &p, m.Raw, nil); errors.Is(err, inbox.ErrDeleted) {
		// The person deleted it meanwhile, which wrote the claim stored.
		again, err := s.Read(ctx, b, c.Occurrence)
		if err != nil {
			return err
		}
		*c = *again
		return nil
	} else if err != nil {
		return err
	}
	// The mark, within the step's deadline, at the version of the claim's
	// importing write; no fallback (I6): another version means another
	// actor decides.
	if err := s.inStep(ctx, b); err != nil {
		return err
	}
	next := *c
	next.markStored(m.CheckedIn)
	next.Origin, next.Size = m.Origin, int64(len(m.Raw))
	if !m.Date.IsZero() {
		next.Date = m.Date
	}
	if err := s.putClaim(ctx, b, &next, c.Version, s.now()); errors.Is(err, store.ErrConflict) || errors.Is(err, store.ErrExists) {
		return ErrMarkLost
	} else if err != nil {
		return err
	}
	*c = next
	if s.cfg.Arrivals != nil {
		s.cfg.Arrivals.Arrived(b.Box.MailboxID, c.ReceivedAt)
	}
	return nil
}

// notStored ends an import that a bound refused with the claim's
// Rejection (ADR 0042, I6): excluded with the reason and the unit's nonce
// for a claim acquired new or fresh, under which nothing was published; for
// a stale takeover, whose first writer may have published parts under it,
// deleting, then the deletion finished, so it is never left terminal over a
// readable item. Finish's failure is the answer: the claim is deleting, its
// finish owed to whoever finds it stale.
func (s importer) notStored(ctx context.Context, b ProviderBox, c *ProviderClaim, why, nonce string) error {
	if c.Acquired == AcquiredStale {
		// A bound is no evidence the message is gone: an earlier writer's
		// published copy stands (F1).
		kept, err := s.Keep(ctx, b, c, nonce)
		if err != nil || kept {
			return err
		}
	}
	w, err := c.Rejection(ClaimExcluded, why)
	if err != nil {
		return err
	}
	w.CheckedAt = s.now()
	if w.To == ClaimExcluded {
		w.CheckedIn = nonce
	}
	if err := s.Transit(ctx, b, c, w); err != nil {
		return err
	}
	if w.To == ClaimDeleting {
		return s.Finish(ctx, b, c)
	}
	return nil
}

// importSlot takes one of the enclave's ImportsAtOnce slots, waiting at most
// ImportWait: ErrImportBusy otherwise.
func (s *Service) importSlot(ctx context.Context) (func(), error) {
	t := time.NewTimer(importWait)
	defer t.Stop()
	select {
	case s.imports <- struct{}{}:
		return func() { <-s.imports }, nil
	case <-t.C:
		return nil, ErrImportBusy
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// importWait is ImportWait, which a test shortens.
var importWait = ImportWait

// preflightImport is the provider ingress's preflight (ADR 0042, "Too
// complex", H7 and choice 43), before DKIM and the parser: msgauth's
// bounds on the top header block and the body's blank runs, then inbox's
// on the MIME entities the parser would read. A test replaces it.
var preflightImport = func(raw []byte) error {
	if err := msgauth.Preflight(raw); err != nil {
		return err
	}
	return inbox.PreflightMIME(raw)
}

// importAuth is the provider ingress's checks before the parser: the
// preflight, then DKIM through the providers' authenticator (Config's
// ImportAuth, msgauth.ImportDKIM's shape) only when the image approves
// DKIM's lookups for the kind (question 9); without it, no lookup and no
// result ("not checked"). complex says the message passed a bound.
func (s *Service) importAuth(ctx context.Context, kind contracts.MailboxKind, raw []byte) (auth []inbox.AuthResult, complex bool) {
	if preflightImport(raw) != nil {
		return nil, true
	}
	if !s.uses(kind).DKIM || s.cfg.ImportAuth == nil {
		return nil, false
	}
	auth, err := s.cfg.ImportAuth(ctx, raw)
	if err != nil {
		return nil, true
	}
	return auth, false
}

// Retain implements Importer.
func (s importer) Retain(ctx context.Context, b ProviderBox, c *ProviderClaim) error {
	if c.State != ClaimStored || c.Deleted || c.Occurrence.Kind != b.Kind {
		return ErrTransition
	}
	if err := s.inStep(ctx, b); err != nil {
		return err
	}
	next := *c
	next.Kept = true
	if err := s.putClaim(ctx, b, &next, c.Version, c.sealed.StoredAt); err != nil {
		return err
	}
	*c = next
	return nil
}

// Keep implements Importer.
func (s importer) Keep(ctx context.Context, b ProviderBox, c *ProviderClaim, checkedIn string) (bool, error) {
	if c.State != ClaimImporting || c.Acquired != AcquiredStale || c.Occurrence.Kind != b.Kind || c.Deleted {
		return false, ErrTransition
	}
	if err := s.nearExpiry(claimExpiry(c)); err != nil {
		return false, err
	}
	// The item is the last part Store writes: there, the copy was
	// published whole. A deletion mark (a finish or the person's delete
	// under way) leaves it to that deletion.
	history, err := s.reader.History(ctx, b.Box, c.Message)
	if errors.Is(err, contracts.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	gone, err := s.writer.Gone(ctx, b.Box, c.Message)
	if err != nil || gone {
		return false, err
	}
	// The mark, within the step's deadline, at the version of the
	// takeover; no fallback (I6).
	if err := s.inStep(ctx, b); err != nil {
		return false, err
	}
	next := *c
	next.markStored(checkedIn)
	next.CheckedAt = s.now()
	if err := s.putClaim(ctx, b, &next, c.Version, s.now()); errors.Is(err, store.ErrConflict) || errors.Is(err, store.ErrExists) {
		return false, ErrMarkLost
	} else if err != nil {
		return false, err
	}
	*c = next
	if s.cfg.Arrivals != nil && !history {
		s.cfg.Arrivals.Arrived(b.Box.MailboxID, c.ReceivedAt)
	}
	return true, nil
}

// Finish implements Importer.
func (s importer) Finish(ctx context.Context, b ProviderBox, c *ProviderClaim) error {
	return s.FinishIn(ctx, b, c, "", "")
}

// FinishIn implements Importer.
func (s importer) FinishIn(ctx context.Context, b ProviderBox, c *ProviderClaim, checkedIn, reconciledIn string) error {
	if c.State == ClaimGone {
		return nil
	}
	if c.State != ClaimDeleting {
		return ErrTransition
	}
	if err := s.inStep(ctx, b); err != nil {
		return err
	}
	if err := s.nearExpiry(claimExpiry(c)); err != nil {
		return err
	}
	if _, err := s.reader.Delete(inbox.MirroredDeletion(ctx), b.Box, []string{c.Message}); err != nil {
		return err
	}
	// The gone write within the step's deadline, whatever the deletion
	// took (T196): a finish cut there is owed to the next taker.
	if err := s.inStep(ctx, b); err != nil {
		return err
	}
	next := *c
	next.State, next.ExcludedWhy, next.CheckedIn, next.ReconciledIn = ClaimGone, "", checkedIn, reconciledIn
	err := s.putClaim(ctx, b, &next, c.Version, time.Time{})
	if errors.Is(err, store.ErrConflict) || errors.Is(err, store.ErrExists) {
		// Another finisher wrote it first: done when it is gone for this
		// copy (or a later copy took it over).
		again, rerr := s.Read(ctx, b, c.Occurrence)
		if rerr == nil && (again.State == ClaimGone || again.Deleted || again.Message != c.Message) {
			*c = *again
			return nil
		}
		return err
	}
	if err != nil {
		return err
	}
	*c = next
	return nil
}

// SyncViewer is what the person's view of a provider mailbox reads of its
// reading (ADR 0042, "States"); providersync implements it (pull request 7)
// from the sync state and the schedule. State is MailboxImporting,
// MailboxSyncing, MailboxResyncing or MailboxBackoff; the counts, times and
// flags of contracts.MailboxSync are its, and the view sets Display,
// ConnectedAt, HistoryDays, IMAPHost and ReauthWhy itself.
type SyncViewer interface {
	SyncView(ctx context.Context, b inbox.Box, kind contracts.MailboxKind) (contracts.MailboxState, contracts.MailboxSync, error)
}

type endedKey struct{}

// EndedAt is ctx for a Claim of a claim the caller's own step wrote last, at
// version, that step ended since: its writer is gone, so the claim is taken
// over as a stale one is, not waited on for ClaimStale (the fifth review of
// #310: at a slow provider's pace a step left claims importing that every
// later step of its poll waited on). A version written since by anyone is
// another writer's, waited on as before.
func EndedAt(ctx context.Context, version uint64) context.Context {
	return context.WithValue(ctx, endedKey{}, version)
}

func endedAt(ctx context.Context) uint64 { v, _ := ctx.Value(endedKey{}).(uint64); return v }
