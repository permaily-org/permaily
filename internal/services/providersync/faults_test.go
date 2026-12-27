package providersync_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/providerstest"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/services/providersync"
	"github.com/permaily-org/permaily/internal/services/providersync/providersynctest"
	"github.com/permaily-org/permaily/internal/store"
)

// Fault sweeps (T18, T20, T76 across every call): a scenario of each kind
// is played once without a fault, then again with the n-th store call, or
// the n-th provider call, failing, for every n; each run then settles. The
// invariant: the same occurrences are held as without a fault, no copy is
// held twice, no copy was deleted that the fault-free run kept, and no
// store call was made after its step's deadline. A fault can delay work;
// it can never decide it.

// scenario plays a mailbox's life: history, new mail, a deletion, a move to
// an excluded place, a lost position, and the kind's own (Graph: a copy
// kept away and deleted; IMAP: a presence pass). It answers the
// occurrences it made, in order.
type scenario func(w *world, e *enclave, id string) []providers.Occurrence

func scenarioOf(kind contracts.MailboxKind) scenario {
	return func(w *world, e *enclave, id string) []providers.Occurrence {
		var os []providers.Occurrence
		for i := range 3 {
			os = append(os, w.fake.Add(w.t, providerstest.Message(i), w.clock.Now()))
		}
		w.settle(e, id, 2)
		w.fake.Delete(w.t, os[0])
		moved := w.fake.Exclude(w.t, os[1])
		if moved != os[1] {
			os = append(os, moved)
		}
		os = append(os, w.fake.Add(w.t, providerstest.Message(10), w.clock.Now()))
		w.settle(e, id, 2)
		switch kind {
		case contracts.MailboxOutlook:
			sub := w.fake.AddFolder(providerstest.GraphJunk, "")
			w.fake.Move(os[2], sub)
			w.settle(e, id, 2)
			w.fake.Delete(w.t, os[2])
			w.clock.Advance(providersync.AwayEvery)
		case contracts.MailboxIMAP:
			w.clock.Advance(providersync.PresenceEvery)
		}
		w.settle(e, id, 2)
		w.fake.LosePosition(w.t)
		os = append(os, w.fake.Add(w.t, providerstest.Message(20), w.clock.Now()))
		w.settle(e, id, 3)
		// The scheduler's paths under the same faults: passes over the due
		// index, the repair, the person's view and the send-time check.
		for range 2 {
			w.clock.Advance(providersync.PollEvery + providersync.PollJitter)
			e.Pass(bg, true)
			e.Wait()
		}
		e.Repair(bg)
		e.Wait() // it dispatches what it finds overdue
		if b, err := e.mb.Importer().OpenProvider(bg, id); err == nil {
			_, _, _ = e.SyncView(bg, b.Box, kind)
			_, _ = e.NoticeCurrent(bg, providersync.ReauthNotice(account, id, kind, "0123456789abcdef0123456789abcdef", providers.WhyInvalidGrant, w.clock.Now()))
		}
		return os
	}
}

// held is which of os a mailbox holds, and whether any is held twice.
func (w *world) held(e *enclave, id string, os []providers.Occurrence) ([]bool, bool) {
	out := make([]bool, len(os))
	for i, o := range os {
		out[i] = w.stored(e, id, o)
	}
	cs := claims(w, e, id)
	return out, len(w.messages(id)) != countState(cs, mailboxes.ClaimStored)
}

// faults are a world's armed faults: the n-th store call, and the n-th
// provider call, fail.
type faults struct {
	mu        sync.Mutex
	store     int
	provider  int
	storeN    int
	providerN int
	err       error
	perr      error
	fired     bool
	// late: at the n-th call the clock passes the step's deadline instead
	// of the call failing.
	late  bool
	clock *playClock
	// landed: the n-th entry write (a checkpoint, a claim, a schedule) is
	// made and then answered with an error, as a write whose answer is
	// lost: the step that made it dies after it (the review of #310).
	landed int
}

func (f *faults) storeCall() error {
	f.mu.Lock()
	f.storeN++
	hit := f.store > 0 && f.storeN == f.store
	if hit {
		f.fired = true
	}
	late, clock, err := f.late, f.clock, f.err
	f.mu.Unlock()
	if hit && late {
		clock.Advance(mailboxes.IngestDeadline)
		return nil
	}
	if hit {
		return err
	}
	return nil
}

func (f *faults) providerCall() error {
	f.mu.Lock()
	f.providerN++
	hit := f.provider > 0 && f.providerN == f.provider
	if hit {
		f.fired = true
	}
	late, clock, err := f.late, f.clock, f.perr
	f.mu.Unlock()
	if hit && late {
		clock.Advance(mailboxes.IngestDeadline)
		return nil
	}
	if hit {
		return err
	}
	return nil
}

// arm installs f in w: store calls through the store's Interrupt, provider
// calls through the fake's Before.
func (w *world) arm(f *faults) {
	f.mu.Lock()
	f.clock = w.clock
	f.mu.Unlock()
	saved := w.st.Interrupt
	w.st.Interrupt = func(ctx context.Context, step store.Step, partition, key string) error {
		// The due index's minute reads (a deep pass lists 4,320 of them)
		// are not counted: a fault there only skips a minute, and would
		// crowd out the calls that decide.
		if !strings.HasPrefix(partition, providersync.PartitionDue) {
			if err := f.storeCall(); err != nil {
				return err
			}
		}
		return saved(ctx, step, partition, key)
	}
	w.fake.Before = func(providerstest.Call) error { return f.providerCall() }
}

