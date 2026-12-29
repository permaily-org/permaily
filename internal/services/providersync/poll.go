package providersync

import (
	"sync"

	"sync/atomic"

	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/services/notices"
	"github.com/permaily-org/permaily/internal/store"
)

// The mailboxes service's times the engine keeps to (ADR 0026, ADR 0042).
const (
	ingestDeadline = mailboxes.IngestDeadline
	clockSkew      = mailboxes.ClockSkew
	claimStale     = mailboxes.ClaimStale
)

// pollState is what one poll carries from step to step.
type pollState struct {
	// proved: the claims a step of this poll found proved under their
	// unit's nonce, not read again by its later steps (X1).
	proved  map[provedKey]bool
	q       queued
	started time.Time
	until   time.Time // the lease's
	outcome providers.Outcome
	failure *providers.Failure
	// refreshed: a 401 already made this poll refresh once. A 401 breaks
	// the grant only when the token that refresh gave failed at its first
	// call; one that read first, or after a step that ended well, is a new
	// 401, refreshed once again (found
	// by the simulation, Gmail 833, Outlook 680: an access token
	// invalidated twice in a poll asked the person to reconnect a grant
	// whose refresh still worked).
	refreshed bool
	// refreshes: the refreshes a 401 made this poll, at most
	// UnauthorizedRefreshes; last401: a body's read was refused with a
	// 401 and no body read since succeeded, so the poll ends unauthorized,
	// never OK (D33).
	refreshes int
	last401   atomic.Bool // both sides of a Graph step's turns write it (X5)
	box401    *mailboxes.ProviderBox
	// auth: the authorisation (mailboxes.AuthOf) the poll's last step
	// read with, what its outcome counts against (U5).
	auth string
	// cut counts the poll's steps that ran out of their time; progressed
	// says a call read mail or folders, or a cursor, unit or claim moved
	// (U1, V2).
	cut        int
	progressed atomic.Bool
	// readOK: a read completed; open: the claims the poll wrote and left
	// unfinished (V2, W1).
	readOK atomic.Bool
	// A limit reached on either side of a Graph turn holds further
	// deletion attempts until the next poll. Other work can continue.
	deletionsDeferred atomic.Bool
	// undone: due work the poll put off for its steps' time, or a unit an
	// earlier poll left that it did not finish (X2).
	undone   atomic.Bool
	claimsMu sync.Mutex
	open     map[string]bool
	domain   string
	// broke: this poll wrote the grant broken (or found it so).
	broke bool
	// again: the step failed in a way the next step retries (a 401 met
	// once, refreshed by the next step).
	again bool
	steps int
	// idle counts the poll's steps in a row cut before any call started.
	idle int
	// stopDue: the mailbox ended; its schedule and due minute go.
	ended bool
	// list is the poll's folder discovery (IMAP's LIST once a poll, Graph's
	// last); foldKeys the mailbox's fold# keys, read once a poll.
	// listBegan is when list began (step.listBegan).
	list      *providers.FolderList
	listBegan time.Time
	foldKeys  map[string]bool
	// settled are the folders this poll left nothing to do (F10);
	// walkShared says the poll gave the refresh walk its share (H2);
	// debtsRead that it read its folders' reset debts (owedResets).
	settled    map[string]bool
	walkShared bool
	debtsRead  bool
	// reconcileShared: the poll gave an owed reconciliation its turn
	// before the folders' rotation.
	reconcileShared bool
	// owedTried: the poll's first step tried the claims the walk owes.
	owedTried bool
	// foldList is the fold# listing under way, kept across the poll's steps
	// (V1); foldBytes what the kept fold# texts hold (FoldTextBytes).
	foldList  *foldListing
	foldBytes int
	// passedOver are the Graph folders whose fold# passed over additions
	// for place, and when (owedResets): each owes its round once a listing
	// begun after that places it included.
	passedOver map[string]time.Time
	// first is the Graph folder whose import a step deferred for its
	// time: the next step begins with it.
	first string
	// liveRead: the folders whose live delta this poll read during their
	// add-only round (X4).
	liveRead map[string]bool
	// gmailRead: the poll read Gmail's history to its end.
	gmailRead bool
	// folds are the fold# entries as this poll last read or wrote them,
	// their plain text at their version: a later step of the poll reads
	// them here, not from the store (the lease makes the poll their one
	// writer, and every write is at the version read, so a stale one only
	// fails a write, after which the poll reads them again). A step that
	// fails forgets them.
	folds map[string]foldText
	// keptFirst says the poll took a kept page's folder first (H7).
	keptFirst bool
}

