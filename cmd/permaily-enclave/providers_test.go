package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/inbox"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/egress"
	"github.com/permaily-org/permaily/internal/providers/oauth"
	"github.com/permaily-org/permaily/internal/services/providersync"
	"github.com/permaily-org/permaily/internal/store"
)

// testApps are the mail applications' secrets, as the operator set them.
type testApps struct {
	mu   sync.Mutex
	apps map[string][2]string
}

func (a *testApps) MailApp(_ context.Context, name string) (string, string, bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	v, ok := a.apps[name]
	return v[0], v[1], ok, nil
}

func (a *testApps) set(name, id, secret string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.apps == nil {
		a.apps = map[string][2]string{}
	}
	a.apps[name] = [2]string{id, secret}
}

// noDial is a provider egress that reaches nothing, counting each try.
type noDial struct {
	mu    sync.Mutex
	tries int
}

func (d *noDial) dial(context.Context) (net.Conn, error) {
	d.mu.Lock()
	d.tries++
	d.mu.Unlock()
	return nil, errors.New("no proxy here")
}

// testProviders composes providers as the image does over cfg, with a
// dial that reaches nothing.
func testProviders(t *testing.T, cfg providers.Config, apps *testApps) (*composedProviders, *noDial) {
	t.Helper()
	d := &noDial{}
	c, err := composeProviders(providersParts{
		cfg: cfg, dial: d.dial, apps: apps, entries: store.NewMemory(), keys: rootKeys{"the root secret"},
		redirect: "https://app.permaily.com/api/v1/mailboxes/connect/callback",
	})
	if err != nil {
		t.Fatal(err)
	}
	return c, d
}

// The production image's providers, as nix/eif.nix passes them.
func imageProviders(t *testing.T) providers.Config {
	t.Helper()
	cfg, err := parseImage(providersArgs(t, readProviders(t, false)))
	if err != nil {
		t.Fatal(err)
	}
	return cfg.providers
}

// T169 (pull request 9's composed half), T199's /status half, T106's image
// half: the composed image publishes providers.open false at /status, with
// every use closed, no determination, the complete egress policy (Google's
// three destinations and the nine IMAP hosts, no Microsoft destination
// while Outlook is off) and nothing a person did: exactly
// permaily-verify's testdata/providers-status.json, which its pin passes.
// No secret is set, so nothing is ready, whatever the operator later sets:
// a dormant image is never ready.
func TestT169TheComposedImagePublishesItsProvidersDormant(t *testing.T) {
	apps := &testApps{}
	c, _ := testProviders(t, imageProviders(t), apps)
	got, err := json.Marshal(c.status(context.Background()))
	if err != nil {
		t.Fatal(err)
	}
	golden, err := os.ReadFile("../permaily-verify/testdata/providers-status.json")
	var compact bytes.Buffer
	if err == nil {
		err = json.Compact(&compact, golden)
	}
	if err != nil || compact.String() != string(got) {
		t.Fatalf("permaily-verify's testdata/providers-status.json is not what the image says (%v): write it as\n%s", err, got)
	}
	for _, never := range []string{`"host":"login.microsoftonline.com"`, `"host":"graph.microsoft.com"`, `"open":true`, `"outlook_open":true`, `"ready":true`, `"test_subjects"`} {
		if strings.Contains(string(got), never) {
			t.Errorf("/status's providers say %s", never)
		}
	}
	// The operator sets Google's secret while the image is dormant: it is
	// said set, and nothing is ready.
	apps.set(oauth.AppGoogle, "client.apps.googleusercontent.com", "a secret")
	st := c.status(context.Background())
	if st.Ready || *st.Kinds["gmail"].SecretSet {
		t.Fatalf("an image with no client identifier: %+v", st.Kinds)
	}
	cfg := imageProviders(t)
	cfg.GoogleClientID = "client.apps.googleusercontent.com"
	c, d := testProviders(t, cfg, apps)
	if st := c.status(context.Background()); st.Ready || !*st.Kinds["gmail"].SecretSet || *st.Kinds["outlook"].SecretSet {
		t.Fatalf("a dormant image with Google's secret: ready %t, kinds %+v", st.Ready, st.Kinds)
	}
	if d.tries != 0 {
		t.Fatalf("/status dialled the provider egress %d times", d.tries)
	}
	// A staging image says how many test subjects it compiles.
	c.staging = true
	if st := c.status(context.Background()); st.TestSubjects != len(cfg.TestSubjects) {
		t.Fatal(st.TestSubjects)
	}
}

