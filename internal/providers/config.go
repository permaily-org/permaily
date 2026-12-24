package providers

import (
	"errors"
	"fmt"
	"regexp"
	"slices"

	"github.com/permaily-org/permaily/internal/contracts"
)

// Config is deploy/enclave.json's "providers" (ADR 0042, "The applications",
// "Launch: one barrier"), compiled into the image as entry point arguments
// that nix/eif.nix writes and cmd/permaily-enclave reads: everything about
// reading mail from providers that only a release changes. No part of it
// comes from the parent instance or the operator; client secrets come
// through the operator's route and are no part of it.
type Config struct {
	// Open is the barrier: false in every release up to the opening one,
	// whose image makes Gmail and IMAP connectable together (decisions 13
	// and 18). While false no provider mailbox can be made, nothing is
	// polled, and every use is closed.
	Open bool
	// OutlookOpen is Outlook's own switch, false through the opening release
	// and until Outlook's (decision 18): while false Outlook is never
	// offered, connected or polled, its uses are closed, and the egress
	// holds no Microsoft destination.
	OutlookOpen bool
	// Uses are, per provider kind, the uses the owner's determination
	// allows (ADR 0042, "The owner's legal gate"): every kind named, every
	// bit closed while the kind is closed.
	Uses map[contracts.MailboxKind]Uses
	// GoogleClientID and MicrosoftClientID are the mail applications' client
	// identifiers (choice 1), separate from signing in's; Microsoft's stays
	// empty until Outlook's release.
	GoogleClientID    string
	MicrosoftClientID string
	// Determination is the dated sections of ADR 0042 that record the
	// owner's legal determination, each by its date and the SHA-256 of its
	// text: none before the opening release, Outlook's row added by
	// Outlook's release.
	Determination []Determination
	// TestSubjects, on a staging image only, are the provider accounts a
	// connection may be made with (ADR 0042, "Staging before the opening
	// release"); every other identity is refused after the exchange.
	TestSubjects []Subject
	// StagingMode is the explicit, compiled staging mode (ADR 0042, "Changed
	// while building pull request 9, first half", item 13): the one way an
	// image is open with no legal determination. Check allows it only in a
	// staging image (Image) that is open, lists test subjects, keeps every
	// use closed and compiles no determination; /status publishes it, and
	// the production verifier refuses every image that has it.
	StagingMode bool
}

// Image is what Check needs of the rest of an image's configuration:
// whether its provenance (the releases that may receive its root secret)
// and its storage (its table and buckets) are the staging deployment's.
type Image struct {
	StagingProvenance bool
	StagingStorage    bool
}

// Production is an image of the production deployment: neither its
// provenance nor its storage staging's.
var Production = Image{}

// staging says img is wholly the staging deployment's.
func (img Image) staging() bool { return img.StagingProvenance && img.StagingStorage }

// Uses are the two bits a determination may open for a kind (ADR 0042,
// choice 39), and DKIM's lookups (question 9).
type Uses struct {
	// Model: the mailbox's mail may be put to the model (AccessModel, and
	// inbox.Box.ModelClosed in the discloser).
	Model bool `json:"model"`
	// Vendors: connections may read the mailbox (AccessConnection).
	Vendors bool `json:"vendors"`
	// DKIM: each DKIM signature's selector and domain may be sent to the
	// DNS-over-HTTPS resolver; otherwise provider mail is stored without
	// DKIM results.
	DKIM bool `json:"dkim"`
}

// Determination is one dated section of the owner's legal determination.
type Determination struct {
	// Date is the section's date, YYYY-MM-DD.
	Date string `json:"date"`
	// SHA256 is the hex SHA-256 of the section's text.
	SHA256 string `json:"sha256"`
}

var (
	dateShape   = regexp.MustCompile(`^20[0-9]{2}-(0[1-9]|1[0-2])-(0[1-9]|[12][0-9]|3[01])$`)
	sha256Shape = regexp.MustCompile(`^[0-9a-f]{64}$`)
	// A client identifier of Google's or Microsoft's: printable ASCII, no
	// space.
	clientIDShape = regexp.MustCompile(`^[\x21-\x7e]{1,512}$`)
)

// ErrConfig refuses a providers configuration that breaks one of ADR 0042's
// rules for what an image may compile.
var ErrConfig = errors.New("providers: the image's providers configuration is not one ADR 0042 allows")

