package attestation

import (
	"errors"
	"fmt"
	"slices"
)

// ProvidersStatus is what an enclave publishes of reading mail from
// providers (ADR 0042, "What /status and permaily-verify show"), in
// Status.Providers. Pull request 0 of ADR 0042 defines it; pull request 9
// fills it from the image's configuration, the providers' applications and
// the provider egress policy, and adds permaily-verify's checks against its
// pinned policy and determination. Everything but Ready and each kind's
// SecretSet is compiled into the image. It never holds a count, an
// address, an account, a mailbox identifier or a provider's error text.
type ProvidersStatus struct {
	// Open is the barrier: false in every release before the opening one.
	Open bool `json:"open"`
	// OutlookOpen is Outlook's own switch: false in every release before
	// Outlook's.
	OutlookOpen bool `json:"outlook_open"`
	// StagingMode is the explicit staging mode: an image of the staging
	// deployment, open with no determination for its test subjects, every
	// use closed. The production verifier refuses every image that says
	// it; only a staging verification, asked for, takes one.
	StagingMode bool `json:"staging_mode"`
	// Determination is the dated sections of ADR 0042 holding the owner's
	// legal determination the image compiles; empty before the opening
	// release. permaily-verify pins it.
	Determination []ProvidersDetermination `json:"determination"`
	// Uses are, per kind ("gmail", "outlook", "imap"), the uses compiled
	// from the determination.
	Uses map[string]ProvidersUses `json:"uses"`
	// Ready is Gmail's and IMAP's joint readiness now: Google's mail
	// secret installed and matching the image's client identifier, and the
	// closed IMAP list not empty. Reported, not pinned: it is run-time
	// state.
	Ready bool `json:"ready"`
	// Kinds are, per kind, whether its secret is set; IMAP has none.
	Kinds map[string]ProvidersKind `json:"kinds"`
	// Scopes are, per kind, the scopes requested and the granted
	// allowlists, exactly as compiled; none for IMAP.
	Scopes map[string]ProvidersScopes `json:"scopes"`
	// ReadOnly is true: Permaily never changes, moves or sends anything in
	// a mailbox. Push is false: polling only. Revokes is false: Permaily
	// does not call a provider's revocation at disconnect. permaily-verify
	// fails on ReadOnly false and on Push true.
	ReadOnly bool `json:"read_only"`
	Push     bool `json:"push"`
	Revokes  bool `json:"revokes"`
	// PollSeconds is ProvidersPollSeconds; permaily-verify fails under it.
	PollSeconds int `json:"poll_seconds"`
	// HistoryDays are the history choices offered.
	HistoryDays []int `json:"history_days"`
	// ClientIDs are the mail applications' client identifiers, by
	// "google" and "microsoft"; Microsoft's empty until Outlook's release.
	ClientIDs map[string]string `json:"client_ids"`
	// Egress is the complete provider egress policy, as compiled: each
	// HTTPS destination and each IMAP host. permaily-verify fails on any
	// difference from its pinned policy, and on a Microsoft destination
	// while OutlookOpen is false.
	Egress ProvidersEgress `json:"egress"`
	// TokenStorage is ProvidersTokenStorage.
	TokenStorage string `json:"token_storage"`
	// TestSubjects, on a staging image only, is how many test subjects it
	// compiles; absent in production.
	TestSubjects int `json:"test_subjects,omitempty"`
}

// The constants a ProvidersStatus says.
const (
	// ProvidersPollSeconds is how often a provider mailbox is polled.
	ProvidersPollSeconds = 300
	// ProvidersTokenStorage: refresh tokens and app passwords are sealed in
	// each mailbox's partition under its own key.
	ProvidersTokenStorage = "sealed_per_mailbox" //nolint:gosec // G101: where tokens are kept, not a token
	// ProvidersIMAPTLS is how an IMAP host is reached: TLS from the first
	// byte, on 993.
	ProvidersIMAPTLS = "implicit"
)

