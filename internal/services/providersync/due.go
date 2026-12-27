package providersync

import (
	"context"
	"errors"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/store"
)

// scanPos is where a listing of the due minutes is (ADR 0039's scanCursor):
// a minute and the key after the last entry examined in it. The short scan
// and the deep pass each keep their own, in this enclave's memory.
type scanPos struct {
	started bool
	minute  time.Time
	after   string
}

// queued is a due mailbox held ready.
type queued struct {
	mailbox string
	account string
	kind    contracts.MailboxKind
	due     store.Entry
}

// admission is one enclave's ready queues (ADR 0042, "Admission"): one per
// provider kind, and within it one per account, taken in turn, at most
// ReadyMax in all; at most Polls polls at once, PollsPerAccount of one
// account, IMAPSessions IMAP sessions and IMAPPerDomain to one failure
// domain. What does not fit stays in the due index.
type admission struct {
	kinds    map[contracts.MailboxKind]*kindQueue
	order    []contracts.MailboxKind
	next     int
	total    int
	held     map[string]bool
	running  map[string]bool
	accounts map[string]int
	inFlight int
	imap     int
	domains  map[string]int
	// domainOf is the failure domain an IMAP mailbox was last polled in;
	// counted the domain each running IMAP poll is counted against.
	domainOf map[string]string
	counted  map[string]string
}

type kindQueue struct {
	accounts map[string][]queued
	order    []string
	next     int
	n        int
}

func newAdmission() *admission {
	return &admission{
		kinds: map[contracts.MailboxKind]*kindQueue{}, held: map[string]bool{}, running: map[string]bool{},
		accounts: map[string]int{}, domains: map[string]int{}, domainOf: map[string]string{}, counted: map[string]string{},
		order: []contracts.MailboxKind{contracts.MailboxGmail, contracts.MailboxOutlook, contracts.MailboxIMAP},
	}
}

// admit holds q ready, and says whether it does: not when it is held or
// running already, or every place is taken.
func (a *admission) admit(q queued) bool {
	if a.held[q.mailbox] || a.running[q.mailbox] || a.total >= ReadyMax {
		return false
	}
	k := a.kinds[q.kind]
	if k == nil {
		k = &kindQueue{accounts: map[string][]queued{}}
		a.kinds[q.kind] = k
	}
	if len(k.accounts[q.account]) == 0 {
		k.order = append(k.order, q.account)
	}
	k.accounts[q.account] = append(k.accounts[q.account], q)
	k.n++
	a.total++
	a.held[q.mailbox] = true
	return true
}

// pick takes the next ready mailbox in turn, kinds first and accounts
// within a kind, that may start now, and counts it running.
func (a *admission) pick() (queued, bool) {
	if a.inFlight >= Polls {
		return queued{}, false
	}
	for i := range a.order {
		kind := a.order[(a.next+i)%len(a.order)]
		k := a.kinds[kind]
		if k == nil || k.n == 0 {
			continue
		}
		if q, ok := a.takeFrom(kind, k); ok {
			a.next = (a.next + i + 1) % len(a.order)
			return q, true
		}
	}
	return queued{}, false
}

func (a *admission) takeFrom(kind contracts.MailboxKind, k *kindQueue) (queued, bool) {
	for j := range k.order {
		at := (k.next + j) % len(k.order)
		account := k.order[at]
		items := k.accounts[account]
		if a.accounts[account] >= PollsPerAccount {
			continue
		}
		for n, q := range items {
			if kind == contracts.MailboxIMAP {
				if a.imap >= IMAPSessions {
					return queued{}, false
				}
				if d := a.domainOf[q.mailbox]; d != "" && a.domains[d] >= IMAPPerDomain {
					continue
				}
			}
			items = slices.Delete(items, n, n+1)
			if len(items) == 0 {
				delete(k.accounts, account)
				k.order = slices.Delete(k.order, at, at+1)
				k.next = at
			} else {
				k.accounts[account] = items
				k.next = at + 1
			}
			k.n--
			a.total--
			delete(a.held, q.mailbox)
			a.running[q.mailbox] = true
			a.accounts[account]++
			a.inFlight++
			if kind == contracts.MailboxIMAP {
				a.imap++
				if d := a.domainOf[q.mailbox]; d != "" {
					a.domains[d]++
					a.counted[q.mailbox] = d
				}
			}
			return q, true
		}
	}
	return queued{}, false
}

