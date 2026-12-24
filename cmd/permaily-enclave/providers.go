package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/httpapi"
	"github.com/permaily-org/permaily/internal/inbox"
	"github.com/permaily-org/permaily/internal/msgauth"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/egress"
	"github.com/permaily-org/permaily/internal/providers/gmail"
	"github.com/permaily-org/permaily/internal/providers/graph"
	"github.com/permaily-org/permaily/internal/providers/imap"
	"github.com/permaily-org/permaily/internal/providers/oauth"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/services/notices"
	"github.com/permaily-org/permaily/internal/services/providersync"
	"github.com/permaily-org/permaily/internal/store"
	"github.com/permaily-org/permaily/pkg/attestation"
)

// Reading mail from providers, composed (ADR 0042, pull request 9): the
// provider egress compiled from the image's keys and the closed IMAP list,
// its transport and IMAP dialer over the host's CONNECT proxy, the
// adapters, OAuth with the mail applications' secrets, the connect routes'
// configuration and the mailboxes' provider fields, the same in the image
// as in dev mode. The sync engine (pull request 7) is plugged in at one
// place, newProviderSync; until it is, an image whose providers are not
// dormant does not compose, and does not start (errNoProviderSync).

// providerSync is the sync engine (internal/services/providersync, ADR
// 0042, "Sync") as the composition uses it: the schedule the mailboxes
// service writes (provisioning, the person's list, the sweep), what the
// person sees of a provider mailbox's reading, the poller every enclave
// runs, and the buckets connecting's provider calls are charged to (ADR
// 0042, "Cold starts and calls outside a poll": connecting's calls to the
// project bucket, an IMAP trial login to its failure domain's sessions).
type providerSync interface {
	mailboxes.Scheduler
	mailboxes.SyncViewer
	// Run polls until ctx ends; every enclave runs it.
	Run(ctx context.Context)
	// Budget is the bucket a connection's provider calls of kind are
	// charged to.
	Budget(kind contracts.MailboxKind) providers.Budget
}

// providerSyncParts is what the engine is made of: everything it reads and
// writes through, none of it made for it alone.
type providerSyncParts struct {
	// Providers is the image's compiled configuration.
	Providers providers.Config
	// Entries are the table (the schedule, the due minutes), Keys the root
	// secret's derived keys.
	Entries store.Entries
	Keys    oauth.Keys
	// Importer and Grants are the mailboxes service's seams (pull request
	// 1): the strict reads, the claims, Import, the grant.
	Importer mailboxes.Importer
	Grants   mailboxes.GrantStore
	// Adapters are the composed adapters by kind: Outlook's only while it
	// is open.
	Adapters map[contracts.MailboxKind]providers.Adapter
	// Tokens refreshes a grant's access token (OAuth, through the egress).
	Tokens providers.Tokens
	// Notices queues a broken grant's notice (ADR 0041's queue).
	Notices notices.Queue
	Log     *slog.Logger
	Now     func() time.Time
}

// newProviderSync makes the engine. It is nil until pull request 7 sets it,
// here and nowhere else; the tests of a composed image with providers open
// set a fake of their own (providers_dev_test.go).
var newProviderSync func(providerSyncParts) (providerSync, error)

// errNoProviderSync refuses an image whose providers are not dormant while
// no sync engine is composed: it could make provider mailboxes that nothing
// polls, and show them as read.
var errNoProviderSync = errors.New("providers: this image composes no sync engine, so its providers.open and providers.outlook_open must be false")

// providersStartable is the start check (ADR 0042, H15): the image's
// providers configuration is one ADR 0042 allows for img (the staging mode
// only in a staging image), and dormant unless a sync engine is composed. A configuration made without the flags, as a
// test makes one, is providers.Closed()'s.
func providersStartable(p providers.Config, img providers.Image) error {
	if p.Uses == nil {
		p.Uses = providers.Closed().Uses
	}
	if err := p.Check(img); err != nil {
		return err
	}
	if !p.Dormant() && newProviderSync == nil {
		return errNoProviderSync
	}
	return nil
}

