package mailboxes

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/inbox"
	"github.com/permaily-org/permaily/internal/providers"
)

// ADR 0042, pull request 1: AccessModel has AccessSearch's row of the
// standing (its column for provider kinds is the access table's,
// TestT84TheAccessTablesColumn).
func TestAccessModelHasTheSearchsRow(t *testing.T) {
	for _, st := range []Standing{{TermsAgreed: true}, {Closing: true}, {}, {Closing: true, TermsAgreed: true}} {
		if got, want := allows(st, AccessModel), allows(st, AccessSearch); !errors.Is(got, want) {
			t.Errorf("%+v: %v, not %v", st, got, want)
		}
	}
	if AccessModel == AccessConnection || KeyProviderSeen != inbox.KeySeenProvider || inbox.KeySeenProvider != "seen#p" {
		t.Error("the seam's names")
	}
	for _, s := range []ClaimState{ClaimImporting, ClaimStored, ClaimExcluded, ClaimChecking, ClaimDeleting, ClaimGone} {
		if !slices.Contains([]string{inbox.SeenImporting, inbox.SeenStored, inbox.SeenExcluded, inbox.SeenChecking, inbox.SeenDeleting, inbox.SeenGone}, string(s)) {
			t.Errorf("%s is not one of inbox's", s)
		}
	}
}

func TestClaimTerminal(t *testing.T) {
	for state, want := range map[ClaimState]bool{
		ClaimImporting: false, ClaimChecking: false, ClaimDeleting: false, ClaimStored: true, ClaimExcluded: true, ClaimGone: true,
	} {
		if (&ProviderClaim{State: state}).Terminal() != want {
			t.Errorf("%s", state)
		}
	}
}

func goodGrant(kind contracts.MailboxKind) *Grant {
	at := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	switch kind {
	case contracts.MailboxIMAP:
		return &Grant{
			Kind: kind, Subject: providers.Subject{Kind: kind, Host: "fastmail", ID: "me@fastmail.com"},
			IMAP:      &providers.IMAPAccount{Host: "fastmail", Username: "Me@Fastmail.com", AppPassword: providers.NewSecret("abcd efgh ijkl")},
			GrantedAt: at, State: GrantOK,
		}
	case contracts.MailboxOutlook:
		return &Grant{
			Kind: kind, Subject: providers.Subject{Kind: kind, Tenant: "t", Object: "o"}, RefreshToken: providers.NewSecret("M.C5_BAY.0.U.-refresh"),
			Scopes: []string{"mail.read", "user.read"}, GrantedAt: at, State: GrantOK,
		}
	}
	return &Grant{
		Kind: kind, Subject: providers.Subject{Kind: kind, ID: "110248495921238986420"}, RefreshToken: providers.NewSecret("1//0refresh"),
		Scopes: []string{"https://www.googleapis.com/auth/gmail.readonly", "openid"}, GrantedAt: at, State: GrantOK,
	}
}