// done ends a poll picked.
func (a *admission) done(q queued, domain string) {
	delete(a.running, q.mailbox)
	if a.accounts[q.account]--; a.accounts[q.account] <= 0 {
		delete(a.accounts, q.account)
	}
	a.inFlight--
	if q.kind == contracts.MailboxIMAP {
		a.imap--
		if d := a.counted[q.mailbox]; d != "" {
			if a.domains[d]--; a.domains[d] <= 0 {
				delete(a.domains, d)
			}
		}
		delete(a.counted, q.mailbox)
		if domain != "" {
			a.domainOf[q.mailbox] = domain
		}
	}
}

// Ready is how many mailboxes are held ready and how many polls run.
func (e *Engine) Ready() (ready, running int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.ready.total, e.ready.inFlight
}

// Pass reads the due index (the short scan, and the deep pass when deep)
// and starts every poll admission lets start, each in its own goroutine.
// It answers false when a deep pass asked for ended on an error: the caller
// tries it again at its next pass, not a DeepEvery later (a first deep pass
// after a start that met a held read left a mailbox two hours overdue
// unpolled for an hour: found by the simulation on fresh seeds, Gmail
// 10746). A deep pass that stops at its caps is no error and keeps its
// position.
func (e *Engine) Pass(ctx context.Context, deep bool) bool {
	// What is ready runs first; the pass's schedule reads, its scans' and
	// its retries' together, have one budget, ScheduleReadFor: what it
	// leaves is remembered for the next pass; what each phase made ready
	// runs at once (W5). The budget is for schedule reads, not the index:
	// the scans read the due minutes under the pass's own context, and a
	// deep pass left unfinished, by its caps or its budget, goes on at the
	// next ordinary pass, not a DeepEvery later (the ninth review, X3: 72
	// hours of empty minutes passed a 15 s budget and the rest waited an
	// hour).
	e.dispatch(ctx)
	rb := &readBudget{left: ScheduleReadFor}
	e.scanShort(ctx, rb)
	e.dispatch(ctx)
	ok := true
	if deep {
		done, read := e.scanDeep(ctx, rb)
		ok = done && read
		e.dispatch(ctx)
	}
	e.retrySchedules(ctx, rb)
	e.retryLeases(ctx, rb)
	e.dispatch(ctx)
	return ok
}

// leaseWaiter is a due mailbox met under a lease another holder keeps:
// considered again once until has passed.
type leaseWaiter struct {
	due   store.Entry
	until time.Time
}

// retryLeases considers again each mailbox remembered under another
// holder's lease whose lease has ended, within the pass's budget (R11.3:
// an enclave that died holding a lease leaves its mailbox waiting that
// lease and a pass, not a walk of the due index).
func (e *Engine) retryLeases(ctx context.Context, rb *readBudget) {
	now := e.now()
	e.mu.Lock()
	var ents []store.Entry
	for k, w := range e.leaseWait {
		if !now.Before(w.until) {
			ents = append(ents, w.due)
			delete(e.leaseWait, k)
		}
	}
	e.mu.Unlock()
	slices.SortFunc(ents, func(a, b store.Entry) int { return strings.Compare(a.Key, b.Key) })
	for _, ent := range ents {
		if rb.left <= 0 || ctx.Err() != nil {
			keepIn(e, &e.scheduleRetry, ent.Key, ent)
			continue
		}
		e.consider(ctx, rb, ent)
	}
}

// scanShort reads the due minute of now from its start and, while the scan
// is behind, each minute back to ScanBack, then goes on with its forward
// scan from where the last pass stopped, at most ScanEntriesMax entries in
// all, paginating within a minute (ADR 0042, "Due index").
func (e *Engine) scanShort(ctx context.Context, rb *readBudget) {
	now := e.now().Truncate(time.Minute)
	e.mu.Lock()
	pos := e.short
	e.mu.Unlock()
	if !pos.started || pos.minute.Before(now.Add(-ScanBack)) {
		pos = scanPos{started: true, minute: now.Add(-ScanBack)}
	}
	read := 0
	// The minute of now, from its start, at every pass.
	head, err := e.listDue(ctx, DuePartition(now), "", ScanEntriesMax/2, DueReadFor)
	if err != nil {
		e.count("scan_failed")
		return
	}
	read += len(head)
	for _, ent := range head {
		e.consider(ctx, rb, ent)
	}
	for read < ScanEntriesMax && !pos.minute.After(now) {
		limit := ScanEntriesMax - read
		page, err := e.listDue(ctx, DuePartition(pos.minute), pos.after, limit, DueReadFor)
		if err != nil {
			e.count("scan_failed")
			break
		}
		read += len(page)
		for _, ent := range page {
			pos.after = ent.Key
			e.consider(ctx, rb, ent)
		}
		if len(page) < limit {
			if pos.minute.Equal(now) {
				// Caught up: the next pass reads from ScanBack again,
				// so an entry written late into a minute passed is
				// read within ScanBack.
				pos = scanPos{started: true, minute: now.Add(-ScanBack)}
				break
			}
			pos.minute, pos.after = pos.minute.Add(time.Minute), ""
		}
	}
	e.mu.Lock()
	e.short = pos
	e.mu.Unlock()
}