// Once one deletion waits, opening the same check again in another
// step would spend provider calls and writes without moving its cursor.
// Work already opened still settles, and other folders can import mail.
func (st *step) deletionsHeld() bool {
	return st.ps != nil && st.ps.deletionsDeferred.Load()
}

// A poll deliberately holding a deletion is not a provider timeout.
func (ps *pollState) stalled() bool {
	if ps.outcome != providers.OutcomeOK || ps.steps == 0 || ps.last401.Load() || ps.progressed.Load() || ps.deletionsDeferred.Load() {
		return false
	}
	return !ps.readOK.Load() || ps.claimsOpen() || ps.undone.Load()
}

// poll is one poll of a mailbox under its lease (ADR 0042, "The lease",
// "Steps"): the schedule read, the lease taken at the version read, steps
// while PollBudget and the lease allow, then the lease released by the
// write that sets next_due. It answers the IMAP failure domain it used.
func (e *Engine) poll(ctx context.Context, q queued) string {
	se, err := e.readSchedule(ctx, q.mailbox)
	if errors.Is(err, store.ErrNotFound) {
		_ = e.cfg.Entries.DeleteEntryAt(ctx, &q.due)
		return ""
	}
	if err != nil {
		e.count("schedule_unreadable")
		return ""
	}
	now := e.now()
	if se.s.NextDue.After(now) {
		return ""
	}
	if l := se.s.Lease; l != nil && l.Holder != e.name && now.Before(l.Until.Add(clockSkew)) {
		return ""
	}
	if until, held := e.budgets.gmailHeld(now); held && se.s.Kind == contracts.MailboxGmail {
		e.release(ctx, q, se, &pollState{q: q, started: now, outcome: providers.OutcomeDailyLimit}, until)
		return ""
	}
	if now.Sub(se.s.NextDue) > PollEvery {
		// Polled later than its interval after it was due: the hourly
		// line counts it (ADR 0042, "Bounds", overload).
		e.count("overdue")
	}
	taken := *se.s
	taken.Lease = &Lease{Holder: e.name, Until: now.Add(LeaseFor)}
	ent, err := e.putSchedule(ctx, q.mailbox, &taken, se.e.Version)
	if err != nil {
		// Another enclave took it first, or the store failed: nothing done.
		return ""
	}
	se = &schedEntry{s: &taken, e: ent}
	ps := &pollState{q: q, started: now, until: taken.Lease.Until, outcome: providers.OutcomeOK}
	release, err := e.pool.Reserve(ctx, ClassPages)
	if err != nil {
		ps.outcome = providers.OutcomeBusy
		e.release(ctx, q, se, ps, time.Time{})
		return ""
	}
	defer release()
	for {
		left := e.now()
		if left.Sub(ps.started) >= PollBudget || ps.until.Sub(left) < ingestDeadline+clockSkew || ctx.Err() != nil {
			break
		}
		ps.steps++
		more := e.step(ctx, ps, se.s)
		if !more {
			break
		}
	}
	if ps.stalled() {
		// No call read mail or folders and nothing moved: nothing was
		// read, whatever the provider and however its steps ended. It
		// ends as a timeout, backed off from and shown (CheckedAt stays,
		// the backoff is the view's), never OK for ever (the sixth review,
		// U1: a slow IMAP server's every command at 24 seconds; the
		// seventh, V2: a step cut by mayStart, or one that returned with
		// nothing read, counted as progress).
		ps.outcome = providers.OutcomeTimeout
		e.count("poll_no_progress")
	}
	e.release(ctx, q, se, ps, time.Time{})
	return ps.domain
}