// The staging deployment's provenance and storage, as deploy/enclave.json's
// staging object compiles them (TestTheStagingImageIsStagings holds them
// to it).
const (
	stagingWorkflow  = ".github/workflows/staging-image.yml"
	stagingRefPrefix = "refs/heads/staging/"
)

// imageOf says whether cfg's provenance and storage are the staging
// deployment's: releases of the staging-image workflow on a staging/
// branch, and no ref of production's; the staging table and buckets. Only
// such an image may compile the staging mode.
func imageOf(cfg config) providers.Image {
	return providers.Image{
		StagingProvenance: cfg.releases.Ref == "" && cfg.releases.RefPrefix == stagingRefPrefix && cfg.releases.Workflow == stagingWorkflow,
		StagingStorage: strings.HasSuffix(cfg.dynamoTable, "-staging") && strings.Contains(cfg.s3Bucket, "-staging-") &&
			strings.Contains(cfg.anchorBucket, "-staging-"),
	}
}

// imapListed is the closed IMAP list the image's egress policy holds: every
// host of internal/providers/imap's list, verified or not (ADR 0042, "The
// closed list"); the adapter offers, logs in to and dials only the
// verified ones (imap.Adapter.Hosts). The host's allowlist holds the same
// (T45).
func imapListed() (names []string, ids map[string]string) {
	ids = map[string]string{}
	for _, h := range imap.Candidates() {
		names = append(names, h.Name)
		ids[h.Name] = h.ID
	}
	return names, ids
}

// providersParts is what composeProviders is given.
type providersParts struct {
	cfg providers.Config
	// image is whether the image's provenance and storage are staging's
	// (imageOf): its staging mode is allowed only then, and a staging
	// image refuses a connection whose identity is not a test subject
	// (choice 33).
	image providers.Image
	// dial reaches the host's CONNECT proxy (enclave.ProviderEgressDial on
	// vsock 8000 in the image; dev mode's own); roots verify every
	// destination, nil for the image's.
	dial  egress.Dial
	roots *x509.CertPool
	// apps are the mail applications' secrets (the providers' applications'
	// record, accounts' MailApp).
	apps oauth.Apps
	// entries and keys keep the trips (sealed, ten minutes).
	entries store.Entries
	keys    oauth.Keys
	// redirect is https://app.<domain>/api/v1/mailboxes/connect/callback.
	redirect string
	// lookup is DKIM's DNS-over-HTTPS lookup, the one forwarded mail uses.
	lookup msgauth.LookupTXT
	// googleKeys and microsoftKeys replace where the ID tokens' keys are
	// read: a test's played providers; empty in the image.
	googleKeys, microsoftKeys string
	log                       *slog.Logger
	now                       func() time.Time
}

// composedProviders is what composeProviders made.
type composedProviders struct {
	cfg     providers.Config
	staging bool
	policy  *egress.Policy
	// imapIDs names each IMAP host of the policy by its identifier.
	imapIDs map[string]string
	// http is the egress's transport, its errors given as the providers'
	// failures (failures).
	http     http.RoundTripper
	adapters map[contracts.MailboxKind]providers.Adapter
	imap     *imap.Adapter
	gmail    *gmail.Adapter
	oauth    *oauth.Client
	trips    *oauth.Trips
	lookup   msgauth.LookupTXT
	// slots are the connect-time reservations (ADR 0042, "Memory"), and
	// slotWait how long a connect request waits for one.
	slots    chan struct{}
	slotWait time.Duration
	// sync is the engine, nil until pull request 7; slot forwards the
	// mailboxes service's calls to it once it is made.
	sync providerSync
	slot *syncSlot
	log  *slog.Logger
	now  func() time.Time
}

// The connect-time class (ADR 0042, "Memory"): 1.5 MiB each, four at once,
// outside the poller's slots; a request that waits ten seconds is answered
// provider_failed before it allocates.
const (
	connectSlots    = providersync.ConnectRequests
	connectSlotWait = 10 * time.Second
)

// errConnectBusy is a connect request that found no reservation in time.
var errConnectBusy = errors.New("providers: no connect-time reservation")