// ProvidersDetermination is one dated section of the owner's legal
// determination: its date (YYYY-MM-DD) and the SHA-256 of its text, hex.
type ProvidersDetermination struct {
	Date   string `json:"date"`
	SHA256 string `json:"sha256"`
}

// ProvidersUses are a kind's uses: the model, vendors, and DKIM's lookups.
type ProvidersUses struct {
	Model   bool `json:"model"`
	Vendors bool `json:"vendors"`
	DKIM    bool `json:"dkim"`
}

// ProvidersKind is what is said of one kind now.
type ProvidersKind struct {
	// SecretSet says the operator installed its mail application's secret
	// and it matches the image's client identifier; absent for IMAP.
	SecretSet *bool `json:"secret_set,omitempty"`
}

// ProvidersScopes are one kind's scopes: what is requested, what a grant
// must hold, and what it may hold besides.
type ProvidersScopes struct {
	Requested []string `json:"requested"`
	Must      []string `json:"must"`
	May       []string `json:"may"`
}

// ProvidersEgress is the provider egress policy as published.
type ProvidersEgress struct {
	Destinations []ProvidersDestination `json:"destinations"`
	IMAP         []ProvidersIMAPHost    `json:"imap"`
}

// ProvidersDestination is one HTTPS destination: its host and port, the
// HTTP version compiled for it ("h2" or "http/1.1"), and each method with
// the path templates it may ask.
type ProvidersDestination struct {
	Host   string           `json:"host"`
	Port   int              `json:"port"`
	HTTP   string           `json:"http"`
	Routes []ProvidersRoute `json:"routes"`
}

// ProvidersRoute is a method and a path template ("{id}" one percent-encoded
// segment, "{tenant}" only the record's tid).
type ProvidersRoute struct {
	Method string `json:"method"`
	Path   string `json:"path"`
}

// ProvidersIMAPHost is one host of the closed list: port 993, TLS
// ProvidersIMAPTLS.
type ProvidersIMAPHost struct {
	ID   string `json:"id"`
	Host string `json:"host"`
	Port int    `json:"port"`
	TLS  string `json:"tls"`
}

// ProvidersPin is what a verifier pins of an enclave's providers (ADR
// 0042, "What /status and permaily-verify show"), from its release's
// source: the determination (Open, OutlookOpen, Determination and Uses:
// open false for every release before the opening one, outlook_open false
// for every release before Outlook's), the complete egress policy, and the
// read-only scopes each kind may request or be granted.
type ProvidersPin struct {
	Open          bool
	OutlookOpen   bool
	Determination []ProvidersDetermination
	Uses          map[string]ProvidersUses
	Egress        ProvidersEgress
	// ReadOnlyScopes are, by kind ("gmail", "outlook"), every scope a
	// grant may be asked for, must hold or may hold: read-only ones alone.
	ReadOnlyScopes map[string][]string
}

// microsoftHosts are Microsoft's destinations, which no policy holds while
// Outlook is off (decision 18).
var microsoftHosts = []string{"login.microsoftonline.com", "graph.microsoft.com"}

// Check says whether p keeps what ADR 0042 promises against pin, the
// verifier's own: read-only, polling only, every five minutes or less
// often; the determination exactly the pinned one; no Microsoft
// destination while Outlook is off; the egress policy exactly the pinned
// one (no destination or IMAP host missing, extra or named twice, and each
// port, HTTP version, method and path the pinned one); and every scope
// requested or allowed one of the pinned read-only scopes of its kind. The
// first error says which differs. A nil p is an enclave that publishes
// nothing of providers. Ready and each secret are run-time state,
// reported and never pinned.
func (p *ProvidersStatus) Check(pin ProvidersPin) error {
	switch {
	case p == nil:
		return errors.New("the enclave publishes nothing of providers (providers)")
	case p.StagingMode:
		return errors.New("this image is in the staging mode (staging_mode is true): a staging image is never verified as production; only a staging verification, asked for, takes it")
	}
	if err := p.checkConstants(); err != nil {
		return err
	}
	switch {
	case p.Open != pin.Open:
		return fmt.Errorf("providers.open is %t, not %t", p.Open, pin.Open)
	case p.OutlookOpen != pin.OutlookOpen:
		return fmt.Errorf("providers.outlook_open is %t, not %t", p.OutlookOpen, pin.OutlookOpen)
	case !slices.Equal(p.Determination, pin.Determination):
		return fmt.Errorf("the determination is %v, not %v", p.Determination, pin.Determination)
	}
	if err := p.checkUses(pin.Uses); err != nil {
		return err
	}
	return p.checkEgressAndScopes(pin.Egress, pin.ReadOnlyScopes)
}

