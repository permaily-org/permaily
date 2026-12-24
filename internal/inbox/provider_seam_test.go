package inbox_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/envelope"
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

// ADR 0042, G1 and choice 11: a person's delete writes the message's
// provider claim Deleted, whatever its state (importing written stored
// with it), at the version read, keeping its expiry and clearing its proof
// slots, before anything is deleted; a claim naming another message, or a
// forwarded claim of another message, is left as it is.
func TestADeleteWritesOnlyItsOwnImportingClaim(t *testing.T) {
	ctx := context.Background()
	gm := &inbox.SeenProvider{Kind: "gmail", ID: "18c1"}
	for name, seen := range map[string]inbox.SeenEntry{
		"importing":       {State: inbox.SeenImporting, CheckedIn: "u", Provider: gm},
		"stored":          {State: inbox.SeenStored, Stored: true, CheckedIn: "u", ReconciledIn: "r", Provider: gm},
		"checking":        {State: inbox.SeenChecking, ReconciledIn: "r", Provider: gm},
		"deleting":        {State: inbox.SeenDeleting, Provider: gm},
		"gone":            {State: inbox.SeenGone, Provider: gm},
		"excluded":        {State: inbox.SeenExcluded, ExcludedWhy: "excluded", Provider: gm},
		"another message": {Message: id(now, 999), State: inbox.SeenImporting, Provider: gm},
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
			own := seen.Message == ""
			if own {
				seen.Message = mid
			}
			w.putClaim(key, seen)
			expires := now.AddDate(0, 0, 31)
			before, _ := w.st.GetEntry(ctx, inbox.Partition(w.b.MailboxID), key)
			before.ExpiresAt = expires
			before.Version = 0
			if err := w.st.DeleteEntry(ctx, before.Partition, key); err != nil {
				t.Fatal(err)
			}
			if err := w.st.PutEntry(ctx, before); err != nil {
				t.Fatal(err)
			}
			if n, err := w.r.Delete(ctx, w.b, []string{mid}); err != nil || n != 1 {
				t.Fatalf("delete: %d %v", n, err)
			}
			after, _ := w.st.GetEntry(ctx, inbox.Partition(w.b.MailboxID), key)
			if !own {
				if after.Version != before.Version || string(after.Value) != string(before.Value) {
					t.Fatal("the delete wrote another's claim")
				}
				return
			}
			got, err := inbox.OpenSeen(w.b, after)
			if err != nil || after.Version != before.Version+1 || !after.ExpiresAt.Equal(expires) {
				t.Fatalf("the delete's claim write: %+v %v", after, err)
			}
			want := seen.State
			if want == inbox.SeenImporting {
				want = inbox.SeenStored
			}
			if !got.Deleted || got.State != want || got.Stored != (want == inbox.SeenStored) || got.CheckedIn != "" || got.ReconciledIn != "" || got.Message != mid {
				t.Fatalf("the claim: %+v", got)
			}
			// A delete asked again writes nothing more.
			if _, err := w.r.Delete(ctx, w.b, []string{mid}); err != nil {
				t.Fatal(err)
			}
			if again, _ := w.st.GetEntry(ctx, inbox.Partition(w.b.MailboxID), key); again.Version != after.Version {
				t.Fatal("written again")
			}
		})
	}
	// A claim already the person's deletion, or a forwarded one already
	// stored, is not written again by a delete of a copy still there.
	for _, k := range []string{"provider", "forwarded"} {
		w := newWorld(t)
		key, _ := inbox.ProviderSeenKey(w.b.Key, "gmail", "18c1")
		key = inbox.KeySeen + key
		seen := inbox.SeenEntry{State: inbox.SeenStored, Stored: true, Deleted: true, Provider: gm}
		if k == "forwarded" {
			key, seen = inbox.KeySeen+strings.Repeat("ef", 32), inbox.SeenEntry{Stored: true}
		}
		mid := w.seedClaimed(now.Add(-time.Hour), key, "gmail")
		seen.Message = mid
		w.putClaim(key, seen)
		before, _ := w.st.GetEntry(ctx, inbox.Partition(w.b.MailboxID), key)
		if n, err := w.r.Delete(ctx, w.b, []string{mid}); err != nil || n != 1 {
			t.Fatalf("%s: %d %v", k, n, err)
		}
		if after, _ := w.st.GetEntry(ctx, inbox.Partition(w.b.MailboxID), key); after.Version != before.Version {
			t.Fatalf("%s: written again", k)
		}
	}
	// A mirrored deletion's Delete writes no claim.
	w := newWorld(t)
	key, _ := inbox.ProviderSeenKey(w.b.Key, "gmail", "18c1")
	key = inbox.KeySeen + key
	mid := w.seedClaimed(now.Add(-time.Hour), key, "gmail")
	w.putClaim(key, inbox.SeenEntry{Message: mid, State: inbox.SeenDeleting, Provider: gm})
	before, _ := w.st.GetEntry(ctx, inbox.Partition(w.b.MailboxID), key)
	if n, err := w.r.Delete(inbox.MirroredDeletion(ctx), w.b, []string{mid}); err != nil || n != 1 {
		t.Fatalf("a mirrored deletion's delete: %d %v", n, err)
	}
	if after, _ := w.st.GetEntry(ctx, inbox.Partition(w.b.MailboxID), key); after.Version != before.Version {
		t.Fatal("a mirrored deletion wrote the claim")
	}
}

