// Package providersynctest is the poller's test store (ADR 0042, pull
// request 0): one store.Memory that two services share as "two enclaves",
// with a controllable interleaving (Cut), a log of every call, a count of
// the calls made after their context ended, and values no write may hold.
// Pull request 7's tests of the engine run on it ("Tests": "Two enclaves"
// and "stopped-worker replay"). Tests only (depguard no-fakes-in-production).
package providersynctest

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/store"
)

// Match names the store calls a Cut stops: by step, partition and key
// prefix, each empty for any, and which of the matching calls
// (Nth, from 1; zero is the first).
type Match struct {
	Step      store.Step
	Partition string
	KeyPrefix string
	Nth       int
}

func (m Match) matches(step store.Step, partition, key string) bool {
	return (m.Step == "" || m.Step == step) && (m.Partition == "" || m.Partition == partition) && strings.HasPrefix(key, m.KeyPrefix)
}

// Cut is one call stopped before it reaches the store: a worker paused at a
// named write, resumed, failed, or answered ambiguously after the other
// worker acted.
type Cut struct {
	match   Match
	seen    int
	fired   bool
	reached chan struct{}
	resume  chan resumption
}

type resumption struct {
	err       error
	ambiguous bool
}

// Reached is closed when the call arrives and waits.
func (c *Cut) Reached() <-chan struct{} { return c.reached }

// WaitFor is how long Wait waits for a call.
var WaitFor = 10 * time.Second

// Wait waits for the call to arrive, at most WaitFor, and fails the test
// when it does not.
func (c *Cut) Wait(tb testing.TB) {
	tb.Helper()
	select {
	case <-c.reached:
	case <-time.After(WaitFor):
		tb.Fatalf("providersynctest: no call matched %+v", c.match)
	}
}

// Release lets the call go on.
func (c *Cut) Release() { c.resume <- resumption{} }

// Fail fails the call with err; nothing of it is done.
func (c *Cut) Fail(err error) { c.resume <- resumption{err: err} }

// Ambiguous does the call, then answers err, as a write that was made and
// whose answer was lost (PutEntry, DeleteEntry, DeleteEntryAt, PutRaw,
// PutItem and PutMessage; any other call fails with err and does
// nothing).
func (c *Cut) Ambiguous(err error) { c.resume <- resumption{err: err, ambiguous: true} }

// Op is one call the store was asked, as Interrupt names it.
type Op struct {
	Step      store.Step
	Partition string
	Key       string
	// Late: the call's context had ended when it was made (GetEntry,
	// ListEntries, PutEntry, DeleteEntry, DeleteEntryAt, PutRaw, PutItem,
	// PutMessage). A step
	// checks its context before each store call (T196), so the engine
	// makes none; the call reaches nothing.
	Late bool
}

// Store is a store.Memory with cuts, a log and forbidden values. Its
// Interrupt is its own: set Now, PageItems and the rest as on Memory.
type Store struct {
	*store.Memory
	tb testing.TB

	mu        sync.Mutex
	cuts      []*Cut
	ops       []Op
	forbidden [][]byte
	ambiguous map[string]error
}

// NewStore is an empty store whose calls tb's test can cut.
func NewStore(tb testing.TB) *Store {
	s := &Store{Memory: store.NewMemory(), tb: tb, ambiguous: map[string]error{}}
	s.Interrupt = s.interrupt
	return s
}

// Cut stops the call m names, once.
func (s *Store) Cut(m Match) *Cut {
	if m.Nth == 0 {
		m.Nth = 1
	}
	c := &Cut{match: m, reached: make(chan struct{}), resume: make(chan resumption, 1)}
	s.mu.Lock()
	s.cuts = append(s.cuts, c)
	s.mu.Unlock()
	return c
}

// Forbid makes every later write that holds one of values, in its key or
// its value, fail the test: an access token, a refresh token, an app
// password, an address.
func (s *Store) Forbid(values ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, v := range values {
		s.forbidden = append(s.forbidden, []byte(v))
	}
}

// Ops is every call so far, in order.
func (s *Store) Ops() []Op {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Op(nil), s.ops...)
}

// Late counts the calls made after their context ended.
func (s *Store) Late() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, o := range s.ops {
		if o.Late {
			n++
		}
	}
	return n
}

// Count counts the calls of step on keys of partition starting with
// prefix: Count(store.StepDeleteEntry, p, "sync") is how often the sync
// entry was asked to be deleted (T195).
func (s *Store) Count(step store.Step, partition, prefix string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, o := range s.ops {
		if o.Step == step && o.Partition == partition && strings.HasPrefix(o.Key, prefix) {
			n++
		}
	}
	return n
}

func (s *Store) interrupt(ctx context.Context, step store.Step, partition, key string) error {
	s.mu.Lock()
	s.ops = append(s.ops, Op{Step: step, Partition: partition, Key: key})
	var cut *Cut
	for _, c := range s.cuts {
		if !c.fired && c.match.matches(step, partition, key) {
			c.seen++
			if c.seen == c.match.Nth {
				c.fired, cut = true, c
				break
			}
		}
	}
	s.mu.Unlock()
	if cut == nil {
		return nil
	}
	close(cut.reached)
	r := <-cut.resume
	if r.ambiguous {
		s.mu.Lock()
		s.ambiguous[partition+"\x00"+key] = r.err
		s.mu.Unlock()
		return nil
	}
	return r.err
}