// deepPending says a deep pass was cut, by its caps or an error, and goes
// on from its position at the next pass.
func (e *Engine) deepPending() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.deep.started
}

// scanDeep walks the due minutes of the last DueLife oldest first from its
// own position, at most ScanEntriesMax entries and DeepScanFor of index
// reads, moving past every entry it examines, whether it took it, found
// its lease held or found the queue full; one that reaches the newest
// minute is done, and the next begins at the oldest retained minute (ADR
// 0042, "One rule for what falls behind", H10, I8, X3). An enclave started
// again begins at the oldest.
func (e *Engine) scanDeep(ctx context.Context, rb *readBudget) (done, read bool) {
	now := e.now().Truncate(time.Minute)
	oldest := now.Add(-DueLife)
	e.mu.Lock()
	pos := e.deep
	e.mu.Unlock()
	if !pos.started || pos.minute.Before(oldest) || pos.minute.After(now) {
		pos = scanPos{started: true, minute: oldest}
	}
	start := e.now()
	entries, failed := 0, false
	for entries < ScanEntriesMax && !pos.minute.After(now) && e.now().Sub(start) < DeepScanFor {
		limit := ScanEntriesMax - entries
		left := DeepScanFor - e.now().Sub(start)
		if left <= 0 {
			// Its time ran out between the check and the read: its cap, no
			// failure.
			break
		}
		page, err := e.listDue(ctx, DuePartition(pos.minute), pos.after, limit, min(DueReadFor, left))
		if err != nil {
			e.count("scan_failed")
			failed = true
			break
		}
		entries += len(page)
		for _, ent := range page {
			e.consider(ctx, rb, ent)
			pos.after = ent.Key
		}
		if len(page) < limit {
			pos.minute, pos.after = pos.minute.Add(time.Minute), ""
		}
	}
	done = pos.minute.After(now)
	if done {
		// Ended: the next deep pass begins at the oldest retained minute
		// again. Kept, its position was a minute that an hour later is no
		// longer after now, and every older minute went unread for good: a
		// mailbox whose only due minute this pass passed over while another
		// enclave's lease held it was never polled again (6f, Gmail 63644).
		pos = scanPos{}
	}
	e.mu.Lock()
	e.deep = pos
	e.mu.Unlock()
	return done, !failed
}

// listDue reads a page of a due minute under a time of its own, for: a held
// index read is counted as the scan's failure, and the rest of the pass
// (dispatch, its retries) goes on (the tenth review, R10.5). The time is
// the store's, not the engine's clock: a clock played forward by another
// call (the fault sweeps) would end a read just begun, and nothing of the
// index read decides by the engine's time.
func (e *Engine) listDue(ctx context.Context, partition, after string, limit int, d time.Duration) ([]store.Entry, error) {
	rctx, cancel := context.WithTimeout(ctx, d)
	defer cancel()
	if err := rctx.Err(); err != nil {
		return nil, err
	}
	return e.cfg.Entries.ListEntries(rctx, partition, "", after, limit)
}