// fakeSync is a test's sync engine: it schedules into memory, shows every
// mailbox syncing, polls nothing, and charges nothing.
type fakeSync struct {
	mu        sync.Mutex
	scheduled map[string]contracts.MailboxKind
	runs      int
}

func (f *fakeSync) Schedule(_ context.Context, mailbox string, kind contracts.MailboxKind) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.scheduled == nil {
		f.scheduled = map[string]contracts.MailboxKind{}
	}
	f.scheduled[mailbox] = kind
	return nil
}

func (f *fakeSync) Unschedule(_ context.Context, mailbox string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.scheduled, mailbox)
	return nil
}

func (f *fakeSync) SyncView(context.Context, inbox.Box, contracts.MailboxKind) (contracts.MailboxState, contracts.MailboxSync, error) {
	return contracts.MailboxSyncing, contracts.MailboxSync{}, nil
}

func (f *fakeSync) Run(ctx context.Context) {
	f.mu.Lock()
	f.runs++
	f.mu.Unlock()
	<-ctx.Done()
}

func (f *fakeSync) Budget(contracts.MailboxKind) providers.Budget { return freeBudget{} }

// freeBudget charges nothing.
type freeBudget struct{}

func (freeBudget) Charge(ctx context.Context, _ int) error { return ctx.Err() }

// withSync plugs a fake engine in for the test, as pull request 7 will
// plug its own.
func withSync(t *testing.T) *fakeSync {
	t.Helper()
	f := &fakeSync{}
	prev := newProviderSync
	newProviderSync = func(providerSyncParts) (providerSync, error) { return f, nil }
	t.Cleanup(func() { newProviderSync = prev })
	return f
}

// openProviders is a configuration ADR 0042 allows with providers open and
// every use closed: Google's client identifier and a determination.
func openProviders() providers.Config {
	c := providers.Closed()
	c.Open = true
	c.GoogleClientID = "client.apps.googleusercontent.com"
	c.Determination = []providers.Determination{{Date: "2026-12-24", SHA256: strings.Repeat("a", 64)}}
	return c
}

