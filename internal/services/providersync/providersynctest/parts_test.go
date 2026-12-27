package providersynctest

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/inbox"
	"github.com/permaily-org/permaily/internal/store"
)

func writer(s *Store) *inbox.Writer {
	return &inbox.Writer{Entries: s, Parts: s, Now: time.Now, SeenFor: 7 * 24 * time.Hour, ClaimStale: 2 * time.Minute}
}

func box() inbox.Box {
	return inbox.Box{MailboxID: "mbx_a", Key: bytes.Repeat([]byte{7}, 32)}
}

var raw = []byte("From: a@example.org\r\nTo: b@example.org\r\nSubject: hi\r\n\r\nhello\r\n")

// Review of #294, finding 7: the import writes through PutRaw and PutItem,
// so a cut answered ambiguously there makes the write and then fails the
// writer, through the real inbox.Writer.
func TestAnAmbiguousPartFailsTheWriterAfterItsWrite(t *testing.T) {
	ctx := context.Background()
	for _, step := range []store.Step{store.StepRaw, store.StepItem} {
		s := NewStore(t)
		w := writer(s)
		c, err := w.Claim(ctx, box(), "seen1", 30)
		if err != nil {
			t.Fatal(err)
		}
		cut := s.Cut(Match{Step: step, Partition: "mailbox#mbx_a"})
		done := make(chan error)
		p := inbox.Parse(ctx, raw)
		go func() { done <- w.Store(ctx, box(), c, &p, raw, nil) }()
		cut.Wait(t)
		cut.Ambiguous(ErrCut)
		if err := <-done; !errors.Is(err, ErrCut) {
			t.Fatalf("%s: the writer answered %v", step, err)
		}
		switch step {
		case store.StepRaw:
			if _, err := s.ReadRaw(ctx, "mbx_a", c.Seen.Message, 1<<20); err != nil {
				t.Fatalf("the raw object was not written: %v", err)
			}
		case store.StepItem:
			if _, err := s.Item(ctx, "mbx_a", c.Seen.Message); err != nil {
				t.Fatalf("the item was not written: %v", err)
			}
		}
	}
}

// A part written after its context ended is counted late and reaches
// nothing; a part that holds a forbidden value fails the test.
func TestPartsAreLateAndForbiddenAsEntriesAre(t *testing.T) {
	ctx := context.Background()
	s := NewStore(t)
	w := writer(s)
	c, err := w.Claim(ctx, box(), "seen1", 30)
	if err != nil {
		t.Fatal(err)
	}
	ended, cancel := context.WithCancel(ctx)
	cancel()
	p := inbox.Parse(ctx, raw)
	// The writer makes no call under an ended context (T196); the store
	// counts one made anyway as late, and it reaches nothing.
	if err := w.Store(ended, box(), c, &p, raw, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("a late store: %v", err)
	}
	if s.Late() != 0 || s.Count(store.StepRaw, "mailbox#mbx_a", "msg#") != 0 {
		t.Fatalf("%+v", s.Ops())
	}
	if err := s.PutRaw(ended, &store.Message{MailboxID: "mbx_a", ID: c.Seen.Message}, raw); !errors.Is(err, context.Canceled) || s.Late() != 1 {
		t.Fatalf("a late raw: %v", err)
	}
	if _, err := s.ReadRaw(ctx, "mbx_a", c.Seen.Message, 1<<20); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("a late part was written")
	}
	if err := s.PutItem(ended, &store.Message{MailboxID: "mbx_a", ID: "m2"}); !errors.Is(err, context.Canceled) || s.Late() != 2 {
		t.Fatal("a late item")
	}

	r := &recorder{TB: t}
	f := NewStore(r)
	f.Forbid("ya29.secret-token")
	m := &store.Message{MailboxID: "mbx_a", ID: "m1", Meta: []byte("meta"), ReceivedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour)}
	_ = f.PutRaw(ctx, m, []byte("raw ya29.secret-token"))
	m2 := *m
	m2.ID, m2.Meta = "m2", []byte("ya29.secret-token")
	_ = f.PutItem(ctx, &m2)
	_ = f.PutRaw(ctx, &store.Message{MailboxID: "mbx_a", ID: "m3"}, []byte("clean"))
	if r.failed != 2 {
		t.Fatalf("%d failures", r.failed)
	}
}