// ADR 0042, G1, the writer's half: a takeover reads the message's deletion
// mark first and, when it is there, marks the claim stored and writes
// nothing; Store reads the mark again after its item and, when it is there,
// deletes what it wrote through its Deleter (the Reader, which writes the
// claim stored first) and answers ErrDeleted; a failed read of the mark, or
// a failed delete, is an error, never success.
func TestTheWritersReadsOfTheMark(t *testing.T) {
	ctx := context.Background()
	at := now
	clock := func() time.Time { return at }
	raw := []byte(plainMail)
	p := inbox.Parse(ctx, raw)
	setup := func(t *testing.T) (*world, inbox.Writer, string) {
		w := newWorld(t)
		wr := inbox.Writer{Entries: w.st, Parts: w.mem, Now: clock, SeenFor: 7 * 24 * time.Hour, ClaimStale: 2 * time.Minute, Deleter: inbox.NewReaderAt(w.mem, clock)}
		seen, err := inbox.SeenKey(w.b.Key, "ann@example.org", raw)
		if err != nil {
			t.Fatal(err)
		}
		return w, wr, seen
	}
	mark := func(t *testing.T, w *world, mid string) {
		t.Helper()
		if err := w.st.PutEntry(ctx, &store.Entry{Partition: inbox.GonePartition, Key: inbox.GoneKey(w.b.MailboxID, mid), Value: []byte("gone"), UpdatedAt: at}); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("store finds the mark", func(t *testing.T) {
		w, wr, seen := setup(t)
		c, err := wr.Claim(ctx, w.b, seen, 30)
		if err != nil || c.Key() != inbox.KeySeen+seen || c.Version() != 1 || (&inbox.Claim{}).Version() != 0 {
			t.Fatalf("the claim: %v", err)
		}
		mark(t, w, c.Seen.Message)
		if err := wr.Store(ctx, w.b, c, &p, raw, nil); !errors.Is(err, inbox.ErrDeleted) {
			t.Fatalf("store: %v", err)
		}
		if _, err := w.mem.Item(ctx, w.b.MailboxID, c.Seen.Message); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("the item stays: %v", err)
		}
		e, _ := w.st.GetEntry(ctx, inbox.Partition(w.b.MailboxID), c.Key())
		if s, err := inbox.OpenSeen(w.b, e); err != nil || !s.Stored {
			t.Fatalf("the claim: %+v %v", s, err)
		}
	})
	t.Run("failures", func(t *testing.T) {
		for name, cut := range map[string]func(step store.Step, partition, key string) bool{
			"the mark's read": func(s store.Step, p, _ string) bool { return s == store.StepRead && p == inbox.GonePartition },
			"the delete":      func(s store.Step, _, _ string) bool { return s == store.StepDeleteRaw },
		} {
			w, wr, seen := setup(t)
			c, err := wr.Claim(ctx, w.b, seen, 30)
			if err != nil {
				t.Fatal(err)
			}
			mark(t, w, c.Seen.Message)
			w.mem.Interrupt = func(_ context.Context, s store.Step, p, k string) error {
				if cut(s, p, k) {
					return errors.New("the table did not answer")
				}
				return nil
			}
			err = wr.Store(ctx, w.b, c, &p, raw, nil)
			w.mem.Interrupt = nil
			if err == nil || errors.Is(err, inbox.ErrDeleted) {
				t.Errorf("%s: %v", name, err)
			}
		}
	})
	t.Run("a takeover finds the mark", func(t *testing.T) {
		w, wr, seen := setup(t)
		c, err := wr.Claim(ctx, w.b, seen, 30)
		if err != nil {
			t.Fatal(err)
		}
		mark(t, w, c.Seen.Message)
		at = now.Add(3 * time.Minute)
		defer func() { at = now }()
		w.mem.Interrupt = func(_ context.Context, s store.Step, p, _ string) error {
			if s == store.StepRead && p == inbox.GonePartition {
				return errors.New("the table did not answer")
			}
			return nil
		}
		if _, err := wr.Claim(ctx, w.b, seen, 30); err == nil {
			t.Error("a failed read of the mark answered")
		}
		w.mem.Interrupt = func(_ context.Context, s store.Step, p, _ string) error {
			if s == store.StepEntry && p == inbox.Partition(w.b.MailboxID) {
				return errors.New("the table did not answer")
			}
			return nil
		}
		if _, err := wr.Claim(ctx, w.b, seen, 30); err == nil {
			t.Error("a failed write answered")
		}
		w.mem.Interrupt = nil
		again, err := wr.Claim(ctx, w.b, seen, 30)
		if err != nil || !again.Stored() || again.Seen.Message != c.Seen.Message {
			t.Fatalf("the takeover: %+v %v", again, err)
		}
		if _, err := w.mem.ReadRaw(ctx, w.b.MailboxID, c.Seen.Message, 1<<20); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("written: %v", err)
		}
	})
}