// The engine's one place (pull request 7): an image whose providers are
// open does not compose, and does not start, without it; with an engine
// plugged in it composes, the mailboxes service's schedule and view go to
// the engine, the connect routes are given its buckets, and every enclave
// runs it. A dormant image composes either way, and without an engine its
// mailboxes service has no schedule and its connect routes no budget, so
// no kind is ever ready.
func TestTheSyncEngineIsPluggedInAtOnePlace(t *testing.T) {
	if newProviderSync != nil {
		t.Skip("pull request 7's engine is composed: TestT116… and the engine's own tests hold the open image")
	}
	_, err := composeProviders(providersParts{cfg: openProviders(), dial: (&noDial{}).dial, apps: &testApps{}, entries: store.NewMemory(), keys: rootKeys{"r"}, redirect: "https://app/cb"})
	if !errors.Is(err, errNoProviderSync) {
		t.Fatalf("an open image composed without an engine: %v", err)
	}
	outlook := openProviders()
	outlook.OutlookOpen, outlook.MicrosoftClientID = true, "microsoft-client"
	if !errors.Is(providersStartable(outlook, providers.Production), errNoProviderSync) || !errors.Is(providersStartable(openProviders(), providers.Production), errNoProviderSync) {
		t.Fatal("the start check let an open image start without an engine")
	}
	var logs bytes.Buffer
	cfg := config{domain: "permaily.test", acmeDirectory: "unused", providers: openProviders()}
	if err := run(cfg, slog.New(slog.NewJSONHandler(&logs, nil))); !errors.Is(err, errNoProviderSync) || logs.Len() != 0 {
		t.Fatalf("an open image started: %v %s", err, logs.String())
	}

	dormant, _ := testProviders(t, imageProviders(t), &testApps{})
	if dormant.slot != nil || dormant.sync != nil || dormant.connect(nil, nil).Budget != nil {
		t.Fatal("a dormant image without an engine scheduled, viewed or budgeted something")
	}
	if err := dormant.plug(nil, store.NewMemory(), rootKeys{"r"}, nil); err != nil {
		t.Fatal(err)
	}

	f := withSync(t)
	c, err := composeProviders(providersParts{cfg: openProviders(), dial: (&noDial{}).dial, apps: &testApps{}, entries: store.NewMemory(), keys: rootKeys{"r"}, redirect: "https://app/cb"})
	if err != nil || c.slot == nil {
		t.Fatalf("with an engine: %v", err)
	}
	// Before it is plugged, the slot schedules nothing and shows nothing.
	if err := c.slot.Schedule(context.Background(), "mbx_1", contracts.MailboxGmail); !errors.Is(err, errSyncNotPlugged) {
		t.Fatal(err)
	}
	if _, _, err := c.slot.SyncView(context.Background(), inbox.Box{}, contracts.MailboxGmail); !errors.Is(err, errSyncNotPlugged) {
		t.Fatal(err)
	}
	c.sync = f
	c.slot.plug(f)
	if err := c.slot.Schedule(context.Background(), "mbx_1", contracts.MailboxGmail); err != nil || f.scheduled["mbx_1"] != contracts.MailboxGmail {
		t.Fatal(err)
	}
	if c.connect(nil, nil).Budget == nil {
		t.Fatal("the connect routes were not given the engine's buckets")
	}
	ctx, cancel := context.WithCancel(context.Background())
	c.run(ctx)
	deadline := time.Now().Add(5 * time.Second)
	for {
		f.mu.Lock()
		runs := f.runs
		f.mu.Unlock()
		if runs == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the engine was not run")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	// An engine that cannot be made fails the composition.
	newProviderSync = func(providerSyncParts) (providerSync, error) { return nil, errors.New("no engine") }
	if err := c.plug(nil, store.NewMemory(), rootKeys{"r"}, nil); err == nil {
		t.Fatal("an engine that failed was plugged in")
	}
}

// failedRT answers every request with err, or a body that fails with
// bodyErr.
type failedRT struct{ err, bodyErr error }

func (f failedRT) RoundTrip(*http.Request) (*http.Response, error) {
	if f.err != nil {
		return nil, f.err
	}
	return &http.Response{StatusCode: 200, Body: io.NopCloser(io.MultiReader(strings.NewReader("ab"), errReader{f.bodyErr}))}, nil
}

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }

