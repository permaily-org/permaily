package mailboxes_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/permaily-org/permaily/internal/envelope"
	"github.com/permaily-org/permaily/internal/inbox"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
)

// A provider claim keeps whole, through every write this release makes of
// it (a transition, an import's mark, a finish, a takeover, the person's
// delete), a member a later release wrote that this one does not know: a
// rollback onto the floor loses nothing a later release keeps in a claim
// (ADR 0042, "Launch: one barrier", 1).
func TestAClaimKeepsWhatALaterReleaseWrote(t *testing.T) {
	const later = `"x_later":{"from":"a later release"}`
	const nested = `"x_nested":7`
	addLater := func(t *testing.T, c *claims, b mailboxes.ProviderBox, o providers.Occurrence) {
		t.Helper()
		e := c.claimEntry(t, c.id, c.claimState(t, o).Key)
		plain, err := envelope.OpenText(b.Box.Key, e.Value, envelope.AAD(inbox.PurposeSeen, c.id, e.Key))
		if err != nil {
			t.Fatal(err)
		}
		plain = append(plain[:len(plain)-1], []byte(","+later+"}")...)
		plain = []byte(strings.Replace(string(plain), `"provider":{`, `"provider":{`+nested+",", 1))
		sealed, err := envelope.SealText(b.Box.Key, plain, envelope.AAD(inbox.PurposeSeen, c.id, e.Key))
		if err != nil {
			t.Fatal(err)
		}
		e.Value = sealed
		c.mem.SetEntry(*e)
	}
	kept := func(t *testing.T, c *claims, b mailboxes.ProviderBox, o providers.Occurrence, after string) {
		t.Helper()
		e := c.claimEntry(t, c.id, c.claimState(t, o).Key)
		plain, err := envelope.OpenText(b.Box.Key, e.Value, envelope.AAD(inbox.PurposeSeen, c.id, e.Key))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(plain), later) || !strings.Contains(string(plain), nested) || !json.Valid(plain) {
			t.Fatalf("after %s: %s", after, plain)
		}
	}
	c := newClaims(t)
	b := c.step(t)
	o := gmailMsg("18c1")
	if _, err := c.e.Importer().Claim(ctx, b, o); err != nil {
		t.Fatal(err)
	}
	addLater(t, c, b, o)
	cl, _ := c.e.Importer().Read(ctx, b, o)
	cl.Acquired = mailboxes.AcquiredNew
	if err := c.e.Importer().Import(ctx, b, cl, mailboxes.ImportMessage{Raw: message("one"), Origin: mailboxes.OriginLive}); err != nil {
		t.Fatal(err)
	}
	kept(t, c, b, o, "an import's mark")
	m, _ := c.e.Importer().Read(ctx, b, o)
	for _, to := range []mailboxes.ClaimState{mailboxes.ClaimChecking, mailboxes.ClaimDeleting} {
		if err := c.e.Importer().Transit(ctx, b, m, mailboxes.ClaimWrite{To: to}); err != nil {
			t.Fatal(err)
		}
		kept(t, c, b, o, string(to))
	}
	if err := c.e.Importer().Finish(ctx, b, m); err != nil {
		t.Fatal(err)
	}
	kept(t, c, b, o, "a finish")
	again, err := c.e.Importer().Claim(ctx, b, o)
	if err != nil || again.Acquired != mailboxes.AcquiredFresh {
		t.Fatal(again, err)
	}
	kept(t, c, b, o, "a takeover")
	if err := c.e.Importer().Import(ctx, b, again, mailboxes.ImportMessage{Raw: message("one"), Origin: mailboxes.OriginLive}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.r.Delete(ctx, c.person(t), []string{again.Message}); err != nil {
		t.Fatal(err)
	}
	kept(t, c, b, o, "the person's delete")
}
