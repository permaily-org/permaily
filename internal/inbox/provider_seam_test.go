package inbox_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/inbox"
	"github.com/permaily-org/permaily/internal/inbox/inboxtest"
	"github.com/permaily-org/permaily/internal/store"
)

// seedClaimed stores a message whose meta names claim, as an ingress from
// ADR 0042's pull request 1 on writes it (StoredMeta.Claim).
func (w *world) seedClaimed(at time.Time, claim, source string) string {
	w.t.Helper()
	w.n++
	mid := id(at, w.n)
	meta := inbox.StoredMeta{From: []contracts.MailAddress{{Address: "ann@example.org"}}, Subject: "Hi", Claim: claim, Source: source, Origin: "live"}
	if err := inboxtest.Seed(context.Background(), w.st, w.st, w.b, inboxtest.Message{ID: mid, ReceivedAt: at, RetentionDays: 30, Raw: []byte(plainMail), Meta: meta}); err != nil {
		w.t.Fatal(err)
	}
	return mid
}

// putClaim writes a provider claim's sealed value at key, as whoever last
// wrote it left it.
func (w *world) putClaim(key string, s inbox.SeenEntry) {
	w.t.Helper()
	sealed, err := inbox.SealSeen(w.b, key, &s)
	if err != nil {
		w.t.Fatal(err)
	}
	p := "mailbox#" + w.b.MailboxID
	if old, err := w.st.GetEntry(context.Background(), p, key); err == nil {
		if err := w.st.DeleteEntry(context.Background(), p, old.Key); err != nil {
			w.t.Fatal(err)
		}
	}
	if err := w.st.PutEntry(context.Background(), &store.Entry{Partition: p, Key: key, Value: sealed}); err != nil {
		w.t.Fatal(err)
	}
}

// ADR 0042, K3 and J1, the seam pull request 1c reads: Reader.Mirrored says
// a provider message's mirrored deletion is committed from its claim's
// deleting write, and Reader.Gone says a person's delete is from its mark;
// a forwarded message reads no claim.
func TestMirroredAndGone(t *testing.T) {
	t.Run("memory", func(t *testing.T) { mirroredAndGone(t, newWorld(t)) })
	t.Run("emulators", func(t *testing.T) { mirroredAndGone(t, emulatedWorld(t)) })
}

