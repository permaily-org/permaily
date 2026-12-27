package main

import (
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/permaily-org/permaily/pkg/attestation"
)

// What this verifier pins of reading mail from providers (ADR 0042, "What
// /status and permaily-verify show"), written out from its release's
// source: the determination this release compiles (deploy/enclave.json's
// providers: dormant, every use closed, no determination; the opening
// release, pull request 10, changes it) and its provider egress policy
// (internal/providers/egress with the closed IMAP list of
// internal/providers/imap and Outlook off). TestT106ThePinnedPolicyIsTheImages
// compares each with what the image compiles, field by field.

// providersPinnedDetermination is the determination this release compiles.
func providersPinnedDetermination() attestation.ProvidersPin {
	closed := attestation.ProvidersUses{}
	return attestation.ProvidersPin{
		Open: false, OutlookOpen: false,
		Determination: []attestation.ProvidersDetermination{},
		Uses:          map[string]attestation.ProvidersUses{"gmail": closed, "outlook": closed, "imap": closed},
	}
}

// providersPinnedEgress is the provider egress policy this release
// compiles: Google's three destinations over HTTP/2 and the nine hosts of
// the closed IMAP list on 993 with implicit TLS; no Microsoft destination
// while Outlook is off (decision 18).
func providersPinnedEgress() attestation.ProvidersEgress {
	get := func(paths ...string) []attestation.ProvidersRoute {
		var out []attestation.ProvidersRoute
		for _, p := range paths {
			out = append(out, attestation.ProvidersRoute{Method: "GET", Path: p})
		}
		return out
	}
	imap := func(id, host string) attestation.ProvidersIMAPHost {
		return attestation.ProvidersIMAPHost{ID: id, Host: host, Port: 993, TLS: attestation.ProvidersIMAPTLS}
	}
	return attestation.ProvidersEgress{
		Destinations: []attestation.ProvidersDestination{
			{Host: "gmail.googleapis.com", Port: 443, HTTP: "h2", Routes: get(
				"/gmail/v1/users/me/profile", "/gmail/v1/users/me/history", "/gmail/v1/users/me/messages", "/gmail/v1/users/me/messages/{id}")},
			{Host: "oauth2.googleapis.com", Port: 443, HTTP: "h2", Routes: []attestation.ProvidersRoute{{Method: "POST", Path: "/token"}}},
			{Host: "www.googleapis.com", Port: 443, HTTP: "h2", Routes: get("/oauth2/v3/certs")},
		},
		IMAP: []attestation.ProvidersIMAPHost{
			imap("aol", "imap.aol.com"),
			imap("fastmail", "imap.fastmail.com"),
			imap("gmx-com", "imap.gmx.com"),
			imap("gmx-net", "imap.gmx.net"),
			imap("icloud", "imap.mail.me.com"),
			imap("yahoo", "imap.mail.yahoo.com"),
			imap("zoho-eu", "imap.zoho.eu"),
			imap("zoho", "imap.zoho.com"),
			imap("zoho-pro", "imappro.zoho.com"),
		},
	}
}

// providersReadOnlyScopes are, by kind, every scope a grant may be asked
// for, must hold or may hold: Google's openid, email (and its long form)
// and gmail.readonly; Microsoft's four OpenID scopes, Mail.Read in both
// forms and user.read. None writes, moves or sends.
var providersReadOnlyScopes = map[string][]string{
	"gmail": {"openid", "email", "https://www.googleapis.com/auth/userinfo.email", "https://www.googleapis.com/auth/gmail.readonly"},
	"outlook": {"openid", "email", "profile", "offline_access", "https://graph.microsoft.com/Mail.Read",
		"mail.read", "https://graph.microsoft.com/mail.read", "user.read"},
}

// providersPin is everything this verifier pins of providers.
func providersPin() attestation.ProvidersPin {
	pin := providersPinnedDetermination()
	pin.Egress = providersPinnedEgress()
	pin.ReadOnlyScopes = providersReadOnlyScopes
	return pin
}

// checkProviders checks what the enclave publishes of providers against
// this verifier's pin (attestation.ProvidersStatus.Check): it fails when
// the egress differs in any way, a scope is not read-only, the mailbox may
// be changed, mail is pushed, polling is more often than every five
// minutes, or the determination is not this release's, a Microsoft
// destination included while Outlook is off.
func checkProviders(p *attestation.ProvidersStatus) (*attestation.ProvidersStatus, error) {
	if err := p.Check(providersPin()); err != nil {
		return nil, err
	}
	return p, nil
}