// composeProviders composes reading mail from providers over p. It refuses
// a configuration ADR 0042 does not allow, and one whose providers are not
// dormant while no engine can be made.
func composeProviders(p providersParts) (*composedProviders, error) {
	if p.cfg.Uses == nil {
		p.cfg.Uses = providers.Closed().Uses
	}
	if err := providersStartable(p.cfg, p.image); err != nil {
		return nil, err
	}
	if p.dial == nil || p.apps == nil || p.entries == nil || p.keys == nil || p.redirect == "" {
		return nil, errors.New("providers: a dial, the applications, the table, the keys and the redirect are needed")
	}
	if p.log == nil {
		p.log = slog.New(slog.DiscardHandler)
	}
	if p.now == nil {
		p.now = time.Now
	}
	names, ids := imapListed()
	policy, err := egress.New(names, p.cfg.OutlookOpen)
	if err != nil {
		return nil, err
	}
	ec := egress.Config{Dial: p.dial, Roots: p.roots, Log: p.log}
	tr := policy.Transport(ec)
	c := &composedProviders{
		cfg: p.cfg, staging: p.image.StagingProvenance, policy: policy, imapIDs: ids, http: failures{tr}, lookup: p.lookup,
		adapters: map[contracts.MailboxKind]providers.Adapter{},
		slots:    make(chan struct{}, connectSlots), slotWait: connectSlotWait, log: p.log, now: p.now,
	}
	bearer := func(token string) http.RoundTripper { return failures{tr.Bearer(token)} }
	if c.gmail, err = gmail.New(bearer); err != nil {
		return nil, err
	}
	c.adapters[contracts.MailboxGmail] = c.gmail
	c.imap = imap.New(imap.Config{Dial: imapDial(policy.IMAP(ec))})
	c.adapters[contracts.MailboxIMAP] = c.imap
	// Outlook's adapter only while Outlook is open (decision 18): its
	// egress rows are not in the policy otherwise, and nothing composes it.
	if p.cfg.OutlookOpen {
		c.adapters[contracts.MailboxOutlook] = graph.New(bearer)
	}
	c.oauth = oauth.New(oauth.Config{
		HTTP: c.http, Providers: p.cfg, Apps: p.apps, RedirectURL: p.redirect, Now: p.now,
		GoogleKeys: p.googleKeys, MicrosoftKeys: p.microsoftKeys,
	})
	c.trips = &oauth.Trips{Entries: p.entries, Keys: p.keys, Now: p.now}
	if newProviderSync != nil {
		c.slot = &syncSlot{}
	}
	return c, nil
}

// mailboxes sets the mailboxes service's provider fields: the compiled
// configuration, DKIM for provider imports (msgauth.ImportDKIM over the
// same lookup as forwarded mail, asked only for a kind whose DKIM use the
// image approves), and, when an engine can be made, the schedule and the
// view through the slot it is plugged into once made.
func (c *composedProviders) mailboxes(mc *mailboxes.Config) {
	mc.Providers = c.cfg
	if c.lookup != nil {
		mc.ImportAuth = msgauth.ImportDKIM(c.lookup)
	}
	if c.slot != nil {
		mc.Scheduler, mc.Sync = c.slot, c.slot
	}
}

// plug makes the engine over the mailboxes service, once it exists. Without
// pull request 7's engine only a dormant image composes.
func (c *composedProviders) plug(svc *mailboxes.Service, entries store.Entries, keys oauth.Keys, queue notices.Queue) error {
	if newProviderSync == nil || c.slot == nil {
		if !c.cfg.Dormant() {
			return errNoProviderSync
		}
		return nil
	}
	e, err := newProviderSync(providerSyncParts{
		Providers: c.cfg, Entries: entries, Keys: keys, Importer: svc.Importer(), Grants: svc,
		Adapters: c.adapters, Tokens: c.oauth, Notices: queue, Log: c.log, Now: c.now,
	})
	if err != nil {
		return err
	}
	if e == nil {
		return errNoProviderSync
	}
	c.sync = e
	c.slot.plug(e)
	return nil
}

