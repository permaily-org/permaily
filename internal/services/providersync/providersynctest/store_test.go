package providersynctest

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/store"
)

type recorder struct {
	testing.TB
	mu     sync.Mutex
	failed int
}

func (r *recorder) Errorf(string, ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.failed++
}

const part = "mailbox#mbx_a"

// Two writers of one entry, the first stopped at its write while the
// second writes: the first, released, conflicts; a cut answered
// ambiguously wrote; a failed one wrote nothing.
func TestACutStopsAWriterWhileTheOtherWrites(t *testing.T) {
	ctx := context.Background()
	s := NewStore(t)
	if err := s.PutEntry(ctx, &store.Entry{Partition: part, Key: "sync", Value: []byte("v1")}); err != nil {
		t.Fatal(err)
	}
	a, _ := s.GetEntry(ctx, part, "sync")
	b, _ := s.GetEntry(ctx, part, "sync")
	cut := s.Cut(Match{Step: store.StepEntry, Partition: part, KeyPrefix: "sync"})
	done := make(chan error)
	go func() { a.Value = []byte("a"); done <- s.PutEntry(ctx, a) }()
	cut.Wait(t)
	b.Value = []byte("b")
	if err := s.PutEntry(ctx, b); err != nil {
		t.Fatalf("the other writer: %v", err)
	}
	cut.Release()
	if err := <-done; !errors.Is(err, store.ErrConflict) {
		t.Fatalf("the stopped writer: %v", err)
	}

	amb := s.Cut(Match{Step: store.StepEntry, KeyPrefix: "seen#p"})
	go func() { done <- s.PutEntry(ctx, &store.Entry{Partition: part, Key: "seen#p1", Value: []byte("x")}) }()
	amb.Wait(t)
	amb.Ambiguous(ErrCut)
	if err := <-done; !errors.Is(err, ErrCut) {
		t.Fatalf("ambiguous: %v", err)
	}
	if e, err := s.GetEntry(ctx, part, "seen#p1"); err != nil || string(e.Value) != "x" {
		t.Fatal("an ambiguous write was not made")
	}

	fail := s.Cut(Match{Step: store.StepEntry, KeyPrefix: "seen#p2"})
	go func() { done <- s.PutEntry(ctx, &store.Entry{Partition: part, Key: "seen#p2", Value: []byte("y")}) }()
	fail.Wait(t)
	fail.Fail(ErrCut)
	if err := <-done; !errors.Is(err, ErrCut) {
		t.Fatal(err)
	}
	if _, err := s.GetEntry(ctx, part, "seen#p2"); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("a failed write was made")
	}

	// The second deletion of away# entries, and an ambiguous one.
	second := s.Cut(Match{Step: store.StepDeleteEntry, KeyPrefix: "away#", Nth: 2})
	_ = s.PutEntry(ctx, &store.Entry{Partition: part, Key: "away#1", Value: []byte("1")})
	_ = s.PutEntry(ctx, &store.Entry{Partition: part, Key: "away#2", Value: []byte("2")})
	if err := s.DeleteEntry(ctx, part, "away#1"); err != nil {
		t.Fatal(err)
	}
	e2, _ := s.GetEntry(ctx, part, "away#2")
	go func() { done <- s.DeleteEntryAt(ctx, e2) }()
	second.Wait(t)
	second.Ambiguous(ErrCut)
	if err := <-done; !errors.Is(err, ErrCut) {
		t.Fatal(err)
	}
	if _, err := s.GetEntry(ctx, part, "away#2"); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("an ambiguous delete was not made")
	}
	if s.Count(store.StepDeleteEntry, part, "away#") != 2 || s.Count(store.StepDeleteEntry, part, "sync") != 0 {
		t.Fatalf("%+v", s.Ops())
	}
	// A cut that waits for nothing: the other calls go on.
	never := s.Cut(Match{Partition: "nowhere"})
	if _, err := s.GetEntry(ctx, part, "sync"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-never.Reached():
		t.Fatal("reached")
	default:
	}
}

// A call made after its context ended is counted, and does nothing.
func TestALateCallIsCounted(t *testing.T) {
	s := NewStore(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := s.PutEntry(ctx, &store.Entry{Partition: part, Key: "sync", Value: []byte("v")}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	_, _ = s.GetEntry(ctx, part, "sync")
	_, _ = s.ListEntries(ctx, part, "fold#", "", 10)
	_ = s.DeleteEntry(ctx, part, "sync")
	_ = s.DeleteEntryAt(ctx, &store.Entry{Partition: part, Key: "sync"})
	_ = s.PutMessage(ctx, &store.Message{MailboxID: "mbx_a", ID: "m1"}, nil)
	if s.Late() != 6 || len(s.Ops()) != 6 {
		t.Fatalf("%+v", s.Ops())
	}
	if _, err := s.GetEntry(context.Background(), part, "sync"); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("a late write was made")
	}
	if es, err := s.ListEntries(context.Background(), part, "", "", 10); err != nil || len(es) != 0 {
		t.Fatal("a late call wrote")
	}
}

// A forbidden value in an entry's value, its key, or a message fails the
// test.
func TestForbiddenValuesFailTheTest(t *testing.T) {
	ctx := context.Background()
	r := &recorder{TB: t}
	s := NewStore(r)
	s.Forbid("ya29.secret-token")
	_ = s.PutEntry(ctx, &store.Entry{Partition: part, Key: "grant", Value: []byte(`{"access_token":"ya29.secret-token"}`)})
	_ = s.PutEntry(ctx, &store.Entry{Partition: part, Key: "seen#ya29.secret-token", Value: []byte("x")})
	_ = s.PutMessage(ctx, &store.Message{MailboxID: "mbx_a", ID: "m1", Meta: []byte("meta")}, []byte("ya29.secret-token"))
	_ = s.PutEntry(ctx, &store.Entry{Partition: part, Key: "sync", Value: []byte("sealed")})
	if r.failed != 3 {
		t.Fatalf("%d failures", r.failed)
	}
	if err := s.DeleteEntry(ctx, part, "nothing"); !errors.Is(err, store.ErrNotFound) {
		t.Fatal(err)
	}
}

// Wait fails the test when no call comes.
func TestWaitWithoutACall(t *testing.T) {
	defer func(w time.Duration) { WaitFor = w }(WaitFor)
	WaitFor = 10 * time.Millisecond
	r := &fatalRecorder{TB: t}
	c := NewStore(t).Cut(Match{Partition: "nowhere"})
	done := make(chan struct{})
	go func() { defer close(done); c.Wait(r) }()
	<-done
	if !r.fatal {
		t.Fatal("Wait returned")
	}
}

type fatalRecorder struct {
	testing.TB
	fatal bool
}

func (r *fatalRecorder) Helper() {}

func (r *fatalRecorder) Fatalf(string, ...any) {
	r.fatal = true
	// As testing's FailNow, end the goroutine.
	runtime.Goexit()
}