// A grant reads back as it was written, secrets included, and its codec
// refuses whatever is outside the grant's shape or bound, both ways.
func TestTheGrantsCodec(t *testing.T) {
	for _, kind := range contracts.MailboxProviderKinds {
		g := goodGrant(kind)
		if kind == contracts.MailboxGmail {
			g.State, g.BrokenAt, g.BreakID, g.BrokenWhy, g.Noticed = GrantBroken, g.GrantedAt, strings.Repeat("ab", 16), providers.WhyInvalidGrant, true
			g.Reconnects = []time.Time{g.GrantedAt}
		}
		data, err := MarshalGrant(g)
		if err != nil {
			t.Fatalf("%s: %v", kind, err)
		}
		back, err := UnmarshalGrant(data)
		if err != nil || back.Kind != g.Kind || back.Subject != g.Subject || back.RefreshToken.Reveal() != g.RefreshToken.Reveal() ||
			back.State != g.State || back.BreakID != g.BreakID || len(back.Reconnects) != len(g.Reconnects) || !back.GrantedAt.Equal(g.GrantedAt) {
			t.Fatalf("%s: %+v %v", kind, back, err)
		}
		if kind == contracts.MailboxIMAP && (back.IMAP == nil || back.IMAP.AppPassword.Reveal() != "abcd efgh ijkl" || back.IMAP.Username != "Me@Fastmail.com") {
			t.Fatalf("imap: %+v", back.IMAP)
		}
	}
	bad := map[string]func(g *Grant){
		"forwarding":                     func(g *Grant) { g.Kind = contracts.MailboxForwarding },
		"another kind's subject":         func(g *Grant) { g.Subject = providers.Subject{Kind: contracts.MailboxIMAP, Host: "h", ID: "u"} },
		"a malformed subject":            func(g *Grant) { g.Subject.ID = "" },
		"no refresh token":               func(g *Grant) { g.RefreshToken = providers.Secret{} },
		"a refresh token past its bound": func(g *Grant) { g.RefreshToken = providers.NewSecret(strings.Repeat("r", 4097)) },
		"a refresh token with a control": func(g *Grant) { g.RefreshToken = providers.NewSecret("a\nb") },
		"an IMAP login for gmail":        func(g *Grant) { g.IMAP = &providers.IMAPAccount{} },
		"no grant time":                  func(g *Grant) { g.GrantedAt = time.Time{} },
		"nine scopes":                    func(g *Grant) { g.Scopes = make([]string, 9) },
		"an empty scope":                 func(g *Grant) { g.Scopes = []string{""} },
		"no state":                       func(g *Grant) { g.State = "" },
		"ok with a break":                func(g *Grant) { g.BreakID = strings.Repeat("ab", 16) },
		"ok noticed":                     func(g *Grant) { g.Noticed = true },
		"broken without a break":         func(g *Grant) { g.State = GrantBroken },
		"broken with an unknown reason": func(g *Grant) {
			g.State, g.BrokenAt, g.BreakID, g.BrokenWhy = GrantBroken, g.GrantedAt, strings.Repeat("ab", 16), "tired"
		},
		"broken with a short break": func(g *Grant) {
			g.State, g.BrokenAt, g.BreakID, g.BrokenWhy = GrantBroken, g.GrantedAt, "ab", providers.WhyScope
		},
		"eleven reconnections": func(g *Grant) { g.Reconnects = make([]time.Time, contracts.MaxReconnects+1) },
		// Each part within its bound, the whole past it: JSON writes "<" as
		// six bytes.
		"an encoding past its bound": func(g *Grant) { g.RefreshToken = providers.NewSecret(strings.Repeat("<", 4096)) },
	}
	for name, change := range bad {
		g := goodGrant(contracts.MailboxGmail)
		change(g)
		if _, err := MarshalGrant(g); err == nil {
			t.Errorf("%s: written", name)
		}
	}
	badIMAP := map[string]func(g *Grant){
		"no login":            func(g *Grant) { g.IMAP = nil },
		"a refresh token too": func(g *Grant) { g.RefreshToken = providers.NewSecret("r") },
		"another host":        func(g *Grant) { g.IMAP.Host = "yahoo" },
		"another username":    func(g *Grant) { g.IMAP.Username = "other@fastmail.com" },
		"no app password":     func(g *Grant) { g.IMAP.AppPassword = providers.Secret{} },
		"an app password past its bound": func(g *Grant) {
			g.IMAP.AppPassword = providers.NewSecret(strings.Repeat("p", contracts.MaxIMAPAppPassword+1))
		},
	}
	for name, change := range badIMAP {
		g := goodGrant(contracts.MailboxIMAP)
		change(g)
		if _, err := MarshalGrant(g); err == nil {
			t.Errorf("imap, %s: written", name)
		}
	}
	good, _ := MarshalGrant(goodGrant(contracts.MailboxGmail))
	for name, data := range map[string]string{
		"past its bound":      strings.Repeat(" ", MaxGrantBytes+1),
		"not JSON":            "{",
		"another version":     strings.Replace(string(good), `"v":1`, `"v":2`, 1),
		"an unknown field":    strings.Replace(string(good), `"v":1`, `"v":1,"access_token":"x"`, 1),
		"trailing data":       string(good) + "{}",
		"a malformed subject": strings.Replace(string(good), `"gmail:110248495921238986420"`, `"gmail:"`, 1),
		"a broken shape":      strings.Replace(string(good), `"state":"ok"`, `"state":"broken"`, 1),
	} {
		if g, err := UnmarshalGrant([]byte(data)); err == nil {
			t.Errorf("%s: read as %+v", name, g)
		}
	}
	if strings.Contains(string(good), "access") {
		t.Error("an access token's field in the grant")
	}
}
