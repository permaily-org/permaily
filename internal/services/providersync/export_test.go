package providersync

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/store"
)

// PollNow runs one poll of mailbox at once, its schedule made due first,
// and answers the outcome its release wrote (tests only).
func (e *Engine) PollNow(ctx context.Context, mailbox string) providers.Outcome {
	se, err := e.readSchedule(ctx, mailbox)
	if err != nil {
		return ""
	}
	now := e.now()
	if se.s.NextDue.After(now) || se.s.Lease != nil {
		s := *se.s
		s.NextDue, s.Lease = now, nil
		if _, err := e.putSchedule(ctx, mailbox, &s, se.e.Version); err != nil {
			return ""
		}
		_ = e.putDue(ctx, mailbox, now)
	}
	due, err := e.cfg.Entries.GetEntry(ctx, DuePartition(now), mailbox)
	if err != nil {
		due = &store.Entry{Partition: DuePartition(now), Key: mailbox}
	}
	q := queued{mailbox: mailbox, account: "?" + mailbox, kind: se.s.Kind, due: *due}
	e.mu.Lock()
	e.ready.running[mailbox] = true
	e.ready.inFlight++
	e.mu.Unlock()
	domain := e.poll(ctx, q)
	e.mu.Lock()
	e.ready.done(q, domain)
	e.mu.Unlock()
	after, err := e.readSchedule(ctx, mailbox)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return providers.OutcomeEnded
		}
		return ""
	}
	return after.s.LastOutcome
}

// ScheduleOf is a mailbox's schedule as stored (tests only).
func (e *Engine) ScheduleOf(ctx context.Context, mailbox string) (*Schedule, error) {
	se, err := e.readSchedule(ctx, mailbox)
	if err != nil {
		return nil, err
	}
	return se.s, nil
}

// PutScheduleAt writes a mailbox's schedule over whatever is stored (tests
// only: a schedule put back, or made due).
func (e *Engine) PutScheduleAt(ctx context.Context, mailbox string, s *Schedule) error {
	se, err := e.readSchedule(ctx, mailbox)
	version := uint64(0)
	if err == nil {
		version = se.e.Version
	}
	_, err = e.putSchedule(ctx, mailbox, s, version)
	return err
}

// Name is this enclave's lease holder (tests only).
func (e *Engine) Name() string { return e.name }

// Started is when the engine started (tests only).
func (e *Engine) Started() time.Time { return e.started }

// Backoff is the wait after failures in a row (tests only).
func (e *Engine) BackoffFor(failures int, retryAfter time.Duration) (time.Duration, bool) {
	return e.backoff(failures, retryAfter)
}

// Jitter is a mailbox's share of PollJitter (tests only).
func Jitter(mailbox string) time.Duration { return jitter(mailbox) }

// ProjectBucket charges Gmail's project bucket (tests only).
func (e *Engine) Charge(ctx context.Context, kind string, mailbox string, cost int) error {
	switch kind {
	case "project":
		return charge(ctx, e.clock, float64(cost), e.budgets.project)
	case "import":
		return charge(ctx, e.clock, float64(cost), e.budgets.importBucket(mailbox))
	}
	return errors.New("no such bucket")
}

// TurnsFor runs the turnstile of a Graph step's two sides over pass and
// live requests and answers the order the sides took them (tests only).
func TurnsFor(pass, live int) []int {
	t := newTurns(pass > 0, live > 0)
	order := make(chan int, pass+live)
	done := make(chan struct{}, 2)
	run := func(side, n int) {
		defer func() { done <- struct{}{} }()
		defer t.leave(side)
		for range n {
			t.take(side)
			order <- side
			t.give(side)
		}
	}
	go run(sidePass, pass)
	go run(sideLive, live)
	<-done
	<-done
	close(order)
	var out []int
	for s := range order {
		out = append(out, s)
	}
	return out
}

// The sides of a Graph step's turns (tests only).
const (
	SidePass = sidePass
	SideLive = sideLive
)

// DropTokens forgets every access token this enclave holds (tests only).
func (e *Engine) DropTokens() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.tokens = map[string]heldToken{}
}

// MailboxBudget is a step's budget for a mailbox of kind (tests only).
func (e *Engine) MailboxBudget(mailbox string, kind contracts.MailboxKind, importing bool) providers.Budget {
	b := &stepBudget{e: e, kind: kind, id: mailbox}
	b.importMode(importing)
	return b
}

// LogCounts writes the hourly line now (tests only).
func (e *Engine) LogCounts() { e.logCounts() }

// PollQueued runs one poll of mailbox as a pass would, its schedule as
// stored: a lease another holds is kept (tests only).
func (e *Engine) PollQueued(ctx context.Context, mailbox string) {
	se, err := e.readSchedule(ctx, mailbox)
	if err != nil {
		return
	}
	q := queued{mailbox: mailbox, account: "?" + mailbox, kind: se.s.Kind, due: store.Entry{Partition: DuePartition(e.now()), Key: mailbox}}
	e.poll(ctx, q)
}

// HistoryOpen says whether a sync state with these counts still admits
// history, on the engine's clock (tests only).
func (e *Engine) HistoryOpen(s *SyncState) bool {
	st := &step{e: e, sync: s}
	return st.historyOpen()
}

// Remembered says whether this enclave keeps anything of a mailbox in its
// memory: its account, token, page sizes, walks, buckets or memos (tests
// only, G10).
func (e *Engine) Remembered(mailbox string) bool {
	e.mu.Lock()
	_, a := e.accounts[mailbox]
	_, tk := e.tokens[mailbox]
	_, wk := e.walks[mailbox]
	_, sn := e.seen[mailbox]
	l := false
	for k := range e.limits {
		l = l || strings.HasPrefix(k, mailbox)
	}
	e.mu.Unlock()
	e.budgets.mu.Lock()
	_, b := e.budgets.mailbox[mailbox]
	_, i := e.budgets.imports[mailbox]
	e.budgets.mu.Unlock()
	return a || tk || wk || sn || l || b || i
}

// Prune forgets the mailboxes this enclave has not polled for ForgetAfter
// (tests only).
func (e *Engine) Prune() { e.pruneIdle(e.now()) }

// KeepParent puts a message's parent in the enclave's memory as an earlier
// step's read before its body would (H7; tests only).
func (e *Engine) KeepParent(mailbox, id, parent string) {
	keepIn(e, &e.keptParents, mailbox+"\x00"+id, keptPlace{value: parent, at: e.now()})
}

// SetTallyPage sets the walk's page size (tests only): the simulation's
// lives hold few claims, and walk them a claim a page.
func SetTallyPage(n int) (restore func()) {
	old := tallyPage
	tallyPage = n
	return func() { tallyPage = old }
}