// answer is a write's answer: an ambiguous cut's error when one stopped it,
// after the write was made.
func (s *Store) answer(partition, key string, err error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if amb, ok := s.ambiguous[partition+"\x00"+key]; ok {
		delete(s.ambiguous, partition+"\x00"+key)
		if err == nil {
			return amb
		}
	}
	return err
}

func (s *Store) check(partition, key string, value []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, f := range s.forbidden {
		if bytes.Contains(value, f) || strings.Contains(partition+key, string(f)) {
			s.tb.Errorf("providersynctest: a write to %s/%s holds a forbidden value", partition, key)
		}
	}
}

// held is the context a call made before its context ended reaches the
// memory under: one whose end does not cut it short. A call a cut holds
// stays held until the test releases it, whatever the clock does meanwhile,
// and a write released after its step's deadline lands, as a request sent
// before it would (a call made after the deadline never reaches it: late).
// Without it, store.Memory answers a held call at its context's end, and
// the held worker runs on beside the test's next moves: a played world
// that is not the same run every time.
func held(ctx context.Context) context.Context { return context.WithoutCancel(ctx) }

// late logs a call whose context has ended and answers its error; such a
// call reaches nothing.
func (s *Store) late(ctx context.Context, step store.Step, partition, key string) error {
	err := ctx.Err()
	if err != nil {
		s.mu.Lock()
		s.ops = append(s.ops, Op{Step: step, Partition: partition, Key: key, Late: true})
		s.mu.Unlock()
	}
	return err
}

// GetEntry reads an entry.
func (s *Store) GetEntry(ctx context.Context, partition, key string) (*store.Entry, error) {
	if err := s.late(ctx, store.StepRead, partition, key); err != nil {
		return nil, err
	}
	return s.Memory.GetEntry(held(ctx), partition, key)
}

// ListEntries lists entries.
func (s *Store) ListEntries(ctx context.Context, partition, prefix, after string, limit int) ([]store.Entry, error) {
	if err := s.late(ctx, store.StepRead, partition, prefix); err != nil {
		return nil, err
	}
	return s.Memory.ListEntries(held(ctx), partition, prefix, after, limit)
}

// PutEntry checks e for forbidden values, then writes it.
func (s *Store) PutEntry(ctx context.Context, e *store.Entry) error {
	if err := s.late(ctx, store.StepEntry, e.Partition, e.Key); err != nil {
		return err
	}
	s.check(e.Partition, e.Key, e.Value)
	return s.answer(e.Partition, e.Key, s.Memory.PutEntry(held(ctx), e))
}

// DeleteEntry deletes an entry.
func (s *Store) DeleteEntry(ctx context.Context, partition, key string) error {
	if err := s.late(ctx, store.StepDeleteEntry, partition, key); err != nil {
		return err
	}
	return s.answer(partition, key, s.Memory.DeleteEntry(held(ctx), partition, key))
}

// DeleteEntryAt deletes an entry as it was read.
func (s *Store) DeleteEntryAt(ctx context.Context, e *store.Entry) error {
	if err := s.late(ctx, store.StepDeleteEntry, e.Partition, e.Key); err != nil {
		return err
	}
	return s.answer(e.Partition, e.Key, s.Memory.DeleteEntryAt(held(ctx), e))
}

// PutMessage checks the message's item and raw object for forbidden values,
// then writes them.
func (s *Store) PutMessage(ctx context.Context, m *store.Message, raw []byte) error {
	if err := s.late(ctx, store.StepItem, "mailbox#"+m.MailboxID, "msg#"+m.ID); err != nil {
		return err
	}
	s.check("mailbox#"+m.MailboxID, "msg#"+m.ID, append(append([]byte(nil), m.Meta...), raw...))
	return s.answer("mailbox#"+m.MailboxID, "msg#"+m.ID, s.Memory.PutMessage(held(ctx), m, raw))
}

// PutRaw checks the raw object and the item's meta for forbidden values,
// then writes the raw object: the first of a message's two parts, which
// inbox.Writer writes on its own.
func (s *Store) PutRaw(ctx context.Context, m *store.Message, raw []byte) error {
	if err := s.late(ctx, store.StepRaw, "mailbox#"+m.MailboxID, "msg#"+m.ID); err != nil {
		return err
	}
	s.check("mailbox#"+m.MailboxID, "msg#"+m.ID, append(append([]byte(nil), m.Meta...), raw...))
	return s.answer("mailbox#"+m.MailboxID, "msg#"+m.ID, s.Memory.PutRaw(held(ctx), m, raw))
}

// PutItem checks the item's meta for forbidden values, then writes it: the
// part that makes a message visible.
func (s *Store) PutItem(ctx context.Context, m *store.Message) error {
	if err := s.late(ctx, store.StepItem, "mailbox#"+m.MailboxID, "msg#"+m.ID); err != nil {
		return err
	}
	s.check("mailbox#"+m.MailboxID, "msg#"+m.ID, m.Meta)
	return s.answer("mailbox#"+m.MailboxID, "msg#"+m.ID, s.Memory.PutItem(held(ctx), m))
}

// ErrCut is an error a test fails a cut call with, when any will do.
var ErrCut = errors.New("providersynctest: the call was cut")

var (
	_ store.Entries      = (*Store)(nil)
	_ store.Store        = (*Store)(nil)
	_ store.MessageParts = (*Store)(nil)
)
