package mailboxes_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/envelope"
	"github.com/permaily-org/permaily/internal/inbox"
	"github.com/permaily-org/permaily/internal/msgauth"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/store"
)

// The floor's claim and storing tests (ADR 0042, pull request 1): provider
// claims and their lifetime, Import with the provider ingress, a person's
// delete of a provider message, the mirrored deletion's finish, the
// takeover's mark check and the writer's read of the mark after its item,
// and the sweep's second deletion (H1), over store.Memory with its cuts.

// claims is a floor with one Gmail mailbox of acc_me and a reader of its
// store.
type claims struct {
	*floor
	e  *enclave
	id string
	r  inbox.Reader
}

func newClaims(t *testing.T) *claims {
	t.Helper()
	f := newFloor(t, open(allUses, true))
	e := f.enclave()
	m := e.connect(t, caller("acc_me", f.clock), gmailSubject)
	return &claims{floor: f, e: e, id: m.ID, r: inbox.NewReaderAt(f.mem, f.clock.now)}
}

// step is a step's box, read now.
func (c *claims) step(t *testing.T) mailboxes.ProviderBox { t.Helper(); return c.e.box(t, c.id) }

// person is the person's box for a delete, opened now.
func (c *claims) person(t *testing.T) inbox.Box {
	t.Helper()
	b, err := c.e.Open(ctx, caller("acc_me", c.clock), c.id, mailboxes.AccessDeleteMessages)
	if err != nil {
		t.Fatalf("open to delete: %v", err)
	}
	return b
}

// deleteRoutes are the person's two delete routes (DELETE of one message,
// and the delete of a list), as internal/httpapi calls Reader.Delete.
var deleteRoutes = map[string]func(r inbox.Reader, b inbox.Box, id string) (int, error){
	"one": func(r inbox.Reader, b inbox.Box, id string) (int, error) { return r.Delete(ctx, b, []string{id}) },
	"list": func(r inbox.Reader, b inbox.Box, id string) (int, error) {
		return r.Delete(ctx, b, []string{inbox.NewMessageID(start), id})
	},
}

// parts says what is left of message mid in mailbox id: its item, its raw
// object, its search, confirmation and decisions entries.
func (f *floor) parts(id, mid string) []string {
	var out []string
	if _, err := f.mem.Item(ctx, id, mid); err == nil {
		out = append(out, "item")
	}
	if _, err := f.mem.ReadRaw(ctx, id, mid, 1<<20); err == nil {
		out = append(out, "raw")
	}
	for _, k := range []string{inbox.KeySearch, inbox.KeyConfirm, inbox.KeyDecision} {
		if _, err := f.mem.GetEntry(ctx, inbox.Partition(id), k+mid); err == nil {
			out = append(out, k)
		}
	}
	return out
}

// mark says whether the deletion mark of message mid is there.
func (f *floor) mark(id, mid string) bool {
	_, err := f.mem.GetEntry(ctx, inbox.GonePartition, inbox.GoneKey(id, mid))
	return err == nil
}

