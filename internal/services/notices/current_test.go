package notices_test

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/services/notices"
	"github.com/permaily-org/permaily/internal/services/notices/noticestest"
)

// reauthAt is a KindMailboxNeedsReauth at now.
func reauthAt(now time.Time) notices.Notice {
	const mailbox, brk = "mbx_aaaaaaaaaaaaaaaaaaaaaaaaaa", "0123456789abcdef0123456789abcdef"
	return notices.Notice{
		Account: "acc_ana", Kind: notices.KindMailboxNeedsReauth, Key: notices.ReauthKey("acc_ana", mailbox, brk), At: now,
		Facts: notices.Facts{Provider: contracts.MailboxGmail, Reason: notices.ReauthBroken, Mailbox: mailbox, Break: brk},
	}
}

// ADR 0042, "Notices by mail": right before a needs-reauth notice is
// delivered the queue asks Current whether its grant is still broken by the
// same break: false skips it, never sent; an error is tried again; without
// a Current it is refused, never sent unchecked. Other kinds are not asked.
func TestTheReauthNoticeIsCheckedAtSend(t *testing.T) {
	for _, c := range []struct {
		name    string
		current func(context.Context, notices.Notice) (bool, error)
		sent    int
		check   func(t *testing.T, q *notices.Service)
	}{
		{"no check", nil, 0, func(t *testing.T, q *notices.Service) {
			if q.Status().Refused != 1 {
				t.Fatalf("status %+v", q.Status())
			}
		}},
		{"mended", func(context.Context, notices.Notice) (bool, error) { return false, nil }, 0, func(t *testing.T, q *notices.Service) {
			if q.Status().Skipped != 1 {
				t.Fatalf("status %+v", q.Status())
			}
		}},
		{"still broken", func(context.Context, notices.Notice) (bool, error) { return true, nil }, 1, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newWorld(t)
			d := &noticestest.Recorder{}
			q, err := notices.New(notices.Config{Entries: w.entries, Keys: w.keys, Deliverer: d, Now: w.clock.Now, Current: c.current, Log: slog.New(slog.DiscardHandler)})
			must(t, err)
			notices.Play(q, nil)
			t.Cleanup(func() { stop(q) })
			must(t, q.Enqueue(ctx, reauthAt(w.clock.Now())))
			must(t, notices.Wait(ctx, q))
			if d.Tries() != c.sent {
				t.Fatalf("%d sent, want %d", d.Tries(), c.sent)
			}
			if c.check != nil {
				c.check(t, q)
			}
		})
	}
	t.Run("an error is tried again", func(t *testing.T) {
		w := newWorld(t)
		d := &noticestest.Recorder{}
		var fail atomic.Bool
		fail.Store(true)
		current := func(context.Context, notices.Notice) (bool, error) {
			if fail.Load() {
				return false, errors.New("the grant could not be read")
			}
			return true, nil
		}
		q, err := notices.New(notices.Config{Entries: w.entries, Keys: w.keys, Deliverer: d, Now: w.clock.Now, Current: current, Log: slog.New(slog.DiscardHandler)})
		must(t, err)
		notices.Play(q, nil)
		t.Cleanup(func() { stop(q) })
		must(t, q.Enqueue(ctx, reauthAt(w.clock.Now())))
		// Another kind is not asked.
		must(t, q.Enqueue(ctx, noticestest.Sample("rcp_2")))
		must(t, notices.Wait(ctx, q))
		if d.Tries() != 1 || q.Status().Failed != 1 {
			t.Fatalf("%d sent, status %+v", d.Tries(), q.Status())
		}
		fail.Store(false)
		w.clock.Advance(notices.Backoff(1))
		must(t, notices.Pass(ctx, q))
		if d.Tries() != 2 {
			t.Fatalf("%d sent after the retry", d.Tries())
		}
	})
}
