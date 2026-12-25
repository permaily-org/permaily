package providersync

import (
	"context"
	"errors"
	"time"

	"github.com/permaily-org/permaily/internal/providers"
)

// Clock is the engine's time: the instant, timers that end a step at its
// deadline, and waits (a bucket's, a backoff's). The enclave runs on the
// system's clock (SystemClock); the tests play one, so that no interleaving
// rests on a sleep.
type Clock interface {
	Now() time.Time
	// AfterFunc calls f once d has passed, unless stop is called first; it
	// is what ends a step's context at its IngestDeadline.
	AfterFunc(d time.Duration, f func()) (stop func() bool)
	// Sleep waits d, or until ctx ends (its error then).
	Sleep(ctx context.Context, d time.Duration) error
}

// SystemClock is the system's clock.
type SystemClock struct{}

func (SystemClock) Now() time.Time { return time.Now() }

func (SystemClock) AfterFunc(d time.Duration, f func()) func() bool { return time.AfterFunc(d, f).Stop }

func (SystemClock) Sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// deadlineCtx is a context that ends at deadline on clock: what a step does
// runs under it (ADR 0042, "Steps"), and every store call is checked
// against it first (T196).
type deadlineCtx struct {
	context.Context
	clock    Clock
	deadline time.Time
}

// withDeadline is parent ended at deadline by clock, and its cancel.
func withDeadline(parent context.Context, clock Clock, deadline time.Time) (*deadlineCtx, context.CancelFunc) {
	// Each provider call made under it is bounded on the same clock
	// (providers.CallContext, R3).
	parent = providers.WithCallClock(parent, func(p context.Context, d time.Duration) (context.Context, context.CancelFunc) {
		return withDeadline(p, clock, clock.Now().Add(d))
	})
	ctx, cancel := context.WithCancelCause(parent)
	stop := clock.AfterFunc(deadline.Sub(clock.Now()), func() { cancel(context.DeadlineExceeded) })
	return &deadlineCtx{Context: ctx, clock: clock, deadline: deadline}, func() {
		stop()
		cancel(context.Canceled)
	}
}

// Err is the context's error, or DeadlineExceeded once the clock has passed
// the deadline, whether or not the timer has fired yet.
func (c *deadlineCtx) Err() error {
	if err := c.Context.Err(); err != nil {
		if cause := context.Cause(c.Context); errors.Is(cause, context.DeadlineExceeded) {
			return cause
		}
		return err
	}
	if !c.clock.Now().Before(c.deadline) {
		return context.DeadlineExceeded
	}
	return nil
}

// left is how much of the step is left on the clock.
func (c *deadlineCtx) left() time.Duration { return c.deadline.Sub(c.clock.Now()) }
