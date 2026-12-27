package providersync

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
)

// bucket is one per-enclave budget (ADR 0042, "Cold starts and calls outside
// a poll", G16, H12): it starts empty when its enclave starts, fills at its
// rate and holds at most cap, so it spends at most cap + rate·W in any
// window W, however long it was idle and however the enclave restarts.
type bucket struct {
	clock Clock
	rate  float64 // per second
	cap   float64

	mu     sync.Mutex
	tokens float64
	last   time.Time
}

func newBucket(clock Clock, started time.Time, perSecond, capacity float64) *bucket {
	return &bucket{clock: clock, rate: perSecond, cap: capacity, last: started}
}

// errCostPastCap is a call whose cost no bucket of its kind could ever hold.
var errCostPastCap = errors.New("providersync: a call costs more than its bucket holds")

func (b *bucket) refill(now time.Time) {
	if now.After(b.last) {
		// float64(x*y): the Go spec forbids fusing a product into the sum
		// across an explicit conversion, so arm64 (which fuses x*y+z) and
		// amd64 round alike and a seed plays one life on both (the ninth
		// review: Outlook 53661 woke 1 ns apart on the two).
		b.tokens = min(b.cap, b.tokens+float64(b.rate*now.Sub(b.last).Seconds()))
		b.last = now
	}
}

// take spends cost now when the bucket holds it, or says how long until it
// will.
func (b *bucket) take(cost float64) (time.Duration, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.refill(b.clock.Now())
	if b.tokens >= cost {
		b.tokens -= cost
		return 0, true
	}
	wait := time.Duration((cost - b.tokens) / b.rate * float64(time.Second))
	return max(wait, time.Millisecond), false
}

// available is what the bucket holds now, and its rate a second.
func (b *bucket) available() (float64, float64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.refill(b.clock.Now())
	return b.tokens, b.rate
}

// give puts back what a charge spent before another bucket of the same
// call refused it.
func (b *bucket) give(cost float64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.tokens = min(b.cap, b.tokens+cost)
}

// charge spends cost from every bucket of bs, waiting on the clock until
// each holds it, or spends nothing and answers ctx's error.
func charge(ctx context.Context, clock Clock, cost float64, bs ...*bucket) error {
	for _, b := range bs {
		if cost > b.cap {
			return errCostPastCap
		}
	}
	for i := 0; i < len(bs); {
		wait, ok := bs[i].take(cost)
		if ok {
			i++
			continue
		}
		for _, done := range bs[:i] {
			done.give(cost)
		}
		i = 0
		if err := clock.Sleep(ctx, wait); err != nil {
			return err
		}
	}
	return nil
}

// budgets are an enclave's buckets: each mailbox's, Gmail's imports of
// each mailbox, Gmail's project, made as they are first used and counted
// from the enclave's start.
type budgets struct {
	clock   Clock
	started time.Time

	mu      sync.Mutex
	mailbox map[string]*bucket
	imports map[string]*bucket
	project *bucket
	// gmailUntil holds every Gmail poll of this enclave after a
	// dailyLimitExceeded, until the next hour.
	gmailUntil time.Time
}

func newBudgets(clock Clock, started time.Time) *budgets {
	return &budgets{
		clock: clock, started: started, mailbox: map[string]*bucket{}, imports: map[string]*bucket{},
		project: newBucket(clock, started, GmailProjectPerSecond, GmailProjectCap),
	}
}

func (b *budgets) mailboxBucket(id string, kind contracts.MailboxKind) *bucket {
	b.mu.Lock()
	defer b.mu.Unlock()
	if mb, ok := b.mailbox[id]; ok {
		return mb
	}
	mb := newBucket(b.clock, b.started, GmailMailboxPerSecond, GmailMailboxCap)
	if kind == contracts.MailboxOutlook {
		mb = newBucket(b.clock, b.started, GraphMailboxPerMinute/60.0, GraphMailboxCap)
	}
	b.mailbox[id] = mb
	return mb
}

// forget drops a mailbox's buckets (G10): one made again starts full, as
// one idle that long would be.
func (b *budgets) forget(id string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.mailbox, id)
	delete(b.imports, id)
}

func (b *budgets) importBucket(id string) *bucket {
	b.mu.Lock()
	defer b.mu.Unlock()
	if ib, ok := b.imports[id]; ok {
		return ib
	}
	ib := newBucket(b.clock, b.started, GmailImportPerSecond, GmailImportCap)
	b.imports[id] = ib
	return ib
}

// holdGmail holds every Gmail poll of this enclave until the next hour.
func (b *budgets) holdGmail(now time.Time) time.Time {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.gmailUntil = now.Truncate(time.Hour).Add(time.Hour)
	return b.gmailUntil
}

func (b *budgets) gmailHeld(now time.Time) (time.Time, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.gmailUntil, now.Before(b.gmailUntil)
}