// sweepRun plays the scenario in a fresh world with f armed after the
// connect, then disarmed, then settles; it answers what is held, and how
// many store calls, provider calls and entry writes the armed part made.
// history is how many messages the mailbox holds before connecting: past
// 100 its claims fill more than a page (ClaimPage), Gmail's backfill and
// a Graph round take two pages, IMAP's history three slices, and a Graph
// step's requests pass 50.
func sweepRun(t *testing.T, kind contracts.MailboxKind, f *faults, history int) ([]bool, bool, *world, int, int, int) {
	w := newWorld(t, kind)
	w.history = 30
	a := w.enclave()
	w.fill()
	var old []providers.Occurrence
	for i := range history {
		old = append(old, w.fake.Add(t, providerstest.Message(100+i), w.clock.Now().AddDate(0, 0, -2)))
	}
	if kind == contracts.MailboxIMAP {
		w.fake.AddFolder("Projects", "")
		old = append(old, w.fake.AddTo("Projects", providerstest.Message(200), w.clock.Now().AddDate(0, 0, -1)))
	}
	id := w.connect(a)
	w.arm(f)
	writes := len(w.st.Ops())
	if f.landed > 0 {
		cut := w.st.Cut(providersynctest.Match{Step: store.StepEntry, Nth: f.landed})
		stop := make(chan struct{})
		defer close(stop)
		go func() {
			select {
			case <-cut.Reached():
				f.mu.Lock()
				f.fired = true
				f.mu.Unlock()
				cut.Ambiguous(providersynctest.ErrCut)
			case <-stop:
			}
		}()
	}
	w.settle(a, id, 3)
	w.arm(f)
	os := append(old, scenarioOf(kind)(w, a, id)...)
	if kind == contracts.MailboxIMAP {
		w.fake.DeleteFolder("Projects")
		w.clock.Advance(providersync.MissingFor)
		w.settle(a, id, 2)
		w.clock.Advance(providersync.MissingFor)
		w.settle(a, id, 2)
	}
	f.mu.Lock()
	f.store, f.provider = 0, 0
	sn, pn := f.storeN, f.providerN
	f.mu.Unlock()
	wn := 0
	for _, o := range w.st.Ops()[writes:] {
		if o.Step == store.StepEntry {
			wn++
		}
	}
	w.clock.Advance(mailboxes.ClaimStale + time.Second)
	switch kind {
	case contracts.MailboxOutlook:
		w.clock.Advance(providersync.AwayEvery)
	case contracts.MailboxIMAP:
		w.clock.Advance(providersync.PresenceEvery)
	}
	w.settle(a, id, 6)
	held, twice := w.held(a, id, os)
	return held, twice, w, sn, pn, wn
}

func TestFaultSweeps(t *testing.T) {
	for _, kind := range []contracts.MailboxKind{contracts.MailboxGmail, contracts.MailboxIMAP, contracts.MailboxOutlook} {
		for _, history := range []int{3, 101} {
			t.Run(fmt.Sprintf("%s/%d", kind, history), func(t *testing.T) {
				if history > 100 && (testing.Short() || raceOn) {
					// The size is the page boundaries' point, not the race
					// detector's: the small sweep runs under it.
					t.Skip("the large sweep runs without -short and -race")
				}
				t.Parallel()
				sweep(t, kind, history)
			})
		}
	}
}

// sweep is one kind's and size's sweep. The large size is swept coarser:
// its point is the page boundaries, not every call.
func sweep(t *testing.T, kind contracts.MailboxKind, history int) {
	began := time.Now()
	golden, twice, _, storeCalls, providerCalls, writes := sweepRun(t, kind, &faults{}, history)
	t.Logf("%d store calls, %d provider calls, %d entry writes, a run takes %v", storeCalls, providerCalls, writes, time.Since(began))
	if twice {
		t.Fatal("the fault-free run holds a copy twice")
	}
	// Without -short and the race detector every store call has a
	// deadline passed at it, every entry write is answered lost after it
	// landed, and every one in 200 store calls fails.
	points := func(n, all, some int) int {
		if testing.Short() || raceOn || history > 100 {
			return max(1, n/some)
		}
		return max(1, n/all)
	}
	stride, lstride, wstride, pstride := points(storeCalls, 200, 20), points(storeCalls, storeCalls, 20), points(writes, writes, 20), points(providerCalls, providerCalls, 10)
	check := func(what string, f *faults) {
		t.Helper()
		held, twice, w, _, _, _ := sweepRun(t, kind, f, history)
		if twice {
			t.Fatalf("%s: a copy held twice", what)
		}
		if !slices.Equal(held, golden) {
			t.Fatalf("%s: held %v, want %v", what, held, golden)
		}
		if n := w.st.Late(); n != 0 {
			t.Fatalf("%s: %d store calls after a deadline", what, n)
		}
	}
	for n := 1; n <= storeCalls; n += stride {
		for _, err := range []error{errors.New("the store failed"), store.ErrConflict} {
			check(fmt.Sprintf("store call %d (%v)", n, err), &faults{store: n, err: err})
		}
	}
	for n := 1; n <= storeCalls; n += lstride {
		check(fmt.Sprintf("deadline at store call %d", n), &faults{store: n, late: true})
	}
	for n := 1; n <= writes; n += wstride {
		check(fmt.Sprintf("entry write %d landed, its answer lost", n), &faults{landed: n})
	}
	for n := 1; n <= providerCalls; n += pstride {
		for _, err := range []error{providers.ErrUnavailable, providers.Throttled(time.Minute), providers.ErrTimeout, providers.ErrInvalid} {
			check(fmt.Sprintf("provider call %d (%v)", n, err), &faults{provider: n, perr: err})
		}
		check(fmt.Sprintf("deadline at provider call %d", n), &faults{provider: n, late: true})
	}
}