// IMAPSlowestCommand is the slowest an IMAP server's every command may
// answer with everything working: each call, its commands all, within its
// bound (providers.CallTimeout), the largest a presence check's (EXAMINE,
// UID SEARCH, the FETCH that confirms an absence, a LIST), and a step's
// session and a call more within its time (the sixth review, U1). Past it
// a call is a timeout, the poll a failure backed off from and shown.
const IMAPSlowestCommand = 6 * time.Second

// errPanicked is a step that panicked: recovered, it ends that step as
// unavailable, so its mailbox backs off and no other mailbox is touched.
var errPanicked = errors.New("providersync: a step panicked")

// recovered, deferred at the top of a step and of every goroutine a step
// starts, turns a panic into errPanicked in *err: counted and logged as a
// fixed kind, never its value (which may hold what is never logged). Every
// lock of the engine is held only around code that cannot panic, and every
// reservation and claim is released by its own defer, so the process and
// the other mailboxes go on.
func (e *Engine) recovered(err *error) {
	if p := recover(); p != nil {
		e.panicked()
		*err = errPanicked
	}
}

// recoverStep, deferred by step itself (recover answers only in the
// deferred call), ends a panicking step as errPanicked.
func (e *Engine) recoverStep(ps *pollState, more *bool) {
	if p := recover(); p != nil {
		e.panicked()
		ps.fail(errPanicked)
		ps.folds, ps.foldBytes = nil, 0
		*more = false
	}
}

func (e *Engine) panicked() {
	e.count("step_panic")
	e.log.Error("providersync", "kind", "step_panic")
}

// jitter is a mailbox's share of PollJitter, from its identifier.
func jitter(mailbox string) time.Duration {
	sum := sha256.Sum256([]byte("providersync jitter\x00" + mailbox))
	return time.Duration(binary.BigEndian.Uint64(sum[:8]) % uint64(PollJitter))
}