// consider holds a due entry's mailbox ready when it is due and fits: an
// entry that does not open, or whose mailbox has no schedule, is deleted;
// one whose mailbox is not due yet, or whose lease another holder keeps,
// stays where it is.
func (e *Engine) consider(ctx context.Context, rb *readBudget, ent store.Entry) {
	e.mu.Lock()
	e.stuck(ent.Key)
	busy := e.ready.held[ent.Key] || e.ready.running[ent.Key]
	full := e.ready.total >= ReadyMax
	e.mu.Unlock()
	if busy || full {
		return
	}
	if !validMailbox(ent.Key) || !e.dueOpens(ctx, &ent) {
		_ = e.cfg.Entries.DeleteEntryAt(ctx, &ent)
		return
	}
	// Each schedule read has its own deadline, within the pass's budget,
	// so a few held reads cannot take a pass (U4, W5).
	if rb.left <= 0 {
		// The pass's budget is spent: read at the next pass.
		keepIn(e, &e.scheduleRetry, ent.Key, ent)
		return
	}
	began := e.now()
	rctx, cancel := context.WithTimeout(ctx, rb.left)
	se, err := e.readSchedule(rctx, ent.Key)
	cancel()
	rb.left -= max(e.now().Sub(began), time.Nanosecond)
	if errors.Is(err, store.ErrNotFound) {
		// Unscheduled (the mailbox ended): its due minutes go.
		e.mu.Lock()
		delete(e.scheduleRetry, ent.Key)
		e.mu.Unlock()
		_ = e.cfg.Entries.DeleteEntryAt(ctx, &ent)
		return
	}
	if err != nil {
		// Unread: the pass goes on past it, and the next pass, short or
		// deep, reads it again (Gmail 10746: a schedule read held to its
		// deadline was passed over, and the mailbox waited for the next
		// deep pass; stopping the deep pass before it left every mailbox
		// behind it unpolled while it stayed unreadable: the sixth
		// review, U4).
		e.count("schedule_unreadable")
		keepIn(e, &e.scheduleRetry, ent.Key, ent)
		return
	}
	e.mu.Lock()
	delete(e.scheduleRetry, ent.Key)
	e.mu.Unlock()
	e.weigh(ctx, ent, se)
}

// weigh holds ent's mailbox ready on its schedule se, read now, under the
// admission's rules: not due yet, it stays where it is; due under a lease
// another holder keeps, it is remembered and considered again by the first
// pass after that lease ends (retryLeases, R11.3); else it is admitted.
func (e *Engine) weigh(ctx context.Context, ent store.Entry, se *schedEntry) {
	now := e.now()
	if se.s.NextDue.After(now) {
		// Not due yet: a due minute of an earlier poll whose next one was
		// written; it goes once that one is there.
		if DuePartition(se.s.NextDue) != ent.Partition {
			if _, err := e.cfg.Entries.GetEntry(ctx, DuePartition(se.s.NextDue), ent.Key); err == nil {
				_ = e.cfg.Entries.DeleteEntryAt(ctx, &ent)
			}
		}
		return
	}
	if l := se.s.Lease; l != nil && l.Holder != e.name && now.Before(l.Until.Add(clockSkew)) {
		e.mu.Lock()
		if _, ok := e.leaseWait[ent.Key]; ok || len(e.leaseWait) < ReadyMax {
			if e.leaseWait == nil {
				e.leaseWait = map[string]leaseWaiter{}
			}
			e.leaseWait[ent.Key] = leaseWaiter{due: ent, until: l.Until.Add(clockSkew)}
		}
		e.mu.Unlock()
		return
	}
	e.mu.Lock()
	delete(e.leaseWait, ent.Key)
	account := e.accounts[ent.Key]
	if account == "" {
		account = "?" + ent.Key
	}
	if e.ready.admit(queued{mailbox: ent.Key, account: account, kind: se.s.Kind, due: ent}) {
		e.markSince(ent.Key)
	}
	e.mu.Unlock()
}

// HeldFor bounds how long a mailbox stays held ready and not picked; a
// poll runs at most PollBudget under a lease of LeaseFor, so one running
// past LeaseFor and a step's IngestDeadline is past its own bounds.
const HeldFor = DeepEvery

// stuck is the defence of 6f's family S (a mailbox nobody polls any more):
// a mailbox held ready longer than HeldFor without being picked is let go,
// counted ready_stale, so the scan that meets its due entry admits it
// again; a poll running past its lease and a step is counted poll_overrun
// once and never let go, since a second poll of one mailbox in one enclave
// could then run beside it (rule 4). The caller holds e.mu.
func (e *Engine) stuck(mailbox string) {
	at, ok := e.since[mailbox]
	if !ok {
		return
	}
	age := e.now().Sub(at)
	switch {
	case e.ready.held[mailbox] && age > HeldFor:
		e.ready.unhold(mailbox)
		delete(e.since, mailbox)
		e.counts["ready_stale"]++
	case e.ready.running[mailbox] && age > LeaseFor+ingestDeadline && !e.overrun[mailbox]:
		if e.overrun == nil {
			e.overrun = map[string]bool{}
		}
		e.overrun[mailbox] = true
		e.counts["poll_overrun"]++
	}
}

