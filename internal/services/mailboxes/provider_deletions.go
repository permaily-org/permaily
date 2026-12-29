package mailboxes

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/permaily-org/permaily/internal/envelope"
	"github.com/permaily-org/permaily/internal/inbox"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/store"
)

// A reservation can precede the deleting write by up to IngestDeadline.
// Keep the whole oldest minute and allow for the two clocks' difference
// before freeing it. The limit applies to commits, even across a restart
// or a change of poller (ADR 0045).
const (
	deletionsPerHour = 300
	deletionMinutes  = int((time.Hour+IngestDeadline+ClockSkew)/time.Minute) + 1
)

// Used[0] counts reservations in Minute (UTC), Used[1] the minute before,
// and so on. The window only moves forward, even on a slower clock.
type deletionWindow struct {
	V      int      `json:"v"`
	Minute int64    `json:"minute"`
	Used   []uint16 `json:"used"`
}

func newDeletionWindow(now time.Time) deletionWindow {
	return deletionWindow{V: 1, Minute: now.Unix() / 60, Used: make([]uint16, deletionMinutes)}
}

func (w *deletionWindow) total() int {
	n := 0
	for _, count := range w.Used {
		n += int(count)
	}
	return n
}

func (w *deletionWindow) reserve(now time.Time) bool {
	if minute := now.Unix() / 60; minute > w.Minute {
		n := min(minute-w.Minute, int64(deletionMinutes))
		copy(w.Used[n:], w.Used)
		clear(w.Used[:n])
		w.Minute = minute
	}
	if w.total() >= deletionsPerHour {
		return false
	}
	w.Used[0]++
	return true
}

func deletionAAD(id string, version uint64) []byte {
	return envelope.AAD("mailbox-deletions", id, KeyDeletions, strconv.FormatUint(version, 10))
}

func (w *deletionWindow) open(b ProviderBox, e *store.Entry) bool {
	if len(e.Value) > 1024 || !e.ExpiresAt.IsZero() || e.Version == 0 {
		return false
	}
	plain, err := envelope.OpenText(b.Box.Key, e.Value, deletionAAD(b.Box.MailboxID, e.Version))
	return err == nil && providers.UnmarshalStrict(plain, w) == nil && w.V == 1 &&
		w.Minute > 0 && len(w.Used) == deletionMinutes && w.total() <= deletionsPerHour
}

func (s *Service) putDeletions(ctx context.Context, b ProviderBox, w deletionWindow, version uint64) error {
	plain, err := json.Marshal(w)
	if err != nil {
		return err
	}
	sealed, err := envelope.SealText(b.Box.Key, plain, deletionAAD(b.Box.MailboxID, version+1))
	if err != nil {
		return err
	}
	if err := s.inStep(ctx, b); err != nil {
		return err
	}
	return s.cfg.Storage.PutEntry(ctx, &store.Entry{
		Partition: inbox.Partition(b.Box.MailboxID), Key: KeyDeletions,
		Version: version, Value: sealed, UpdatedAt: s.now(),
	})
}

// reserveDeletion spends before the claim write. A cut or a lost race on
// the claim can waste a slot, never spend one twice. Only provisioning can
// start empty. A missing or unreadable window is replaced full and ages
// out normally, so losing the entry cannot grant a second allowance.
func (s *Service) reserveDeletion(ctx context.Context, b ProviderBox) error {
	for range 2 {
		if err := s.inStep(ctx, b); err != nil {
			return err
		}
		e, err := s.cfg.Storage.GetEntry(ctx, inbox.Partition(b.Box.MailboxID), KeyDeletions)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		var version uint64
		var w deletionWindow
		if err == nil {
			version = e.Version
		}
		recovering := err != nil || !w.open(b, e)
		now := s.now()
		if recovering {
			w = newDeletionWindow(now)
			w.Used[0] = deletionsPerHour
		} else if !w.reserve(now) {
			return ErrDeletionLimited
		}
		err = s.putDeletions(ctx, b, w, version)
		if errors.Is(err, store.ErrConflict) || errors.Is(err, store.ErrExists) {
			continue
		}
		if err != nil {
			return err
		}
		if recovering {
			return ErrDeletionLimited
		}
		return nil
	}
	return ErrDeletionLimited
}