// release ends a poll: the next due minute written, then the schedule at
// the version read with the lease cleared and next_due set (the backoff
// when later), then the due minute the poll was found by deleted (T126).
// held, when set, is when an enclave-wide hold ends (Gmail's daily limit).
func (e *Engine) release(ctx context.Context, q queued, se *schedEntry, ps *pollState, held time.Time) {
	now := e.now()
	s := *se.s
	s.Lease = nil
	if ps.ended {
		e.forget(q.mailbox)
		_ = e.Unschedule(ctx, q.mailbox)
		_ = e.cfg.Entries.DeleteEntryAt(ctx, &q.due)
		e.count("ended")
		return
	}
	next := ps.started.Add(PollEvery + jitter(q.mailbox))
	if ps.last401.Load() && ps.outcome == providers.OutcomeOK {
		// A body's read refused and none read since: the mail stopped
		// (D33). Right after
		// a poll that ended so, the grant is broken, at its current
		// version (a refresh may have rotated it since), if it is still
		// the authorisation the refused token came from: a reconnection
		// since is not answered by its predecessor's refusals (U5).
		ps.outcome = providers.OutcomeUnauthorized
		if s.LastOutcome == providers.OutcomeUnauthorized && s.Auth == ps.auth && ps.box401 != nil {
			if g, err := e.cfg.Grants.Grant(ctx, *ps.box401); err == nil && g.State == mailboxes.GrantOK && mailboxes.AuthOf(g) == ps.auth {
				e.breakGrant(ctx, *ps.box401, g, providers.WhyUnauthorized)
			}
		}
	}
	if ps.outcome == s.LastOutcome && (ps.auth == "" || s.Auth == ps.auth) {
		s.Streak++
	} else {
		s.Streak = 1
	}
	s.LastOutcome = ps.outcome
	if ps.deletionsDeferred.Load() {
		s.DeletionsDeferred = true
	} else if ps.outcome == providers.OutcomeOK && ps.readOK.Load() {
		s.DeletionsDeferred = false
	}
	if ps.auth != "" {
		s.Auth = ps.auth
	}
	switch ps.outcome {
	case providers.OutcomeOK, providers.OutcomeReset:
		s.Failures, s.BackoffUntil, s.LastOK = 0, time.Time{}, now
	case providers.OutcomeDailyLimit:
		if held.IsZero() {
			held = e.budgets.holdGmail(now)
		}
		s.BackoffUntil = held
	case providers.OutcomeThrottled, providers.OutcomeUnavailable, providers.OutcomeTimeout,
		providers.OutcomeIdentity, providers.OutcomeForbidden, providers.OutcomeAuthenticationFailed, providers.OutcomeLongRetry:
		s.Failures++
		var retry time.Duration
		if ps.failure != nil {
			retry = ps.failure.RetryAfter
		}
		wait, long := e.backoff(s.Failures, retry)
		if long {
			s.LastOutcome = providers.OutcomeLongRetry
		}
		s.BackoffUntil = now.Add(wait)
	case providers.OutcomeBusy:
		next = now.Add(time.Minute)
	}
	if s.BackoffUntil.After(next) {
		next = s.BackoffUntil
	}
	s.NextDue = next
	dueWritten := true
	if err := e.putDue(ctx, q.mailbox, next); err != nil {
		// The schedule still says when: the repair remakes the due minute,
		// and the entry this poll was found by is kept, so the next pass
		// finds the mailbox again (F15).
		e.count("due_unwritten")
		dueWritten = false
	}
	if _, err := e.putSchedule(ctx, q.mailbox, &s, se.e.Version); err != nil {
		// A lease lost or skewed: the other holder's write stands.
		e.count("release_lost")
		return
	}
	if dueWritten && DuePartition(next) != q.due.Partition {
		_ = e.cfg.Entries.DeleteEntryAt(ctx, &q.due)
	}
	e.count("poll_" + string(ps.outcome))
}

// backoff is the wait after failures in a row (ADR 0042, "Quotas and
// backoff"): the provider's Retry-After as given, up to RetryAfterMax
// (longer is RetryAfterMax and long); without one 1, 5, 15 and 60 minutes,
// then hourly, each within BackoffJitter of itself.
func (e *Engine) backoff(failures int, retryAfter time.Duration) (time.Duration, bool) {
	if retryAfter > 0 {
		if retryAfter > RetryAfterMax {
			return RetryAfterMax, true
		}
		return retryAfter, false
	}
	base := Backoff[len(Backoff)-1]
	if failures >= 1 && failures <= len(Backoff) {
		base = Backoff[failures-1]
	}
	var b [8]byte
	_, _ = rand.Read(b[:])
	// float64(x*y): never fused into the sum, on any platform (bucket.refill).
	f := float64(float64(binary.BigEndian.Uint64(b[:])%10001)/10000*2) - 1 // [-1, 1]
	return time.Duration(float64(base) * (1 + float64(BackoffJitter*f))), false
}

// takeAgain says once whether the poll goes on after a failed step.
func (ps *pollState) takeAgain() bool {
	again := ps.again
	ps.again = false
	return again
}

// fail records what ended a step: its outcome and the failure that said it.
func (ps *pollState) fail(err error) {
	ps.outcome = providers.OutcomeOf(err)
	var f *providers.Failure
	if errors.As(err, &f) {
		ps.failure = f
	} else {
		ps.failure = nil
	}
}

