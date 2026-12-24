package mailboxes

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/inbox"
	"github.com/permaily-org/permaily/internal/providers"
)

// Review of #294, finding 2: what Claim acquired decides how the claim may
// end. A fresh acquisition (new, or taken over from gone or excluded) has
// published nothing under its message and may end excluded or gone; a
// stale importing takeover may hold an earlier writer's parts, so evidence
// that excludes the message, or finds it gone, commits deleting and is
// finished, never excluded or gone. A claim read without Claim decides
// nothing; every other transition follows ADR 0042's order.
func TestTheAcquisitionDecidesHowAClaimEnds(t *testing.T) {
	gm := providers.Occurrence{Kind: contracts.MailboxGmail, ID: "m1"}
	im := providers.Occurrence{Kind: contracts.MailboxIMAP, Folder: "INBOX", UIDValidity: 1, UID: 1}
	claim := func(o providers.Occurrence, s ClaimState, a Acquisition) *ProviderClaim {
		return &ProviderClaim{Occurrence: o, State: s, Acquired: a}
	}
	allowed := []struct {
		c  *ProviderClaim
		to ClaimState
	}{
		{claim(gm, ClaimImporting, AcquiredNew), ClaimExcluded},
		{claim(gm, ClaimImporting, AcquiredNew), ClaimGone},
		{claim(gm, ClaimImporting, AcquiredFresh), ClaimExcluded},
		{claim(gm, ClaimImporting, AcquiredFresh), ClaimGone},
		{claim(gm, ClaimImporting, AcquiredNew), ClaimDeleting},
		{claim(gm, ClaimImporting, AcquiredStale), ClaimDeleting},
		{claim(gm, ClaimStored, ""), ClaimChecking},
		{claim(gm, ClaimChecking, ""), ClaimStored},
		{claim(gm, ClaimChecking, ""), ClaimDeleting},
		{claim(gm, ClaimChecking, AcquiredCheck), ClaimDeleting},
		{claim(im, ClaimStored, ""), ClaimDeleting},
	}
	write := func(to ClaimState) ClaimWrite {
		if to == ClaimExcluded {
			return ClaimWrite{To: to, ExcludedWhy: ExcludedPlace}
		}
		return ClaimWrite{To: to}
	}
	for _, a := range allowed {
		if err := a.c.Allows(write(a.to)); err != nil {
			t.Errorf("%s (%s, %s) to %s: %v", a.c.Occurrence.Kind, a.c.State, a.c.Acquired, a.to, err)
		}
	}
	refused := []struct {
		c  *ProviderClaim
		to ClaimState
	}{
		{claim(gm, ClaimImporting, AcquiredStale), ClaimExcluded},
		{claim(gm, ClaimImporting, AcquiredStale), ClaimGone},
		{claim(gm, ClaimImporting, ""), ClaimExcluded},
		{claim(gm, ClaimImporting, ""), ClaimGone},
		{claim(gm, ClaimImporting, AcquiredNew), ClaimStored},
		{claim(gm, ClaimImporting, AcquiredNew), ClaimChecking},
		{claim(gm, ClaimStored, ""), ClaimDeleting},
		{claim(gm, ClaimStored, ""), ClaimGone},
		{claim(gm, ClaimStored, HeldStored), ClaimChecking},
		{claim(gm, ClaimChecking, ""), ClaimGone},
		{claim(gm, ClaimChecking, ""), ClaimExcluded},
		{claim(gm, ClaimDeleting, HeldDeleting), ClaimGone},
		{claim(gm, ClaimDeleting, ""), ClaimStored},
		{claim(gm, ClaimGone, ""), ClaimImporting},
		{claim(gm, ClaimExcluded, ""), ClaimStored},
		{claim(gm, ClaimImporting, AcquiredNew), ClaimImporting},
		{claim(gm, ClaimImporting, "taken"), ClaimExcluded},
	}
	for _, r := range refused {
		if err := r.c.Allows(write(r.to)); !errors.Is(err, ErrTransition) {
			t.Errorf("%s (%s, %s) to %s: %v", r.c.Occurrence.Kind, r.c.State, r.c.Acquired, r.to, err)
		}
	}
	// The reasons an excluded claim gives.
	if err := claim(gm, ClaimImporting, AcquiredNew).Allows(ClaimWrite{To: ClaimExcluded, ExcludedWhy: "tired"}); !errors.Is(err, ErrTransition) {
		t.Error("an unknown reason")
	}
	if err := claim(gm, ClaimImporting, AcquiredNew).Allows(ClaimWrite{To: ClaimGone, ExcludedWhy: ExcludedPlace}); !errors.Is(err, ErrTransition) {
		t.Error("a reason without excluded")
	}
	// What a caller does next, by what was acquired.
	for a, want := range map[Acquisition]bool{AcquiredNew: true, AcquiredFresh: true, AcquiredStale: true, AcquiredCheck: false, HeldStored: false, HeldDeleting: false} {
		if (&ProviderClaim{Acquired: a}).MayImport() != want {
			t.Errorf("%s: may import", a)
		}
	}
}

