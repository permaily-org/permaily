package providers

import (
	"context"
	"testing"
	"time"
)

// A call's context tells its own bound from its caller's end: by its cause
// once ended, by the deadlines before (the sixth review's U1).
func TestACallsOwnBound(t *testing.T) {
	// Its own bound first: ended with ErrTimeout as its cause.
	cctx, cancel := CallContext(context.Background(), time.Millisecond)
	defer cancel()
	if !OwnBound(context.Background(), cctx) {
		t.Fatal("a call with no caller's deadline: not its own bound")
	}
	<-cctx.Done()
	if !TimedOut(cctx) || !OwnBound(context.Background(), cctx) {
		t.Fatal("a call past its own bound: not timed out")
	}
	// Its caller's deadline first: the caller's end, before and after.
	parent, pcancel := context.WithTimeout(context.Background(), time.Millisecond)
	defer pcancel()
	cctx2, cancel2 := CallContext(parent, time.Hour)
	defer cancel2()
	if OwnBound(parent, cctx2) {
		t.Fatal("a caller's earlier deadline taken for the call's own bound")
	}
	<-cctx2.Done()
	if TimedOut(cctx2) || OwnBound(parent, cctx2) {
		t.Fatal("a caller's end taken for the call's own bound")
	}
	// A caller's later deadline: the call's own bound, before it ends.
	later, lcancel := context.WithTimeout(context.Background(), time.Hour)
	defer lcancel()
	cctx3, cancel3 := CallContext(later, time.Minute)
	defer cancel3()
	if !OwnBound(later, cctx3) {
		t.Fatal("a call's earlier bound not its own")
	}
	// A call's context of a step's clock with no deadline of its own: only
	// its cause decides.
	clocked := WithCallClock(context.Background(), func(p context.Context, d time.Duration) (context.Context, context.CancelFunc) {
		return context.WithCancel(p)
	})
	cctx4, cancel4 := CallContext(clocked, time.Minute)
	if OwnBound(clocked, cctx4) {
		t.Fatal("a call with no deadline taken for its own bound")
	}
	cancel4()
}
