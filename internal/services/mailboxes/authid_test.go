package mailboxes

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
)

// An authorisation's id: new at each draw, kept by the grant's codec, and
// refused in any other shape; a grant without one is named by its time.
func TestAnAuthorisationsID(t *testing.T) {
	a, b := NewAuthID(), NewAuthID()
	if a == b || !lowerHex(a, 32) || !lowerHex(b, 32) {
		t.Fatalf("drawn: %q %q", a, b)
	}
	g := goodGrant(contracts.MailboxGmail)
	if got, want := AuthOf(g), g.GrantedAt.UTC().Format(time.RFC3339Nano); got != want {
		t.Errorf("a grant with no id is named %q, not by its time %q", got, want)
	}
	g.AuthID = a
	data, err := MarshalGrant(g)
	if err != nil {
		t.Fatal(err)
	}
	back, err := UnmarshalGrant(data)
	if err != nil || back.AuthID != a || AuthOf(back) != a {
		t.Fatalf("read back: %+v %v", back, err)
	}
	for name, id := range map[string]string{
		"short": a[1:], "long": a + "0", "upper case": strings.Repeat("AB", 16),
		"past f": strings.Repeat("g", 32), "before 0": strings.Repeat("/", 32), "between 9 and a": strings.Repeat(":", 32),
	} {
		g.AuthID = id
		if _, err := MarshalGrant(g); err == nil {
			t.Errorf("%s: %q was taken", name, id)
		}
	}
}

// Go's own syntax prints neither a box nor a grant, called by name too.
func TestABoxAndAGrantHaveNoGoSyntax(t *testing.T) {
	g := goodGrant(contracts.MailboxGmail)
	for what, s := range map[string]string{
		"box": ProviderBox{Account: "acc_x", Subject: g.Subject}.GoString(), "grant": g.GoString(),
		"both": fmt.Sprintf("%#v %#v", ProviderBox{Account: "acc_x", Subject: g.Subject}, *g),
	} {
		if strings.Contains(s, "acc_x") || strings.Contains(s, g.Subject.ID) || strings.Contains(s, g.RefreshToken.Reveal()) || s == "" {
			t.Errorf("%s: %s", what, s)
		}
	}
}