// step is one step of a poll (ADR 0042, "Steps"): the record read strictly
// and the account's list (Importer.OpenProvider), then the grant, then the
// kind's work, every remote call and write under a context of
// IngestDeadline from before those reads. It says whether the poll goes on.
func (e *Engine) step(parent context.Context, ps *pollState, sched *Schedule) (more bool) {
	defer e.recoverStep(ps, &more)
	ctx, cancel := withDeadline(parent, e.clock, e.now().Add(ingestDeadline))
	defer cancel()
	box, err := e.cfg.Importer.OpenProvider(ctx, ps.q.mailbox)
	switch {
	case errors.Is(err, mailboxes.ErrProviderPaused):
		ps.outcome = providers.OutcomePaused
		return false
	case errors.Is(err, mailboxes.ErrProviderEnded):
		ps.outcome, ps.ended = providers.OutcomeEnded, true
		return false
	case errors.Is(err, mailboxes.ErrProviderOff):
		ps.outcome = providers.OutcomeOff
		return false
	case err != nil:
		ps.fail(err)
		return false
	}
	e.mu.Lock()
	e.accounts[box.Box.MailboxID] = box.Account
	e.seen[box.Box.MailboxID] = e.now()
	e.mu.Unlock()
	if !e.kindReady(box.Kind) {
		ps.outcome = providers.OutcomeOff
		return false
	}
	if ctx.Err() != nil {
		// The step's time passed in its strict reads: no store call after
		// it (T196); the poll goes on with another step.
		e.count("step_out_of_time")
		ps.cut++
		ps.again = true
		return ps.takeAgain()
	}
	g, err := e.cfg.Grants.Grant(ctx, box)
	if errors.Is(err, mailboxes.ErrNoGrant) {
		// needs_reauth ("Connect again"): nothing read, no notice.
		ps.outcome = providers.OutcomeBroken
		return false
	}
	if err != nil {
		ps.fail(err)
		return false
	}
	if g.State == mailboxes.GrantBroken {
		e.findBroken(ctx, box, g)
		ps.outcome, ps.broke = providers.OutcomeBroken, true
		return false
	}
	st := &step{e: e, ctx: ctx, box: box, kind: box.Kind, ps: ps}
	// What this step meets counts against the authorisation it reads with
	// (U5).
	ps.auth = mailboxes.AuthOf(g)
	cred := providers.Credential{Kind: box.Kind}
	var domainRelease func()
	switch box.Kind {
	case contracts.MailboxIMAP:
		host, ok := e.imapHost(g.IMAP.Host)
		if !ok {
			ps.outcome = providers.OutcomeOff
			return false
		}
		release, err := e.imapSession(ctx, box.Box.MailboxID, host.FailureDomain)
		if err != nil {
			ps.fail(err)
			return false
		}
		domainRelease = release
		ps.domain = host.FailureDomain
		cred.IMAP = *g.IMAP
	default:
		tok, ok := e.accessToken(ctx, st, g, sched)
		if !ok {
			return false
		}
		cred.AccessToken = tok
	}
	if domainRelease != nil {
		defer domainRelease()
	}
	adapter := e.cfg.Adapters[box.Kind]
	st.budget = &stepBudget{e: e, kind: box.Kind, id: box.Box.MailboxID}
	st.caps = adapter.Capabilities()
	src, err := adapter.Open(ctx, cred, st.budget)
	if err != nil {
		e.stepFailed(ctx, st, g, sched, err)
		return ps.takeAgain()
	}
	defer func() { _ = src.Close() }()
	defer st.budget.keepPace()
	st.src = withProgress(src, ps)
	more, err = st.run()
	if err != nil {
		e.stepFailed(ctx, st, g, sched, err)
		return ps.takeAgain()
	}
	if st.cut.Load() && st.budget.sent() == 0 {
		// Cut before any call could start: the next step, given the same
		// time, starts none either. Two in a row end the poll (found with
		// the ninth review's X2: a Graph import that never fit its step
		// played 400 steps a poll, each reading the store again).
		ps.idle++
		if ps.idle >= 2 {
			more = false
			// Nothing started, so nothing measured the pace anew: the next
			// poll measures it again rather than wait KeepFor on a pace
			// kept from a slower time (the ninth review, X1: Graph back at
			// 5 s a call waited an hour on its pace kept at 24 s).
			st.budget.forgetPace()
		}
	} else {
		ps.idle = 0
	}
	if ps.outcome == providers.OutcomeOK || ps.outcome == "" {
		ps.outcome = providers.OutcomeOK
	}
	// A step that ended well read with its token: a later 401 is a new one.
	ps.refreshed = false
	return more
}

