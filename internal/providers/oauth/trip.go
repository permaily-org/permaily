package oauth

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/envelope"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/store"
)

// A trip to connect a mailbox (ADR 0042, "The trip", steps 1 and 3) is kept
// between its start and its callback in pending#mailconnect#<hex SHA-256 of
// its state>, one entry sealed with a key of the root secret and bound to
// where it is stored, for TripLife: the account, the session and its
// sign-out generation, the provider, the purpose, the history and the label,
// the PKCE verifier and the nonce, and the hash of the browser's cookie.
// Whoever reads the table learns nothing of it. Its callback can land on any
// enclave; it is consumed by DeleteEntryAt at the version read, so of two
// callbacks exactly one consumes it, and once consumed it is gone: a replay
// meets nothing (T72).

// The purposes of a trip.
const (
	PurposeConnect   = "connect"
	PurposeReconnect = "reconnect"
)

// tripPurpose names the key that seals trips; tripKey is the entry's key in
// its partition.
const (
	tripPurpose = "permaily mail connect trips v1"
	tripKey     = "trip"
)

// Keys derives a key of the root secret (keys.Root).
type Keys interface {
	Derive(ctx context.Context, purpose string) ([]byte, error)
}

// Trip is what a trip keeps.
type Trip struct {
	// Account, Session and SignOuts are the starting session's account, its
	// identifier and its sign-out generation: the standing read again
	// before the commit (accounts.Service.SessionOpen).
	Account  string `json:"account"`
	Session  string `json:"session"`
	SignOuts int    `json:"sign_outs"`
	// Provider is gmail or outlook.
	Provider contracts.MailboxKind `json:"provider"`
	// Purpose is PurposeConnect, or PurposeReconnect of Mailbox.
	Purpose string `json:"purpose"`
	Mailbox string `json:"mailbox,omitempty"`
	// HistoryDays and Label are a new mailbox's.
	HistoryDays int    `json:"history_days"`
	Label       string `json:"label"`
	// Verifier and Nonce are what Begin made, to check the answer with.
	Verifier string `json:"verifier"`
	Nonce    string `json:"nonce"`
	// Browser is the SHA-256 of the cookie the starting browser was given.
	Browser []byte    `json:"browser"`
	Made    time.Time `json:"made"`
	Expires time.Time `json:"expires"`
}

// Started is the part of the trip Exchange checks the answer with.
func (t *Trip) Started() Started { return Started{Verifier: t.Verifier, Nonce: t.Nonce} }

// Trips keeps trips in the store.
type Trips struct {
	Entries store.Entries
	Keys    Keys
	// Now is the clock (time.Now).
	Now func() time.Time
}

// The trip's refusals. None says more than which; the callback answers
// provider_failed for each.
var (
	// ErrTripUnknown: no trip of that state can be ended here: never made,
	// past its ten minutes, consumed, or not sealed for where it is.
	ErrTripUnknown = errors.New("oauth: no such trip")
	// ErrTripNotThisBrowser: the trip exists, and the callback came without
	// its cookie, or with another trip's: nothing is consumed.
	ErrTripNotThisBrowser = errors.New("oauth: the trip was started in another browser, or replaced")
)

func (s *Trips) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// partition is where the trip of state is kept.
func partition(state string) string {
	sum := sha256.Sum256([]byte(state))
	return "pending#mailconnect#" + hex.EncodeToString(sum[:])
}

func aad(partition string) []byte { return envelope.AAD("entry", partition, tripKey) }

func (s *Trips) key(ctx context.Context) ([]byte, error) {
	key, err := s.Keys.Derive(ctx, tripPurpose)
	if err != nil {
		return nil, fmt.Errorf("oauth: the key of trips: %w", err)
	}
	return key, nil
}

// Put keeps t for the trip of state, made now and ending TripLife later,
// and returns the value of the cookie that binds it to the browser: 32
// random bytes, whose hash the entry holds.
func (s *Trips) Put(ctx context.Context, state string, t Trip) (string, error) {
	if !ValidState(state) {
		return "", errors.New("oauth: a trip needs a state")
	}
	key, err := s.key(ctx)
	if err != nil {
		return "", err
	}
	cookie := random()
	sum := sha256.Sum256([]byte(cookie))
	now := s.now()
	t.Browser, t.Made, t.Expires = sum[:], now, now.Add(TripLife)
	raw, err := json.Marshal(t)
	if err != nil {
		return "", err
	}
	p := partition(state)
	e := &store.Entry{Partition: p, Key: tripKey, ExpiresAt: t.Expires, UpdatedAt: now}
	if e.Value, err = envelope.SealText(key, raw, aad(p)); err != nil {
		return "", err
	}
	if err := s.Entries.PutEntry(ctx, e); err != nil {
		return "", err
	}
	return cookie, nil
}

// Consume ends the trip of state for the browser holding cookie (ADR 0042,
// "The trip", step 3): the cookie is checked against the entry's hash
// first, so a callback without it, or with another trip's, consumes
// nothing (ErrTripNotThisBrowser) and that trip's entry expires
// unconsumed; then the entry is deleted at the version read, so one
// callback consumes it (ErrTripUnknown for the others).
func (s *Trips) Consume(ctx context.Context, state, cookie string) (*Trip, error) {
	if !ValidState(state) {
		return nil, ErrTripUnknown
	}
	p := partition(state)
	e, err := s.Entries.GetEntry(ctx, p, tripKey)
	if errors.Is(err, store.ErrNotFound) {
		return nil, ErrTripUnknown
	}
	if err != nil {
		return nil, err
	}
	key, err := s.key(ctx)
	if err != nil {
		return nil, err
	}
	var t Trip
	raw, err := envelope.OpenText(key, e.Value, aad(p))
	if err != nil || providers.UnmarshalStrict(raw, &t) != nil {
		return nil, ErrTripUnknown
	}
	if !t.Expires.After(s.now()) {
		return nil, ErrTripUnknown
	}
	sum := sha256.Sum256([]byte(cookie))
	if cookie == "" || subtle.ConstantTimeCompare(sum[:], t.Browser) != 1 {
		return nil, ErrTripNotThisBrowser
	}
	switch err := s.Entries.DeleteEntryAt(ctx, e); {
	case errors.Is(err, store.ErrConflict), errors.Is(err, store.ErrNotFound):
		return nil, ErrTripUnknown
	case err != nil:
		return nil, err
	}
	return &t, nil
}
