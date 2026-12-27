package oauth_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers/oauth"
	"github.com/permaily-org/permaily/internal/store"
)

// keys derives one key of each purpose from a seed: two enclaves of one
// deployment share it, another deployment has another.
type keys string

func (k keys) Derive(_ context.Context, purpose string) ([]byte, error) {
	sum := sha256.Sum256([]byte(string(k) + "\x00" + purpose))
	return sum[:], nil
}

func newTrip() oauth.Trip {
	return oauth.Trip{
		Account: "acc_1", Session: "ses_1", SignOuts: 2, Provider: contracts.MailboxGmail, Purpose: oauth.PurposeConnect,
		HistoryDays: 30, Label: "Work", Verifier: "verifier-of-the-trip", Nonce: "nonce-of-the-trip",
	}
}

func TestTripIsSealedAndConsumedOnce(t *testing.T) {
	mem := store.NewMemory()
	now := time.Now()
	a := &oauth.Trips{Entries: mem, Keys: keys("deployment"), Now: func() time.Time { return now }}
	b := &oauth.Trips{Entries: mem, Keys: keys("deployment"), Now: func() time.Time { return now }}
	ctx := context.Background()
	state := oauth.NewState()
	cookie, err := a.Put(ctx, state, newTrip())
	if err != nil || len(cookie) != 43 {
		t.Fatal(cookie, err)
	}
	// The entry is where ADR 0042 says, ends at ten minutes, and holds
	// nothing readable: not the state, the cookie, the verifier or the
	// account.
	sum := sha256.Sum256([]byte(state))
	e, err := mem.GetEntry(ctx, "pending#mailconnect#"+hex.EncodeToString(sum[:]), "trip")
	if err != nil {
		t.Fatal(err)
	}
	if !e.ExpiresAt.Equal(now.Add(10 * time.Minute)) {
		t.Fatalf("expires %v", e.ExpiresAt)
	}
	for _, s := range []string{state, cookie, "verifier-of-the-trip", "acc_1", "ses_1", "Work"} {
		if bytes.Contains(e.Value, []byte(s)) {
			t.Fatalf("%q readable in the entry", s)
		}
	}
	// Without the cookie, or with another's: nothing consumed (T7, T113).
	for _, c := range []string{"", "another-cookie", oauth.NewState()} {
		if _, err := b.Consume(ctx, state, c); !errors.Is(err, oauth.ErrTripNotThisBrowser) {
			t.Fatalf("%q: %v", c, err)
		}
	}
	// Through the other enclave, with the cookie: consumed, whole.
	got, err := b.Consume(ctx, state, cookie)
	if err != nil {
		t.Fatal(err)
	}
	want := newTrip()
	if got.Account != want.Account || got.Session != want.Session || got.SignOuts != 2 || got.Label != "Work" ||
		got.Started() != (oauth.Started{Verifier: want.Verifier, Nonce: want.Nonce}) || !got.Made.Equal(now) {
		t.Fatalf("%+v", got)
	}
	// A replay, through either enclave, after a restart: nothing (T72).
	restarted := &oauth.Trips{Entries: mem, Keys: keys("deployment")}
	for _, s := range []*oauth.Trips{a, b, restarted} {
		if _, err := s.Consume(ctx, state, cookie); !errors.Is(err, oauth.ErrTripUnknown) {
			t.Fatal(err)
		}
	}
}

