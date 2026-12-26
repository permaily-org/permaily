package providersync_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/permaily-org/permaily/internal/services/providersync"
	"github.com/permaily-org/permaily/internal/store"
)

// simStore is one store.Memory for the whole deployment, every call of an
// actor a yield (simSched), every write that landed logged for the oracle,
// and a write whose fate is "lost" made and then answered errSimLost.
type simStore struct {
	*store.Memory
	sched *simSched

	mu   sync.Mutex
	lost map[simLostKey]bool
	log  []simOp
}

type simLostKey struct {
	ctx            context.Context
	partition, key string
}

// simOp is one store call that reached the store.
type simOp struct {
	at             time.Time
	actor          string
	step           store.Step
	partition, key string
	err            error
}

func newSimStore(sched *simSched) *simStore {
	s := &simStore{Memory: store.NewMemory(), sched: sched, lost: map[simLostKey]bool{}}
	s.Now = time.Now
	s.Interrupt = s.interrupt
	return s
}

func isWrite(step store.Step) bool { return step != store.StepRead }

func (s *simStore) interrupt(ctx context.Context, step store.Step, partition, key string) error {
	if step == store.StepRead && strings.HasPrefix(partition, providersync.PartitionDue) {
		// The due index's minute reads (a deep pass lists 4,320) decide
		// only which polls a pass starts: they run in their actor's turn.
		return nil
	}
	f, err := s.sched.yield(ctx, "store", string(step)+" "+partition+" "+key, isWrite(step))
	if err != nil {
		return err
	}
	if f.err != nil {
		return f.err
	}
	if f.lost && isWrite(step) {
		s.mu.Lock()
		s.lost[simLostKey{ctx, partition, key}] = true
		s.mu.Unlock()
	}
	return nil
}

// done logs a call that reached the store and answers its error, errSimLost
// when its answer was to be lost.
func (s *simStore) done(ctx context.Context, step store.Step, partition, key string, err error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := simLostKey{ctx, partition, key}
	if s.lost[k] {
		delete(s.lost, k)
		if err == nil {
			err = errSimLost
		}
	}
	if actorOf(ctx) != "" && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		s.log = append(s.log, simOp{at: time.Now(), actor: actorOf(ctx), step: step, partition: partition, key: key, err: err})
	}
	return err
}

// takeLog answers the calls logged since the last take.
func (s *simStore) takeLog() []simOp {
	s.mu.Lock()
	defer s.mu.Unlock()
	l := s.log
	s.log = nil
	return l
}

func (s *simStore) PutEntry(ctx context.Context, e *store.Entry) error {
	return s.done(ctx, store.StepEntry, e.Partition, e.Key, s.Memory.PutEntry(ctx, e))
}

func (s *simStore) DeleteEntry(ctx context.Context, partition, key string) error {
	return s.done(ctx, store.StepDeleteEntry, partition, key, s.Memory.DeleteEntry(ctx, partition, key))
}

func (s *simStore) DeleteEntryAt(ctx context.Context, e *store.Entry) error {
	return s.done(ctx, store.StepDeleteEntry, e.Partition, e.Key, s.Memory.DeleteEntryAt(ctx, e))
}

func (s *simStore) PutMessage(ctx context.Context, m *store.Message, raw []byte) error {
	return s.done(ctx, store.StepItem, "mailbox#"+m.MailboxID, "msg#"+m.ID, s.Memory.PutMessage(ctx, m, raw))
}

func (s *simStore) PutRaw(ctx context.Context, m *store.Message, raw []byte) error {
	return s.done(ctx, store.StepRaw, "mailbox#"+m.MailboxID, "msg#"+m.ID, s.Memory.PutRaw(ctx, m, raw))
}

func (s *simStore) PutItem(ctx context.Context, m *store.Message) error {
	return s.done(ctx, store.StepItem, "mailbox#"+m.MailboxID, "msg#"+m.ID, s.Memory.PutItem(ctx, m))
}

func (s *simStore) DeleteMessage(ctx context.Context, mailboxID, id string) error {
	return s.done(ctx, store.StepDeleteItem, "mailbox#"+mailboxID, "msg#"+id, s.Memory.DeleteMessage(ctx, mailboxID, id))
}

var (
	_ store.Entries      = (*simStore)(nil)
	_ store.Store        = (*simStore)(nil)
	_ store.MessageParts = (*simStore)(nil)
)