// The egress's plain errors are given as the providers' failures (graph's
// egress_test.go's composed, in the image): a refusal is ErrEgressRefused,
// an answer past its bound a Failure of OutcomeBounds, for the call, for
// every read of its body and for the IMAP dial; any other error is left
// as it is. Through the real policy too: a request off the policy, and an
// IMAP host off the list, are refused before anything is dialled.
func TestTheEgressFailsAsTheProviders(t *testing.T) {
	wrapped := func(e error) error { return fmt.Errorf("call: %w", e) }
	_, err := failures{failedRT{err: wrapped(egress.ErrRefused)}}.RoundTrip(httpRequest(t, "https://gmail.googleapis.com/"))
	if !errors.Is(err, providers.ErrEgressRefused) {
		t.Fatalf("a refusal: %v", err)
	}
	_, err = failures{failedRT{err: wrapped(egress.ErrTooLarge)}}.RoundTrip(httpRequest(t, "https://gmail.googleapis.com/"))
	var f *providers.Failure
	if !errors.As(err, &f) || f.Outcome != providers.OutcomeBounds {
		t.Fatalf("too large: %v", err)
	}
	other := errors.New("reset")
	if _, err := (failures{failedRT{err: other}}).RoundTrip(httpRequest(t, "https://gmail.googleapis.com/")); !errors.Is(err, other) {
		t.Fatalf("another error: %v", err)
	}
	for _, tc := range []struct {
		bodyErr error
		want    func(error) bool
	}{
		{wrapped(egress.ErrTooLarge), func(err error) bool { return errors.As(err, &f) && f.Outcome == providers.OutcomeBounds }},
		{wrapped(egress.ErrRefused), func(err error) bool { return errors.Is(err, providers.ErrEgressRefused) }},
		{other, func(err error) bool { return errors.Is(err, other) }},
		{io.EOF, func(err error) bool { return errors.Is(err, io.EOF) }},
	} {
		resp, err := failures{failedRT{bodyErr: tc.bodyErr}}.RoundTrip(httpRequest(t, "https://gmail.googleapis.com/"))
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(resp.Body)
		if string(b) != "ab" || errors.Is(tc.bodyErr, io.EOF) != (err == nil) || err != nil && !tc.want(err) {
			t.Errorf("a body failing with %v: %q %v", tc.bodyErr, b, err)
		}
	}

	c, d := testProviders(t, imageProviders(t), &testApps{})
	for _, u := range []string{"https://graph.microsoft.com/v1.0/me/messages/x", "https://gmail.googleapis.com/gmail/v1/users/me/labels", "https://example.org/"} {
		if _, err := c.http.RoundTrip(httpRequest(t, u)); !errors.Is(err, providers.ErrEgressRefused) {
			t.Errorf("%s: %v", u, err)
		}
	}
	names, _ := imapListed()
	dial := imapDial(c.policy.IMAP(egress.Config{Dial: d.dial}))
	if _, err := dial(context.Background(), "imap.example.org"); !errors.Is(err, providers.ErrEgressRefused) {
		t.Fatalf("an IMAP host off the list: %v", err)
	}
	if d.tries != 0 {
		t.Fatalf("a refusal dialled %d times", d.tries)
	}
	if _, err := dial(context.Background(), names[0]); err == nil || errors.Is(err, providers.ErrEgressRefused) || d.tries != 1 {
		t.Fatalf("a listed host: %v, %d dials", err, d.tries)
	}
}

func httpRequest(t *testing.T, u string) *http.Request {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, u, nil)
	if err != nil {
		t.Fatal(err)
	}
	return req
}

// /status's scopes are exactly oauth's allowlist: what a grant must hold
// and may hold is accepted, nothing else is, and what is requested is the
// compiled request.
func TestProvidersScopesAreTheAllowlist(t *testing.T) {
	g := providerScopes[contracts.MailboxGmail]
	if got, err := oauth.GoogleGranted(strings.Join(append(slices.Clone(g.Must), g.May...), " ")); err != nil || !slices.Equal(got, []string{"email", oauth.GmailReadonly, "openid"}) {
		t.Fatalf("Google: %v %v", got, err)
	}
	if _, err := oauth.GoogleGranted(strings.Join(g.May, " ")); err == nil {
		t.Fatal("Google without its must")
	}
	if _, err := oauth.GoogleGranted(oauth.GmailReadonly + " https://www.googleapis.com/auth/gmail.modify"); err == nil {
		t.Fatal("Google with a scope that writes")
	}
	m := providerScopes[contracts.MailboxOutlook]
	if got, err := oauth.MicrosoftGranted(strings.Join(append(slices.Clone(m.Must), m.May...), " ")); err != nil || !slices.Equal(got, []string{oauth.MailRead, "user.read"}) {
		t.Fatalf("Microsoft: %v %v", got, err)
	}
	if _, err := oauth.MicrosoftGranted("mail.read mail.send"); err == nil {
		t.Fatal("Microsoft with a scope that sends")
	}
	if strings.Join(g.Requested, " ") != oauth.GoogleScopes || strings.Join(m.Requested, " ") != oauth.MicrosoftScopes {
		t.Fatal("the requested scopes are not the compiled ones")
	}
	if _, ok := providerScopes[contracts.MailboxIMAP]; ok {
		t.Fatal("IMAP asks no scope")
	}
}