// stagingVerification is what -staging-providers pins of a staging image
// in the providers' staging mode: how many test subjects it compiles, and
// whether it must say it is ready.
type stagingVerification struct {
	testSubjects int
	ready        bool
}

// stagingFlags reads -staging-providers and its two pins: neither pin
// without the flag, and the flag only with both.
func stagingFlags(on bool, subjects int, ready string) (*stagingVerification, error) {
	if !on {
		if subjects != -1 || ready != "" {
			return nil, errors.New("-staging-test-subjects and -staging-ready are for -staging-providers, a staging verification")
		}
		return nil, nil
	}
	if subjects < 1 {
		return nil, errors.New("-staging-providers needs -staging-test-subjects, the staging image's number of test subjects (at least 1)")
	}
	if ready != "true" && ready != "false" {
		return nil, errors.New("-staging-providers needs -staging-ready true or false")
	}
	return &stagingVerification{testSubjects: subjects, ready: ready == "true"}, nil
}

// verificationOf names what was verified: "production", or "staging".
func verificationOf(s *stagingVerification) string {
	if s != nil {
		return "staging"
	}
	return "production"
}

// checkStagingProviders checks a staging image's providers against what
// -staging-providers pins (attestation.ProvidersStatus.CheckStaging), with
// the release's egress policy and read-only scopes.
func checkStagingProviders(p *attestation.ProvidersStatus, s stagingVerification) (*attestation.ProvidersStatus, error) {
	if err := p.CheckStaging(attestation.ProvidersStagingPin{
		TestSubjects: s.testSubjects, Ready: s.ready, Egress: providersPinnedEgress(), ReadOnlyScopes: providersReadOnlyScopes,
	}); err != nil {
		return nil, err
	}
	return p, nil
}

// printVerification ends a staging verification's output in words no
// production verification prints.
func printVerification(w io.Writer, s *stagingVerification, ok bool) {
	if s == nil {
		return
	}
	if ok {
		fmt.Fprintln(w, "\nSTAGING VERIFICATION PASSED: a staging image in the providers' staging mode, as asked. This is not a verification of production, and production's verifier refuses this image.")
		return
	}
	fmt.Fprintln(w, "\nSTAGING VERIFICATION FAILED: this is not a verification of production either.")
}

// printProviders describes reading mail from providers.
func printProviders(w io.Writer, p *attestation.ProvidersStatus) {
	if p == nil {
		return
	}
	state := "dormant: no provider mailbox can be connected"
	switch {
	case p.StagingMode:
		state = fmt.Sprintf("STAGING MODE: open for %d test subjects with no legal determination, every use closed, ready %t", p.TestSubjects, p.Ready)
	case p.Open && p.Ready:
		state = "open and ready"
	case p.Open:
		state = "open, not ready (a secret or the IMAP list missing)"
	}
	outlook := "Outlook off"
	if p.OutlookOpen {
		outlook = "Outlook open"
	}
	determination := "no determination"
	if len(p.Determination) > 0 {
		var ds []string
		for _, d := range p.Determination {
			ds = append(ds, d.Date+" "+d.SHA256)
		}
		determination = "determination " + strings.Join(ds, ", ")
	}
	fmt.Fprintf(w, "      providers: %s; %s; %s; read-only, polled every %ds, no push, no revocation call; tokens %s\n",
		state, outlook, determination, p.PollSeconds, strings.ReplaceAll(p.TokenStorage, "_", " "))
	kinds := make([]string, 0, len(p.Uses))
	for k := range p.Uses {
		kinds = append(kinds, k)
	}
	sort.Strings(kinds)
	var uses []string
	for _, k := range kinds {
		u := p.Uses[k]
		uses = append(uses, fmt.Sprintf("%s model %s, vendors %s, DKIM %s", k, openClosed(u.Model), openClosed(u.Vendors), openClosed(u.DKIM)))
	}
	fmt.Fprintf(w, "      uses: %s\n", strings.Join(uses, "; "))
	var hosts []string
	for _, d := range p.Egress.Destinations {
		hosts = append(hosts, fmt.Sprintf("%s:%d (%s)", d.Host, d.Port, d.HTTP))
	}
	for _, h := range p.Egress.IMAP {
		hosts = append(hosts, fmt.Sprintf("%s:%d", h.Host, h.Port))
	}
	fmt.Fprintf(w, "      provider egress, as pinned: %s\n", strings.Join(hosts, ", "))
}

func openClosed(b bool) string {
	if b {
		return "open"
	}
	return "closed"
}
