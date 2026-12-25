package providers

import (
	"context"
	"errors"
	"testing"
	"time"
)

// R3 (the fourth review of #310): a call's context is bounded at its
// timeout on the step's clock when the step gives one, on the wall clock
// otherwise.
func TestCallContext(t *testing.T) {
	asked := time.Duration(0)
	played := WithCallClock(context.Background(), func(p context.Context, d time.Duration) (context.Context, context.CancelFunc) {
		asked = d
		return context.WithCancel(p)
	})
	ctx, cancel := CallContext(played, CallTimeout)
	defer cancel()
	if asked != CallTimeout || ctx.Err() != nil {
		t.Fatalf("the step's clock was asked %v: %v", asked, ctx.Err())
	}
	wall, stop := CallContext(context.Background(), time.Nanosecond)
	defer stop()
	<-wall.Done()
	if !errors.Is(wall.Err(), context.DeadlineExceeded) {
		t.Fatalf("on the wall clock: %v", wall.Err())
	}
}