// The connect-time class (ADR 0042, "Memory"): four reservations at once;
// a fifth waits, and past its wait is refused before anything of the
// provider is read; one given back is taken again.
func TestConnectTimeReservations(t *testing.T) {
	c, _ := testProviders(t, imageProviders(t), &testApps{})
	if connectSlots != 4 || cap(c.slots) != 4 || c.slotWait != 10*time.Second {
		t.Fatalf("%d slots, %s", cap(c.slots), c.slotWait)
	}
	c.slotWait = 50 * time.Millisecond
	var releases []func()
	for range 4 {
		r, err := c.reserve(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		releases = append(releases, r)
	}
	if _, err := c.reserve(context.Background()); !errors.Is(err, errConnectBusy) {
		t.Fatalf("a fifth: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.reserve(ctx); err == nil {
		t.Fatal("a request already ended took one")
	}
	releases[0]()
	if r, err := c.reserve(context.Background()); err != nil {
		t.Fatal(err)
	} else {
		r()
	}
}

// The memory the record sizes (ADR 0042, "Memory"): the pool's classes at
// once fit ProviderBytes, and ADR 0026's 1,032 MiB at every limit with the
// whole pool counted (1,352 MiB) fits the runtime's bound, GOMEMLIMIT in
// nix/eif.nix, which fits the enclave's memory in deploy/tofu.
func TestTheProvidersPoolFitsTheImage(t *testing.T) {
	const mib = 1 << 20
	classes := providersync.RawImports*providersync.RawImportBytes + providersync.PageReservations*providersync.PageBytes +
		4*providersync.IMAPSessionBytes + providersync.Connections*providersync.ConnectionBytes + providersync.ConnectRequests*providersync.ConnectBytes
	if classes > providersync.ProviderBytes || classes/mib != 289 || providersync.ProviderBytes != 320*mib {
		t.Fatalf("the classes hold %d MiB of a %d MiB pool", classes/mib, providersync.ProviderBytes/mib)
	}
	eif, err := os.ReadFile("../../nix/eif.nix")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`gomemlimit \? "(\d+)MiB"`).FindSubmatch(eif)
	tofu, err := os.ReadFile("../../deploy/tofu/variables.tf")
	if err != nil {
		t.Fatal(err)
	}
	e := regexp.MustCompile(`(?s)variable "enclave_memory_mib".*?default\s*=\s*(\d+)`).FindSubmatch(tofu)
	if m == nil || e == nil {
		t.Fatal("GOMEMLIMIT or the enclave's memory is not where it was")
	}
	limit, _ := strconv.Atoi(string(m[1]))
	enclave, _ := strconv.Atoi(string(e[1]))
	const adr0026 = 1032
	if total := adr0026 + providersync.ProviderBytes/mib; total != 1352 || total > limit || limit >= enclave {
		t.Fatalf("%d MiB at every limit, GOMEMLIMIT %d MiB, the enclave %d MiB", total, limit, enclave)
	}
}

// The web app offers history only up to the retention by default (ADR
// 0042, choice 5): its MAILBOX_RETENTION_DEFAULT is the service's.
func TestTheWebAppsRetentionIsTheServices(t *testing.T) {
	src, err := os.ReadFile("../../web/src/lib/api.ts")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^export const MAILBOX_RETENTION_DEFAULT = (\d+)$`).FindSubmatch(src)
	if m == nil {
		t.Fatal("web/src/lib/api.ts has no MAILBOX_RETENTION_DEFAULT")
	}
	if got, _ := strconv.Atoi(string(m[1])); got != contracts.MailboxRetentionDefault {
		t.Fatalf("the web app's retention is %d days, the service's %d", got, contracts.MailboxRetentionDefault)
	}
}

// stagingConfig is the image's configuration of deploy/enclave.json,
// production's or staging's (its object over production's), read as
// nix/eif.nix passes it.
func stagingConfig(t *testing.T, staging bool) config {
	t.Helper()
	raw, err := os.ReadFile("../../deploy/enclave.json")
	if err != nil {
		t.Fatal(err)
	}
	type deployment struct {
		Table        string `json:"dynamodb_table"`
		Bucket       string `json:"s3_bucket"`
		AnchorBucket string `json:"anchor_bucket"`
		Workflow     string `json:"release_workflow"`
		Ref          string `json:"release_ref"`
		RefPrefix    string `json:"release_ref_prefix"`
	}
	var top struct {
		deployment
		Staging deployment `json:"staging"`
	}
	if err := json.Unmarshal(raw, &top); err != nil {
		t.Fatal(err)
	}
	d := top.deployment
	if staging {
		d = top.Staging
	}
	var c config
	c.dynamoTable, c.s3Bucket, c.anchorBucket = d.Table, d.Bucket, d.AnchorBucket
	c.releases.Workflow, c.releases.Ref, c.releases.RefPrefix = d.Workflow, d.Ref, d.RefPrefix
	return c
}

// The staging mode belongs to the staging deployment alone (ADR 0042,
// item 13): deploy/enclave.json's staging object is staging's provenance
// and storage and production's is neither, each part on its own; the
// image's start refuses the mode in production's, and takes it in
// staging's (with an engine, test subjects and every use closed);
// nix/eif.nix refuses to evaluate a production image with it, and the
// flake builds that refusal in CI.
func TestTheStagingImageIsStagings(t *testing.T) {
	prod, stg := stagingConfig(t, false), stagingConfig(t, true)
	if imageOf(prod) != providers.Production {
		t.Fatalf("production is taken for staging: %+v", imageOf(prod))
	}
	if img := imageOf(stg); !img.StagingProvenance || !img.StagingStorage {
		t.Fatalf("staging is not staging's: %+v", img)
	}
	for name, change := range map[string]func(c *config){
		"production's workflow": func(c *config) { c.releases.Workflow = prod.releases.Workflow },
		"production's ref":      func(c *config) { c.releases.Ref = "refs/heads/main" },
		"no ref prefix":         func(c *config) { c.releases.RefPrefix = "" },
		"another prefix":        func(c *config) { c.releases.RefPrefix = "refs/heads/" },
	} {
		c := stg
		change(&c)
		if imageOf(c).StagingProvenance {
			t.Errorf("%s: still staging's provenance", name)
		}
	}
	for name, change := range map[string]func(c *config){
		"production's table":         func(c *config) { c.dynamoTable = prod.dynamoTable },
		"production's bucket":        func(c *config) { c.s3Bucket = prod.s3Bucket },
		"production's anchor bucket": func(c *config) { c.anchorBucket = prod.anchorBucket },
	} {
		c := stg
		change(&c)
		if imageOf(c).StagingStorage {
			t.Errorf("%s: still staging's storage", name)
		}
	}
	mode := providers.Closed()
	mode.Open, mode.StagingMode, mode.GoogleClientID = true, true, "client.apps.googleusercontent.com"
	mode.TestSubjects = []providers.Subject{{Kind: contracts.MailboxGmail, ID: "110248495921238986420"}}
	withSync(t)
	if err := providersStartable(mode, imageOf(prod)); !errors.Is(err, providers.ErrConfig) {
		t.Fatalf("production started in staging mode: %v", err)
	}
	if err := providersStartable(mode, imageOf(stg)); err != nil {
		t.Fatalf("staging in staging mode: %v", err)
	}
	var logs bytes.Buffer
	prod.domain, prod.acmeDirectory, prod.providers = "permaily.test", "unused", mode
	if err := run(prod, slog.New(slog.NewJSONHandler(&logs, nil))); !errors.Is(err, providers.ErrConfig) || logs.Len() != 0 {
		t.Fatalf("production ran in staging mode: %v %s", err, logs.String())
	}
	eif, err := os.ReadFile("../../nix/eif.nix")
	if err != nil {
		t.Fatal(err)
	}
	flake, err := os.ReadFile("../../flake.nix")
	if err != nil {
		t.Fatal(err)
	}
	ci, err := os.ReadFile("../../.github/workflows/ci.yml")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(eif), "lib.assertMsg (!stagingMode || staging)") || !strings.Contains(string(eif), "stagingModeArg") ||
		!strings.Contains(string(flake), "staging-mode-refused") || !strings.Contains(string(ci), ".#staging-mode-refused") {
		t.Fatal("nix/eif.nix no longer refuses the staging mode in a production image, or CI no longer builds that refusal")
	}
}