// ADR 0042, G1, the delete's half: a person's delete writes the message's
// importing claim stored (a provider's state with it) at the version read,
// tries again when another write moved it, fails when it keeps moving or
// cannot be read, and deletes nothing until then.
func TestADeleteWritesTheClaimStoredFirst(t *testing.T) {
	ctx := context.Background()
	setup := func(t *testing.T) (*world, string, string) {
		w := newWorld(t)
		k, _ := inbox.ProviderSeenKey(w.b.Key, "gmail", "18c1")
		k = inbox.KeySeen + k
		mid := w.seedClaimed(now.Add(-time.Hour), k, "gmail")
		w.putClaim(k, inbox.SeenEntry{Message: mid, State: inbox.SeenImporting, CheckedIn: "x", Provider: &inbox.SeenProvider{Kind: "gmail", ID: "18c1"}})
		return w, k, mid
	}
	claim := func(t *testing.T, w *world, k string) *inbox.SeenEntry {
		t.Helper()
		e, err := w.st.GetEntry(ctx, inbox.Partition(w.b.MailboxID), k)
		if err != nil {
			t.Fatal(err)
		}
		s, err := inbox.OpenSeen(w.b, e)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	t.Run("written stored", func(t *testing.T) {
		w, k, mid := setup(t)
		// Another write moves the claim once while the delete writes it.
		var once sync.Once
		w.mem.Interrupt = func(_ context.Context, s store.Step, _, key string) error {
			if s == store.StepEntry && key == k {
				once.Do(func() {
					e, _ := w.mem.GetEntry(ctx, inbox.Partition(w.b.MailboxID), k)
					e.Version++
					w.mem.SetEntry(*e)
				})
			}
			return nil
		}
		n, err := w.r.Delete(ctx, w.b, []string{mid})
		w.mem.Interrupt = nil
		if err != nil || n != 1 {
			t.Fatalf("delete: %d %v", n, err)
		}
		if s := claim(t, w, k); !s.Stored || s.State != inbox.SeenStored || s.CheckedIn != "" {
			t.Fatalf("the claim: %+v", s)
		}
	})
	t.Run("kept moving", func(t *testing.T) {
		w, k, mid := setup(t)
		w.mem.Interrupt = func(_ context.Context, s store.Step, _, key string) error {
			if s == store.StepEntry && key == k {
				e, _ := w.mem.GetEntry(ctx, inbox.Partition(w.b.MailboxID), k)
				e.Version++
				w.mem.SetEntry(*e)
			}
			return nil
		}
		_, err := w.r.Delete(ctx, w.b, []string{mid})
		w.mem.Interrupt = nil
		if !errors.Is(err, store.ErrConflict) {
			t.Fatalf("delete: %v", err)
		}
		if _, err := w.mem.Item(ctx, w.b.MailboxID, mid); err != nil {
			t.Fatalf("deleted: %v", err)
		}
	})
	t.Run("no claim", func(t *testing.T) {
		w, k, mid := setup(t)
		if err := w.st.DeleteEntry(ctx, inbox.Partition(w.b.MailboxID), k); err != nil {
			t.Fatal(err)
		}
		if n, err := w.r.Delete(ctx, w.b, []string{mid}); err != nil || n != 1 {
			t.Fatalf("a delete whose claim expired: %d %v", n, err)
		}
	})
	t.Run("mirrored not read", func(t *testing.T) {
		w, k, mid := setup(t)
		w.mem.Interrupt = func(_ context.Context, s store.Step, _, key string) error {
			if s == store.StepRead && key == k {
				return errors.New("the table did not answer")
			}
			return nil
		}
		defer func() { w.mem.Interrupt = nil }()
		if _, err := w.r.Mirrored(ctx, w.b, mid); err == nil || errors.Is(err, contracts.ErrNotFound) {
			t.Fatalf("a claim not read answered: %v", err)
		}
	})
	t.Run("not read", func(t *testing.T) {
		w, k, mid := setup(t)
		w.mem.Interrupt = func(_ context.Context, s store.Step, _, key string) error {
			if s == store.StepRead && key == k {
				return errors.New("the table did not answer")
			}
			return nil
		}
		_, err := w.r.Delete(ctx, w.b, []string{mid})
		w.mem.Interrupt = nil
		if err == nil {
			t.Fatal("a delete whose claim was not read")
		}
		if _, err := w.mem.Item(ctx, w.b.MailboxID, mid); err != nil {
			t.Fatalf("deleted: %v", err)
		}
	})
}

// A claim keeps whole a member a later release wrote, through OpenSeen and
// SealSeen and a writer's rebuild (Kept), and never keeps a member that is
// a known field's under another case beside that field.
func TestAClaimIsKeptWhole(t *testing.T) {
	w := newWorld(t)
	key := inbox.KeySeen + strings.Repeat("ab", 32)
	plain := `{"stored":false,"message":"m1","STATE":"importing","x_later":{"a":1},"provider":{"kind":"gmail","id":"18c1","x_nested":2}}`
	sealed, err := envelope.SealText(w.b.Key, []byte(plain), envelope.AAD(inbox.PurposeSeen, w.b.MailboxID, key))
	if err != nil {
		t.Fatal(err)
	}
	s, err := inbox.OpenSeen(w.b, &store.Entry{Key: key, Value: sealed})
	if err != nil || s.State != "importing" || s.Message != "m1" {
		t.Fatalf("read: %+v %v", s, err)
	}
	rebuilt := s.Kept(inbox.SeenEntry{Message: "m1", Stored: true, State: inbox.SeenStored, Provider: &inbox.SeenProvider{Kind: "gmail", ID: "18c1"}})
	for _, v := range []inbox.SeenEntry{*s, rebuilt} {
		again, err := inbox.SealSeen(w.b, key, &v)
		if err != nil {
			t.Fatal(err)
		}
		out, err := envelope.OpenText(w.b.Key, again, envelope.AAD(inbox.PurposeSeen, w.b.MailboxID, key))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(out), `"x_later":{"a":1}`) || !strings.Contains(string(out), `"x_nested":2`) || strings.Contains(string(out), `"STATE"`) {
			t.Fatalf("written: %s", out)
		}
	}
	var bad inbox.SeenEntry
	if err := json.Unmarshal([]byte(`"not a claim"`), &bad); err == nil {
		t.Fatal("a claim read from a string")
	}
	if err := json.Unmarshal([]byte(`{"provider":"not an occurrence"}`), &bad); err == nil {
		t.Fatal("an occurrence read from a string")
	}
}