// shown says what the person's list, read and search show of mid in the
// mailbox id.
func (c *claims) shown(t *testing.T, id, mid string) []string {
	t.Helper()
	b, err := c.e.Open(ctx, caller("acc_me", c.clock), id, mailboxes.AccessSearch)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	page, err := c.r.List(ctx, b, "", 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range page.Messages {
		if m.ID == mid {
			out = append(out, "listed")
		}
	}
	if _, err := c.r.Get(ctx, b, mid); err == nil {
		out = append(out, "read")
	} else if !errors.Is(err, contracts.ErrNotFound) {
		t.Fatal(err)
	}
	found, err := c.r.Search(ctx, b, "one", "", 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range found.Messages {
		if m.ID == mid {
			out = append(out, "searchable")
		}
	}
	return out
}

// claimEntry is the claim's entry as stored.
func (f *floor) claimEntry(t *testing.T, id, key string) *store.Entry {
	t.Helper()
	e, err := f.mem.GetEntry(ctx, inbox.Partition(id), key)
	if err != nil {
		t.Fatalf("the claim: %v", err)
	}
	return e
}

// unchanged runs f and fails when it wrote anything in the mailbox's
// partition or among the deletion marks.
func (c *claims) unchanged(t *testing.T, what string, f func()) {
	t.Helper()
	snap := func() string {
		var out []string
		for _, e := range c.mem.AllEntries() {
			if e.Partition == inbox.Partition(c.id) || e.Partition == inbox.GonePartition {
				out = append(out, fmt.Sprintf("%s/%s@%d", e.Partition, e.Key, e.Version))
			}
		}
		slices.Sort(out)
		return strings.Join(out, ",") + "|" + strings.Join(c.ids(), ",")
	}
	before := snap()
	f()
	if after := snap(); after != before {
		t.Errorf("%s wrote: %s\n→ %s", what, before, after)
	}
}

// ids are the message items of the mailbox.
func (c *claims) ids() []string {
	var out []string
	for _, m := range c.messages(c.id) {
		out = append(out, m.ID)
	}
	return out
}

// stoppedBeforeMark claims o and imports raw, failing the mark: the item is
// published under the claim, which stays importing (A stopped before Mark).
func (c *claims) stoppedBeforeMark(t *testing.T, e *enclave, o providers.Occurrence, raw []byte) *mailboxes.ProviderClaim {
	t.Helper()
	b := e.box(t, c.id)
	cl, err := e.Importer().Claim(ctx, b, o)
	if err != nil || cl.Acquired != mailboxes.AcquiredNew {
		t.Fatalf("claim: %+v %v", cl, err)
	}
	stop := c.failing(store.StepEntry, cl.Key, errStopped)
	err = e.Importer().Import(ctx, b, cl, mailboxes.ImportMessage{Raw: raw, Origin: mailboxes.OriginLive, CheckedIn: "n1"})
	stop()
	if !errors.Is(err, errStopped) {
		t.Fatalf("the import stopped before its mark: %v", err)
	}
	if got := c.parts(c.id, cl.Message); !slices.Contains(got, "item") || !slices.Contains(got, "raw") {
		t.Fatalf("nothing published: %v", got)
	}
	return cl
}

// claimState is the claim of o as stored now.
func (c *claims) claimState(t *testing.T, o providers.Occurrence) *mailboxes.ProviderClaim {
	t.Helper()
	cl, err := c.e.Importer().Read(ctx, c.step(t), o)
	if err != nil {
		t.Fatalf("read the claim: %v", err)
	}
	return cl
}

// polledAgain is what a poll and a resync do with o once the person
// deleted it: the resync lists the scope and finds the claim the person's
// deletion, and each Claim answers HeldDeleted and writes nothing.
func (c *claims) polledAgain(t *testing.T, o providers.Occurrence) {
	t.Helper()
	c.unchanged(t, "a poll", func() {
		cl, err := c.e.Importer().Claim(ctx, c.step(t), o)
		if err != nil || cl.Acquired != mailboxes.HeldDeleted || !cl.Deleted || !cl.Terminal() || cl.MayImport() {
			t.Errorf("a poll: %+v %v", cl, err)
		}
	})
	c.unchanged(t, "a resync", func() {
		b := c.step(t)
		listed, err := c.e.Importer().List(ctx, b, o.Scope(), "", 100)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for i := range listed {
			if listed[i].Occurrence == o {
				found = listed[i].Deleted
			}
		}
		if !found {
			t.Errorf("the resync's listing: %+v", listed)
		}
		cl, err := c.e.Importer().Claim(ctx, b, o)
		if err != nil || cl.Acquired != mailboxes.HeldDeleted {
			t.Errorf("a resync: %+v %v", cl, err)
		}
	})
}

// T61: a person's delete of a provider message through either route: the
// copy and its kept decisions go, the claim is kept (stored), and neither
// the next poll nor a resync copies the message again.
func TestT61APersonsDeleteOfAProviderMessage(t *testing.T) {
	for route, del := range deleteRoutes {
		t.Run(route, func(t *testing.T) {
			c := newClaims(t)
			o := gmailMsg("18c1")
			cl := c.e.imported(t, c.step(t), o, message("one"))
			if _, err := inbox.NewKeptStore(c.mem).Keep(ctx, c.step(t).Box, cl.Message, cl.ExpiresAt, decisionsFor("x")); err != nil {
				t.Fatal(err)
			}
			if got := c.parts(c.id, cl.Message); len(got) != 4 {
				t.Fatalf("before: %v", got)
			}
			before := c.claimEntry(t, c.id, cl.Key).Version
			if n, err := del(c.r, c.person(t), cl.Message); err != nil || n != 1 {
				t.Fatalf("delete: %d %v", n, err)
			}
			if got := c.parts(c.id, cl.Message); len(got) != 0 {
				t.Fatalf("left: %v", got)
			}
			if e := c.claimEntry(t, c.id, cl.Key); e.Version != before+1 || !e.ExpiresAt.Equal(cl.ExpiresAt.Add(mailboxes.ClaimLifeAfterCopy)) {
				t.Fatalf("the delete's claim write: %d → %d, expires %v", before, e.Version, e.ExpiresAt)
			}
			if st := c.claimState(t, o); !st.Deleted || st.State != mailboxes.ClaimStored {
				t.Fatalf("the claim after the delete: %+v", st)
			}
			c.polledAgain(t, o)
			c.clock.add(mailboxes.SweepGrace + time.Second)
			if err := c.e.Sweep(ctx); err != nil {
				t.Fatal(err)
			}
			c.polledAgain(t, o)
			if len(c.ids()) != 0 {
				t.Fatal("copied again")
			}
		})
	}
}

// metaOf is the sealed meta of message mid of the box, opened.
func (c *claims) metaOf(t *testing.T, b inbox.Box, mid string) inbox.StoredMeta {
	t.Helper()
	m, err := c.mem.Item(ctx, c.id, mid)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := envelope.Open(b.Key, m.Meta, envelope.AAD(inbox.PurposeMeta, c.id, mid))
	if err != nil {
		t.Fatal(err)
	}
	var meta inbox.StoredMeta
	if err := json.Unmarshal(plain, &meta); err != nil {
		t.Fatal(err)
	}
	return meta
}

// T85: Import with the provider ingress charges no SMTP quota and reads no
// forwarding confirmation, even of a message that is one; the envelope
// sender is empty, Source is the kind, Origin the one given, Claim the
// claim's key.
func TestT85TheProviderIngress(t *testing.T) {
	c := newClaims(t)
	b := c.step(t)
	cl, err := c.e.Importer().Claim(ctx, b, gmailMsg("18c1"))
	if err != nil {
		t.Fatal(err)
	}
	raw := googleSigned(t, "me@gmail.com", "other@gmail.com")
	if err := c.e.Importer().Import(ctx, b, cl, mailboxes.ImportMessage{Raw: raw, Origin: mailboxes.OriginHistory, CheckedIn: "n1"}); err != nil {
		t.Fatal(err)
	}
	if n := mailboxes.Delivered(c.e.Service, c.id); n != 0 {
		t.Fatalf("charged %d deliveries", n)
	}
	if keysWith(c.partition(c.id), inbox.KeyConfirm) != 0 {
		t.Fatal("a confirmation entry")
	}
	meta := c.metaOf(t, b.Box, cl.Message)
	if meta.Confirmation || meta.EnvelopeFrom != "" || meta.Source != "gmail" || meta.Origin != mailboxes.OriginHistory || meta.Claim != cl.Key {
		t.Fatalf("the meta: %+v", meta)
	}
	m, err := c.r.Get(ctx, c.person(t), cl.Message)
	if err != nil || m.Confirmation {
		t.Fatalf("read as a confirmation: %+v %v", m, err)
	}
	if got, err := c.r.History(ctx, b.Box, cl.Message); err != nil || !got {
		t.Fatalf("history: %v %v", got, err)
	}
	if cl.State != mailboxes.ClaimStored || cl.CheckedIn != "n1" {
		t.Fatalf("the mark: %+v", cl)
	}
	// An origin that is neither is refused before anything is written.
	other, err := c.e.Importer().Claim(ctx, b, gmailMsg("18c2"))
	if err != nil {
		t.Fatal(err)
	}
	c.unchanged(t, "an import of no origin", func() {
		if err := c.e.Importer().Import(ctx, b, other, mailboxes.ImportMessage{Raw: message("two"), Origin: "forwarded"}); err == nil {
			t.Error("imported")
		}
	})
}

// T86, its storage half: a provider claim lives until its copy's expiry
// plus a day (an excluded one, which holds no copy, SeenFor); retention
// counts from the copy, by the settings read at the step.
func TestT86AClaimsLifetime(t *testing.T) {
	c := newClaims(t)
	if _, err := c.e.Update(ctx, caller("acc_me", c.clock), c.id, contracts.MailboxUpdate{RetentionDays: new(90)}); err != nil {
		t.Fatal(err)
	}
	c.clock.add(time.Hour)
	b := c.step(t)
	if b.RetentionDays != 90 {
		t.Fatalf("the step's retention: %d", b.RetentionDays)
	}
	cl := c.e.imported(t, b, gmailMsg("18c1"), message("one"))
	now := c.clock.now()
	if !cl.ReceivedAt.Equal(now) || !cl.ExpiresAt.Equal(now.AddDate(0, 0, 90)) || cl.RetentionDays != 90 {
		t.Fatalf("the copy's dates: %+v", cl)
	}
	if e := c.claimEntry(t, c.id, cl.Key); !e.ExpiresAt.Equal(cl.ExpiresAt.Add(mailboxes.ClaimLifeAfterCopy)) {
		t.Fatalf("the claim expires %v, the copy %v", e.ExpiresAt, cl.ExpiresAt)
	}
	m, err := c.mem.Item(ctx, c.id, cl.Message)
	if err != nil || !m.ExpiresAt.Equal(cl.ExpiresAt) || !m.ReceivedAt.Equal(now) {
		t.Fatalf("the item: %+v %v", m, err)
	}
	ex, err := c.e.Importer().Claim(ctx, b, gmailMsg("18c2"))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.e.Importer().Transit(ctx, b, ex, mailboxes.ClaimWrite{To: mailboxes.ClaimExcluded, ExcludedWhy: mailboxes.ExcludedPlace, CheckedAt: now}); err != nil {
		t.Fatal(err)
	}
	if e := c.claimEntry(t, c.id, ex.Key); !e.ExpiresAt.Equal(ex.ReceivedAt.Add(mailboxes.SeenFor)) {
		t.Fatalf("an excluded claim expires %v", e.ExpiresAt)
	}
	// The claim outlives its copy by a day: the message is held, not
	// copied again, while it lives.
	c.clock.set(cl.ExpiresAt.Add(time.Hour))
	if len(c.ids()) != 0 {
		t.Fatal("the copy outlived its retention")
	}
	again, err := c.e.Importer().Claim(ctx, c.step(t), gmailMsg("18c1"))
	if err != nil || again.Acquired != mailboxes.HeldStored {
		t.Fatalf("a day after the copy: %+v %v", again, err)
	}
	c.clock.set(cl.ExpiresAt.Add(mailboxes.ClaimLifeAfterCopy))
	if _, err := c.e.Importer().Read(ctx, c.step(t), gmailMsg("18c1")); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("the claim after its life: %v", err)
	}
}

// mirrored deletes o's copy as the engine's deletion order does: checking
// at the version read, then deleting at the checking version, then Finish.
func (c *claims) mirrored(t *testing.T, e *enclave, o providers.Occurrence) *mailboxes.ProviderClaim {
	t.Helper()
	b := e.box(t, c.id)
	cl, err := e.Importer().Read(ctx, b, o)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Importer().Transit(ctx, b, cl, mailboxes.ClaimWrite{To: mailboxes.ClaimChecking}); err != nil {
		t.Fatal(err)
	}
	if err := e.Importer().Transit(ctx, b, cl, mailboxes.ClaimWrite{To: mailboxes.ClaimDeleting, CheckedAt: c.clock.now()}); err != nil {
		t.Fatal(err)
	}
	if err := e.Importer().Finish(ctx, b, cl); err != nil {
		t.Fatal(err)
	}
	return cl
}

// T89: a mirrored deletion removes the message's dec# as a person's delete
// does, with the rest of the copy; the claim is gone, never deleted.
func TestT89AMirroredDeletionTakesTheKeptDecisions(t *testing.T) {
	c := newClaims(t)
	o := gmailMsg("18c1")
	cl := c.e.imported(t, c.step(t), o, message("one"))
	if _, err := inbox.NewKeptStore(c.mem).Keep(ctx, c.step(t).Box, cl.Message, cl.ExpiresAt, decisionsFor("x")); err != nil {
		t.Fatal(err)
	}
	gone := c.mirrored(t, c.e, o)
	if got := c.parts(c.id, cl.Message); len(got) != 0 {
		t.Fatalf("left: %v", got)
	}
	if gone.State != mailboxes.ClaimGone || c.claimState(t, o).State != mailboxes.ClaimGone {
		t.Fatalf("the claim: %+v", gone)
	}
	if !c.mark(c.id, cl.Message) {
		t.Fatal("no deletion mark: a Keep in flight would write dec# again")
	}
}

// ---- the takeover, the person's delete and the sweep (G1, H1) ----

// forwarded is a forwarding mailbox of acc_me in the same world.
func (c *claims) forwarded(t *testing.T) *contracts.Mailbox {
	t.Helper()
	return c.e.mustCreate(t, caller("acc_me", c.clock))
}

// personOf is the person's box of mailbox id, to delete.
func (c *claims) personOf(t *testing.T, id string) inbox.Box {
	t.Helper()
	b, err := c.e.Open(ctx, caller("acc_me", c.clock), id, mailboxes.AccessDeleteMessages)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// seenKeys are the forwarded claims of mailbox id.
func (c *claims) seenKeys(id string) []string {
	var out []string
	for k := range c.partition(id) {
		if strings.HasPrefix(k, inbox.KeySeen) {
			out = append(out, k)
		}
	}
	return out
}

// forwardedStopped delivers raw to m and stops the delivery before its mark:
// the item is published, the claim not stored.
func (c *claims) forwardedStopped(t *testing.T, e *enclave, m *contracts.Mailbox, raw []byte) (mid, key string) {
	t.Helper()
	var n atomic.Int32
	c.setInterrupt(func(_ context.Context, s store.Step, p, k string) error {
		if s == store.StepEntry && p == inbox.Partition(m.ID) && strings.HasPrefix(k, inbox.KeySeen) && n.Add(1) == 2 {
			return errStopped
		}
		return nil
	})
	err := e.deliver(t, raw, m.Address)
	c.setInterrupt(nil)
	ids := c.messages(m.ID)
	keys := c.seenKeys(m.ID)
	if err == nil || len(ids) != 1 || len(keys) != 1 {
		t.Fatalf("a delivery stopped before its mark: %v, %d items, %d claims", err, len(ids), len(keys))
	}
	return ids[0].ID, keys[0]
}

// forwardedClaim is the forwarded claim at key, opened.
func (c *claims) forwardedClaim(t *testing.T, id, key string) *inbox.SeenEntry {
	t.Helper()
	b := c.personOf(t, id)
	s, err := inbox.OpenSeen(b, c.claimEntry(t, id, key))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// retried is the sender's retry of raw to m, after ClaimStale: it finds the
// claim stored and writes nothing.
func (c *claims) retried(t *testing.T, e *enclave, m *contracts.Mailbox, raw []byte, key string) {
	t.Helper()
	before := c.claimEntry(t, m.ID, key).Version
	if err := e.deliver(t, raw, m.Address); err != nil {
		t.Errorf("the retry: %v", err)
	}
	if len(c.messages(m.ID)) != 0 || c.claimEntry(t, m.ID, key).Version != before {
		t.Errorf("the retry wrote: %d items", len(c.messages(m.ID)))
	}
}

// deletedBeforeTheFloor is a person's delete as a release before the floor
// made it: the mark, then the copy, and the claim left importing.
func (c *claims) deletedBeforeTheFloor(t *testing.T, id, mid string) {
	t.Helper()
	if err := c.mem.PutEntry(ctx, &store.Entry{Partition: inbox.GonePartition, Key: inbox.GoneKey(id, mid), Value: []byte("gone"), UpdatedAt: c.clock.now()}); err != nil {
		t.Fatal(err)
	}
	if err := c.mem.DeleteMessage(ctx, id, mid); err != nil {
		t.Fatal(err)
	}
}

// T121: a claim whose item was written and whose writer stopped before the
// mark, the message then deleted by the person: the delete writes the claim
// stored, so the takeover writes nothing and the copy stays deleted; and a
// takeover that finds the claim still importing (a delete made before the
// floor) reads the message's deletion mark first, marks the claim stored and
// writes nothing of it. Provider and forwarded.
func TestT121TheTakeoverAndTheDeletionMark(t *testing.T) {
	for route, del := range deleteRoutes {
		t.Run("provider "+route, func(t *testing.T) {
			c := newClaims(t)
			o := gmailMsg("18c1")
			a := c.stoppedBeforeMark(t, c.e, o, message("one"))
			if n, err := del(c.r, c.person(t), a.Message); err != nil || n != 1 {
				t.Fatalf("delete: %d %v", n, err)
			}
			if st := c.claimState(t, o); st.State != mailboxes.ClaimStored || st.Message != a.Message || st.CheckedIn != "" {
				t.Fatalf("the delete's claim write: %+v", st)
			}
			c.clock.add(mailboxes.ClaimStale)
			c.polledAgain(t, o)
			if got := c.parts(c.id, a.Message); len(got) != 0 {
				t.Fatalf("written again: %v", got)
			}
		})
		t.Run("forwarded "+route, func(t *testing.T) {
			c := newClaims(t)
			m := c.forwarded(t)
			raw := message("one")
			mid, key := c.forwardedStopped(t, c.e, m, raw)
			if n, err := del(c.r, c.personOf(t, m.ID), mid); err != nil || n != 1 {
				t.Fatalf("delete: %d %v", n, err)
			}
			if s := c.forwardedClaim(t, m.ID, key); !s.Stored || s.Message != mid || s.State != "" {
				t.Fatalf("the delete's claim write: %+v", s)
			}
			c.clock.add(mailboxes.ClaimStale)
			c.retried(t, c.e, m, raw, key)
		})
	}
	t.Run("provider, deleted before the floor", func(t *testing.T) {
		c := newClaims(t)
		o := gmailMsg("18c1")
		a := c.stoppedBeforeMark(t, c.e, o, message("one"))
		c.deletedBeforeTheFloor(t, c.id, a.Message)
		c.clock.add(mailboxes.ClaimStale)
		cl, err := c.e.Importer().Claim(ctx, c.step(t), o)
		if err != nil || cl.Acquired != mailboxes.HeldDeleted || !cl.Deleted || cl.State != mailboxes.ClaimStored || cl.Message != a.Message {
			t.Fatalf("the takeover: %+v %v", cl, err)
		}
		if st := c.claimState(t, o); st.State != mailboxes.ClaimStored {
			t.Fatalf("not marked: %+v", st)
		}
		if got := c.parts(c.id, a.Message); slices.Contains(got, "item") || slices.Contains(got, "raw") {
			t.Fatalf("written again: %v", got)
		}
	})
	t.Run("forwarded, deleted before the floor", func(t *testing.T) {
		c := newClaims(t)
		m := c.forwarded(t)
		raw := message("one")
		mid, key := c.forwardedStopped(t, c.e, m, raw)
		c.deletedBeforeTheFloor(t, m.ID, mid)
		c.clock.add(mailboxes.ClaimStale)
		if err := c.e.deliver(t, raw, m.Address); err != nil {
			t.Fatal(err)
		}
		if s := c.forwardedClaim(t, m.ID, key); !s.Stored || s.Message != mid || len(c.messages(m.ID)) != 0 {
			t.Fatalf("the takeover: %+v, %d items", s, len(c.messages(m.ID)))
		}
	})
}

// sweptAfterGrace runs one sweep SweepGrace after now.
func (c *claims) sweptAfterGrace(t *testing.T) {
	t.Helper()
	c.clock.add(mailboxes.SweepGrace + time.Second)
	if err := c.e.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
}

// T129: the review's cut. A writes the item and stops before its mark; the
// person deletes it through each route; the sweep after SweepGrace removes
// the deletion mark; then a poll, a resync and, for forwarded mail, the
// sender's retry each take the claim over, find it stored and write
// nothing; the copy stays deleted.
func TestT129TheTakeoverAfterTheSweep(t *testing.T) {
	for route, del := range deleteRoutes {
		t.Run("provider "+route, func(t *testing.T) {
			c := newClaims(t)
			o := gmailMsg("18c1")
			a := c.stoppedBeforeMark(t, c.e, o, message("one"))
			if _, err := del(c.r, c.person(t), a.Message); err != nil {
				t.Fatal(err)
			}
			c.sweptAfterGrace(t)
			if c.mark(c.id, a.Message) {
				t.Fatal("the sweep kept the mark")
			}
			c.polledAgain(t, o)
			if got := c.parts(c.id, a.Message); len(got) != 0 || len(c.shown(t, c.id, a.Message)) != 0 {
				t.Fatalf("written again: %v", got)
			}
		})
		t.Run("forwarded "+route, func(t *testing.T) {
			c := newClaims(t)
			m := c.forwarded(t)
			raw := message("one")
			mid, key := c.forwardedStopped(t, c.e, m, raw)
			if _, err := del(c.r, c.personOf(t, m.ID), mid); err != nil {
				t.Fatal(err)
			}
			c.sweptAfterGrace(t)
			if c.mark(m.ID, mid) {
				t.Fatal("the sweep kept the mark")
			}
			c.retried(t, c.e, m, raw, key)
			if got := c.parts(m.ID, mid); len(got) != 0 {
				t.Fatalf("written again: %v", got)
			}
		})
	}
}

// errAmbiguous is a write that was made and answered as a failure.
var errAmbiguous = errors.New("written, but answered as an error")

// ambiguous is the store as one enclave sees it, where a test says which
// successful writes are answered errAmbiguous.
type ambiguous struct {
	mailboxes.Storage
	mu    sync.Mutex
	after func(step store.Step, partition, key string) bool
}

func (a *ambiguous) set(f func(step store.Step, partition, key string) bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.after = f
}

func (a *ambiguous) answered(step store.Step, partition, key string) error {
	a.mu.Lock()
	f := a.after
	a.mu.Unlock()
	if f != nil && f(step, partition, key) {
		return errAmbiguous
	}
	return nil
}

func (a *ambiguous) PutEntry(ctx context.Context, e *store.Entry) error {
	if err := a.Storage.PutEntry(ctx, e); err != nil {
		return err
	}
	return a.answered(store.StepEntry, e.Partition, e.Key)
}

func (a *ambiguous) PutItem(ctx context.Context, m *store.Message) error {
	if err := a.Storage.PutItem(ctx, m); err != nil {
		return err
	}
	return a.answered(store.StepItem, inbox.Partition(m.MailboxID), "msg#"+m.ID)
}

// ambiguousEnclave is an enclave whose store answers as amb says.
func (c *claims) ambiguousEnclave() (*enclave, *ambiguous) {
	amb := &ambiguous{Storage: c.mem}
	return c.enclaveWith(func(cfg *mailboxes.Config) { cfg.Scheduler = c.sched; cfg.Storage = amb }), amb
}

// T130: the concurrent cut. B takes A's stale claim over; the person's
// delete then writes the claim stored, writes its mark and deletes the
// item; B's PutItem lands after that: B's read of the mark after PutItem
// finds it, deletes what B wrote, and the claim stays stored; nothing stays
// visible. The same with B's PutItem and with the delete's claim write each
// answered ambiguously: that request fails before it deletes anything, and
// its retry ends in the same state (B's left item by the sweep's pass, H1).
func TestT130TheConcurrentCut(t *testing.T) {
	t.Run("provider", func(t *testing.T) {
		c := newClaims(t)
		o := gmailMsg("18c1")
		a := c.stoppedBeforeMark(t, c.e, o, message("one"))
		c.clock.add(mailboxes.ClaimStale)
		b := c.step(t)
		taken, err := c.e.Importer().Claim(ctx, b, o)
		if err != nil || taken.Acquired != mailboxes.AcquiredStale || taken.Message != a.Message {
			t.Fatalf("B's takeover: %+v %v", taken, err)
		}
		person := c.person(t)
		var once onlyOnce
		c.setInterrupt(func(_ context.Context, s store.Step, _, k string) error {
			if s == store.StepItem && k == "msg#"+a.Message {
				once.Do(func() {
					if n, err := c.r.Delete(ctx, person, []string{a.Message}); err != nil || n != 1 {
						t.Errorf("the person's delete: %d %v", n, err)
					}
				})
			}
			return nil
		})
		err = c.e.Importer().Import(ctx, b, taken, mailboxes.ImportMessage{Raw: message("one"), Origin: mailboxes.OriginLive, CheckedIn: "n2"})
		c.setInterrupt(nil)
		if err != nil || taken.State != mailboxes.ClaimStored {
			t.Fatalf("B's import: %+v %v", taken, err)
		}
		if got := c.parts(c.id, a.Message); len(got) != 0 || len(c.shown(t, c.id, a.Message)) != 0 {
			t.Fatalf("left: %v", got)
		}
		c.polledAgain(t, o)
	})
	t.Run("forwarded", func(t *testing.T) {
		c := newClaims(t)
		m := c.forwarded(t)
		raw := message("one")
		mid, key := c.forwardedStopped(t, c.e, m, raw)
		c.clock.add(mailboxes.ClaimStale)
		person := c.personOf(t, m.ID)
		var once onlyOnce
		c.setInterrupt(func(_ context.Context, s store.Step, _, k string) error {
			if s == store.StepItem && k == "msg#"+mid {
				once.Do(func() {
					if n, err := c.r.Delete(ctx, person, []string{mid}); err != nil || n != 1 {
						t.Errorf("the person's delete: %d %v", n, err)
					}
				})
			}
			return nil
		})
		err := c.e.deliver(t, raw, m.Address)
		c.setInterrupt(nil)
		if err != nil {
			t.Fatalf("B's delivery: %v", err)
		}
		if got := c.parts(m.ID, mid); len(got) != 0 || !c.forwardedClaim(t, m.ID, key).Stored {
			t.Fatalf("left: %v", got)
		}
	})
	t.Run("provider, B's PutItem answered ambiguously", func(t *testing.T) {
		c := newClaims(t)
		o := gmailMsg("18c1")
		a := c.stoppedBeforeMark(t, c.e, o, message("one"))
		c.clock.add(mailboxes.ClaimStale)
		be, amb := c.ambiguousEnclave()
		bb := be.box(t, c.id)
		taken, err := be.Importer().Claim(ctx, bb, o)
		if err != nil || taken.Acquired != mailboxes.AcquiredStale {
			t.Fatal(taken, err)
		}
		if _, err := c.r.Delete(ctx, c.person(t), []string{a.Message}); err != nil {
			t.Fatal(err)
		}
		amb.set(func(s store.Step, _, k string) bool { return s == store.StepItem && k == "msg#"+a.Message })
		err = be.Importer().Import(ctx, bb, taken, mailboxes.ImportMessage{Raw: message("one"), Origin: mailboxes.OriginLive, CheckedIn: "n2"})
		amb.set(nil)
		if !errors.Is(err, errAmbiguous) {
			t.Fatalf("B's import: %v", err)
		}
		if !c.mark(c.id, a.Message) {
			t.Fatal("no mark")
		}
		// B's retry finds the claim stored and writes nothing; what B left
		// is listed until the sweep's pass after SweepGrace (choice 41).
		c.polledAgain(t, o)
		if got := c.shown(t, c.id, a.Message); !slices.Contains(got, "listed") {
			t.Fatalf("before the sweep: %v", got)
		}
		c.sweptAfterGrace(t)
		if got := c.parts(c.id, a.Message); len(got) != 0 || len(c.shown(t, c.id, a.Message)) != 0 || c.mark(c.id, a.Message) {
			t.Fatalf("after the sweep: %v", got)
		}
	})
	t.Run("provider, the delete's claim write answered ambiguously", func(t *testing.T) {
		c := newClaims(t)
		o := gmailMsg("18c1")
		a := c.stoppedBeforeMark(t, c.e, o, message("one"))
		c.clock.add(mailboxes.ClaimStale)
		b := c.step(t)
		taken, err := c.e.Importer().Claim(ctx, b, o)
		if err != nil || taken.Acquired != mailboxes.AcquiredStale {
			t.Fatal(taken, err)
		}
		amb := &ambiguous{Storage: c.mem}
		r := inbox.NewReaderAt(amb, c.clock.now)
		person := c.person(t)
		var once onlyOnce
		c.setInterrupt(func(_ context.Context, s store.Step, _, k string) error {
			if s == store.StepItem && k == "msg#"+a.Message {
				once.Do(func() {
					amb.set(func(s store.Step, _, k string) bool { return s == store.StepEntry && k == a.Key })
					_, err := r.Delete(ctx, person, []string{a.Message})
					amb.set(nil)
					if !errors.Is(err, errAmbiguous) {
						t.Errorf("the delete: %v", err)
					}
					if c.mark(c.id, a.Message) || !slices.Contains(c.parts(c.id, a.Message), "item") {
						t.Errorf("the failed delete deleted: %v", c.parts(c.id, a.Message))
					}
					if n, err := r.Delete(ctx, person, []string{a.Message}); err != nil || n != 1 {
						t.Errorf("the retry: %d %v", n, err)
					}
				})
			}
			return nil
		})
		err = c.e.Importer().Import(ctx, b, taken, mailboxes.ImportMessage{Raw: message("one"), Origin: mailboxes.OriginLive, CheckedIn: "n2"})
		c.setInterrupt(nil)
		if err != nil || taken.State != mailboxes.ClaimStored {
			t.Fatalf("B's import: %+v %v", taken, err)
		}
		if got := c.parts(c.id, a.Message); len(got) != 0 || len(c.shown(t, c.id, a.Message)) != 0 {
			t.Fatalf("left: %v", got)
		}
	})
}

// T153: the review's cut. A publishes the item and stops before its mark; B
// takes the stale claim over and pauses before its parts; the person
// deletes the message through each route; B's raw object, search entry and
// PutItem land, then B dies before its read of the mark (and, separately,
// B's PutItem is answered ambiguously and B exits). The item is listed until
// the sweep's pass after SweepGrace; a pass whose second deletion fails
// keeps the mark, the next deletes the raw object, the item, txt#, confirm#
// and dec# again and only then the mark. Afterwards nothing is listed, read
// or searchable, and a poll, a resync and, for forwarded mail, the sender's
// retry each find the claim stored and write nothing.
func TestT153TheSweepsSecondDeletion(t *testing.T) {
	type cut struct {
		name string
		// dies arms what ends B after its PutItem, on B's enclave e and its
		// store amb; it gives back the error B ends with.
		dies func(c *claims, amb *ambiguous, mid string) error
	}
	cuts := []cut{
		{"dies before its read of the mark", func(c *claims, _ *ambiguous, mid string) error {
			var item atomic.Bool
			c.setInterrupt(func(_ context.Context, s store.Step, p, k string) error {
				if s == store.StepItem && k == "msg#"+mid {
					item.Store(true)
				}
				if s == store.StepRead && p == inbox.GonePartition && strings.HasSuffix(k, mid) && item.Load() {
					return errStopped
				}
				return nil
			})
			return errStopped
		}},
		{"its PutItem answered ambiguously", func(c *claims, amb *ambiguous, mid string) error {
			amb.set(func(s store.Step, _, k string) bool { return s == store.StepItem && k == "msg#"+mid })
			return errAmbiguous
		}},
	}
	// swept checks what is shown before the sweep, runs a pass whose second
	// deletion fails, then one that finishes.
	swept := func(t *testing.T, c *claims, id, mid string) {
		t.Helper()
		if got := c.shown(t, id, mid); !slices.Contains(got, "listed") || !slices.Contains(got, "read") {
			t.Fatalf("before the sweep: %v", got)
		}
		// A Keep stopped between its write and its read of the mark.
		if err := c.mem.PutEntry(ctx, &store.Entry{Partition: inbox.Partition(id), Key: inbox.KeyDecision + mid, Value: []byte("sealed")}); err != nil {
			t.Fatal(err)
		}
		c.clock.add(mailboxes.SweepGrace + time.Second)
		stop := c.failing(store.StepDeleteItem, "msg#"+mid, errStopped)
		if err := c.e.Sweep(ctx); err == nil {
			t.Fatal("a pass whose second deletion failed")
		}
		stop()
		if !c.mark(id, mid) {
			t.Fatal("the failed pass took the mark")
		}
		if err := c.e.Sweep(ctx); err != nil {
			t.Fatal(err)
		}
		if got := c.parts(id, mid); len(got) != 0 || c.mark(id, mid) {
			t.Fatalf("after the sweep: %v, mark %v", got, c.mark(id, mid))
		}
		if got := c.shown(t, id, mid); len(got) != 0 {
			t.Fatalf("shown after the sweep: %v", got)
		}
	}
	for _, k := range cuts {
		for route, del := range deleteRoutes {
			t.Run("provider, "+k.name+", "+route, func(t *testing.T) {
				c := newClaims(t)
				o := gmailMsg("18c1")
				a := c.stoppedBeforeMark(t, c.e, o, message("one"))
				c.clock.add(mailboxes.ClaimStale)
				be, amb := c.ambiguousEnclave()
				b := be.box(t, c.id)
				taken, err := be.Importer().Claim(ctx, b, o)
				if err != nil || taken.Acquired != mailboxes.AcquiredStale {
					t.Fatal(taken, err)
				}
				if n, err := del(c.r, c.person(t), a.Message); err != nil || n != 1 {
					t.Fatalf("delete: %d %v", n, err)
				}
				want := k.dies(c, amb, a.Message)
				err = be.Importer().Import(ctx, b, taken, mailboxes.ImportMessage{Raw: message("one"), Origin: mailboxes.OriginLive, CheckedIn: "n2"})
				c.setInterrupt(nil)
				amb.set(nil)
				if !errors.Is(err, want) {
					t.Fatalf("B: %v", err)
				}
				swept(t, c, c.id, a.Message)
				c.polledAgain(t, o)
			})
			t.Run("forwarded, "+k.name+", "+route, func(t *testing.T) {
				c := newClaims(t)
				m := c.forwarded(t)
				raw := message("one")
				mid, key := c.forwardedStopped(t, c.e, m, raw)
				c.clock.add(mailboxes.ClaimStale)
				be, amb := c.ambiguousEnclave()
				person := c.personOf(t, m.ID)
				// B, the sender's retry, takes the claim over and pauses
				// before its parts, where the person deletes the message.
				var once onlyOnce
				var item atomic.Bool
				dies := k.name == cuts[0].name
				c.setInterrupt(func(_ context.Context, s store.Step, p, key string) error {
					if s == store.StepRaw && key == "msg#"+mid {
						once.Do(func() {
							if n, err := del(c.r, person, mid); err != nil || n != 1 {
								t.Errorf("delete: %d %v", n, err)
							}
						})
					}
					if s == store.StepItem && key == "msg#"+mid {
						item.Store(true)
					}
					if dies && s == store.StepRead && p == inbox.GonePartition && strings.HasSuffix(key, mid) && item.Load() {
						return errStopped
					}
					return nil
				})
				if !dies {
					amb.set(func(s store.Step, _, key string) bool { return s == store.StepItem && key == "msg#"+mid })
				}
				err := be.deliver(t, raw, m.Address)
				c.setInterrupt(nil)
				amb.set(nil)
				if err == nil || !item.Load() {
					t.Fatalf("B: %v, its item written %v", err, item.Load())
				}
				if !c.forwardedClaim(t, m.ID, key).Stored {
					t.Fatal("the claim is not stored")
				}
				swept(t, c, m.ID, mid)
				c.clock.add(mailboxes.ClaimStale)
				c.retried(t, c.e, m, raw, key)
			})
		}
	}
}

// ---- the mirrored deletion's finish and incarnations (G2, H2, I6) ----

// committed imports o with a kept decision and commits its deletion
// (checking, then deleting) without finishing it.
func (c *claims) committed(t *testing.T, o providers.Occurrence) (*mailboxes.ProviderClaim, mailboxes.ProviderBox) {
	t.Helper()
	b := c.step(t)
	stored := c.e.imported(t, b, o, message("one"))
	if _, err := inbox.NewKeptStore(c.mem).Keep(ctx, b.Box, stored.Message, stored.ExpiresAt, decisionsFor("x")); err != nil {
		t.Fatal(err)
	}
	cl, err := c.e.Importer().Read(ctx, b, o)
	if err != nil {
		t.Fatal(err)
	}
	for _, to := range []mailboxes.ClaimState{mailboxes.ClaimChecking, mailboxes.ClaimDeleting} {
		if err := c.e.Importer().Transit(ctx, b, cl, mailboxes.ClaimWrite{To: to, CheckedAt: c.clock.now()}); err != nil {
			t.Fatal(err)
		}
	}
	return cl, b
}

// restored is the message restored at the provider and imported again: a
// takeover of the gone claim with a fresh identifier, stored.
func (c *claims) restored(t *testing.T, o providers.Occurrence, old string) *mailboxes.ProviderClaim {
	t.Helper()
	b := c.step(t)
	cl, err := c.e.Importer().Claim(ctx, b, o)
	if err != nil || cl.Acquired != mailboxes.AcquiredFresh || cl.Message == old {
		t.Fatalf("the restore's claim: %+v %v", cl, err)
	}
	if err := c.e.Importer().Import(ctx, b, cl, mailboxes.ImportMessage{Raw: message("one"), Origin: mailboxes.OriginLive, CheckedIn: "n3"}); err != nil {
		t.Fatal(err)
	}
	if got := c.parts(c.id, cl.Message); len(got) != 3 || len(c.shown(t, c.id, cl.Message)) != 3 {
		t.Fatalf("the new copy: %v", got)
	}
	return cl
}

// T122: a mirrored deletion stopped after its deleting commit, at each of
// its writes (the mark, the raw object, the item, the entries, the claim):
// whoever finds the claim older than ClaimStale finishes it, and a message
// restored at the provider after the commit is copied again as a new
// message once the claim is gone.
func TestT122AStoppedDeletionIsFinished(t *testing.T) {
	cuts := map[string]struct {
		step   store.Step
		prefix func(c *claims, mid string) string
	}{
		"the mark":  {store.StepEntry, func(c *claims, mid string) string { return inbox.GoneKey(c.id, mid) }},
		"the raw":   {store.StepDeleteRaw, func(_ *claims, mid string) string { return "msg#" + mid }},
		"the item":  {store.StepDeleteItem, func(_ *claims, mid string) string { return "msg#" + mid }},
		"txt#":      {store.StepDeleteEntry, func(_ *claims, mid string) string { return inbox.KeySearch + mid }},
		"confirm#":  {store.StepDeleteEntry, func(_ *claims, mid string) string { return inbox.KeyConfirm + mid }},
		"dec#":      {store.StepDeleteEntry, func(_ *claims, mid string) string { return inbox.KeyDecision + mid }},
		"the claim": {store.StepEntry, func(_ *claims, _ string) string { return mailboxes.KeyProviderSeen }},
	}
	for name, k := range cuts {
		t.Run(name, func(t *testing.T) {
			c := newClaims(t)
			o := gmailMsg("18c1")
			cl, b := c.committed(t, o)
			stop := c.failing(k.step, k.prefix(c, cl.Message), errStopped)
			err := c.e.Importer().Finish(ctx, b, cl)
			stop()
			if !errors.Is(err, errStopped) {
				t.Fatalf("the finish: %v", err)
			}
			if st := c.claimState(t, o); st.State != mailboxes.ClaimDeleting {
				t.Fatalf("the claim after the cut: %+v", st)
			}
			// Young, it is another actor's: a restore waits.
			if _, err := c.e.Importer().Claim(ctx, c.step(t), o); !errors.Is(err, inbox.ErrClaimed) {
				t.Fatalf("a young deleting claim: %v", err)
			}
			c.clock.add(mailboxes.ClaimStale)
			fin := c.step(t)
			held, err := c.e.Importer().Claim(ctx, fin, o)
			if err != nil || held.Acquired != mailboxes.HeldDeleting {
				t.Fatalf("the finisher's claim: %+v %v", held, err)
			}
			if err := c.e.Importer().Finish(ctx, fin, held); err != nil || held.State != mailboxes.ClaimGone {
				t.Fatalf("finished: %+v %v", held, err)
			}
			if got := c.parts(c.id, cl.Message); len(got) != 0 || !c.mark(c.id, cl.Message) {
				t.Fatalf("left: %v", got)
			}
			c.restored(t, o, cl.Message)
		})
	}
}

// T133: a mirrored deletion cut after the raw object's delete and before
// the item's, then the message restored at the provider: the restore waits
// on the deleting claim; after ClaimStale the next actor finishes the
// delete (no item without its raw object remains) and the claim; the
// restore then makes a new copy.
func TestT133ARestoreWaitsOnADeletingClaim(t *testing.T) {
	c := newClaims(t)
	o := gmailMsg("18c1")
	cl, b := c.committed(t, o)
	stop := c.failing(store.StepDeleteItem, "msg#"+cl.Message, errStopped)
	if err := c.e.Importer().Finish(ctx, b, cl); !errors.Is(err, errStopped) {
		t.Fatal(err)
	}
	stop()
	if got := c.parts(c.id, cl.Message); !slices.Contains(got, "item") || slices.Contains(got, "raw") {
		t.Fatalf("the cut: %v", got)
	}
	if _, err := c.e.Importer().Claim(ctx, c.step(t), o); !errors.Is(err, inbox.ErrClaimed) {
		t.Fatalf("the restore did not wait: %v", err)
	}
	c.clock.add(mailboxes.ClaimStale)
	fin := c.step(t)
	held, err := c.e.Importer().Claim(ctx, fin, o)
	if err != nil || held.Acquired != mailboxes.HeldDeleting {
		t.Fatal(held, err)
	}
	if err := c.e.Importer().Finish(ctx, fin, held); err != nil {
		t.Fatal(err)
	}
	if got := c.parts(c.id, cl.Message); len(got) != 0 {
		t.Fatalf("an item without its raw object: %v", got)
	}
	c.restored(t, o, cl.Message)
}

// T154: incarnations. A mirrored deletion leaves the claim gone at its
// deleting version plus one, and the restore's import takes it over at the
// version read, so the key's versions only grow; a delayed write from the
// deleted incarnation's checking at its version fails. A claim read less
// than IngestDeadline plus ClockSkew before its expiry takes no transition;
// after its expiry a new claim is made, and no delayed write of the old one
// lands on it, with the clocks of the two writers ClockSkew apart.
func TestT154Incarnations(t *testing.T) {
	c := newClaims(t)
	o := gmailMsg("18c1")
	b := c.step(t)
	stored := c.e.imported(t, b, o, message("one"))
	if stored.Version != 2 {
		t.Fatalf("stored at %d", stored.Version)
	}
	cl, err := c.e.Importer().Read(ctx, b, o)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.e.Importer().Transit(ctx, b, cl, mailboxes.ClaimWrite{To: mailboxes.ClaimChecking}); err != nil {
		t.Fatal(err)
	}
	delayed := *cl // the checking incarnation, as a delayed writer holds it
	if err := c.e.Importer().Transit(ctx, b, cl, mailboxes.ClaimWrite{To: mailboxes.ClaimDeleting, CheckedAt: c.clock.now()}); err != nil {
		t.Fatal(err)
	}
	deleting := cl.Version
	if err := c.e.Importer().Finish(ctx, b, cl); err != nil {
		t.Fatal(err)
	}
	if cl.Version != deleting+1 || c.claimEntry(t, c.id, cl.Key).Version != deleting+1 {
		t.Fatalf("gone at %d, deleting at %d", cl.Version, deleting)
	}
	again := c.restored(t, o, stored.Message)
	if again.Version <= deleting+1 {
		t.Fatalf("the restore's versions did not grow: %d", again.Version)
	}
	if err := c.e.Importer().Transit(ctx, b, &delayed, mailboxes.ClaimWrite{To: mailboxes.ClaimStored, CheckedAt: c.clock.now()}); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("the delayed write: %v", err)
	}

	// Near the expiry: a writer whose clock is ClockSkew behind.
	expires := c.claimEntry(t, c.id, again.Key).ExpiresAt
	behind := c.enclaveWith(func(cfg *mailboxes.Config) {
		cfg.Scheduler = c.sched
		cfg.Now = func() time.Time { return c.clock.now().Add(-mailboxes.ClockSkew) }
	})
	c.clock.set(expires.Add(-mailboxes.IngestDeadline + 2*time.Second))
	late := behind.box(t, c.id)
	old, err := behind.Importer().Read(ctx, late, o)
	if err != nil || old.State != mailboxes.ClaimStored {
		t.Fatal(old, err)
	}
	c.unchanged(t, "a write near the expiry", func() {
		near := *old
		if err := behind.Importer().Transit(ctx, late, &near, mailboxes.ClaimWrite{To: mailboxes.ClaimChecking}); !errors.Is(err, mailboxes.ErrClaimTooOld) {
			t.Errorf("near the expiry: %v", err)
		}
	})
	// After it, the key holds a new incarnation at the old one's version.
	c.clock.set(expires.Add(time.Second))
	fresh := c.step(t)
	n, err := c.e.Importer().Claim(ctx, fresh, o)
	if err != nil || n.Acquired != mailboxes.AcquiredNew || n.Version != 1 {
		t.Fatalf("a new incarnation: %+v %v", n, err)
	}
	if err := c.e.Importer().Import(ctx, fresh, n, mailboxes.ImportMessage{Raw: message("one"), Origin: mailboxes.OriginLive}); err != nil {
		t.Fatal(err)
	}
	if n, err = c.e.Importer().Read(ctx, fresh, o); err != nil {
		t.Fatal(err)
	}
	for n.Version < old.Version {
		if err := c.e.Importer().Transit(ctx, fresh, n, mailboxes.ClaimWrite{To: mailboxes.ClaimChecking}); err != nil {
			t.Fatal(err)
		}
		if n.Version == old.Version {
			break
		}
		if err := c.e.Importer().Transit(ctx, fresh, n, mailboxes.ClaimWrite{To: mailboxes.ClaimStored, CheckedAt: c.clock.now()}); err != nil {
			t.Fatal(err)
		}
	}
	if n.Version != old.Version {
		t.Fatalf("versions %d and %d", n.Version, old.Version)
	}
	before := c.claimEntry(t, c.id, n.Key)
	if err := behind.Importer().Transit(ctx, late, old, mailboxes.ClaimWrite{To: mailboxes.ClaimChecking}); err == nil {
		t.Fatal("a delayed write of the old incarnation landed")
	}
	if after := c.claimEntry(t, c.id, n.Key); after.Version != before.Version || string(after.Value) != string(before.Value) {
		t.Fatal("the new incarnation changed")
	}
}

// heldAtMark runs A's import of o in the background and holds it before its
// mark, A's enclave clock frozen (A stopped there, its step's deadline not
// passed on its own clock); release lets the mark go on, and done gives
// Import's answer.
func (c *claims) heldAtMark(t *testing.T, o providers.Occurrence) (a *mailboxes.ProviderClaim, release func(), done <-chan error) {
	t.Helper()
	frozen := c.clock.now()
	ae := c.enclaveWith(func(cfg *mailboxes.Config) {
		cfg.Scheduler = c.sched
		cfg.Now = func() time.Time { return frozen }
	})
	b := ae.box(t, c.id)
	cl, err := ae.Importer().Claim(ctx, b, o)
	if err != nil {
		t.Fatal(err)
	}
	var item, held atomic.Bool
	reached, resume := make(chan struct{}), make(chan struct{})
	c.setInterrupt(func(_ context.Context, s store.Step, _, k string) error {
		if s == store.StepItem && k == "msg#"+cl.Message {
			item.Store(true)
		}
		if s == store.StepEntry && k == cl.Key && item.Load() && held.CompareAndSwap(false, true) {
			close(reached)
			<-resume
		}
		return nil
	})
	out := make(chan error, 1)
	go func() {
		out <- ae.Importer().Import(ctx, b, cl, mailboxes.ImportMessage{Raw: message("one"), Origin: mailboxes.OriginLive, CheckedIn: "nA"})
	}()
	select {
	case <-reached:
	case <-time.After(30 * time.Second):
		t.Fatal("A never reached its mark")
	}
	var once sync.Once
	return cl, func() { once.Do(func() { close(resume) }) }, out
}

// T155: the review's takeover. A publishes a Gmail item and dies before its
// mark; the message moves to trash; B takes the claim over, reads TRASH and
// commits deleting (never excluded), and the deletion's finish removes A's
// item and parts and writes gone; then a restore copies it again as a new
// copy. A resumed after B's commit: its mark meets another version and
// fails, writing nothing; A resumed while B's claim is still importing: its
// mark fails the same way, never marking B's version, and B decides.
func TestT155TheTakeoverCommitsDeleting(t *testing.T) {
	t.Run("A dead", func(t *testing.T) {
		c := newClaims(t)
		o := gmailMsg("18c1")
		a := c.stoppedBeforeMark(t, c.e, o, message("one"))
		c.clock.add(mailboxes.ClaimStale)
		b := c.step(t)
		taken, err := c.e.Importer().Claim(ctx, b, o)
		if err != nil || taken.Acquired != mailboxes.AcquiredStale {
			t.Fatal(taken, err)
		}
		c.unchanged(t, "excluded from a takeover", func() {
			for _, w := range []mailboxes.ClaimWrite{
				{To: mailboxes.ClaimExcluded, ExcludedWhy: mailboxes.ExcludedPlace, CheckedAt: c.clock.now()},
				{To: mailboxes.ClaimGone, CheckedAt: c.clock.now()},
			} {
				if err := c.e.Importer().Transit(ctx, b, taken, w); !errors.Is(err, mailboxes.ErrTransition) {
					t.Errorf("%s from a stale takeover: %v", w.To, err)
				}
			}
		})
		if err := c.e.Importer().Transit(ctx, b, taken, mailboxes.ClaimWrite{To: mailboxes.ClaimDeleting, CheckedAt: c.clock.now()}); err != nil {
			t.Fatal(err)
		}
		if err := c.e.Importer().Finish(ctx, b, taken); err != nil {
			t.Fatal(err)
		}
		if got := c.parts(c.id, a.Message); len(got) != 0 || c.claimState(t, o).State != mailboxes.ClaimGone {
			t.Fatalf("A's parts: %v", got)
		}
		c.restored(t, o, a.Message)
	})
	t.Run("A resumed after B's commit", func(t *testing.T) {
		c := newClaims(t)
		o := gmailMsg("18c1")
		a, release, done := c.heldAtMark(t, o)
		defer release()
		c.clock.add(mailboxes.ClaimStale)
		b := c.step(t)
		taken, err := c.e.Importer().Claim(ctx, b, o)
		if err != nil || taken.Acquired != mailboxes.AcquiredStale {
			t.Fatal(taken, err)
		}
		if err := c.e.Importer().Transit(ctx, b, taken, mailboxes.ClaimWrite{To: mailboxes.ClaimDeleting, CheckedAt: c.clock.now()}); err != nil {
			t.Fatal(err)
		}
		before := c.claimEntry(t, c.id, a.Key)
		release()
		if err := <-done; err == nil {
			t.Fatal("A's mark succeeded")
		}
		c.setInterrupt(nil)
		if after := c.claimEntry(t, c.id, a.Key); after.Version != before.Version {
			t.Fatal("A's mark wrote")
		}
		if err := c.e.Importer().Finish(ctx, b, taken); err != nil {
			t.Fatal(err)
		}
		if got := c.parts(c.id, a.Message); len(got) != 0 {
			t.Fatalf("left: %v", got)
		}
		c.restored(t, o, a.Message)
	})
	t.Run("A resumed while B imports", func(t *testing.T) {
		c := newClaims(t)
		o := gmailMsg("18c1")
		a, release, done := c.heldAtMark(t, o)
		defer release()
		c.clock.add(mailboxes.ClaimStale)
		b := c.step(t)
		taken, err := c.e.Importer().Claim(ctx, b, o)
		if err != nil || taken.Acquired != mailboxes.AcquiredStale {
			t.Fatal(taken, err)
		}
		release()
		if err := <-done; err == nil {
			t.Fatal("A's mark succeeded")
		}
		c.setInterrupt(nil)
		st := c.claimState(t, o)
		if st.State != mailboxes.ClaimImporting || st.Version != taken.Version {
			t.Fatalf("A marked B's version: %+v", st)
		}
		if err := c.e.Importer().Import(ctx, b, taken, mailboxes.ImportMessage{Raw: message("one"), Origin: mailboxes.OriginLive, CheckedIn: "nB"}); err != nil {
			t.Fatal(err)
		}
		if st := c.claimState(t, o); st.State != mailboxes.ClaimStored || st.CheckedIn != "nB" || st.Message != a.Message {
			t.Fatalf("B's decision: %+v", st)
		}
	})
}

// T174: the review's provider cut. A publishes its item at the claim's
// version V and stops before its mark; B takes the claim over at V+1, reads
// TRASH, and pauses before its deleting write; A resumes: its mark meets
// V+1, writes nothing and fails; B writes deleting, finishes (A's item and
// parts gone) and writes gone; a restore is imported under a new message
// identifier, and the sweep's pass over the deletion's mark and a repeated
// finish, both after the restore, leave the new copy whole. Forwarded mail
// keeps today's fallback.
func TestT174TheProviderCut(t *testing.T) {
	c := newClaims(t)
	o := gmailMsg("18c1")
	a, release, done := c.heldAtMark(t, o)
	defer release()
	v := c.claimEntry(t, c.id, a.Key).Version
	c.clock.add(mailboxes.ClaimStale)
	b := c.step(t)
	taken, err := c.e.Importer().Claim(ctx, b, o)
	if err != nil || taken.Version != v+1 {
		t.Fatal(taken, err)
	}
	release()
	if err := <-done; err == nil {
		t.Fatal("A's mark succeeded")
	}
	c.setInterrupt(nil)
	if c.claimEntry(t, c.id, a.Key).Version != v+1 {
		t.Fatal("A's mark wrote")
	}
	if err := c.e.Importer().Transit(ctx, b, taken, mailboxes.ClaimWrite{To: mailboxes.ClaimDeleting, CheckedAt: c.clock.now()}); err != nil {
		t.Fatal(err)
	}
	stale := *taken
	if err := c.e.Importer().Finish(ctx, b, taken); err != nil {
		t.Fatal(err)
	}
	if got := c.parts(c.id, a.Message); len(got) != 0 {
		t.Fatalf("A's parts: %v", got)
	}
	n := c.restored(t, o, a.Message)
	c.sweptAfterGrace(t)
	if err := c.e.Importer().Finish(ctx, c.step(t), &stale); err != nil {
		t.Fatalf("a repeated finish: %v", err)
	}
	if got := c.parts(c.id, n.Message); len(got) != 3 || len(c.shown(t, c.id, n.Message)) != 3 {
		t.Fatalf("the new copy: %v", got)
	}
	if st := c.claimState(t, o); st.State != mailboxes.ClaimStored || st.Message != n.Message {
		t.Fatalf("the claim: %+v", st)
	}

	t.Run("forwarded keeps the fallback", func(t *testing.T) {
		c := newClaims(t)
		m := c.forwarded(t)
		raw := message("one")
		// A holds before its mark; B, the sender's retry, takes over and
		// marks; A's mark then finds this message's mark: success.
		var item, held atomic.Bool
		reached, resume := make(chan struct{}), make(chan struct{})
		frozen := c.clock.now()
		ae := c.enclaveWith(func(cfg *mailboxes.Config) { cfg.Now = func() time.Time { return frozen } })
		c.setInterrupt(func(_ context.Context, s store.Step, p, k string) error {
			if s == store.StepItem && p == inbox.Partition(m.ID) {
				item.Store(true)
			}
			if s == store.StepEntry && p == inbox.Partition(m.ID) && strings.HasPrefix(k, inbox.KeySeen) && item.Load() && held.CompareAndSwap(false, true) {
				close(reached)
				<-resume
			}
			return nil
		})
		out := make(chan error, 1)
		go func() { out <- ae.Deliver(ctx, "alice@example.org", []string{mustAccept(t, ae, m.Address)}, raw) }()
		<-reached
		c.clock.add(mailboxes.ClaimStale)
		if err := c.e.deliver(t, raw, m.Address); err != nil {
			t.Fatal(err)
		}
		close(resume)
		if err := <-out; err != nil {
			t.Fatalf("A's mark with the fallback: %v", err)
		}
		c.setInterrupt(nil)
		if len(c.messages(m.ID)) != 1 {
			t.Fatal("not stored once")
		}
	})
}

func mustAccept(t *testing.T, e *enclave, address string) string {
	t.Helper()
	id, err := e.Accept(ctx, address)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// T193, its storage half (choice 53): a mirrored deletion committed, and
// the table answering the claim's earlier authentic stored value: Mirrored
// answers false (the replay admits), as without the commit; once
// Reader.Delete has written the mark, Gone answers true whatever the claim
// says; once the item is deleted, nothing of the message is read.
func TestT193AReplayedClaim(t *testing.T) {
	c := newClaims(t)
	o := gmailMsg("18c1")
	b := c.step(t)
	stored := c.e.imported(t, b, o, message("one"))
	authentic := *c.claimEntry(t, c.id, stored.Key)
	cl, err := c.e.Importer().Read(ctx, b, o)
	if err != nil {
		t.Fatal(err)
	}
	for _, to := range []mailboxes.ClaimState{mailboxes.ClaimChecking, mailboxes.ClaimDeleting} {
		if err := c.e.Importer().Transit(ctx, b, cl, mailboxes.ClaimWrite{To: to, CheckedAt: c.clock.now()}); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := c.r.Mirrored(ctx, b.Box, stored.Message); err != nil || !got {
		t.Fatalf("committed: %v %v", got, err)
	}
	c.mem.SetEntry(authentic) // the replay
	if got, err := c.r.Mirrored(ctx, b.Box, stored.Message); err != nil || got {
		t.Fatalf("the replay: %v %v", got, err)
	}
	// The finish, paused after its mark and before the copy goes.
	reached, resume := make(chan struct{}), make(chan struct{})
	var held atomic.Bool
	c.setInterrupt(func(_ context.Context, s store.Step, _, k string) error {
		if s == store.StepDeleteRaw && k == "msg#"+stored.Message && held.CompareAndSwap(false, true) {
			close(reached)
			<-resume
		}
		return nil
	})
	done := make(chan error, 1)
	go func() { done <- c.e.Importer().Finish(ctx, b, cl) }()
	<-reached
	c.mem.SetEntry(authentic)
	if got, err := c.r.Mirrored(ctx, b.Box, stored.Message); err != nil || got {
		t.Errorf("the replay at the barrier: %v %v", got, err)
	}
	if got, err := c.r.Gone(ctx, b.Box, stored.Message); err != nil || !got {
		t.Errorf("the mark at the barrier: %v %v", got, err)
	}
	if _, err := c.r.Get(ctx, b.Box, stored.Message); err != nil {
		t.Errorf("the copy at the barrier: %v", err)
	}
	close(resume)
	// The copy is deleted; the finish's gone write meets the replayed
	// version and fails, so the claim is checked again by its own evidence.
	if err := <-done; err == nil {
		t.Error("the finish wrote gone over the replay")
	}
	c.setInterrupt(nil)
	if _, err := c.r.Get(ctx, b.Box, stored.Message); !errors.Is(err, contracts.ErrNotFound) {
		t.Fatalf("read after the delete: %v", err)
	}
	if _, err := c.r.Mirrored(ctx, b.Box, stored.Message); !errors.Is(err, contracts.ErrNotFound) {
		t.Fatalf("mirrored after the delete: %v", err)
	}
}

// T195, its floor half (N1, O3): honest storage keeps a sync entry with no
// expiry past every lifetime ADR 0042 uses, and the sweep of an active
// mailbox leaves it; the terminal window: steps A and B admitted before a
// disconnect, A paused before its claim and B before its sync write; the
// sweep's early pass clears the old partition; A writes its claim within
// its deadline and B makes sync again; inside SweepGrace the person
// connects the same provider account again, which provisions a new mailbox
// that polls and stores; no step reaches the old identifier; the final
// sweep deletes A's claim and B's sync, and leaves the new mailbox's whole.
func TestT195TheTerminalWindow(t *testing.T) {
	c := newClaims(t)
	keep := &store.Entry{Partition: inbox.Partition(c.id), Key: mailboxes.KeySync, Value: []byte("sealed")}
	if err := c.mem.PutEntry(ctx, keep); err != nil {
		t.Fatal(err)
	}
	c.clock.add(400 * 24 * time.Hour)
	if err := c.e.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := c.mem.GetEntry(ctx, inbox.Partition(c.id), mailboxes.KeySync); err != nil {
		t.Fatalf("sync after every lifetime: %v", err)
	}

	me := caller("acc_me", c.clock)
	a, bStep := c.step(t), c.step(t)
	if err := c.e.Disconnect(ctx, me, c.id); err != nil {
		t.Fatal(err)
	}
	if err := c.e.Sweep(ctx); err != nil { // the early pass
		t.Fatal(err)
	}
	if left := c.partition(c.id); len(left) != 0 {
		t.Fatalf("the early pass left %v", left)
	}
	if _, err := c.e.Importer().Claim(ctx, a, gmailMsg("18c1")); err != nil {
		t.Fatalf("A within its deadline: %v", err)
	}
	if err := c.mem.PutEntry(ctx, &store.Entry{Partition: inbox.Partition(bStep.Box.MailboxID), Key: mailboxes.KeySync, Value: []byte("made again")}); err != nil {
		t.Fatal(err)
	}
	if len(c.partition(c.id)) != 2 {
		t.Fatalf("the window's writes: %v", c.partition(c.id))
	}
	again := c.e.connect(t, me, gmailSubject)
	if again.ID == c.id {
		t.Fatal("the same identifier")
	}
	if _, err := c.e.Importer().OpenProvider(ctx, c.id); !errors.Is(err, mailboxes.ErrProviderEnded) {
		t.Fatalf("a step of the old identifier: %v", err)
	}
	nb := c.e.box(t, again.ID)
	n := c.e.imported(t, nb, gmailMsg("18c1"), message("one"))
	if err := c.mem.PutEntry(ctx, &store.Entry{Partition: inbox.Partition(again.ID), Key: mailboxes.KeySync, Value: []byte("new")}); err != nil {
		t.Fatal(err)
	}
	newKeys := c.partition(again.ID)
	c.sweptFully(t, c.e)
	if left := c.partition(c.id); len(left) != 0 || len(c.messages(c.id)) != 0 {
		t.Fatalf("the final sweep left %v", left)
	}
	after := c.partition(again.ID)
	if len(after) != len(newKeys) || len(c.messages(again.ID)) != 1 {
		t.Fatalf("the new mailbox changed: %v → %v", newKeys, after)
	}
	for k, e := range newKeys {
		if a, ok := after[k]; !ok || a.Version != e.Version || string(a.Value) != string(e.Value) {
			t.Fatalf("the new mailbox's %s changed", k)
		}
	}
	if got := c.parts(again.ID, n.Message); len(got) != 3 {
		t.Fatalf("the new copy: %v", got)
	}
}

// ---- the importer's refusals ----

// TestAllowsIsTheTransitionTable checks ProviderClaim.Allows against ADR
// 0042's order with what Claim acquired, and that Transit refuses what it
// refuses before writing anything.
func TestAllowsIsTheTransitionTable(t *testing.T) {
	type row struct {
		state    mailboxes.ClaimState
		acquired mailboxes.Acquisition
		kind     contracts.MailboxKind
		to       mailboxes.ClaimState
		why      string
		ok       bool
	}
	g, i := contracts.MailboxGmail, contracts.MailboxIMAP
	rows := []row{
		{mailboxes.ClaimImporting, mailboxes.AcquiredNew, g, mailboxes.ClaimExcluded, mailboxes.ExcludedPlace, true},
		{mailboxes.ClaimImporting, mailboxes.AcquiredFresh, g, mailboxes.ClaimGone, "", true},
		{mailboxes.ClaimImporting, mailboxes.AcquiredNew, g, mailboxes.ClaimDeleting, "", true},
		{mailboxes.ClaimImporting, mailboxes.AcquiredStale, g, mailboxes.ClaimDeleting, "", true},
		{mailboxes.ClaimImporting, mailboxes.AcquiredStale, g, mailboxes.ClaimExcluded, mailboxes.ExcludedTooLarge, false},
		{mailboxes.ClaimImporting, mailboxes.AcquiredStale, g, mailboxes.ClaimGone, "", false},
		{mailboxes.ClaimImporting, "", g, mailboxes.ClaimExcluded, mailboxes.ExcludedPlace, false},
		{mailboxes.ClaimImporting, mailboxes.AcquiredNew, g, mailboxes.ClaimStored, "", false},
		{mailboxes.ClaimImporting, mailboxes.AcquiredNew, g, mailboxes.ClaimChecking, "", false},
		{mailboxes.ClaimStored, "", g, mailboxes.ClaimChecking, "", true},
		{mailboxes.ClaimStored, mailboxes.HeldStored, g, mailboxes.ClaimChecking, "", false},
		{mailboxes.ClaimStored, "", g, mailboxes.ClaimDeleting, "", false},
		{mailboxes.ClaimStored, "", i, mailboxes.ClaimDeleting, "", true},
		{mailboxes.ClaimStored, "", g, mailboxes.ClaimGone, "", false},
		{mailboxes.ClaimChecking, mailboxes.AcquiredCheck, g, mailboxes.ClaimStored, "", true},
		{mailboxes.ClaimChecking, "", g, mailboxes.ClaimDeleting, "", true},
		{mailboxes.ClaimChecking, "", g, mailboxes.ClaimExcluded, mailboxes.ExcludedPlace, false},
		{mailboxes.ClaimChecking, "", g, mailboxes.ClaimGone, "", false},
		{mailboxes.ClaimDeleting, mailboxes.HeldDeleting, g, mailboxes.ClaimGone, "", false},
		{mailboxes.ClaimDeleting, "", g, mailboxes.ClaimStored, "", false},
		{mailboxes.ClaimGone, "", g, mailboxes.ClaimImporting, "", false},
		{mailboxes.ClaimExcluded, "", g, mailboxes.ClaimStored, "", false},
		// The reason goes with excluded, and only with it.
		{mailboxes.ClaimImporting, mailboxes.AcquiredNew, g, mailboxes.ClaimExcluded, "", false},
		{mailboxes.ClaimImporting, mailboxes.AcquiredNew, g, mailboxes.ClaimExcluded, "spam", false},
		{mailboxes.ClaimImporting, mailboxes.AcquiredNew, g, mailboxes.ClaimDeleting, mailboxes.ExcludedPlace, false},
	}
	for _, r := range rows {
		cl := &mailboxes.ProviderClaim{State: r.state, Acquired: r.acquired, Occurrence: providers.Occurrence{Kind: r.kind}}
		if err := cl.Allows(mailboxes.ClaimWrite{To: r.to, ExcludedWhy: r.why}); (err == nil) != r.ok || (err != nil && !errors.Is(err, mailboxes.ErrTransition)) {
			t.Errorf("%s (%s, %s) → %s %q: %v", r.state, r.acquired, r.kind, r.to, r.why, err)
		}
	}

	c := newClaims(t)
	b := c.step(t)
	cl, err := c.e.Importer().Claim(ctx, b, gmailMsg("18c1"))
	if err != nil {
		t.Fatal(err)
	}
	c.unchanged(t, "a refused transit", func() {
		for _, w := range []mailboxes.ClaimWrite{{To: mailboxes.ClaimStored}, {To: mailboxes.ClaimChecking}, {To: mailboxes.ClaimExcluded}} {
			if err := c.e.Importer().Transit(ctx, b, cl, w); !errors.Is(err, mailboxes.ErrTransition) {
				t.Errorf("%s: %v", w.To, err)
			}
		}
		// A deletion's commit carries no proof slot (every write that opens
		// an effect clears them).
		for _, w := range []mailboxes.ClaimWrite{{To: mailboxes.ClaimDeleting, CheckedIn: "n1"}, {To: mailboxes.ClaimDeleting, ReconciledIn: "r1"}} {
			if err := c.e.Importer().Transit(ctx, b, cl, w); !errors.Is(err, mailboxes.ErrTransition) {
				t.Errorf("deleting with a slot: %v", err)
			}
		}
	})
}

// TestClaimsYoungAndStale: a claim importing, checking or deleting and
// younger than ClaimStale is another actor's (inbox.ErrClaimed, nothing
// written); older, an importing one is taken over keeping its message, a
// checking one written checking again (AcquiredCheck), and a deleting one
// answered HeldDeleting without a write; one of another occurrence under
// the same key, or of another kind than the box, is refused.
func TestClaimsYoungAndStale(t *testing.T) {
	c := newClaims(t)
	b := c.step(t)
	imp := gmailMsg("18c1")
	first, err := c.e.Importer().Claim(ctx, b, imp)
	if err != nil || first.Acquired != mailboxes.AcquiredNew || first.Version != 1 {
		t.Fatal(first, err)
	}
	chk := gmailMsg("18c2")
	c.e.imported(t, b, chk, message("two"))
	ck, _ := c.e.Importer().Read(ctx, b, chk)
	if err := c.e.Importer().Transit(ctx, b, ck, mailboxes.ClaimWrite{To: mailboxes.ClaimChecking}); err != nil {
		t.Fatal(err)
	}
	del := gmailMsg("18c3")
	c.e.imported(t, b, del, message("three"))
	dl, _ := c.e.Importer().Read(ctx, b, del)
	if err := c.e.Importer().Transit(ctx, b, dl, mailboxes.ClaimWrite{To: mailboxes.ClaimChecking}); err != nil {
		t.Fatal(err)
	}
	if err := c.e.Importer().Transit(ctx, b, dl, mailboxes.ClaimWrite{To: mailboxes.ClaimDeleting}); err != nil {
		t.Fatal(err)
	}
	c.clock.add(mailboxes.ClaimStale - time.Second)
	c.unchanged(t, "a young claim", func() {
		for _, o := range []providers.Occurrence{imp, chk, del} {
			if _, err := c.e.Importer().Claim(ctx, c.step(t), o); !errors.Is(err, inbox.ErrClaimed) {
				t.Errorf("%s young: %v", o.ID, err)
			}
		}
	})
	c.clock.add(time.Second)
	nb := c.step(t)
	if st, err := c.e.Importer().Claim(ctx, nb, imp); err != nil || st.Acquired != mailboxes.AcquiredStale || st.Message != first.Message || st.Version != 2 || !st.ClaimedAt.Equal(c.clock.now()) {
		t.Fatalf("a stale importing claim: %+v %v", st, err)
	}
	if st, err := c.e.Importer().Claim(ctx, nb, chk); err != nil || st.Acquired != mailboxes.AcquiredCheck || st.State != mailboxes.ClaimChecking || st.Version != ck.Version+1 {
		t.Fatalf("a stale checking claim: %+v %v", st, err)
	}
	c.unchanged(t, "a stale deleting claim", func() {
		if st, err := c.e.Importer().Claim(ctx, nb, del); err != nil || st.Acquired != mailboxes.HeldDeleting {
			t.Errorf("a stale deleting claim: %+v %v", st, err)
		}
	})
	c.unchanged(t, "another kind's occurrence", func() {
		if _, err := c.e.Importer().Claim(ctx, nb, providers.Occurrence{Kind: contracts.MailboxIMAP, Folder: "INBOX", UIDValidity: 1, UID: 2}); err == nil {
			t.Error("claimed an IMAP occurrence in a Gmail mailbox")
		}
		if _, err := c.e.Importer().Claim(ctx, nb, gmailMsg("")); err == nil {
			t.Error("claimed an occurrence outside its shape")
		}
	})
	// A claim whose sealed occurrence is not its key's (copied from another
	// key of the same mailbox) is refused.
	e18c1 := c.claimEntry(t, c.id, first.Key)
	key18c4, _ := inbox.ProviderSeenKey(b.Box.Key, "gmail", "18c4")
	c.mem.SetEntry(store.Entry{Partition: inbox.Partition(c.id), Key: inbox.KeySeen + key18c4, Value: e18c1.Value, Version: 1})
	if _, err := c.e.Importer().Claim(ctx, nb, gmailMsg("18c4")); err == nil {
		t.Error("a claim copied from another key")
	}
}

// TestListIsScoped: List walks the claims of one scope (an IMAP folder
// under one UIDVALIDITY, its prefix), or every provider claim with "", in
// key order from after, at most limit; a forwarded claim and one that does
// not open are left out.
func TestListIsScoped(t *testing.T) {
	f := newFloor(t, open(allUses, true))
	e := f.enclave()
	m := e.connect(t, caller("acc_me", f.clock), imapSubject)
	b := e.box(t, m.ID)
	occ := func(folder string, v, uid uint32) providers.Occurrence {
		return providers.Occurrence{Kind: contracts.MailboxIMAP, Folder: folder, UIDValidity: v, UID: uid}
	}
	inboxV1 := []providers.Occurrence{occ("INBOX", 1, 1), occ("INBOX", 1, 2), occ("INBOX", 1, 3)}
	others := []providers.Occurrence{occ("INBOX", 2, 1), occ("Archive", 1, 1)}
	for _, o := range append(slices.Clone(inboxV1), others...) {
		if _, err := e.Importer().Claim(ctx, b, o); err != nil {
			t.Fatal(err)
		}
	}
	f.mem.SetEntry(store.Entry{Partition: inbox.Partition(m.ID), Key: inbox.KeySeen + strings.Repeat("ab", 32), Value: []byte("forwarded")})
	f.mem.SetEntry(store.Entry{Partition: inbox.Partition(m.ID), Key: mailboxes.KeyProviderSeen + "00.00", Value: []byte("not sealed")})
	scope := inboxV1[0].Scope()
	got, err := e.Importer().List(ctx, b, scope, "", 100)
	if err != nil || len(got) != 3 {
		t.Fatalf("the scope: %d %v", len(got), err)
	}
	for _, cl := range got {
		if !slices.Contains(inboxV1, cl.Occurrence) || cl.Acquired != "" {
			t.Fatalf("another scope's claim: %+v", cl)
		}
	}
	page, err := e.Importer().List(ctx, b, scope, "", 2)
	if err != nil || len(page) != 2 {
		t.Fatal(page, err)
	}
	rest, err := e.Importer().List(ctx, b, scope, page[1].Key, 2)
	if err != nil || len(rest) != 1 || rest[0].Key <= page[1].Key {
		t.Fatalf("after: %+v %v", rest, err)
	}
	all, err := e.Importer().List(ctx, b, "", "", 100)
	if err != nil || len(all) != 5 {
		t.Fatalf("every provider claim: %d %v", len(all), err)
	}
	for _, limit := range []int{0, 101} {
		if _, err := e.Importer().List(ctx, b, "", "", limit); err == nil {
			t.Errorf("a page of %d", limit)
		}
	}
}

// TestTheGrantIsTheMailboxs (T14's storage half): a grant copied from
// another mailbox does not open (its seal is bound to its mailbox), one
// whose subject is not the record's is not used, and PutGrant refuses a
// grant for another subject than the box's.
func TestTheGrantIsTheMailboxs(t *testing.T) {
	f := newFloor(t, open(allUses, true))
	e := f.enclave()
	me := caller("acc_me", f.clock)
	one := e.connect(t, me, gmailSubject)
	other := providers.Subject{Kind: contracts.MailboxGmail, ID: "220248495921238986421"}
	two := e.connect(t, me, other)
	b1, b2 := e.box(t, one.ID), e.box(t, two.ID)
	g1, err := f.mem.GetEntry(ctx, inbox.Partition(one.ID), mailboxes.KeyGrant)
	if err != nil {
		t.Fatal(err)
	}
	f.mem.SetEntry(store.Entry{Partition: inbox.Partition(two.ID), Key: mailboxes.KeyGrant, Value: g1.Value, Version: 1})
	if _, err := e.Grant(ctx, b2); !errors.Is(err, mailboxes.ErrNoGrant) {
		t.Fatalf("a grant copied from another mailbox: %v", err)
	}
	// A grant sealed under the mailbox's key, for another subject.
	wrong := b1
	wrong.Subject = other
	g := grantOf(other)
	g.Kind, g.Subject, g.State = contracts.MailboxGmail, other, mailboxes.GrantOK
	if err := f.mem.DeleteEntry(ctx, inbox.Partition(one.ID), mailboxes.KeyGrant); err != nil {
		t.Fatal(err)
	}
	if err := e.PutGrant(ctx, wrong, &g); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Grant(ctx, b1); !errors.Is(err, mailboxes.ErrNoGrant) {
		t.Fatalf("a grant of another subject: %v", err)
	}
	if err := e.PutGrant(ctx, b1, &g); err == nil {
		t.Fatal("PutGrant wrote a grant for another subject than the box's")
	}
}

// TestReconnecting: connecting again writes the grant at the version read
// with the new token, needs no free slot, refuses another provider account
// (the grant unchanged), and more than contracts.MaxReconnects in
// contracts.MaxReconnectsPeriod; IMAP's keeps the username and takes the
// new app password.
func TestReconnecting(t *testing.T) {
	f := newFloor(t, open(allUses, true))
	e := f.enclave()
	me := caller("acc_me", f.clock)
	m := e.connect(t, me, gmailSubject)
	b := e.box(t, m.ID)
	before, _ := f.mem.GetEntry(ctx, inbox.Partition(m.ID), mailboxes.KeyGrant)
	other := providers.Subject{Kind: contracts.MailboxGmail, ID: "220248495921238986421"}
	if _, err := e.ReconnectProvider(ctx, me, m.ID, mailboxes.Reconnection{Subject: other, RefreshToken: providers.NewSecret("1//0other"), Standing: signedIn}); !errors.Is(err, contracts.ErrProviderAccountMismatch) {
		t.Fatalf("another account: %v", err)
	}
	if after, _ := f.mem.GetEntry(ctx, inbox.Partition(m.ID), mailboxes.KeyGrant); after.Version != before.Version {
		t.Fatal("the grant changed")
	}
	if _, err := e.ReconnectProvider(ctx, me, m.ID, mailboxes.Reconnection{Subject: gmailSubject, Standing: signedIn}); err == nil {
		t.Fatal("connected again with no token")
	}
	for n := range contracts.MaxReconnects {
		if _, err := e.ReconnectProvider(ctx, me, m.ID, mailboxes.Reconnection{Subject: gmailSubject, RefreshToken: providers.NewSecret("1//0new"), Scopes: []string{"https://www.googleapis.com/auth/gmail.readonly"}, Standing: signedIn}); err != nil {
			t.Fatalf("reconnect %d: %v", n, err)
		}
	}
	if g, err := e.Grant(ctx, b); err != nil || g.RefreshToken.Reveal() != "1//0new" || g.State != mailboxes.GrantOK || len(g.Reconnects) != contracts.MaxReconnects {
		t.Fatalf("the grant: %v", err)
	}
	if _, err := e.ReconnectProvider(ctx, me, m.ID, mailboxes.Reconnection{Subject: gmailSubject, RefreshToken: providers.NewSecret("1//0more"), Standing: signedIn}); !errors.Is(err, contracts.ErrTooManyReconnects) {
		t.Fatalf("too many: %v", err)
	}
	f.clock.add(contracts.MaxReconnectsPeriod)
	me = caller("acc_me", f.clock)
	if _, err := e.ReconnectProvider(ctx, me, m.ID, mailboxes.Reconnection{Subject: gmailSubject, RefreshToken: providers.NewSecret("1//0later"), Standing: signedIn}); err != nil {
		t.Fatalf("after the period: %v", err)
	}
	// The session's standing is read last, before the write.
	if _, err := e.ReconnectProvider(ctx, me, m.ID, mailboxes.Reconnection{Subject: gmailSubject, RefreshToken: providers.NewSecret("1//0x"), Standing: func(context.Context) error { return contracts.ErrSignedOut }}); !errors.Is(err, contracts.ErrSignedOut) {
		t.Fatalf("signed out: %v", err)
	}

	im := e.connect(t, me, imapSubject)
	ib := e.box(t, im.ID)
	if _, err := e.ReconnectProvider(ctx, me, im.ID, mailboxes.Reconnection{Subject: imapSubject, AppPassword: providers.NewSecret("qrst uvwx yzab cdef"), Standing: signedIn}); err != nil {
		t.Fatal(err)
	}
	if g, err := e.Grant(ctx, ib); err != nil || g.IMAP.AppPassword.Reveal() != "qrst uvwx yzab cdef" || g.IMAP.Username != imapSubject.ID {
		t.Fatalf("IMAP's grant: %v", err)
	}
}

// TestImportsAreBounded: at most ImportsAtOnce imports at once in an
// enclave; another waits at most ImportWait and ends ErrImportBusy, writing
// nothing; a slot is given back however the import ends.
func TestImportsAreBounded(t *testing.T) {
	defer mailboxes.SetImportWait(mailboxes.SetImportWait(50 * time.Millisecond))
	c := newClaims(t)
	b := c.step(t)
	var held atomic.Int32
	reached, resume := make(chan struct{}, mailboxes.ImportsAtOnce), make(chan struct{})
	c.setInterrupt(func(_ context.Context, s store.Step, _, _ string) error {
		if s == store.StepRaw && held.Add(1) <= mailboxes.ImportsAtOnce {
			reached <- struct{}{}
			<-resume
		}
		return nil
	})
	done := make(chan error, mailboxes.ImportsAtOnce)
	for n := range mailboxes.ImportsAtOnce {
		cl, err := c.e.Importer().Claim(ctx, b, gmailMsg("18c"+string(rune('a'+n))))
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			done <- c.e.Importer().Import(ctx, b, cl, mailboxes.ImportMessage{Raw: message("one"), Origin: mailboxes.OriginLive})
		}()
		<-reached
	}
	busy, err := c.e.Importer().Claim(ctx, b, gmailMsg("18cz"))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.e.Importer().Import(ctx, b, busy, mailboxes.ImportMessage{Raw: message("two"), Origin: mailboxes.OriginLive}); !errors.Is(err, mailboxes.ErrImportBusy) {
		t.Fatalf("a third import: %v", err)
	}
	if st := c.claimState(t, gmailMsg("18cz")); st.State != mailboxes.ClaimImporting || len(c.parts(c.id, busy.Message)) != 0 {
		t.Fatalf("the busy import wrote: %+v", st)
	}
	close(resume)
	for range mailboxes.ImportsAtOnce {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	c.setInterrupt(nil)
	if err := c.e.Importer().Import(ctx, b, busy, mailboxes.ImportMessage{Raw: message("two"), Origin: mailboxes.OriginLive}); err != nil {
		t.Fatalf("after the slots were given back: %v", err)
	}
}

// TestImportsRejections: Import refuses before anything is written a kind
// the image does not open, a claim it did not leave importing, and an
// occurrence of another kind; a message too large or past the preflight's
// bounds is not stored, its new claim written excluded with the reason and
// the unit's nonce, and a stale takeover's claim written deleting and
// finished instead (its first writer's parts removed); DKIM is asked only
// for a kind whose use the image approves, its failure a message too
// complex.
func TestImportsRejections(t *testing.T) {
	c := newClaims(t)
	b := c.step(t)
	imp := func(o providers.Occurrence) *mailboxes.ProviderClaim {
		t.Helper()
		cl, err := c.e.Importer().Claim(ctx, b, o)
		if err != nil {
			t.Fatal(err)
		}
		return cl
	}
	stored := c.e.imported(t, b, gmailMsg("18c0"), message("zero"))
	read, _ := c.e.Importer().Read(ctx, b, gmailMsg("18c0"))
	fresh := imp(gmailMsg("18c1"))
	dormant := c.dormant()
	c.unchanged(t, "a refused import", func() {
		if err := dormant.Importer().Import(ctx, b, fresh, mailboxes.ImportMessage{Raw: message("one"), Origin: mailboxes.OriginLive}); !errors.Is(err, contracts.ErrProvidersClosed) {
			t.Errorf("a dormant image: %v", err)
		}
		for _, cl := range []*mailboxes.ProviderClaim{stored, read} {
			if err := c.e.Importer().Import(ctx, b, cl, mailboxes.ImportMessage{Raw: message("one"), Origin: mailboxes.OriginLive}); !errors.Is(err, mailboxes.ErrTransition) {
				t.Errorf("a claim not left importing: %v", err)
			}
		}
		odd := *fresh
		odd.Occurrence.Kind = contracts.MailboxIMAP
		if err := c.e.Importer().Import(ctx, b, &odd, mailboxes.ImportMessage{Raw: message("one"), Origin: mailboxes.OriginLive}); !errors.Is(err, mailboxes.ErrTransition) {
			t.Errorf("another kind: %v", err)
		}
	})

	big := make([]byte, providers.MaxMessageBytes+1)
	copy(big, message("big"))
	if err := c.e.Importer().Import(ctx, b, fresh, mailboxes.ImportMessage{Raw: big, Origin: mailboxes.OriginLive, CheckedIn: "u1"}); !errors.Is(err, providers.ErrTooLarge) {
		t.Fatalf("too large: %v", err)
	}
	if st := c.claimState(t, gmailMsg("18c1")); st.State != mailboxes.ClaimExcluded || st.ExcludedWhy != mailboxes.ExcludedTooLarge || st.CheckedIn != "u1" || len(c.parts(c.id, st.Message)) != 0 {
		t.Fatalf("too large: %+v", st)
	}

	defer mailboxes.SetPreflight(func(raw []byte) error {
		if strings.Contains(string(raw), "complex") {
			return errors.New("past a bound")
		}
		return nil
	})()
	cx := imp(gmailMsg("18c2"))
	if err := c.e.Importer().Import(ctx, b, cx, mailboxes.ImportMessage{Raw: message("complex"), Origin: mailboxes.OriginLive, CheckedIn: "u2"}); !errors.Is(err, mailboxes.ErrTooComplex) {
		t.Fatalf("too complex: %v", err)
	}
	if st := c.claimState(t, gmailMsg("18c2")); st.State != mailboxes.ClaimExcluded || st.ExcludedWhy != mailboxes.ExcludedTooComplex || st.CheckedIn != "u2" {
		t.Fatalf("too complex: %+v", st)
	}

	// A stale takeover whose message is past a bound, over a copy its
	// first writer published: a bound is no evidence the message is gone,
	// so the copy stands, the claim stored over it (the review of #310,
	// F1), and the import still answers ErrTooComplex.
	a := c.stoppedBeforeMark(t, c.e, gmailMsg("18c3"), message("first try"))
	c.clock.add(mailboxes.ClaimStale)
	b = c.step(t)
	taken, err := c.e.Importer().Claim(ctx, b, gmailMsg("18c3"))
	if err != nil || taken.Acquired != mailboxes.AcquiredStale {
		t.Fatal(taken, err)
	}
	if err := c.e.Importer().Import(ctx, b, taken, mailboxes.ImportMessage{Raw: message("complex now"), Origin: mailboxes.OriginLive, CheckedIn: "u3"}); !errors.Is(err, mailboxes.ErrTooComplex) {
		t.Fatalf("a stale takeover past a bound: %v", err)
	}
	if st := c.claimState(t, gmailMsg("18c3")); st.State != mailboxes.ClaimStored || st.Message != a.Message || st.CheckedIn != "u3" || !slices.Contains(c.parts(c.id, a.Message), "item") {
		t.Fatalf("a stale takeover past a bound over a published copy: %+v %v", st, c.parts(c.id, a.Message))
	}

	// The same over staged parts only (the item never written): deleting,
	// finished, the parts gone.
	b = c.step(t)
	first, err := c.e.Importer().Claim(ctx, b, gmailMsg("18c4"))
	if err != nil || first.Acquired != mailboxes.AcquiredNew {
		t.Fatal(first, err)
	}
	stop := c.failing(store.StepItem, "", errStopped)
	err = c.e.Importer().Import(ctx, b, first, mailboxes.ImportMessage{Raw: message("first try"), Origin: mailboxes.OriginLive})
	stop()
	if !errors.Is(err, errStopped) || !slices.Contains(c.parts(c.id, first.Message), "raw") || slices.Contains(c.parts(c.id, first.Message), "item") {
		t.Fatalf("staged: %v %v", err, c.parts(c.id, first.Message))
	}
	c.clock.add(mailboxes.ClaimStale)
	b = c.step(t)
	taken, err = c.e.Importer().Claim(ctx, b, gmailMsg("18c4"))
	if err != nil || taken.Acquired != mailboxes.AcquiredStale {
		t.Fatal(taken, err)
	}
	if err := c.e.Importer().Import(ctx, b, taken, mailboxes.ImportMessage{Raw: message("complex now"), Origin: mailboxes.OriginLive}); !errors.Is(err, mailboxes.ErrTooComplex) {
		t.Fatalf("a stale takeover past a bound: %v", err)
	}
	if st := c.claimState(t, gmailMsg("18c4")); st.State != mailboxes.ClaimGone || len(c.parts(c.id, first.Message)) != 0 {
		t.Fatalf("a stale takeover past a bound over staged parts: %+v %v", st, c.parts(c.id, first.Message))
	}
}

// TestImportsDKIM: the providers' authenticator is asked only when the
// image approves DKIM's lookups for the kind; its results are stored as
// the message's checks; its failure is a message too complex.
func TestImportsDKIM(t *testing.T) {
	for _, dkim := range []bool{false, true} {
		u := allUses
		u.DKIM = dkim
		f := newFloor(t, open(u, true))
		var asked atomic.Int32
		fail := false
		e := f.enclaveWith(func(cfg *mailboxes.Config) {
			cfg.Scheduler = f.sched
			cfg.ImportAuth = func(_ context.Context, raw []byte) ([]inbox.AuthResult, error) {
				asked.Add(1)
				if fail {
					return nil, errors.New("past a bound")
				}
				return []inbox.AuthResult{{Method: "dkim", Domain: "example.org", Result: "pass"}}, nil
			}
		})
		m := e.connect(t, caller("acc_me", f.clock), gmailSubject)
		b := e.box(t, m.ID)
		cl := e.imported(t, b, gmailMsg("18c1"), message("one"))
		c := &claims{floor: f, e: &enclave{Service: e.Service, records: e.records}, id: m.ID, r: inbox.NewReaderAt(f.mem, f.clock.now)}
		meta := c.metaOf(t, b.Box, cl.Message)
		if dkim != (asked.Load() == 1) || dkim != (len(meta.Auth) == 1 && meta.Auth[0].Result == "pass") {
			t.Fatalf("DKIM %v: asked %d, %+v", dkim, asked.Load(), meta.Auth)
		}
		if !dkim {
			continue
		}
		fail = true
		cx, err := e.Importer().Claim(ctx, b, gmailMsg("18c2"))
		if err != nil {
			t.Fatal(err)
		}
		if err := e.Importer().Import(ctx, b, cx, mailboxes.ImportMessage{Raw: message("two"), Origin: mailboxes.OriginLive}); !errors.Is(err, mailboxes.ErrTooComplex) {
			t.Fatalf("DKIM's failure: %v", err)
		}
	}
}

// TestRecordsAreKeptWhole: a member of the record, its sealed part, the
// account's list or the list's entry that this release does not know,
// written by a later one, is kept through every rewrite this release makes
// (a pause, a label's change, the list's writes when another mailbox is
// made, a disconnect).
func TestRecordsAreKeptWhole(t *testing.T) {
	f := newFloor(t, open(allUses, true))
	e := f.enclave()
	me := caller("acc_me", f.clock)
	m := e.connect(t, me, gmailSubject)
	later := json.RawMessage(`{"from":"a later release"}`)
	if err := mailboxes.AddUnknown(ctx, e.Service, m.ID, "x_later", later); err != nil {
		t.Fatal(err)
	}
	has := func(what string, data []byte, err error, path ...string) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		var v any
		if err := json.Unmarshal(data, &v); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		for _, p := range path {
			switch x := v.(type) {
			case map[string]any:
				v = x[p]
			case []any:
				v = nil
				for _, item := range x {
					if o, ok := item.(map[string]any); ok && o["id"] == p {
						v = o
					}
				}
			}
		}
		got, _ := json.Marshal(v)
		var want any
		_ = json.Unmarshal(later, &want)
		w, _ := json.Marshal(want)
		if string(got) != string(w) {
			t.Fatalf("%s: lost the later member (%s)", what, got)
		}
	}
	check := func(when string) {
		t.Helper()
		rec, sealed, err := mailboxes.RecordJSON(ctx, e.Service, m.ID)
		has(when+", the record", rec, err, "x_later")
		if sealed != nil {
			has(when+", its sealed part", sealed, nil, "x_later")
		}
		list, err := mailboxes.ListJSON(ctx, e.Service, me.Account)
		has(when+", the list", list, err, "x_later")
		has(when+", the list's entry", list, nil, "mailboxes", m.ID, "x_later")
	}
	check("as written")
	if _, _, err := e.Pause(ctx, m.ID); err != nil {
		t.Fatal(err)
	}
	check("paused")
	if _, _, err := e.Resume(ctx, m.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Update(ctx, me, m.ID, contracts.MailboxUpdate{Label: new("Other")}); err != nil {
		t.Fatal(err)
	}
	e.mustCreate(t, me)
	check("after another mailbox")
	if err := e.Disconnect(ctx, me, m.ID); err != nil {
		t.Fatal(err)
	}
	rec, _, err := mailboxes.RecordJSON(ctx, e.Service, m.ID)
	has("disconnected, the record", rec, err, "x_later")
}

// TestConnectProvidersShape: ConnectProvider refuses, before anything is
// written, a label that is not one, history days other than 0, 30 or 90,
// a subject of another kind or outside its shape, a Gmail connection
// without its baseline (or another with one), a display address with a
// control character or past 320 bytes, a grant outside its shape, and a
// trip with no final standing check; a refused standing check at the commit
// gives the reservation up.
func TestConnectProvidersShape(t *testing.T) {
	f := newFloor(t, open(allUses, true))
	e := f.enclave()
	me := caller("acc_me", f.clock)
	for name, change := range map[string]func(n *mailboxes.NewProvider){
		"label":      func(n *mailboxes.NewProvider) { n.Label = strings.Repeat("x", 200) },
		"history 7":  func(n *mailboxes.NewProvider) { n.HistoryDays = 7 },
		"history -1": func(n *mailboxes.NewProvider) { n.HistoryDays = -1 },
		"subject":    func(n *mailboxes.NewProvider) { n.Subject = imapSubject },
		"no subject": func(n *mailboxes.NewProvider) { n.Subject = providers.Subject{Kind: contracts.MailboxGmail} },
		"baseline":   func(n *mailboxes.NewProvider) { n.Baseline = nil },
		"display":    func(n *mailboxes.NewProvider) { n.Display = "me\r\n@example.com" },
		"long":       func(n *mailboxes.NewProvider) { n.Display = strings.Repeat("a", 321) },
		"grant":      func(n *mailboxes.NewProvider) { n.Grant.RefreshToken = providers.NewSecret("") },
		"standing":   func(n *mailboxes.NewProvider) { n.Standing = nil },
	} {
		n := newProvider(gmailSubject)
		change(&n)
		if _, err := e.ConnectProvider(ctx, me, n); err == nil {
			t.Errorf("%s: connected", name)
		}
	}
	n := newProvider(imapSubject)
	n.Baseline = func(context.Context) (uint64, error) { return 1, nil }
	if _, err := e.ConnectProvider(ctx, me, n); err == nil {
		t.Error("an IMAP connection with a baseline")
	}
	if l, err := e.List(ctx, me); err != nil || len(l.Mailboxes) != 0 || len(f.mem.RecordNames()) > 1 {
		t.Fatalf("a refused connection wrote: %v", err)
	}
	n = newProvider(gmailSubject)
	n.Standing = func(context.Context) error { return contracts.ErrSignedOut }
	if _, err := e.ConnectProvider(ctx, me, n); !errors.Is(err, contracts.ErrSignedOut) {
		t.Fatalf("signed out at the commit: %v", err)
	}
	made := func() int {
		t.Helper()
		data, err := mailboxes.ListJSON(ctx, e.Service, me.Account)
		if err != nil {
			t.Fatal(err)
		}
		var l struct{ Made []time.Time }
		_ = json.Unmarshal(data, &l)
		return len(l.Made)
	}
	before := made()
	f.accounts.Set(me.Account, mailboxes.Standing{TermsAgreed: false})
	if _, err := e.ConnectProvider(ctx, me, newProvider(gmailSubject)); !errors.Is(err, contracts.ErrTermsNeeded) || made() != before {
		t.Fatalf("connected without the terms: %v, made %d → %d", err, before, made())
	}
	// The standing read again at the commit: the terms changed while the
	// trip ran.
	f.accounts.Set(me.Account, mailboxes.Standing{TermsAgreed: true})
	n = newProvider(gmailSubject)
	n.Standing = func(context.Context) error {
		f.accounts.Set(me.Account, mailboxes.Standing{TermsAgreed: false})
		return nil
	}
	if _, err := e.ConnectProvider(ctx, me, n); !errors.Is(err, contracts.ErrConnectFailed) {
		t.Fatalf("the terms changed before the commit: %v", err)
	}
	f.accounts.Set(me.Account, mailboxes.Standing{TermsAgreed: true})
	for i, days := range contracts.ProviderHistoryDays {
		n := newProvider(providers.Subject{Kind: contracts.MailboxGmail, ID: "1" + strings.Repeat("0", i+5)})
		n.HistoryDays = days
		if m, err := e.ConnectProvider(ctx, me, n); err != nil || m.Sync == nil {
			t.Fatalf("%d days: %v", days, err)
		}
	}
}

// TestStepsAndTheirDeadline: OpenProvider refuses a paused mailbox
// (ErrProviderPaused, its schedule kept) and an identifier outside its
// shape; Transit, Import (at its start and before its mark) and Finish
// write nothing once IngestDeadline from the step's reads has passed; a
// takeover of a gone, excluded, stale importing or stale checking claim is
// not written near its expiry.
func TestStepsAndTheirDeadline(t *testing.T) {
	c := newClaims(t)
	if _, _, err := c.e.Pause(ctx, c.id); err != nil {
		t.Fatal(err)
	}
	if _, err := c.e.Importer().OpenProvider(ctx, c.id); !errors.Is(err, mailboxes.ErrProviderPaused) {
		t.Fatalf("paused: %v", err)
	}
	if _, _, err := c.e.Resume(ctx, c.id); err != nil {
		t.Fatal(err)
	}
	if _, err := c.e.Importer().OpenProvider(ctx, "not-an-id"); !errors.Is(err, mailboxes.ErrProviderEnded) {
		t.Fatalf("not an identifier: %v", err)
	}

	b := c.step(t)
	stored := c.e.imported(t, b, gmailMsg("18c1"), message("one"))
	read, _ := c.e.Importer().Read(ctx, b, gmailMsg("18c1"))
	imp, err := c.e.Importer().Claim(ctx, b, gmailMsg("18c2"))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.e.Importer().Transit(ctx, b, read, mailboxes.ClaimWrite{To: mailboxes.ClaimChecking}); err != nil {
		t.Fatal(err)
	}
	if err := c.e.Importer().Transit(ctx, b, read, mailboxes.ClaimWrite{To: mailboxes.ClaimDeleting}); err != nil {
		t.Fatal(err)
	}
	c.clock.add(mailboxes.IngestDeadline)
	c.unchanged(t, "a step past its deadline", func() {
		if err := c.e.Importer().Transit(ctx, b, imp, mailboxes.ClaimWrite{To: mailboxes.ClaimDeleting}); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Transit: %v", err)
		}
		if err := c.e.Importer().Import(ctx, b, imp, mailboxes.ImportMessage{Raw: message("two"), Origin: mailboxes.OriginLive}); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Import: %v", err)
		}
		if err := c.e.Importer().Finish(ctx, b, read); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Finish: %v", err)
		}
	})
	_ = stored

	// Before its mark: the item is written within the deadline, the mark
	// not after it.
	b = c.step(t)
	late, err := c.e.Importer().Claim(ctx, b, gmailMsg("18c3"))
	if err != nil {
		t.Fatal(err)
	}
	var once onlyOnce
	c.setInterrupt(func(_ context.Context, s store.Step, _, k string) error {
		if s == store.StepItem && k == "msg#"+late.Message {
			once.Do(func() { c.clock.add(mailboxes.IngestDeadline) })
		}
		return nil
	})
	err = c.e.Importer().Import(ctx, b, late, mailboxes.ImportMessage{Raw: message("three"), Origin: mailboxes.OriginLive})
	c.setInterrupt(nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a mark past the deadline: %v", err)
	}
	if st := c.claimState(t, gmailMsg("18c3")); st.State != mailboxes.ClaimImporting {
		t.Fatalf("marked past the deadline: %+v", st)
	}

	// Near the expiry, no takeover is written.
	b = c.step(t)
	ex, err := c.e.Importer().Claim(ctx, b, gmailMsg("18c4"))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.e.Importer().Transit(ctx, b, ex, mailboxes.ClaimWrite{To: mailboxes.ClaimExcluded, ExcludedWhy: mailboxes.ExcludedPlace}); err != nil {
		t.Fatal(err)
	}
	exExpires := c.claimEntry(t, c.id, ex.Key).ExpiresAt
	c.clock.set(exExpires.Add(-mailboxes.IngestDeadline))
	c.unchanged(t, "takeovers near the expiry", func() {
		if _, err := c.e.Importer().Claim(ctx, c.step(t), gmailMsg("18c4")); !errors.Is(err, mailboxes.ErrClaimTooOld) {
			t.Errorf("an excluded claim near its expiry: %v", err)
		}
	})
	impExpires := c.claimEntry(t, c.id, imp.Key).ExpiresAt
	c.clock.set(impExpires.Add(-mailboxes.IngestDeadline))
	c.unchanged(t, "a stale importing claim near its expiry", func() {
		if _, err := c.e.Importer().Claim(ctx, c.step(t), gmailMsg("18c2")); !errors.Is(err, mailboxes.ErrClaimTooOld) {
			t.Errorf("an importing claim near its expiry: %v", err)
		}
	})
}

// syncView is the poller's view of a provider mailbox, as a fake.
type syncView struct{ calls atomic.Int32 }

func (v *syncView) SyncView(context.Context, inbox.Box, contracts.MailboxKind) (contracts.MailboxState, contracts.MailboxSync, error) {
	v.calls.Add(1)
	return contracts.MailboxBackoff, contracts.MailboxSync{BackoffUntil: start.Add(time.Hour), ReauthWhy: "not the poller's to say"}, nil
}

// TestTheProviderView: what the person sees of a provider mailbox (ADR
// 0042, "States"), the first that holds of paused, provider_off,
// needs_reauth (no grant: missing; a broken one: its reason) and the
// poller's view; no address, the display address, connected_at,
// history_days and, for IMAP, the host.
func TestTheProviderView(t *testing.T) {
	f := newFloor(t, open(allUses, true))
	v := &syncView{}
	e := f.enclaveWith(func(cfg *mailboxes.Config) { cfg.Scheduler = f.sched; cfg.Sync = v })
	me := caller("acc_me", f.clock)
	g := e.connect(t, me, gmailSubject)
	im := e.connect(t, me, imapSubject)
	get := func(id string) *contracts.Mailbox {
		t.Helper()
		m, err := e.Get(ctx, caller("acc_me", f.clock), id)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	m := get(g.ID)
	if m.State != contracts.MailboxBackoff || m.Address != "" || m.Sync == nil || m.Sync.ReauthWhy != "" || m.Sync.Display != "me@example.com" ||
		m.Sync.HistoryDays != 30 || m.Sync.ConnectedAt.IsZero() || m.Sync.IMAPHost != "" || !m.Sync.BackoffUntil.Equal(start.Add(time.Hour)) {
		t.Fatalf("the poller's view: %+v %+v", m, m.Sync)
	}
	if got := get(im.ID); got.Sync.IMAPHost != imapSubject.Host {
		t.Fatalf("IMAP's host: %+v", got.Sync)
	}
	b := e.box(t, g.ID)
	gr, err := e.Grant(ctx, b)
	if err != nil {
		t.Fatal(err)
	}
	gr.State, gr.BrokenAt, gr.BreakID, gr.BrokenWhy = mailboxes.GrantBroken, f.clock.now(), strings.Repeat("ab", 16), providers.WhyInvalidGrant
	if err := e.PutGrant(ctx, b, gr); err != nil {
		t.Fatal(err)
	}
	if got := get(g.ID); got.State != contracts.MailboxNeedsReauth || got.Sync.ReauthWhy != contracts.ReauthBroken {
		t.Fatalf("a broken grant: %s %+v", got.State, got.Sync)
	}
	if err := f.mem.DeleteEntry(ctx, inbox.Partition(g.ID), mailboxes.KeyGrant); err != nil {
		t.Fatal(err)
	}
	if got := get(g.ID); got.State != contracts.MailboxNeedsReauth || got.Sync.ReauthWhy != contracts.ReauthMissing {
		t.Fatalf("no grant: %s %+v", got.State, got.Sync)
	}
	if _, _, err := e.Pause(ctx, g.ID); err != nil {
		t.Fatal(err)
	}
	if got := get(g.ID); got.State != contracts.MailboxPaused {
		t.Fatalf("paused: %s", got.State)
	}
	off := f.dormant()
	if got, err := off.Get(ctx, caller("acc_me", f.clock), im.ID); err != nil || got.State != contracts.MailboxProviderOff {
		t.Fatalf("a dormant image: %+v %v", got, err)
	}
}

// TestImportRunsTheMsgauthPreflight (ADR 0042, "Too complex", choice 43):
// Import runs msgauth's preflight and the MIME preflight before the parser,
// with DKIM's use closed as well as open: a message past a bound is not
// stored, its claim written excluded too_complex.
func TestImportRunsTheMsgauthPreflight(t *testing.T) {
	blank := "From: a@example.org\r\nSubject: blank\r\n\r\nhi\r\n" + strings.Repeat("\r\n", msgauth.MaxBlankRun) + "end\r\n"
	var parts strings.Builder
	parts.WriteString("From: a@example.org\r\nContent-Type: multipart/mixed; boundary=b\r\n\r\n")
	for range inbox.MaxMIMEParts {
		parts.WriteString("--b\r\nContent-Type: text/plain\r\n\r\nx\r\n")
	}
	parts.WriteString("--b--\r\n")
	for _, dkim := range []bool{false, true} {
		u := allUses
		u.DKIM = dkim
		f := newFloor(t, open(u, true))
		e := f.enclave()
		m := e.connect(t, caller("acc_me", f.clock), gmailSubject)
		b := e.box(t, m.ID)
		for i, raw := range []string{blank, parts.String()} {
			o := gmailMsg(fmt.Sprintf("18c%d", i))
			cl, err := e.Importer().Claim(ctx, b, o)
			if err != nil {
				t.Fatal(err)
			}
			if err := e.Importer().Import(ctx, b, cl, mailboxes.ImportMessage{Raw: []byte(raw), Origin: mailboxes.OriginLive, CheckedIn: "u"}); !errors.Is(err, mailboxes.ErrTooComplex) {
				t.Fatalf("DKIM %v, message %d: %v", dkim, i, err)
			}
			st, err := e.Importer().Read(ctx, b, o)
			if err != nil || st.State != mailboxes.ClaimExcluded || st.ExcludedWhy != mailboxes.ExcludedTooComplex || len(f.messages(m.ID)) != 0 {
				t.Fatalf("DKIM %v, message %d: %+v %v", dkim, i, st, err)
			}
		}
	}
}

// hookedNotices is the notifier with a hook run on each notice, after the
// change it tells of is stored.
type hookedNotices struct {
	mailboxes.Notifier
	on func(kind mailboxes.NoticeKind)
}

func (h *hookedNotices) MailboxNotice(ctx context.Context, account string, kind mailboxes.NoticeKind, at time.Time) {
	h.Notifier.MailboxNotice(ctx, account, kind, at)
	if h.on != nil {
		h.on(kind)
	}
}

// lastListed is the newest mailbox of the account's list, read from its
// signed value (no repair).
func (f *floor) lastListed(t *testing.T, e *enclave, account string) string {
	t.Helper()
	data, err := mailboxes.ListJSON(ctx, e.Service, account)
	if err != nil {
		t.Error(err)
		return ""
	}
	var l struct {
		Mailboxes []struct{ ID string } `json:"mailboxes"`
	}
	if err := json.Unmarshal(data, &l); err != nil || len(l.Mailboxes) == 0 {
		t.Error("no mailbox listed", err)
		return ""
	}
	return l.Mailboxes[len(l.Mailboxes)-1].ID
}

// TestTheFirstGrantNeedsTheMailboxAndItsList (provisioning's step 6, G11):
// the grant and the schedule are written only after a strict read finds
// the record active and its account's list open and naming it; a mailbox
// disconnected, or a list closed, between the record's commit and that read
// gets neither.
func TestTheFirstGrantNeedsTheMailboxAndItsList(t *testing.T) {
	for _, end := range []string{"disconnected", "list closed"} {
		t.Run(end, func(t *testing.T) {
			f := newFloor(t, open(allUses, true))
			me := caller("acc_me", f.clock)
			hook := &hookedNotices{Notifier: f.notices}
			var e *enclave
			var made string
			e = f.enclaveWith(func(c *mailboxes.Config) { c.Scheduler = f.sched; c.Notifier = hook })
			var once onlyOnce
			hook.on = func(kind mailboxes.NoticeKind) {
				if kind != mailboxes.NoticeAddedGmail {
					return
				}
				once.Do(func() {
					made = f.lastListed(t, e, me.Account)
					if end == "disconnected" {
						if err := e.Disconnect(ctx, me, made); err != nil {
							t.Error(err)
						}
						return
					}
					e.records.set(func(op, name string) error {
						if op == "put" && strings.HasPrefix(name, "mailbox-") {
							return errStopped
						}
						return nil
					})
					if err := e.RemoveAccount(ctx, me.Account); !errors.Is(err, errStopped) {
						t.Errorf("the removal: %v", err)
					}
					e.records.set(nil)
				})
			}
			if _, err := e.ConnectProvider(ctx, me, newProvider(gmailSubject)); err == nil {
				t.Fatal("connected")
			}
			if made == "" {
				t.Fatal("no mailbox made")
			}
			if _, err := f.mem.GetEntry(ctx, inbox.Partition(made), mailboxes.KeyGrant); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("a grant: %v", err)
			}
			if f.sched.has(made) {
				t.Fatal("a schedule")
			}
		})
	}
}

// TestRefusalsOfOneMailbox: a step does not open a forwarding mailbox; a
// lost record is not connected again; a Gmail connection again with an app
// password, or IMAP's with a refresh token, is outside its shape; Finish
// refuses a claim not deleting and Import one Claim did not leave it (an
// importing claim read by Read); a claim sealed under its key for another
// occurrence, or with no state, is not one.
func TestRefusalsOfOneMailbox(t *testing.T) {
	c := newClaims(t)
	me := caller("acc_me", c.clock)
	fwd := c.forwarded(t)
	if _, err := c.e.Importer().OpenProvider(ctx, fwd.ID); !errors.Is(err, mailboxes.ErrProviderEnded) {
		t.Fatalf("a forwarding mailbox: %v", err)
	}
	g, _ := c.mem.GetEntry(ctx, inbox.Partition(c.id), mailboxes.KeyGrant)
	if _, err := c.e.ReconnectProvider(ctx, me, c.id, mailboxes.Reconnection{Subject: gmailSubject, RefreshToken: providers.NewSecret("1//0x"), AppPassword: providers.NewSecret("abcd efgh ijkl mnop"), Standing: signedIn}); err == nil {
		t.Fatal("Gmail connected again with an app password")
	}
	im := c.e.connect(t, me, imapSubject)
	if _, err := c.e.ReconnectProvider(ctx, me, im.ID, mailboxes.Reconnection{Subject: imapSubject, RefreshToken: providers.NewSecret("1//0x"), AppPassword: providers.NewSecret("abcd efgh ijkl mnop"), Standing: signedIn}); err == nil {
		t.Fatal("IMAP connected again with a refresh token")
	}
	if now, _ := c.mem.GetEntry(ctx, inbox.Partition(c.id), mailboxes.KeyGrant); now.Version != g.Version {
		t.Fatal("the grant changed")
	}

	b := c.step(t)
	stored := c.e.imported(t, b, gmailMsg("18c1"), message("one"))
	read, _ := c.e.Importer().Read(ctx, b, gmailMsg("18c1"))
	c.unchanged(t, "a refused finish", func() {
		for _, cl := range []*mailboxes.ProviderClaim{stored, read} {
			if err := c.e.Importer().Finish(ctx, b, cl); !errors.Is(err, mailboxes.ErrTransition) {
				t.Errorf("finished a stored claim: %v", err)
			}
		}
	})
	if _, err := c.e.Importer().Claim(ctx, b, gmailMsg("18c2")); err != nil {
		t.Fatal(err)
	}
	importing, _ := c.e.Importer().Read(ctx, b, gmailMsg("18c2"))
	c.unchanged(t, "an import of a claim read", func() {
		if err := c.e.Importer().Import(ctx, b, importing, mailboxes.ImportMessage{Raw: message("two"), Origin: mailboxes.OriginLive}); !errors.Is(err, mailboxes.ErrTransition) {
			t.Errorf("imported a claim read: %v", err)
		}
	})
	// Sealed under 18c4's key: 18c1's occurrence, then no state.
	k4, _ := inbox.ProviderSeenKey(b.Box.Key, "gmail", "18c4")
	k4 = inbox.KeySeen + k4
	for _, seen := range []inbox.SeenEntry{
		{Message: stored.Message, State: inbox.SeenStored, Stored: true, Provider: &inbox.SeenProvider{Kind: "gmail", ID: "18c1"}},
		{Message: stored.Message, Provider: &inbox.SeenProvider{Kind: "gmail", ID: "18c4"}},
	} {
		sealed, err := inbox.SealSeen(b.Box, k4, &seen)
		if err != nil {
			t.Fatal(err)
		}
		c.mem.SetEntry(store.Entry{Partition: inbox.Partition(c.id), Key: k4, Value: sealed, Version: 1})
		if _, err := c.e.Importer().Read(ctx, b, gmailMsg("18c4")); err == nil {
			t.Errorf("read %+v", seen)
		}
		if _, err := c.e.Importer().Claim(ctx, b, gmailMsg("18c4")); err == nil {
			t.Errorf("claimed %+v", seen)
		}
	}
	// A lost record is not connected again.
	c.lose(c.id)
	if _, err := c.e.ReconnectProvider(ctx, me, c.id, mailboxes.Reconnection{Subject: gmailSubject, RefreshToken: providers.NewSecret("1//0x"), Standing: signedIn}); !errors.Is(err, contracts.ErrMailboxUnreadable) {
		t.Fatalf("a lost record: %v", err)
	}
}

// TestAForwardedTakeoverOfADeletedMessageWritesNothing (T121's forwarded
// half, the takeover's own check): a sender's retry that takes over a claim
// whose message the person deleted (the mark there, the claim left
// importing by a release before the floor) writes nothing of the message,
// not even what the writer's later read of the mark would delete.
func TestAForwardedTakeoverOfADeletedMessageWritesNothing(t *testing.T) {
	c := newClaims(t)
	m := c.forwarded(t)
	raw := message("one")
	mid, key := c.forwardedStopped(t, c.e, m, raw)
	c.deletedBeforeTheFloor(t, m.ID, mid)
	c.clock.add(mailboxes.ClaimStale)
	var wrote atomic.Int32
	c.setInterrupt(func(_ context.Context, s store.Step, p, k string) error {
		if p == inbox.Partition(m.ID) && (s == store.StepRaw || s == store.StepItem || (s == store.StepEntry && !strings.HasPrefix(k, inbox.KeySeen))) {
			wrote.Add(1)
		}
		return nil
	})
	err := c.e.deliver(t, raw, m.Address)
	c.setInterrupt(nil)
	if err != nil || wrote.Load() != 0 || !c.forwardedClaim(t, m.ID, key).Stored {
		t.Fatalf("the takeover wrote %d parts: %v", wrote.Load(), err)
	}
}

// TestImportsKeep: Keep keeps only a stale takeover's published copy (the
// review of #310, F1): stored over it, with the nonce given; nothing for a
// claim not taken over stale or for staged parts; ErrMarkLost when another
// wrote the claim first.
func TestImportsKeep(t *testing.T) {
	c := newClaims(t)
	b := c.step(t)
	fresh, err := c.e.Importer().Claim(ctx, b, gmailMsg("18d1"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.e.Importer().Keep(ctx, b, fresh, "n"); !errors.Is(err, mailboxes.ErrTransition) {
		t.Fatalf("a fresh claim: %v", err)
	}
	// Staged parts only: nothing kept, nothing written.
	c.clock.add(mailboxes.ClaimStale)
	b = c.step(t)
	taken, err := c.e.Importer().Claim(ctx, b, gmailMsg("18d1"))
	if err != nil || taken.Acquired != mailboxes.AcquiredStale {
		t.Fatal(taken, err)
	}
	if kept, err := c.e.Importer().Keep(ctx, b, taken, "n"); kept || err != nil {
		t.Fatalf("nothing published: %v %v", kept, err)
	}
	// Published, and another writes the claim first.
	a := c.stoppedBeforeMark(t, c.e, gmailMsg("18d2"), message("first try"))
	c.clock.add(mailboxes.ClaimStale)
	b = c.step(t)
	taken, err = c.e.Importer().Claim(ctx, b, gmailMsg("18d2"))
	if err != nil || taken.Acquired != mailboxes.AcquiredStale {
		t.Fatal(taken, err)
	}
	stale := *taken
	stale.Version--
	if _, err := c.e.Importer().Keep(ctx, b, &stale, "n"); !errors.Is(err, mailboxes.ErrMarkLost) {
		t.Fatalf("another version: %v", err)
	}
	// A read or a write that fails, and a step past its deadline: nothing
	// kept, the claim as it was.
	for name, fail := range map[string]func(store.Step, string, string) bool{
		"the item's read": func(s store.Step, _, k string) bool { return s == store.StepRead && k == "msg#"+a.Message },
		"the mark's read": func(s store.Step, p, _ string) bool { return s == store.StepRead && p == inbox.GonePartition },
		"the mark":        func(s store.Step, _, k string) bool { return s == store.StepEntry && k == taken.Key },
	} {
		c.setInterrupt(func(_ context.Context, s store.Step, p, k string) error {
			if fail(s, p, k) {
				return errStopped
			}
			return nil
		})
		kept, err := c.e.Importer().Keep(ctx, b, taken, "n")
		c.setInterrupt(nil)
		if kept || !errors.Is(err, errStopped) {
			t.Fatalf("%s failing: %v %v", name, kept, err)
		}
	}
	late := c.step(t)
	c.clock.add(mailboxes.IngestDeadline)
	if kept, err := c.e.Importer().Keep(ctx, late, taken, "n"); kept || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("past the deadline: %v %v", kept, err)
	}
	b = c.step(t)
	// A deletion mark on the copy leaves it to that deletion.
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	mark := &store.Entry{Partition: inbox.GonePartition, Key: inbox.GoneKey(c.id, a.Message), Value: []byte(`{"gone":true}`)}
	must(c.mem.PutEntry(ctx, mark))
	if kept, err := c.e.Importer().Keep(ctx, b, taken, "n"); kept || err != nil {
		t.Fatalf("a copy marked gone: %v %v", kept, err)
	}
	got, err := c.mem.GetEntry(ctx, inbox.GonePartition, inbox.GoneKey(c.id, a.Message))
	must(err)
	must(c.mem.DeleteEntryAt(ctx, got))
	// Near the claim's expiry: nothing written.
	now := c.clock.now()
	c.clock.set(c.claimEntry(t, c.id, taken.Key).ExpiresAt.Add(-mailboxes.IngestDeadline))
	if kept, err := c.e.Importer().Keep(ctx, c.step(t), taken, "n"); kept || !errors.Is(err, mailboxes.ErrClaimTooOld) {
		t.Fatalf("near the expiry: %v %v", kept, err)
	}
	c.clock.set(now)
	b = c.step(t)
	if kept, err := c.e.Importer().Keep(ctx, b, taken, "n2"); !kept || err != nil || taken.State != mailboxes.ClaimStored {
		t.Fatalf("published: %v %v %+v", kept, err, taken)
	}
	if st := c.claimState(t, gmailMsg("18d2")); st.State != mailboxes.ClaimStored || st.Message != a.Message || st.CheckedIn != "n2" {
		t.Fatalf("kept: %+v", st)
	}
}

// TestImportsFinishIn: a deletion's gone write carries the proof of the pass
// that decided it; Finish carries none.
func TestImportsFinishIn(t *testing.T) {
	c := newClaims(t)
	b := c.step(t)
	for i, proof := range [][2]string{{"u1", ""}, {"", "r1"}, {"", ""}} {
		o := gmailMsg(fmt.Sprintf("18e%d", i))
		c.e.imported(t, b, o, message("one"))
		read, err := c.e.Importer().Read(ctx, b, o)
		if err != nil {
			t.Fatal(err)
		}
		if err := c.e.Importer().Transit(ctx, b, read, mailboxes.ClaimWrite{To: mailboxes.ClaimChecking}); err != nil {
			t.Fatal(err)
		}
		if err := c.e.Importer().Transit(ctx, b, read, mailboxes.ClaimWrite{To: mailboxes.ClaimDeleting}); err != nil {
			t.Fatal(err)
		}
		if err := c.e.Importer().FinishIn(ctx, b, read, proof[0], proof[1]); err != nil {
			t.Fatal(err)
		}
		if st := c.claimState(t, o); st.State != mailboxes.ClaimGone || st.CheckedIn != proof[0] || st.ReconciledIn != proof[1] {
			t.Fatalf("%v: %+v", proof, st)
		}
	}
}

// TestImportsStoreOriginAndDate (G8): what the poller knows of a message is
// stored with its claim: written by ClaimAs into a claim it makes or takes
// over fresh, filled only where empty by a stale takeover, replaced by the
// mark's, kept through every transition; Retain marks a stored claim Kept
// and refuses any other.
func TestImportsStoreOriginAndDate(t *testing.T) {
	c := newClaims(t)
	b := c.step(t)
	day := time.Date(2026, 11, 1, 8, 0, 0, 0, time.UTC)
	o := gmailMsg("18f1")
	cl, err := c.e.Importer().ClaimAs(ctx, b, o, mailboxes.OriginLive, day)
	if err != nil || cl.Origin != mailboxes.OriginLive || !cl.Date.Equal(day) {
		t.Fatalf("made: %+v %v", cl, err)
	}
	if _, err := c.e.Importer().ClaimAs(ctx, b, gmailMsg("18f9"), "sideways", day); err == nil {
		t.Fatal("an origin outside its words")
	}
	// A stale takeover keeps the first writer's.
	c.clock.add(mailboxes.ClaimStale)
	b = c.step(t)
	taken, err := c.e.Importer().ClaimAs(ctx, b, o, mailboxes.OriginHistory, day.AddDate(0, 0, 1))
	if err != nil || taken.Acquired != mailboxes.AcquiredStale || taken.Origin != mailboxes.OriginLive || !taken.Date.Equal(day) {
		t.Fatalf("stale: %+v %v", taken, err)
	}
	// The mark's replace them; a transition keeps them.
	if err := c.e.Importer().Import(ctx, b, taken, mailboxes.ImportMessage{Raw: message("one"), Origin: mailboxes.OriginHistory, Date: day.AddDate(0, 0, 2)}); err != nil {
		t.Fatal(err)
	}
	taken = c.claimState(t, o)
	if err := c.e.Importer().Transit(ctx, b, taken, mailboxes.ClaimWrite{To: mailboxes.ClaimChecking}); err != nil {
		t.Fatal(err)
	}
	if st := c.claimState(t, o); st.Origin != mailboxes.OriginHistory || !st.Date.Equal(day.AddDate(0, 0, 2)) {
		t.Fatalf("after its mark and a transition: %+v", st)
	}
	if err := c.e.Importer().Retain(ctx, b, taken); !errors.Is(err, mailboxes.ErrTransition) {
		t.Fatalf("Retain of a claim not stored: %v", err)
	}
	if err := c.e.Importer().Transit(ctx, b, taken, mailboxes.ClaimWrite{To: mailboxes.ClaimStored}); err != nil {
		t.Fatal(err)
	}
	if err := c.e.Importer().Retain(ctx, b, taken); err != nil {
		t.Fatal(err)
	}
	if st := c.claimState(t, o); !st.Kept || st.State != mailboxes.ClaimStored || st.Origin != mailboxes.OriginHistory {
		t.Fatalf("retained: %+v", st)
	}
	// A fresh takeover (after gone) writes its own and drops Kept.
	b = c.step(t)
	gone := gmailMsg("18f2")
	g, err := c.e.Importer().ClaimAs(ctx, b, gone, mailboxes.OriginLive, day)
	if err != nil {
		t.Fatal(err)
	}
	rej, err := g.Rejection(mailboxes.ClaimGone, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := c.e.Importer().Transit(ctx, b, g, rej); err != nil {
		t.Fatal(err)
	}
	again, err := c.e.Importer().ClaimAs(ctx, b, gone, "", time.Time{})
	if err != nil || again.Acquired != mailboxes.AcquiredFresh || again.Origin != "" || !again.Date.IsZero() {
		t.Fatalf("fresh: %+v %v", again, err)
	}
	// A deadline passed: nothing retained.
	c.clock.add(mailboxes.IngestDeadline)
	if err := c.e.Importer().Retain(ctx, b, taken); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Retain past the deadline: %v", err)
	}
}

// TestImportsStoreWhatTheClaimCounts (the counts' ruling): the mark writes
// the copy's size, which every transition keeps, so a history copy counts
// whatever became of it; a fresh takeover answers what the claim it wrote
// over counted, and starts from nothing; a stale takeover's rejection
// keeps why it was refused through deleting and gone.
func TestImportsStoreWhatTheClaimCounts(t *testing.T) {
	c := newClaims(t)
	b := c.step(t)
	imp := c.e.Importer()
	o := gmailMsg("18c1")
	cl, err := imp.ClaimAs(ctx, b, o, mailboxes.OriginHistory, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	raw := message("one")
	if err := imp.Import(ctx, b, cl, mailboxes.ImportMessage{Raw: raw, Origin: mailboxes.OriginHistory}); err != nil {
		t.Fatal(err)
	}
	want := mailboxes.ClaimCounts{Stored: 1, Bytes: int64(len(raw))}
	if st := c.claimState(t, o); st.Size != int64(len(raw)) || st.Counts() != want {
		t.Fatalf("marked: %+v", st)
	}
	st := c.claimState(t, o)
	for _, to := range []mailboxes.ClaimState{mailboxes.ClaimChecking, mailboxes.ClaimDeleting} {
		if err := imp.Transit(ctx, b, st, mailboxes.ClaimWrite{To: to}); err != nil {
			t.Fatal(err)
		}
	}
	if err := imp.Finish(ctx, b, st); err != nil {
		t.Fatal(err)
	}
	if st := c.claimState(t, o); st.State != mailboxes.ClaimGone || st.Counts() != want {
		t.Fatalf("gone: %+v", st)
	}
	again, err := imp.ClaimAs(ctx, b, o, mailboxes.OriginLive, time.Time{})
	if err != nil || again.Acquired != mailboxes.AcquiredFresh || again.Replaced != want || again.Size != 0 || again.Counts() != (mailboxes.ClaimCounts{}) {
		t.Fatalf("fresh: %+v %v", again, err)
	}

	big := gmailMsg("18c2")
	if _, err := imp.ClaimAs(ctx, b, big, "", time.Time{}); err != nil {
		t.Fatal(err)
	}
	c.clock.add(mailboxes.ClaimStale)
	b = c.step(t)
	stale, err := imp.ClaimAs(ctx, b, big, "", time.Time{})
	if err != nil || stale.Acquired != mailboxes.AcquiredStale {
		t.Fatalf("stale: %+v %v", stale, err)
	}
	rej, err := stale.Rejection(mailboxes.ClaimExcluded, mailboxes.ExcludedTooLarge)
	if err != nil {
		t.Fatal(err)
	}
	if err := imp.Transit(ctx, b, stale, rej); err != nil {
		t.Fatal(err)
	}
	if err := imp.Finish(ctx, b, stale); err != nil {
		t.Fatal(err)
	}
	if st := c.claimState(t, big); st.State != mailboxes.ClaimGone || st.Refused != mailboxes.ExcludedTooLarge || st.Counts() != (mailboxes.ClaimCounts{TooLarge: 1}) {
		t.Fatalf("refused: %+v", st)
	}
}

// TestImportsClaimWritesWithinTheDeadline (T196, found by the fault
// sweeps): a claim's write is made within the step's deadline whatever its
// reads before took: a step whose deadline passes during Claim's read
// writes nothing.
func TestImportsClaimWritesWithinTheDeadline(t *testing.T) {
	c := newClaims(t)
	b := c.step(t)
	o := gmailMsg("18a1")
	var once onlyOnce
	c.setInterrupt(func(_ context.Context, s store.Step, _, _ string) error {
		if s == store.StepRead {
			once.Do(func() { c.clock.add(mailboxes.IngestDeadline) })
		}
		return nil
	})
	_, err := c.e.Importer().ClaimAs(ctx, b, o, mailboxes.OriginLive, time.Time{})
	c.setInterrupt(nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a claim past its step's deadline: %v", err)
	}
	if _, err := c.e.Importer().Read(ctx, c.step(t), o); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a claim written past the deadline: %v", err)
	}
}

// TestImportsWritesRecheckTheDeadline (T196): a takeover's write, Finish's
// gone write and Retain's write are each made within the step's deadline
// whatever came before them; a failed write is Retain's answer.
func TestImportsWritesRecheckTheDeadline(t *testing.T) {
	c := newClaims(t)
	b := c.step(t)
	o := gmailMsg("18b1")
	if _, err := c.e.Importer().ClaimAs(ctx, b, o, "", time.Time{}); err != nil {
		t.Fatal(err)
	}
	c.clock.add(mailboxes.ClaimStale)
	// The takeover: the deadline passes during its read of the deletion mark.
	b = c.step(t)
	var once onlyOnce
	c.setInterrupt(func(_ context.Context, s store.Step, p, _ string) error {
		if s == store.StepRead && p == inbox.GonePartition {
			once.Do(func() { c.clock.add(mailboxes.IngestDeadline) })
		}
		return nil
	})
	_, err := c.e.Importer().ClaimAs(ctx, b, o, "", time.Time{})
	c.setInterrupt(nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a takeover past its deadline: %v", err)
	}
	// Finish: the deadline passes during the deletion.
	b = c.step(t)
	stored := gmailMsg("18b2")
	c.e.imported(t, b, stored, message("one"))
	read := c.claimState(t, stored)
	if err := c.e.Importer().Transit(ctx, b, read, mailboxes.ClaimWrite{To: mailboxes.ClaimChecking}); err != nil {
		t.Fatal(err)
	}
	if err := c.e.Importer().Transit(ctx, b, read, mailboxes.ClaimWrite{To: mailboxes.ClaimDeleting}); err != nil {
		t.Fatal(err)
	}
	var once2 onlyOnce
	c.setInterrupt(func(_ context.Context, s store.Step, _, _ string) error {
		if s == store.StepDeleteItem {
			once2.Do(func() { c.clock.add(mailboxes.IngestDeadline) })
		}
		return nil
	})
	err = c.e.Importer().FinishIn(ctx, b, read, "u", "")
	c.setInterrupt(nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a finish past its deadline: %v", err)
	}
	if st := c.claimState(t, stored); st.State != mailboxes.ClaimDeleting {
		t.Fatalf("gone written past the deadline: %+v", st)
	}
	// Retain's write that fails.
	b = c.step(t)
	kept := gmailMsg("18b3")
	c.e.imported(t, b, kept, message("two"))
	cl := c.claimState(t, kept)
	stop := c.failing(store.StepEntry, cl.Key, errStopped)
	err = c.e.Importer().Retain(ctx, b, cl)
	stop()
	if !errors.Is(err, errStopped) {
		t.Fatalf("a failed retain: %v", err)
	}
}

// R6 (the fourth review of #310): a takeover of a claim refused for its
// bytes keeps the reason, which counts again once the import it opens ends
// refused for its place; only the stored mark clears it.
func TestATakeoverKeepsTheContentReason(t *testing.T) {
	c := newClaims(t)
	b := c.step(t)
	imp := c.e.Importer()
	o := gmailMsg("18d1")
	cl, err := imp.ClaimAs(ctx, b, o, mailboxes.OriginLive, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if err := imp.Transit(ctx, b, cl, mailboxes.ClaimWrite{To: mailboxes.ClaimExcluded, ExcludedWhy: mailboxes.ExcludedTooLarge}); err != nil {
		t.Fatal(err)
	}
	again, err := imp.ClaimAs(ctx, b, o, mailboxes.OriginLive, time.Time{})
	if err != nil || again.Acquired != mailboxes.AcquiredFresh || again.Refused != mailboxes.ExcludedTooLarge || again.Counts() != (mailboxes.ClaimCounts{}) {
		t.Fatalf("taken over: %+v %v", again, err)
	}
	if st := c.claimState(t, o); st.Refused != mailboxes.ExcludedTooLarge {
		t.Fatalf("the takeover's write lost the reason: %+v", st)
	}
	if err := imp.Transit(ctx, b, again, mailboxes.ClaimWrite{To: mailboxes.ClaimExcluded, ExcludedWhy: mailboxes.ExcludedPlace}); err != nil {
		t.Fatal(err)
	}
	if st := c.claimState(t, o); st.Counts() != (mailboxes.ClaimCounts{TooLarge: 1}) {
		t.Fatalf("refused for its place, the content reason not counted: %+v", st)
	}
	// The mark clears it.
	stored, err := imp.ClaimAs(ctx, b, o, mailboxes.OriginLive, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if err := imp.Import(ctx, b, stored, mailboxes.ImportMessage{Raw: message("one"), Origin: mailboxes.OriginLive}); err != nil {
		t.Fatal(err)
	}
	if st := c.claimState(t, o); st.Refused != "" || st.Counts() != (mailboxes.ClaimCounts{}) {
		t.Fatalf("stored: %+v", st)
	}
}

// S4 (the fifth review of #310): every way a claim becomes stored from
// importing clears a refusal's reason: here Keep, over an earlier writer's
// published copy, of a claim whose takeover kept too_large.
func TestKeepClearsTheReason(t *testing.T) {
	c := newClaims(t)
	b := c.step(t)
	imp := c.e.Importer()
	o := gmailMsg("18e1")
	cl, err := imp.ClaimAs(ctx, b, o, mailboxes.OriginLive, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if err := imp.Transit(ctx, b, cl, mailboxes.ClaimWrite{To: mailboxes.ClaimExcluded, ExcludedWhy: mailboxes.ExcludedTooLarge}); err != nil {
		t.Fatal(err)
	}
	fresh, err := imp.ClaimAs(ctx, b, o, mailboxes.OriginLive, time.Time{})
	if err != nil || fresh.Refused != mailboxes.ExcludedTooLarge {
		t.Fatalf("taken over: %+v %v", fresh, err)
	}
	// This writer publishes the copy and stops before its mark.
	stop := c.failing(store.StepEntry, fresh.Key, errStopped)
	err = imp.Import(ctx, b, fresh, mailboxes.ImportMessage{Raw: message("one"), Origin: mailboxes.OriginLive, CheckedIn: "n1"})
	stop()
	if !errors.Is(err, errStopped) {
		t.Fatalf("the import stopped before its mark: %v", err)
	}
	c.clock.add(mailboxes.ClaimStale)
	b = c.step(t)
	stale, err := imp.ClaimAs(ctx, b, o, mailboxes.OriginLive, time.Time{})
	if err != nil || stale.Acquired != mailboxes.AcquiredStale {
		t.Fatalf("stale: %+v %v", stale, err)
	}
	if kept, err := imp.Keep(ctx, b, stale, ""); err != nil || !kept {
		t.Fatalf("kept %v: %v", kept, err)
	}
	if st := c.claimState(t, o); st.State != mailboxes.ClaimStored || st.Refused != "" {
		t.Fatalf("kept: %+v", st)
	}
}

// S4 (the fifth review of #310): the person's delete of a message whose
// claim a takeover holds importing, with too_large kept, over an earlier
// writer's published copy, writes the claim stored and deleted without the
// reason, and the takeover that finds it so answers it stored without it.
func TestThePersonsDeleteClearsTheReason(t *testing.T) {
	c := newClaims(t)
	b := c.step(t)
	imp := c.e.Importer()
	o := gmailMsg("18e2")
	cl, err := imp.ClaimAs(ctx, b, o, mailboxes.OriginLive, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if err := imp.Transit(ctx, b, cl, mailboxes.ClaimWrite{To: mailboxes.ClaimExcluded, ExcludedWhy: mailboxes.ExcludedTooLarge}); err != nil {
		t.Fatal(err)
	}
	fresh, err := imp.ClaimAs(ctx, b, o, mailboxes.OriginLive, time.Time{})
	if err != nil || fresh.Refused != mailboxes.ExcludedTooLarge {
		t.Fatalf("taken over: %+v %v", fresh, err)
	}
	stop := c.failing(store.StepEntry, fresh.Key, errStopped)
	err = imp.Import(ctx, b, fresh, mailboxes.ImportMessage{Raw: message("one"), Origin: mailboxes.OriginLive, CheckedIn: "n1"})
	stop()
	if !errors.Is(err, errStopped) {
		t.Fatalf("the import stopped before its mark: %v", err)
	}
	if n, err := c.r.Delete(ctx, b.Box, []string{fresh.Message}); err != nil || n != 1 {
		t.Fatalf("deleted %d: %v", n, err)
	}
	if st := c.claimState(t, o); st.State != mailboxes.ClaimStored || !st.Deleted || st.Refused != "" {
		t.Fatalf("the person's delete: %+v", st)
	}
}