// connect is the connect routes' configuration (httpapi.ConnectConfig):
// the barrier, the switches and the test subjects; OAuth and its trips;
// the mailboxes service as the provisioner and, through its importer and
// grants, the IMAP reconnect's login; Gmail's adapter for the baseline;
// the engine's buckets; the sessions; the connect-time reservations.
// Without an engine there is no budget, and no kind is ready.
func (c *composedProviders) connect(svc *mailboxes.Service, sessions httpapi.ConnectSessions) *httpapi.ConnectConfig {
	cc := &httpapi.ConnectConfig{
		Providers: c.cfg, Staging: c.staging, OAuth: c.oauth, Trips: c.trips,
		Provisioner: svc, IMAP: c.imap, IMAPAccounts: httpapi.GrantIMAPAccounts{Importer: svc.Importer(), Grants: svc},
		Gmail: c.gmail, Sessions: sessions, Reserve: c.reserve, Now: c.now,
	}
	if c.sync != nil {
		cc.Budget = c.sync.Budget
	}
	return cc
}

// reserve takes one of the connect-time reservations, waiting at most
// slotWait.
func (c *composedProviders) reserve(ctx context.Context) (func(), error) {
	t := time.NewTimer(c.slotWait)
	defer t.Stop()
	select {
	case c.slots <- struct{}{}:
		return func() { <-c.slots }, nil
	case <-t.C:
		return nil, errConnectBusy
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// run runs the engine in every enclave, when there is one.
func (c *composedProviders) run(ctx context.Context) {
	if c != nil && c.sync != nil {
		go c.sync.Run(ctx)
	}
}

// syncSlot is where the engine is plugged in for the mailboxes service,
// which is made before it: every call before then fails closed (nothing
// scheduled, nothing shown as read).
type syncSlot struct {
	e providerSync
}

var errSyncNotPlugged = errors.New("providers: the sync engine is not composed yet")

func (s *syncSlot) plug(e providerSync) { s.e = e }

// Schedule implements mailboxes.Scheduler.
func (s *syncSlot) Schedule(ctx context.Context, mailbox string, kind contracts.MailboxKind) error {
	if s.e == nil {
		return errSyncNotPlugged
	}
	return s.e.Schedule(ctx, mailbox, kind)
}

// Unschedule implements mailboxes.Scheduler.
func (s *syncSlot) Unschedule(ctx context.Context, mailbox string) error {
	if s.e == nil {
		return errSyncNotPlugged
	}
	return s.e.Unschedule(ctx, mailbox)
}

// SyncView implements mailboxes.SyncViewer.
func (s *syncSlot) SyncView(ctx context.Context, b inbox.Box, kind contracts.MailboxKind) (contracts.MailboxState, contracts.MailboxSync, error) {
	if s.e == nil {
		return "", contracts.MailboxSync{}, errSyncNotPlugged
	}
	return s.e.SyncView(ctx, b, kind)
}

// failures gives the egress's plain errors as the providers' failures (the
// egress links the standard library alone): a refusal is
// providers.ErrEgressRefused, an answer past its route's bound a Failure of
// providers.OutcomeBounds, for the call and for every read of its body.
type failures struct{ rt http.RoundTripper }

func (f failures) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := f.rt.RoundTrip(req)
	if err != nil {
		return nil, providerFailure(err)
	}
	resp.Body = failingBody{resp.Body}
	return resp, nil
}

type failingBody struct{ io.ReadCloser }

func (b failingBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		err = providerFailure(err)
	}
	return n, err
}

// providerFailure is err as the providers' failure it stands for, or err.
func providerFailure(err error) error {
	switch {
	case errors.Is(err, egress.ErrRefused):
		return providers.ErrEgressRefused
	case errors.Is(err, egress.ErrTooLarge):
		return &providers.Failure{Outcome: providers.OutcomeBounds}
	}
	return err
}

// imapDial is the IMAP dialer's dial with its refusal and bound given as
// the providers' failures.
func imapDial(d *egress.IMAPDialer) imap.Dial {
	return func(ctx context.Context, host string) (*tls.Conn, error) {
		c, err := d.Dial(ctx, host)
		if err != nil {
			return nil, providerFailure(err)
		}
		return c, nil
	}
}