// ProvidersStagingPin is what a staging verification pins of a staging
// image in the staging mode (ADR 0042, item 13): its number of test
// subjects and whether it is ready, given by whoever asks; the egress
// policy and read-only scopes of the release, as production's pin; and,
// fixed, the mode, open, Outlook off, no determination, every use closed.
type ProvidersStagingPin struct {
	TestSubjects   int
	Ready          bool
	Egress         ProvidersEgress
	ReadOnlyScopes map[string][]string
}

// CheckStaging says whether p is a staging image in the staging mode as
// pin says: staging_mode true, open, Outlook off, no determination, every
// use of every kind closed, pin's number of test subjects and readiness,
// and the same constants, egress and scopes Check requires. It never
// passes an image Check would pass, nor Check one it passes.
func (p *ProvidersStatus) CheckStaging(pin ProvidersStagingPin) error {
	switch {
	case p == nil:
		return errors.New("the enclave publishes nothing of providers (providers): a staging verification needs them")
	case !p.StagingMode:
		return errors.New("this image is not in the staging mode (staging_mode is false): a staging verification takes only a staging image in it")
	case !p.Open:
		return errors.New("providers.open is false: the staging mode is an open staging image")
	case p.OutlookOpen:
		return errors.New("providers.outlook_open is true: a staging image compiles Outlook as production does")
	case len(p.Determination) != 0:
		return errors.New("this staging image compiles a determination: the staging mode compiles none")
	case p.TestSubjects != pin.TestSubjects:
		return fmt.Errorf("the image has %d test subjects, not %d", p.TestSubjects, pin.TestSubjects)
	case p.Ready != pin.Ready:
		return fmt.Errorf("ready is %t, not %t", p.Ready, pin.Ready)
	}
	if err := p.checkConstants(); err != nil {
		return err
	}
	closed := map[string]ProvidersUses{"gmail": {}, "outlook": {}, "imap": {}}
	if err := p.checkUses(closed); err != nil {
		return err
	}
	return p.checkEgressAndScopes(pin.Egress, pin.ReadOnlyScopes)
}

// checkConstants: read-only, no push, polled no more often than every
// five minutes.
func (p *ProvidersStatus) checkConstants() error {
	switch {
	case !p.ReadOnly:
		return errors.New("a provider mailbox may be changed (read_only is false)")
	case p.Push:
		return errors.New("a provider pushes mail (push is true)")
	case p.PollSeconds < ProvidersPollSeconds:
		return fmt.Errorf("a provider mailbox is polled every %d seconds, more often than every %d", p.PollSeconds, ProvidersPollSeconds)
	}
	return nil
}

// checkUses: exactly want's kinds, each with want's bits.
func (p *ProvidersStatus) checkUses(want map[string]ProvidersUses) error {
	if len(p.Uses) != len(want) {
		return fmt.Errorf("the uses name %d kinds, not %d", len(p.Uses), len(want))
	}
	for kind, want := range want {
		got, ok := p.Uses[kind]
		switch {
		case !ok:
			return fmt.Errorf("the uses do not name %s", kind)
		case got != want:
			return fmt.Errorf("the uses of %s are %+v, not %+v", kind, got, want)
		}
	}
	return nil
}