// imapSession takes one of the enclave's IMAP sessions, and counts the
// poll against its failure domain when admission did not know it yet:
// providers.ErrBusy when the domain's IMAPPerDomain are taken.
func (e *Engine) imapSession(ctx context.Context, mailbox, domain string) (func(), error) {
	e.mu.Lock()
	switch c := e.ready.counted[mailbox]; {
	case c == domain:
	case c == "" && e.ready.domains[domain] < IMAPPerDomain:
		e.ready.domains[domain]++
		e.ready.counted[mailbox] = domain
	default:
		e.mu.Unlock()
		return nil, providers.ErrBusy
	}
	e.mu.Unlock()
	return e.pool.Reserve(ctx, ClassIMAPSession)
}

// IMAPTrial takes one of a failure domain's sessions for an IMAP trial
// login at connecting (G16): providers.ErrBusy when the domain's two are
// in use. release gives it back.
func (e *Engine) IMAPTrial(ctx context.Context, host string) (func(), error) {
	h, ok := e.imapHost(host)
	if !ok {
		return nil, providers.ErrInvalid
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.ready.domains[h.FailureDomain] >= IMAPPerDomain {
		return nil, providers.ErrBusy
	}
	e.ready.domains[h.FailureDomain]++
	var done bool
	return func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		if !done {
			done = true
			if e.ready.domains[h.FailureDomain]--; e.ready.domains[h.FailureDomain] <= 0 {
				delete(e.ready.domains, h.FailureDomain)
			}
		}
	}, nil
}

// accessToken is the access token a Gmail or Outlook step reads with: the
// one held in memory while it is more than five minutes from its end, else
// a refresh, whose rotated refresh token is written to the grant at the
// version read before the access token is used (ADR 0042, "Tokens").
func (e *Engine) accessToken(ctx context.Context, st *step, g *mailboxes.Grant, sched *Schedule) (providers.Secret, bool) {
	id := st.box.Box.MailboxID
	now := e.now()
	e.mu.Lock()
	held, ok := e.tokens[id]
	e.mu.Unlock()
	if ok && held.expires.Sub(now) > tokenMargin && held.auth == mailboxes.AuthOf(g) {
		// One of an earlier authorisation (the person connected again
		// since) is refreshed from the new one instead (U5).
		st.tokenAt = held.at
		return held.token, true
	}
	if e.cfg.Tokens == nil {
		st.ps.outcome = providers.OutcomeOff
		return providers.Secret{}, false
	}
	r := providers.Refresh{Kind: g.Kind, RefreshToken: g.RefreshToken, Scopes: g.Scopes}
	if g.Kind == contracts.MailboxOutlook {
		r.Tenant, r.Object = st.box.Subject.Tenant, st.box.Subject.Object
	}
	budget := &stepBudget{e: e, kind: g.Kind, id: id}
	got, err := e.cfg.Tokens.Refresh(ctx, r, budget)
	if err != nil {
		e.stepFailed(ctx, st, g, sched, err)
		return providers.Secret{}, false
	}
	if got.AccessToken.IsZero() {
		st.ps.outcome = providers.OutcomeUnavailable
		return providers.Secret{}, false
	}
	if !got.RefreshToken.IsZero() || !sameScopes(got.Scopes, g.Scopes) {
		next := *g
		if !got.RefreshToken.IsZero() {
			next.RefreshToken = got.RefreshToken
		}
		if len(got.Scopes) > 0 {
			next.Scopes = got.Scopes
		}
		if err := e.cfg.Grants.PutGrant(ctx, st.box, &next); err != nil {
			// Another enclave wrote first, or the person connected again:
			// this access token is dropped and the step ends.
			e.count("grant_write_lost")
			return providers.Secret{}, false
		}
		// The step goes on with the grant it wrote: a break later in the
		// step is written at that version, not lost to its own write (F13).
		*g = next
	}
	e.mu.Lock()
	e.tokens[id] = heldToken{token: got.AccessToken, expires: got.ExpiresAt, at: now, auth: mailboxes.AuthOf(g)}
	e.mu.Unlock()
	st.tokenAt = now
	return got.AccessToken, true
}