// Review of #294, finding 4: a provider mailbox opened for a step and its
// grant reach no print, log line or JSON with their key, subject, token,
// username or password, nested values included.
func TestABoxAndAGrantShowNothingOfThePerson(t *testing.T) {
	const user = "quokka.47@fastmail.test"
	key := []byte("KEY-0123456789abcdef0123456789ab")
	b := ProviderBox{
		Box: inbox.Box{MailboxID: "mbx_q", Key: key}, Account: "acc_q", Kind: contracts.MailboxIMAP,
		Subject: providers.Subject{Kind: contracts.MailboxIMAP, Host: "fastmail", ID: user},
	}
	g := goodGrant(contracts.MailboxIMAP)
	g.Subject.ID, g.IMAP.Username = user, user
	gm := goodGrant(contracts.MailboxGmail)
	type nested struct {
		Box    ProviderBox
		Boxes  []ProviderBox
		Grant  *Grant
		Grants []Grant
		Gmail  Grant
	}
	v := nested{Box: b, Boxes: []ProviderBox{b}, Grant: g, Grants: []Grant{*g}, Gmail: *gm}
	leaks := func(where, out string) {
		t.Helper()
		for _, s := range []string{user, string(key), fmt.Sprintf("%x", key), "abcd efgh", "1//0refresh", "mbx_q", "acc_q", "KEY-"} {
			if strings.Contains(out, s) {
				t.Errorf("%s shows %q: %s", where, s, out)
			}
		}
	}
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%d"} {
		for _, x := range []any{b, &b, *g, g, v, &v} {
			leaks(verb, fmt.Sprintf(verb, x))
		}
	}
	leaks("String", b.String()+g.String())
	out, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	leaks("json", string(out))
	var logs bytes.Buffer
	slog.New(slog.NewJSONHandler(&logs, nil)).Info("x", "box", b, "grant", g, "nested", v, slog.Any("p", &v))
	slog.New(slog.NewTextHandler(&logs, nil)).Info("y", "box", b, "grant", *g, "nested", v)
	leaks("slog", logs.String())
}

// Review of #294, finding 5: the grant's codec reads one value and nothing
// after it.
func TestTheGrantsCodecRefusesWhatFollows(t *testing.T) {
	good, err := MarshalGrant(goodGrant(contracts.MailboxGmail))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := UnmarshalGrant(append(append([]byte(nil), good...), " \n"...)); err != nil {
		t.Fatalf("trailing space: %v", err)
	}
	for _, tail := range []string{"}", "]", `{"v":1}`, "x", "1"} {
		if g, err := UnmarshalGrant(append(append([]byte(nil), good...), tail...)); err == nil {
			t.Errorf("%q after the grant: read as %+v", tail, g)
		}
	}
}
