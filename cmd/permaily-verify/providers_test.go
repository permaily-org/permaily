package main

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/providers/egress"
	"github.com/permaily-org/permaily/internal/providers/imap"
	"github.com/permaily-org/permaily/pkg/attestation"
)

// imageProviders is /status's providers as the image composes them
// (testdata/providers-status.json, which cmd/permaily-enclave's
// TestT169TheComposedImagePublishesItsProvidersDormant checks is what the
// image says).
func imageProviders(t *testing.T) *attestation.ProvidersStatus {
	t.Helper()
	b, err := os.ReadFile("testdata/providers-status.json")
	if err != nil {
		t.Fatal(err)
	}
	var p attestation.ProvidersStatus
	if err := json.Unmarshal(b, &p); err != nil {
		t.Fatal(err)
	}
	return &p
}

// T106 (ADR 0042, E19): the verifier's pinned copy of the egress policy is
// the policy the image compiles (internal/providers/egress with the closed
// list of internal/providers/imap and Outlook off), field by field: the
// pin passes exactly the policy, and the policy with Outlook's rows fails.
func TestT106ThePinnedPolicyIsTheImages(t *testing.T) {
	published := func(outlook bool) *attestation.ProvidersStatus {
		var names []string
		ids := map[string]string{}
		for _, h := range imap.Candidates() {
			names = append(names, h.Name)
			ids[h.Name] = h.ID
		}
		pol, err := egress.New(names, outlook)
		if err != nil {
			t.Fatal(err)
		}
		p := imageProviders(t)
		p.Egress = attestation.ProvidersEgress{}
		for _, d := range pol.Destinations() {
			if d.Protocol == egress.IMAP {
				p.Egress.IMAP = append(p.Egress.IMAP, attestation.ProvidersIMAPHost{ID: ids[d.Host], Host: d.Host, Port: d.Port, TLS: attestation.ProvidersIMAPTLS})
				continue
			}
			pd := attestation.ProvidersDestination{Host: d.Host, Port: d.Port, HTTP: string(d.Version)}
			for _, r := range d.Routes {
				pd.Routes = append(pd.Routes, attestation.ProvidersRoute{Method: r.Method, Path: r.Path})
			}
			p.Egress.Destinations = append(p.Egress.Destinations, pd)
		}
		return p
	}
	if _, err := checkProviders(published(false)); err != nil {
		t.Fatalf("the image's policy: %v", err)
	}
	if _, err := checkProviders(published(true)); err == nil || !strings.Contains(err.Error(), "while Outlook is off") {
		t.Fatalf("the policy with Outlook's rows: %v", err)
	}
	if _, err := checkProviders(imageProviders(t)); err != nil {
		t.Fatalf("what the image publishes: %v", err)
	}
}

// The verifier pins the determination this release compiles:
// deploy/enclave.json's providers (open, outlook_open, the determination,
// the uses), so the verifier of a release passes only an image that
// compiles what that release's source says (T53, T128's dormant half).
func TestThePinnedDeterminationIsTheReleases(t *testing.T) {
	raw, err := os.ReadFile("../../deploy/enclave.json")
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Providers struct {
			Open          bool                                 `json:"open"`
			OutlookOpen   bool                                 `json:"outlook_open"`
			Uses          map[string]attestation.ProvidersUses `json:"uses"`
			Determination []attestation.ProvidersDetermination `json:"determination"`
		} `json:"providers"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	pin := providersPinnedDetermination()
	p := cfg.Providers
	if p.Open != pin.Open || p.OutlookOpen != pin.OutlookOpen || len(p.Determination) != len(pin.Determination) || len(p.Uses) != len(pin.Uses) {
		t.Fatalf("deploy/enclave.json's providers %+v, the pin %+v", p, pin)
	}
	for i := range p.Determination {
		if p.Determination[i] != pin.Determination[i] {
			t.Fatalf("determination %d: %+v, pinned %+v", i, p.Determination[i], pin.Determination[i])
		}
	}
	for k, u := range p.Uses {
		if w, ok := pin.Uses[k]; !ok || w != u {
			t.Fatalf("uses of %s: %+v, pinned %+v", k, u, w)
		}
	}
	if pin.Open || pin.OutlookOpen {
		t.Fatal("this release is dormant: the verifier pins providers.open and providers.outlook_open false")
	}
}

// /status's providers in permaily-verify: checked whatever is skipped,
// printed when they pass, the whole host failed when they do not (T53,
// T199), and an image that publishes none (one older than this verifier,
// v0.23.0) passes as before.
func TestCheckStatusProviders(t *testing.T) {
	now := time.Date(2026, 12, 24, 8, 0, 0, 0, time.UTC)
	host := hostResult{URL: "https://app.example.org", SPKIHash: "ab"}
	r := checkStatus(&attestation.Status{Commit: "abc", Providers: imageProviders(t)}, host, imageA, kmsOptions{now: now, skip: true})
	if !r.OK || r.Providers == nil {
		t.Fatalf("a dormant image: %+v", r)
	}
	var out bytes.Buffer
	printHuman(&out, "test", map[uint][]byte{0: {1}, 1: {2}, 2: {3}}, []hostResult{r})
	for _, want := range []string{"providers: dormant: no provider mailbox can be connected; Outlook off; no determination; read-only, polled every 300s",
		"gmail model closed, vendors closed, DKIM closed", "provider egress, as pinned: gmail.googleapis.com:443 (h2)", "imap.fastmail.com:993"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the output does not say %q:\n%s", want, out.String())
		}
	}
	for name, breakIt := range map[string]func(*attestation.ProvidersStatus){
		"open": func(p *attestation.ProvidersStatus) { p.Open = true },
		"a Microsoft row": func(p *attestation.ProvidersStatus) {
			p.Egress.Destinations = append(p.Egress.Destinations, attestation.ProvidersDestination{Host: "graph.microsoft.com", Port: 443, HTTP: "h2"})
		},
		"an IMAP host":  func(p *attestation.ProvidersStatus) { p.Egress.IMAP = p.Egress.IMAP[1:] },
		"polled faster": func(p *attestation.ProvidersStatus) { p.PollSeconds = 60 },
	} {
		p := imageProviders(t)
		breakIt(p)
		r := checkStatus(&attestation.Status{Commit: "abc", Providers: p}, host, imageA, kmsOptions{now: now, skip: true})
		if r.OK || r.Providers != nil || !strings.HasPrefix(r.Error, "providers: ") {
			t.Errorf("%s: %+v", name, r)
		}
	}
	if r := checkStatus(&attestation.Status{Commit: "abc"}, host, imageA, kmsOptions{now: now, skip: true}); !r.OK || r.Providers != nil {
		t.Fatalf("an image that says nothing of providers: %+v", r)
	}
}