func TestTripRefusals(t *testing.T) {
	mem := store.NewMemory()
	now := time.Now()
	clock := func() time.Time { return now }
	s := &oauth.Trips{Entries: mem, Keys: keys("deployment"), Now: clock}
	ctx := context.Background()
	state := oauth.NewState()
	cookie, err := s.Put(ctx, state, newTrip())
	if err != nil {
		t.Fatal(err)
	}
	// Malformed states are refused before any read.
	for _, bad := range []string{"", "short", state + "A", strings.Repeat("!", 43), state[:42] + "="} {
		if _, err := s.Consume(ctx, bad, cookie); !errors.Is(err, oauth.ErrTripUnknown) {
			t.Fatalf("%q: %v", bad, err)
		}
	}
	if _, err := s.Put(ctx, "short", newTrip()); err == nil {
		t.Fatal("a trip with a state of another shape")
	}
	// A state never made.
	if _, err := s.Consume(ctx, oauth.NewState(), cookie); !errors.Is(err, oauth.ErrTripUnknown) {
		t.Fatal(err)
	}
	// Another deployment's key opens nothing.
	other := &oauth.Trips{Entries: mem, Keys: keys("another"), Now: clock}
	if _, err := other.Consume(ctx, state, cookie); !errors.Is(err, oauth.ErrTripUnknown) {
		t.Fatal(err)
	}
	// After ten minutes, nothing, even with the cookie, and the entry left
	// for the storage to drop.
	late := &oauth.Trips{Entries: mem, Keys: keys("deployment"), Now: func() time.Time { return now.Add(10 * time.Minute) }}
	if _, err := late.Consume(ctx, state, cookie); !errors.Is(err, oauth.ErrTripUnknown) {
		t.Fatal(err)
	}
	// A key that cannot be derived, a store that fails.
	broken := &oauth.Trips{Entries: mem, Keys: failingKeys{}, Now: clock}
	if _, err := broken.Put(ctx, oauth.NewState(), newTrip()); err == nil {
		t.Fatal("put without a key")
	}
	if _, err := broken.Consume(ctx, state, cookie); err == nil || errors.Is(err, oauth.ErrTripUnknown) {
		t.Fatal(err)
	}
	down := &oauth.Trips{Entries: failingEntries{mem}, Keys: keys("deployment"), Now: clock}
	if _, err := down.Consume(ctx, state, cookie); err == nil || errors.Is(err, oauth.ErrTripUnknown) {
		t.Fatal(err)
	}
}

type failingKeys struct{}

func (failingKeys) Derive(context.Context, string) ([]byte, error) { return nil, errors.New("no root") }

type failingEntries struct{ store.Entries }

func (failingEntries) GetEntry(context.Context, string, string) (*store.Entry, error) {
	return nil, errors.New("down")
}

// barrier holds every GetEntry of the trip until n have read it, so both
// callbacks read the same version before either deletes it.
type barrier struct {
	store.Entries
	n    int
	mu   sync.Mutex
	in   int
	open chan struct{}
}

func (b *barrier) GetEntry(ctx context.Context, p, k string) (*store.Entry, error) {
	e, err := b.Entries.GetEntry(ctx, p, k)
	b.mu.Lock()
	b.in++
	if b.in == b.n {
		close(b.open)
	}
	b.mu.Unlock()
	<-b.open
	return e, err
}

// TestConcurrentCallbacksOneConsumer is T72's second half: two enclaves
// read the same trip at once, and exactly one consumes it.
func TestConcurrentCallbacksOneConsumer(t *testing.T) {
	for range 20 {
		mem := store.NewMemory()
		put := &oauth.Trips{Entries: mem, Keys: keys("deployment")}
		state := oauth.NewState()
		cookie, err := put.Put(context.Background(), state, newTrip())
		if err != nil {
			t.Fatal(err)
		}
		bar := &barrier{Entries: mem, n: 2, open: make(chan struct{})}
		var wg sync.WaitGroup
		results := make(chan error, 2)
		for range 2 {
			enclave := &oauth.Trips{Entries: bar, Keys: keys("deployment")}
			wg.Go(func() {
				_, err := enclave.Consume(context.Background(), state, cookie)
				results <- err
			})
		}
		wg.Wait()
		close(results)
		won, lost := 0, 0
		for err := range results {
			switch {
			case err == nil:
				won++
			case errors.Is(err, oauth.ErrTripUnknown):
				lost++
			default:
				t.Fatal(err)
			}
		}
		if won != 1 || lost != 1 {
			t.Fatalf("%d consumed, %d refused", won, lost)
		}
	}
}