// ProjectBudget is Gmail's project bucket as a providers.Budget: what
// connecting's calls (users.getProfile in the trip) are charged to (G16).
func (e *Engine) ProjectBudget() providers.Budget {
	return budgetFunc(func(ctx context.Context, cost int) error {
		return charge(ctx, e.clock, float64(cost), e.budgets.project)
	})
}

// Budget is the bucket a connection's provider calls of kind are charged
// to (ADR 0042, "Cold starts and calls outside a poll"; the composition's
// providerSync): Gmail's project bucket (ProjectBudget). Graph's buckets are
// a mailbox's, and a connection has none yet; IMAP has no bucket, its
// trial login taking one of its failure domain's sessions (IMAPTrial): for
// both every charge passes, as a step's does for IMAP.
func (e *Engine) Budget(kind contracts.MailboxKind) providers.Budget {
	if kind == contracts.MailboxGmail {
		return e.ProjectBudget()
	}
	return budgetFunc(func(ctx context.Context, cost int) error {
		if cost < 0 {
			return providers.ErrInvalid
		}
		return ctx.Err()
	})
}

type budgetFunc func(ctx context.Context, cost int) error

func (f budgetFunc) Charge(ctx context.Context, cost int) error { return f(ctx, cost) }

// stepBudget is a step's providers.Budget: every call charged before it is
// sent to its mailbox's bucket and, for Gmail, the project's, and for a
// Gmail import or resync to the mailbox's import bucket too (live first).
// IMAP's calls are bounded by its sessions, not a bucket.
type stepBudget struct {
	e    *Engine
	kind contracts.MailboxKind
	id   string

	mu        sync.Mutex
	importing bool
	// spent counts what was charged: the number of calls and their cost;
	// first is when the first was.
	calls int
	cost  int
	first time.Time
	// waited is the time later charges spent waiting for the buckets:
	// the pace is the provider's, not this engine's own rationing.
	waited time.Duration
}

// perCall is the time a call of this step has taken on average, from its
// first charge to now (its latency and the step's own work between): zero
// before two calls.
// sent is how many calls the step charged.
func (b *stepBudget) sent() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.calls
}

func (b *stepBudget) perCall() time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.calls < 2 {
		// Not measured in this step yet: the pace an earlier step of this
		// mailbox measured, within KeepFor (H7).
		b.e.mu.Lock()
		defer b.e.mu.Unlock()
		if kp, ok := b.e.keptParents[b.id+"\x00pace"]; ok && b.e.now().Sub(kp.at) < KeepFor {
			return time.Duration(kp.class)
		}
		return 0
	}
	return max(0, b.e.now().Sub(b.first)-b.waited) / time.Duration(b.calls-1)
}

// made is how many calls this step has charged.
func (b *stepBudget) made() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.calls
}

// keepPace keeps the pace this step measured for the next (H7).
func (b *stepBudget) keepPace() {
	b.mu.Lock()
	n, first, waited := b.calls, b.first, b.waited
	b.mu.Unlock()
	if n < 2 {
		return
	}
	// At the step's end every call charged has ended: n calls' time.
	per := max(0, b.e.now().Sub(first)-waited) / time.Duration(n)
	keepIn(b.e, &b.e.keptParents, b.id+"\x00pace", keptPlace{class: providers.Class(per), at: b.e.now()})
}

// forgetPace forgets the pace kept for the mailbox: its next step measures.
func (b *stepBudget) forgetPace() {
	b.e.mu.Lock()
	defer b.e.mu.Unlock()
	delete(b.e.keptParents, b.id+"\x00pace")
}

// importMode charges the calls that follow to the import bucket too.
func (b *stepBudget) importMode(on bool) {
	b.mu.Lock()
	b.importing = on
	b.mu.Unlock()
}

func (b *stepBudget) Charge(ctx context.Context, cost int) error {
	if cost < 0 {
		return providers.ErrInvalid
	}
	b.mu.Lock()
	importing := b.importing
	b.mu.Unlock()
	var bs []*bucket
	switch b.kind {
	case contracts.MailboxGmail:
		bs = append(bs, b.e.budgets.mailboxBucket(b.id, b.kind))
		if importing {
			bs = append(bs, b.e.budgets.importBucket(b.id))
		}
		bs = append(bs, b.e.budgets.project)
	case contracts.MailboxOutlook:
		bs = append(bs, b.e.budgets.mailboxBucket(b.id, b.kind))
	}
	began := b.e.now()
	if err := charge(ctx, b.e.clock, float64(cost), bs...); err != nil {
		return err
	}
	b.mu.Lock()
	if b.calls == 0 {
		b.first = b.e.now()
	} else {
		b.waited += b.e.now().Sub(began)
	}
	b.calls++
	b.cost += cost
	b.mu.Unlock()
	return nil
}