// checkEgressAndScopes: no Microsoft destination while Outlook is off, the
// egress exactly egress, every scope one of scopes' for its kind.
func (p *ProvidersStatus) checkEgressAndScopes(egress ProvidersEgress, scopes map[string][]string) error {
	if !p.OutlookOpen {
		for _, d := range p.Egress.Destinations {
			if slices.Contains(microsoftHosts, d.Host) {
				return fmt.Errorf("the egress holds %s while Outlook is off", d.Host)
			}
		}
		for _, h := range p.Egress.IMAP {
			if slices.Contains(microsoftHosts, h.Host) {
				return fmt.Errorf("the egress holds %s while Outlook is off", h.Host)
			}
		}
	}
	if err := sameDestinations(p.Egress.Destinations, egress.Destinations); err != nil {
		return err
	}
	if err := sameIMAPHosts(p.Egress.IMAP, egress.IMAP); err != nil {
		return err
	}
	for kind, s := range p.Scopes {
		allowed, ok := scopes[kind]
		if !ok {
			return fmt.Errorf("scopes are published for %s, which asks none", kind)
		}
		for _, list := range [][]string{s.Requested, s.Must, s.May} {
			for _, scope := range list {
				if !slices.Contains(allowed, scope) {
					return fmt.Errorf("%s may ask or be granted %q, which is not one of its read-only scopes", kind, scope)
				}
			}
		}
	}
	return nil
}

// sameDestinations says whether got is exactly want, by host: none
// missing, extra or named twice, each with want's port, HTTP version and
// routes, none of them twice.
func sameDestinations(got, want []ProvidersDestination) error {
	byHost := map[string]ProvidersDestination{}
	for _, d := range got {
		if _, twice := byHost[d.Host]; twice {
			return fmt.Errorf("the egress names %s twice", d.Host)
		}
		byHost[d.Host] = d
	}
	for _, w := range want {
		d, ok := byHost[w.Host]
		switch {
		case !ok:
			return fmt.Errorf("the egress does not hold %s", w.Host)
		case d.Port != w.Port:
			return fmt.Errorf("the egress reaches %s on port %d, not %d", w.Host, d.Port, w.Port)
		case d.HTTP != w.HTTP:
			return fmt.Errorf("the egress speaks %q to %s, not %q", d.HTTP, w.Host, w.HTTP)
		}
		seen := map[ProvidersRoute]bool{}
		for _, r := range d.Routes {
			switch {
			case seen[r]:
				return fmt.Errorf("the egress names %s %s on %s twice", r.Method, r.Path, w.Host)
			case !slices.Contains(w.Routes, r):
				return fmt.Errorf("the egress lets %s %s reach %s", r.Method, r.Path, w.Host)
			}
			seen[r] = true
		}
		for _, r := range w.Routes {
			if !seen[r] {
				return fmt.Errorf("the egress does not let %s %s reach %s", r.Method, r.Path, w.Host)
			}
		}
		delete(byHost, w.Host)
	}
	for host := range byHost {
		return fmt.Errorf("the egress holds %s, which the verifier does not", host)
	}
	return nil
}

// sameIMAPHosts says whether got is exactly want, by host: none missing,
// extra or named twice, each with want's identifier, port 993 and implicit
// TLS.
func sameIMAPHosts(got, want []ProvidersIMAPHost) error {
	byHost := map[string]ProvidersIMAPHost{}
	for _, h := range got {
		if _, twice := byHost[h.Host]; twice {
			return fmt.Errorf("the egress names IMAP host %s twice", h.Host)
		}
		byHost[h.Host] = h
	}
	for _, w := range want {
		h, ok := byHost[w.Host]
		switch {
		case !ok:
			return fmt.Errorf("the egress does not hold IMAP host %s", w.Host)
		case h != w:
			return fmt.Errorf("the egress reaches IMAP host %s as %+v, not %+v", w.Host, h, w)
		}
		delete(byHost, w.Host)
	}
	for host := range byHost {
		return fmt.Errorf("the egress holds IMAP host %s, which the verifier does not", host)
	}
	return nil
}