// Check says whether c is a configuration img may compile, failing
// closed: every provider kind's uses named; nothing open while the barrier
// is closed; Outlook's uses closed while Outlook is off; an open image with
// Google's client identifier and at least one determination (T144), or,
// with no determination, the staging mode; the staging mode only in an
// open staging image (staging's provenance and storage) with test subjects,
// every use closed and no determination; Outlook open only in an open
// image with Microsoft's client identifier (T200); each value well-formed,
// and each test subject named once.
func (c Config) Check(img Image) error {
	fail := func(why string) error { return fmt.Errorf("%w: %s", ErrConfig, why) }
	if len(c.Uses) != len(contracts.MailboxProviderKinds) {
		return fail("uses names other kinds than gmail, outlook and imap")
	}
	for _, k := range contracts.MailboxProviderKinds {
		u, ok := c.Uses[k]
		if !ok {
			return fail("uses does not name " + string(k))
		}
		if u != (Uses{}) && (!c.Open || (k == contracts.MailboxOutlook && !c.OutlookOpen)) {
			return fail("a use of " + string(k) + " is open while it is closed")
		}
	}
	if c.GoogleClientID != "" && !clientIDShape.MatchString(c.GoogleClientID) ||
		c.MicrosoftClientID != "" && !clientIDShape.MatchString(c.MicrosoftClientID) {
		return fail("a client identifier is not printable ASCII")
	}
	for _, d := range c.Determination {
		if !dateShape.MatchString(d.Date) || !sha256Shape.MatchString(d.SHA256) {
			return fail("a determination is not a date and a SHA-256")
		}
	}
	if c.StagingMode {
		switch {
		case !img.staging():
			return fail("the staging mode is only for an image of the staging deployment, its provenance and its storage")
		case !c.Open:
			return fail("the staging mode is only for an open staging image")
		case len(c.TestSubjects) == 0:
			return fail("the staging mode needs test subjects")
		case len(c.Determination) != 0:
			return fail("the staging mode compiles no determination")
		}
		for _, k := range contracts.MailboxProviderKinds {
			if c.Uses[k] != (Uses{}) {
				return fail("the staging mode keeps every use closed")
			}
		}
	}
	if c.Open && (c.GoogleClientID == "" || len(c.Determination) == 0 && !c.StagingMode) {
		return fail("an open image needs Google's client identifier and the owner's determination, or the staging mode")
	}
	if c.OutlookOpen && (!c.Open || c.MicrosoftClientID == "") {
		return fail("Outlook opens only in an open image with Microsoft's client identifier")
	}
	if !c.OutlookOpen && c.MicrosoftClientID != "" {
		return fail("Microsoft's client identifier waits for Outlook's release")
	}
	seen := map[string]bool{}
	for _, s := range c.TestSubjects {
		if s.Check() != nil || seen[s.Canonical()] {
			return fail("a test subject is malformed or repeated")
		}
		if s.Kind == contracts.MailboxOutlook && !c.OutlookOpen {
			return fail("an Outlook test subject while Outlook is off")
		}
		seen[s.Canonical()] = true
	}
	return nil
}

// Dormant says nothing of providers is open: what every release up to the
// opening one compiles.
func (c Config) Dormant() bool { return !c.Open && !c.OutlookOpen }

// Closed is the configuration of a dormant image: every kind named, every
// use closed. A Config made without its arguments is this, never one with
// a use open.
func Closed() Config {
	uses := map[contracts.MailboxKind]Uses{}
	for _, k := range contracts.MailboxProviderKinds {
		uses[k] = Uses{}
	}
	return Config{Uses: uses}
}

// strictJSON reads data into v, refusing unknown fields and trailing data.
func strictJSON(data string, v any) error {
	if err := UnmarshalStrict([]byte(data), v); err != nil {
		return fmt.Errorf("%w: %w", ErrConfig, err)
	}
	return nil
}

// ParseUses reads the image's -providers-uses argument, the JSON nix/eif.nix
// writes of deploy/enclave.json's providers.uses: an object of the three
// kinds, each with model, vendors and dkim, all three present.
func ParseUses(data string) (map[contracts.MailboxKind]Uses, error) {
	var raw map[contracts.MailboxKind]map[string]bool
	if err := strictJSON(data, &raw); err != nil {
		return nil, err
	}
	out := map[contracts.MailboxKind]Uses{}
	for k, bits := range raw {
		if !slices.Contains(contracts.MailboxProviderKinds, k) || len(bits) != 3 {
			return nil, fmt.Errorf("%w: uses of %q", ErrConfig, k)
		}
		model, okM := bits["model"]
		vendors, okV := bits["vendors"]
		dkim, okD := bits["dkim"]
		if !okM || !okV || !okD {
			return nil, fmt.Errorf("%w: uses of %q", ErrConfig, k)
		}
		out[k] = Uses{Model: model, Vendors: vendors, DKIM: dkim}
	}
	return out, nil
}

// ParseDetermination reads the image's -providers-determination argument:
// a JSON list of {date, sha256}.
func ParseDetermination(data string) ([]Determination, error) {
	var out []Determination
	if err := strictJSON(data, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// ParseTestSubjects reads the image's -providers-test-subjects argument: a
// JSON list of subjects in Subject.String's form.
func ParseTestSubjects(data string) ([]Subject, error) {
	var raw []string
	if err := strictJSON(data, &raw); err != nil {
		return nil, err
	}
	out := make([]Subject, 0, len(raw))
	for _, v := range raw {
		s, err := ParseSubject(v)
		if err != nil {
			return nil, fmt.Errorf("%w: a test subject", ErrConfig)
		}
		out = append(out, s)
	}
	return out, nil
}