// providerScopes are the scopes /status publishes, exactly as compiled
// (ADR 0042, "Scopes"): what is requested, what a grant must hold and what
// it may hold besides. TestProvidersScopesAreTheAllowlist holds them to
// oauth's checks.
var providerScopes = map[contracts.MailboxKind]attestation.ProvidersScopes{
	contracts.MailboxGmail: {
		Requested: strings.Fields(oauth.GoogleScopes),
		Must:      []string{oauth.GmailReadonly},
		May:       []string{"email", "openid"},
	},
	contracts.MailboxOutlook: {
		Requested: strings.Fields(oauth.MicrosoftScopes),
		Must:      []string{oauth.MailRead},
		May:       []string{"user.read"},
	},
}

// ready is Gmail's and IMAP's joint readiness now (ADR 0042, "Launch: one
// barrier"): the image open, an engine composed, Google's mail secret set
// for the image's identifier and the closed IMAP list's offered hosts not
// empty. A dormant image is never ready.
func (c *composedProviders) ready(ctx context.Context) bool {
	return c.cfg.Open && c.sync != nil && len(c.imap.Hosts()) > 0 && c.oauth.Ready(ctx, contracts.MailboxGmail)
}

// status is /status's providers (ADR 0042, "What /status and
// permaily-verify show"): the compiled configuration, the policy, the
// scopes and the constants; ready and each secret read now. Never a count,
// an address, an account, a mailbox or a provider's words.
func (c *composedProviders) status(ctx context.Context) *attestation.ProvidersStatus {
	st := &attestation.ProvidersStatus{
		Open: c.cfg.Open, OutlookOpen: c.cfg.OutlookOpen, StagingMode: c.cfg.StagingMode, Determination: []attestation.ProvidersDetermination{},
		Uses: map[string]attestation.ProvidersUses{}, Ready: c.ready(ctx), Kinds: map[string]attestation.ProvidersKind{},
		Scopes:   map[string]attestation.ProvidersScopes{},
		ReadOnly: true, PollSeconds: attestation.ProvidersPollSeconds,
		HistoryDays:  slices.Clone(contracts.ProviderHistoryDays),
		ClientIDs:    map[string]string{"google": c.cfg.GoogleClientID, "microsoft": c.cfg.MicrosoftClientID},
		TokenStorage: attestation.ProvidersTokenStorage,
		Egress:       attestation.ProvidersEgress{Destinations: []attestation.ProvidersDestination{}, IMAP: []attestation.ProvidersIMAPHost{}},
	}
	for _, d := range c.cfg.Determination {
		st.Determination = append(st.Determination, attestation.ProvidersDetermination{Date: d.Date, SHA256: d.SHA256})
	}
	for _, k := range contracts.MailboxProviderKinds {
		// The same three bits, as compiled.
		st.Uses[string(k)] = attestation.ProvidersUses(c.cfg.Uses[k])
		if k == contracts.MailboxIMAP {
			st.Kinds[string(k)] = attestation.ProvidersKind{}
			continue
		}
		set := c.oauth.Ready(ctx, k)
		st.Kinds[string(k)] = attestation.ProvidersKind{SecretSet: &set}
		s := providerScopes[k]
		st.Scopes[string(k)] = attestation.ProvidersScopes{Requested: slices.Clone(s.Requested), Must: slices.Clone(s.Must), May: slices.Clone(s.May)}
	}
	for _, d := range c.policy.Destinations() {
		switch d.Protocol {
		case egress.HTTPS:
			pd := attestation.ProvidersDestination{Host: d.Host, Port: d.Port, HTTP: string(d.Version), Routes: []attestation.ProvidersRoute{}}
			for _, r := range d.Routes {
				pd.Routes = append(pd.Routes, attestation.ProvidersRoute{Method: r.Method, Path: r.Path})
			}
			st.Egress.Destinations = append(st.Egress.Destinations, pd)
		case egress.IMAP:
			st.Egress.IMAP = append(st.Egress.IMAP, attestation.ProvidersIMAPHost{ID: c.imapIDs[d.Host], Host: d.Host, Port: d.Port, TLS: attestation.ProvidersIMAPTLS})
		}
	}
	if c.staging {
		st.TestSubjects = len(c.cfg.TestSubjects)
	}
	return st
}