// markSince notes that mailbox became held or began its poll now; the
// caller holds e.mu.
func (e *Engine) markSince(mailbox string) {
	if e.since == nil {
		e.since = map[string]time.Time{}
	}
	e.since[mailbox] = e.now()
}

// unhold drops a mailbox held ready from its queue.
func (a *admission) unhold(mailbox string) {
	for _, k := range a.kinds {
		for i, account := range k.order {
			items := k.accounts[account]
			for n, q := range items {
				if q.mailbox != mailbox {
					continue
				}
				items = slices.Delete(items, n, n+1)
				if len(items) == 0 {
					delete(k.accounts, account)
					k.order = slices.Delete(k.order, i, i+1)
					if k.next > i {
						k.next--
					}
				} else {
					k.accounts[account] = items
				}
				k.n--
				a.total--
				delete(a.held, mailbox)
				return
			}
		}
	}
}

// ScheduleReadFor bounds the time a pass spends reading schedules, in all,
// its scans and its retries together (U4, V4, W5); the time it spends
// reading the due index is not counted (the ninth review, X3: a deep pass
// at 100 ms a due query spent the budget on empty minutes, and a mailbox
// two hours overdue was never read).
const ScheduleReadFor = 15 * time.Second

// DeepScanFor bounds the time one deep pass reads the due index; a deep
// pass cut there goes on from where it stopped at the next pass, passEvery
// later (X3). At 100 ms a due query a pass reads 150 minutes, so the whole
// DueLife takes 29 passes, about 15 minutes; at 10 ms, 3 passes.
const DeepScanFor = passEvery

// DueReadFor bounds one read of the due index (R10.5): a store call past
// it is past the stated slowest storage (5 s a call) as well.
const DueReadFor = 5 * time.Second

// readBudget is what is left of a pass's ScheduleReadFor.
type readBudget struct{ left time.Duration }

// retrySchedules considers again the due entries whose schedule a pass
// could not read, after the pass has dispatched what was ready, within
// ScheduleReadFor in all, taken in rotation from where the last pass
// stopped, so one entry never hides another (U4; the seventh review, V4:
// two dozen held reads took a pass six minutes before anything ran).
func (e *Engine) retrySchedules(ctx context.Context, rb *readBudget) {
	e.mu.Lock()
	ents := make([]store.Entry, 0, len(e.scheduleRetry))
	for _, ent := range e.scheduleRetry {
		ents = append(ents, ent)
	}
	from := e.retryFrom
	e.mu.Unlock()
	if len(ents) == 0 {
		return
	}
	slices.SortFunc(ents, func(a, b store.Entry) int { return strings.Compare(a.Key, b.Key) })
	start := sort.Search(len(ents), func(i int) bool { return ents[i].Key > from })
	for i := range ents {
		if rb.left <= 0 || ctx.Err() != nil {
			return
		}
		ent := ents[(start+i)%len(ents)]
		e.consider(ctx, rb, ent)
		e.mu.Lock()
		e.retryFrom = ent.Key
		e.mu.Unlock()
	}
}

// pollDone ends a dispatched poll: its admission given back, even after a
// panic outside a step (which recovers its own), which ends this poll only;
// its lease runs out and the mailbox is taken again.
func (e *Engine) pollDone(q queued, domain *string) {
	if p := recover(); p != nil {
		e.panicked()
	}
	e.mu.Lock()
	e.ready.done(q, *domain)
	delete(e.since, q.mailbox)
	delete(e.overrun, q.mailbox)
	e.mu.Unlock()
}

// dispatch starts every poll admission lets start.
func (e *Engine) dispatch(ctx context.Context) {
	for {
		e.mu.Lock()
		q, ok := e.ready.pick()
		if ok {
			e.markSince(q.mailbox)
			delete(e.overrun, q.mailbox)
		}
		e.mu.Unlock()
		if !ok {
			return
		}
		e.work.Add(1)
		go func() {
			defer e.work.Done()
			domain := ""
			defer e.pollDone(q, &domain)
			domain = e.poll(ctx, q)
		}()
	}
}