// tokenMargin: an access token within it of its end is refreshed first.
const tokenMargin = 5 * time.Minute

func sameScopes(a, b []string) bool {
	if len(a) == 0 {
		return true
	}
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func (e *Engine) dropToken(mailbox string) {
	e.mu.Lock()
	delete(e.tokens, mailbox)
	e.mu.Unlock()
}

// stepFailed decides what a failure means for the grant and the schedule
// (ADR 0042, "States", "Quotas and backoff"): invalid_grant, a refresh
// outside the allowlist, an identity that names another account and
// LOGINDISABLED break the grant at once; a second 401 after a refresh does;
// the third identity or forbidden in a row, and the second
// AUTHENTICATIONFAILED, do; anything else is the step's outcome, backed off
// from.
func (e *Engine) stepFailed(ctx context.Context, st *step, g *mailboxes.Grant, sched *Schedule, err error) {
	ps := st.ps
	if errors.Is(err, errEndWrite) && ps.progressed.Load() {
		// The step moved something durable and lost its end write: not
		// the provider's failure; the next step writes it again (V2).
		e.count("end_write_lost")
		ps.again = true
		return
	}
	if st.ctx != nil && st.ctx.Err() != nil && !errors.Is(err, errPanicked) && !errors.Is(err, providers.ErrTimeout) {
		// The step's own deadline passed while a call was under way (an
		// adapter may answer it as its own cancellation): the step ran out
		// of time, the provider did not fail; its work goes on in the next step or poll.
		// A call's own bound that came first is the provider's timeout (U1)
		// (claims it left are taken over once stale), with no backoff.
		e.count("step_out_of_time")
		ps.cut++
		ps.again = true
		return
	}
	ps.fail(err)
	// A streak counts against one authorisation: a reconnection begins
	// again (U5).
	in := func(o providers.Outcome) bool { return sched.LastOutcome == o && sched.Auth == mailboxes.AuthOf(g) }
	switch {
	case errors.Is(err, providers.ErrInvalidGrant), errors.Is(err, providers.ErrScopeRefused),
		errors.Is(err, providers.ErrIdentityMismatch), errors.Is(err, providers.ErrLoginDisabled):
		var f *providers.Failure
		errors.As(err, &f)
		e.breakGrant(ctx, st.box, g, f.Why)
	case errors.Is(err, providers.ErrUnauthorized):
		e.dropToken(st.box.Box.MailboxID)
		ps.box401 = &st.box
		if ps.refreshed && st.budget != nil && st.budget.made() < 2 || ps.refreshes >= UnauthorizedRefreshes {
			// A fresh token refused at its first call, or a 401 past this
			// poll's refreshes: the poll ends unauthorized, never OK; right
			// after a poll that ended so, the grant is broken, whatever
			// call was refused (D33).
			if in(providers.OutcomeUnauthorized) {
				e.breakGrant(ctx, st.box, g, providers.WhyUnauthorized)
			}
			return
		}
		// Refresh: the next step refreshes and tries again.
		ps.refreshed = true
		ps.refreshes++
		ps.outcome, ps.failure = providers.OutcomeOK, nil
		ps.again = true
	case errors.Is(err, providers.ErrIdentity) && in(providers.OutcomeIdentity) && sched.Streak+1 >= 3:
		e.breakGrant(ctx, st.box, g, providers.WhyIdentity)
	case errors.Is(err, providers.ErrForbidden) && in(providers.OutcomeForbidden) && sched.Streak+1 >= 3:
		e.breakGrant(ctx, st.box, g, providers.WhyForbidden)
	case errors.Is(err, providers.ErrAuthenticationFailed) && in(providers.OutcomeAuthenticationFailed):
		e.breakGrant(ctx, st.box, g, providers.WhyLoginFailed)
	case errors.Is(err, providers.ErrDailyLimit):
		e.budgets.holdGmail(e.now())
	}
}

// breakGrant writes the grant broken at the version read, with a fresh
// break_id, then queues its notice with this worker's time, then writes it
// noticed (ADR 0042, "Notices by mail", G15, H11). A write that meets
// another version writes nothing: whoever wrote first decided.
func (e *Engine) breakGrant(ctx context.Context, box mailboxes.ProviderBox, g *mailboxes.Grant, why string) {
	e.dropToken(box.Box.MailboxID)
	next := *g
	next.State, next.BrokenAt, next.BreakID, next.BrokenWhy, next.Noticed = mailboxes.GrantBroken, e.now(), random(16), why, false
	if err := e.cfg.Grants.PutGrant(ctx, box, &next); err != nil {
		e.count("break_lost")
		return
	}
	e.count("broken")
	e.findBroken(ctx, box, &next)
}

// findBroken queues the notice of a broken grant not yet noticed, with the
// finder's own time, while the break is less than NoticeWindow old, and
// then writes it noticed; past the window it writes it noticed without
// queuing (choice 45).
func (e *Engine) findBroken(ctx context.Context, box mailboxes.ProviderBox, g *mailboxes.Grant) {
	if g.State != mailboxes.GrantBroken || g.Noticed {
		return
	}
	now := e.now()
	if now.Sub(g.BrokenAt) < NoticeWindow {
		if e.cfg.Notices == nil {
			return
		}
		n := ReauthNotice(box.Account, box.Box.MailboxID, box.Kind, g.BreakID, g.BrokenWhy, now)
		if err := e.cfg.Notices.Enqueue(ctx, n); err != nil {
			// Not queued: a later finder queues it under the same key.
			e.count("notice_unqueued")
			return
		}
		e.count("notice_queued")
	}
	next := *g
	next.Noticed = true
	if err := e.cfg.Grants.PutGrant(ctx, box, &next); err != nil {
		e.count("noticed_lost")
	}
}

// ReauthNotice is the notice "Permaily can't read one of your mailboxes" of
// one break (ADR 0042, "Notices by mail"): its key is the break's
// (mailbox-needs-reauth/<mailbox>/<break_id>), its time the finder's, its
// words the kind's fixed word, IMAP's turned off said apart.
func ReauthNotice(account, mailbox string, kind contracts.MailboxKind, breakID, why string, at time.Time) notices.Notice {
	reason := notices.ReauthBroken
	if why == providers.WhyLoginDisabled {
		reason = notices.ReauthIMAPDisabled
	}
	return notices.Notice{
		Account: account, Kind: notices.KindMailboxNeedsReauth, At: at,
		Key:   notices.ReauthKey(account, mailbox, breakID),
		Facts: notices.Facts{Provider: kind, Mailbox: mailbox, Break: breakID, Reason: reason},
	}
}

// prove keeps that k was found proved, for the poll's later steps.
func (ps *pollState) prove(k provedKey) {
	if ps.proved == nil {
		ps.proved = map[provedKey]bool{}
	}
	ps.proved[k] = true
}