func mirroredAndGone(t *testing.T, w *world) {
	ctx := context.Background()
	at := now.Add(-time.Hour)
	key, err := inbox.ProviderSeenKey(w.b.Key, "gmail", "18c2f0a1b2")
	if err != nil {
		t.Fatal(err)
	}
	key = inbox.KeySeen + key
	if !strings.HasPrefix(key, inbox.KeySeenProvider) {
		t.Fatalf("a provider claim's key: %q", key)
	}
	prefix, _ := inbox.ProviderSeenPrefix(w.b.Key, "gmail")
	if !strings.HasPrefix(key, inbox.KeySeen+prefix) || strings.Contains(key, "18c2f0a1b2") || strings.Contains(key, "gmail") {
		t.Fatalf("the key names its scope by prefix and nothing in the clear: %q", key)
	}
	mid := w.seedClaimed(at, key, "gmail")
	claim := inbox.SeenEntry{
		Message: mid, ReceivedAt: at, ExpiresAt: at.AddDate(0, 0, 30), RetentionDays: 30, ClaimedAt: at,
		Provider: &inbox.SeenProvider{Kind: "gmail", ID: "18c2f0a1b2"},
	}
	for state, want := range map[string]bool{
		inbox.SeenStored: false, inbox.SeenImporting: false, inbox.SeenChecking: false,
		inbox.SeenDeleting: true, inbox.SeenGone: true, inbox.SeenExcluded: true,
	} {
		c := claim
		c.State, c.Stored = state, state == inbox.SeenStored
		w.putClaim(key, c)
		if got, err := w.r.Mirrored(ctx, w.b, mid); err != nil || got != want {
			t.Errorf("%s: %v %v", state, got, err)
		}
	}
	// A later copy took a gone claim over: another message.
	c := claim
	c.State, c.Stored, c.Message = inbox.SeenStored, true, id(now, 999)
	w.putClaim(key, c)
	if got, err := w.r.Mirrored(ctx, w.b, mid); err != nil || !got {
		t.Errorf("a claim naming another message: %v %v", got, err)
	}
	// A claim that is not there.
	if err := w.st.DeleteEntry(ctx, "mailbox#"+w.b.MailboxID, key); err != nil {
		t.Fatal(err)
	}
	if got, err := w.r.Mirrored(ctx, w.b, mid); err != nil || !got {
		t.Errorf("no claim: %v %v", got, err)
	}
	// A claim that does not open is no answer.
	if err := w.st.PutEntry(ctx, &store.Entry{Partition: "mailbox#" + w.b.MailboxID, Key: key, Value: []byte("not sealed")}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.r.Mirrored(ctx, w.b, mid); err == nil {
		t.Error("a claim that does not open answered")
	}

	// Forwarded mail: a forwarded claim, or none, reads no claim.
	fwd := w.seedClaimed(at, inbox.KeySeen+strings.Repeat("ab", 32), "")
	old := w.seedClaimed(at, "", "")
	for _, m := range []string{fwd, old} {
		if got, err := w.r.Mirrored(ctx, w.b, m); err != nil || got {
			t.Errorf("forwarded: %v %v", got, err)
		}
	}
	if _, err := w.r.Mirrored(ctx, w.b, id(now, 12345)); !errors.Is(err, contracts.ErrNotFound) {
		t.Errorf("no item: %v", err)
	}

	// Gone: no mark, then the mark a delete writes first, which outlives
	// the item until the sweep.
	if got, err := w.r.Gone(ctx, w.b, old); err != nil || got {
		t.Errorf("before a delete: %v %v", got, err)
	}
	if n, err := w.r.Delete(ctx, w.b, []string{old}); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	if got, err := w.r.Gone(ctx, w.b, old); err != nil || !got {
		t.Errorf("after a delete: %v %v", got, err)
	}
	if _, err := w.r.Gone(ctx, w.b, "not-an-id"); !errors.Is(err, contracts.ErrNotFound) {
		t.Errorf("not an identifier: %v", err)
	}
	if w.mem != nil {
		w.mem.Interrupt = func(_ context.Context, step store.Step, partition, _ string) error {
			if step == store.StepRead && (partition == inbox.GonePartition || strings.HasPrefix(partition, "mailbox#")) {
				return errors.New("the table did not answer")
			}
			return nil
		}
		defer func() { w.mem.Interrupt = nil }()
		if _, err := w.r.Gone(ctx, w.b, old); err == nil {
			t.Error("a failed read of the mark answered")
		}
		if _, err := w.r.Mirrored(ctx, w.b, mid); err == nil || errors.Is(err, contracts.ErrNotFound) {
			t.Errorf("a failed read answered: %v", err)
		}
	}
}

// ADR 0042, choice 7, the seam pull request 1c reads: Reader.History says a
// provider message came from the provider's past (StoredMeta.Origin
// history); live provider mail, forwarded mail and a meta from before Origin
// answer false; a missing item is not found; a failed read is no answer.
func TestHistory(t *testing.T) {
	t.Run("memory", func(t *testing.T) { history(t, newWorld(t)) })
	t.Run("emulators", func(t *testing.T) { history(t, emulatedWorld(t)) })
}

func history(t *testing.T, w *world) {
	ctx := context.Background()
	at := now.Add(-time.Hour)
	seed := func(source, origin string) string {
		w.t.Helper()
		w.n++
		mid := id(at, w.n)
		meta := inbox.StoredMeta{From: []contracts.MailAddress{{Address: "ann@example.org"}}, Subject: "Hi", Source: source, Origin: origin}
		if err := inboxtest.Seed(ctx, w.st, w.st, w.b, inboxtest.Message{ID: mid, ReceivedAt: at, RetentionDays: 30, Raw: []byte(plainMail), Meta: meta}); err != nil {
			w.t.Fatal(err)
		}
		return mid
	}
	past, live, forwarded := seed("gmail", inbox.OriginHistory), seed("imap", "live"), seed("", "")
	for m, want := range map[string]bool{past: true, live: false, forwarded: false} {
		if got, err := w.r.History(ctx, w.b, m); err != nil || got != want {
			t.Errorf("%s: %v %v", m, got, err)
		}
	}
	if _, err := w.r.History(ctx, w.b, id(now, 12345)); !errors.Is(err, contracts.ErrNotFound) {
		t.Errorf("no item: %v", err)
	}
	if _, err := w.r.History(ctx, w.b, "not-an-id"); !errors.Is(err, contracts.ErrNotFound) {
		t.Errorf("not an identifier: %v", err)
	}
	other := w.b
	other.Key = make([]byte, len(w.b.Key))
	if _, err := w.r.History(ctx, other, past); !errors.Is(err, contracts.ErrNotFound) {
		t.Errorf("under another key: %v", err)
	}
	if w.mem != nil {
		w.mem.Interrupt = func(_ context.Context, step store.Step, _, _ string) error {
			if step == store.StepRead {
				return errors.New("the table did not answer")
			}
			return nil
		}
		defer func() { w.mem.Interrupt = nil }()
		if _, err := w.r.History(ctx, w.b, past); err == nil || errors.Is(err, contracts.ErrNotFound) {
			t.Errorf("a failed read answered: %v", err)
		}
	}
}

// ADR 0042, I6 and H2: Writer.Mark of a provider claim (ClaimAt) writes at
// the claim's version with the expiry its caller fixed, its state stored;
// one that meets another version fails and writes nothing (no fallback,
// whatever the entry holds); a forwarded claim keeps the fallback.
func TestAProvidersMarkHasNoFallback(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	wr := inbox.Writer{Entries: w.st, Parts: w.mem, Now: func() time.Time { return now }, SeenFor: 7 * 24 * time.Hour, ClaimStale: 2 * time.Minute}
	key, _ := inbox.ProviderSeenKey(w.b.Key, "gmail", "18c1")
	key = inbox.KeySeen + key
	expires := now.AddDate(0, 0, 31)
	seen := inbox.SeenEntry{
		Message: id(now, 1), ReceivedAt: now, ExpiresAt: now.AddDate(0, 0, 30), RetentionDays: 30, ClaimedAt: now,
		State: inbox.SeenImporting, Provider: &inbox.SeenProvider{Kind: "gmail", ID: "18c1"},
	}
	put := func() *store.Entry {
		sealed, err := inbox.SealSeen(w.b, key, &seen)
		if err != nil {
			t.Fatal(err)
		}
		e := &store.Entry{Partition: inbox.Partition(w.b.MailboxID), Key: key, Value: sealed, ExpiresAt: expires}
		if old, err := w.st.GetEntry(ctx, e.Partition, key); err == nil {
			e.Version = old.Version
		}
		if err := w.st.PutEntry(ctx, e); err != nil {
			t.Fatal(err)
		}
		return e
	}
	e := put()
	c := inbox.ClaimAt(key, seen, e.Version, expires)
	if err := wr.Mark(ctx, w.b, c); err != nil {
		t.Fatal(err)
	}
	got, err := w.st.GetEntry(ctx, inbox.Partition(w.b.MailboxID), key)
	if err != nil || !got.ExpiresAt.Equal(expires) || got.Version != e.Version+1 {
		t.Fatalf("the mark: %+v %v", got, err)
	}
	if s, err := inbox.OpenSeen(w.b, got); err != nil || !s.Stored || s.State != inbox.SeenStored {
		t.Fatalf("the mark's value: %+v %v", s, err)
	}
	// Another actor's write since: the same message, still importing.
	stale := inbox.ClaimAt(key, seen, got.Version, expires)
	seen.ClaimedAt = now.Add(time.Minute)
	moved := put()
	if err := wr.Mark(ctx, w.b, stale); err == nil {
		t.Fatal("a provider mark over another version")
	}
	if after, _ := w.st.GetEntry(ctx, inbox.Partition(w.b.MailboxID), key); after.Version != moved.Version || string(after.Value) != string(moved.Value) {
		t.Fatal("the failed mark wrote")
	}
}

// ADR 0042, G1: a person's delete writes the message's claim stored only
// while the claim is importing and names this message; a claim naming
// another message (a later copy took it over) or in another state is left
// as it is, and the message is deleted.
func TestADeleteWritesOnlyItsOwnImportingClaim(t *testing.T) {
	ctx := context.Background()
	for name, seen := range map[string]inbox.SeenEntry{
		"another message": {Message: id(now, 999), State: inbox.SeenImporting, Provider: &inbox.SeenProvider{Kind: "gmail", ID: "18c1"}},
		"deleting":        {State: inbox.SeenDeleting, Provider: &inbox.SeenProvider{Kind: "gmail", ID: "18c1"}},
		"forwarded other": {Message: id(now, 998)},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			key, _ := inbox.ProviderSeenKey(w.b.Key, "gmail", "18c1")
			key = inbox.KeySeen + key
			if seen.Provider == nil {
				key = inbox.KeySeen + strings.Repeat("cd", 32)
			}
			mid := w.seedClaimed(now.Add(-time.Hour), key, "gmail")
			if seen.Message == "" {
				seen.Message = mid
			}
			w.putClaim(key, seen)
			before, _ := w.st.GetEntry(ctx, inbox.Partition(w.b.MailboxID), key)
			if n, err := w.r.Delete(ctx, w.b, []string{mid}); err != nil || n != 1 {
				t.Fatalf("delete: %d %v", n, err)
			}
			after, _ := w.st.GetEntry(ctx, inbox.Partition(w.b.MailboxID), key)
			if after.Version != before.Version || string(after.Value) != string(before.Value) {
				t.Fatal("the delete wrote another's claim")
			}
		})
	}
}
