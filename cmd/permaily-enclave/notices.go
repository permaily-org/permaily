package main

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/permaily-org/permaily/internal/services/accounts"
	"github.com/permaily-org/permaily/internal/services/notices"
	"github.com/permaily-org/permaily/pkg/attestation"
)

// noticesParts is what the queue of the notices about connections is
// composed of (ADR 0041, pull request 7).
type noticesParts struct {
	// entries keeps the queue and its marks (notices#queue, notices#sent),
	// signed with the root secret's key for notices.PurposeSign.
	entries notices.Storage
	keys    notices.Keys
	now     func() time.Time
	// log takes the kind and the outcome of what the queue does, never an
	// account, a key, an address or an error's words.
	log *slog.Logger
}

// composedNotices is the queue and the Deliverer it sends through: the
// accounts service, which is composed after the queue because it is given
// the queue (the sign-out notice) and then given to it (deliverBy).
type composedNotices struct {
	svc *notices.Service
	to  *lateDeliverer
	// current is the provider engine's check of a broken grant's notice
	// (notices.Config.Current), given once the engine is made (checkBy):
	// until then, and in a dormant image that composes none, such a notice
	// is refused as with no check, never sent unchecked.
	current atomic.Pointer[func(context.Context, notices.Notice) (bool, error)]
}

// composeNotices is the queue of the notices about connections (ADR 0041,
// "The queue"): its entries and marks in the deployment's table, signed
// with a key of the root secret, words and sent by accounts' Deliver
// through accounts' Mailer (SES, behind the watch of ADR 0021), once
// deliverBy has given it accounts. Until then an attempt fails and is tried
// again, as any attempt that cannot send now.
func composeNotices(n noticesParts) (*composedNotices, error) {
	to := &lateDeliverer{}
	c := &composedNotices{to: to}
	svc, err := notices.New(notices.Config{Entries: n.entries, Keys: n.keys, Deliverer: to, Now: n.now, Log: n.log, Current: c.check})
	if err != nil {
		return nil, err
	}
	c.svc = svc
	return c, nil
}

// check is notices.Config.Current: the engine's NoticeCurrent once it is
// given, else errNoEngine. A dormant image has no engine, yet its queue
// may read a broken grant's notice an open image queued before a rollback
// (the code review of #314, 1): refused, it would be deleted while the
// grant stays noticed, and the person never told of that break. Failing
// instead, the attempt is tried again on the queue's backoff (a minute,
// doubling to an hour: about thirty attempts in the notice's day), so the
// notice waits until an open image's engine checks and sends it, or is
// dropped unsent at the end of its day; the person then sees the mailbox
// as needing its connection again in the app, and no mail of that break.
func (c *composedNotices) check(ctx context.Context, n notices.Notice) (bool, error) {
	if f := c.current.Load(); f != nil {
		return (*f)(ctx, n)
	}
	return false, errNoEngine
}

// errNoEngine is the check of a broken grant's notice in an image with no
// engine: a failure the queue tries again, never a refusal.
var errNoEngine = errors.New("notices: no provider engine to check a broken grant's notice")

// checkBy gives the queue the provider engine's check (ADR 0042, "Notices
// by mail"): the composition calls it once the engine is made.
func (c *composedNotices) checkBy(f func(context.Context, notices.Notice) (bool, error)) {
	c.current.Store(&f)
}

// deliverBy makes a the queue's Deliverer. The composition calls it once,
// right after a is made with the queue.
func (c *composedNotices) deliverBy(a *accounts.Service) { c.to.a.Store(a) }

// status is /status's mail.notices: this enclave's counts (ADR 0041, "What
// /status and permaily-verify show").
func (c *composedNotices) status() *attestation.NoticesStatus {
	st := c.svc.Status()
	return &st
}

// runNotices runs the queue's runner in every enclave, a pass every
// notices.RunEvery, until ctx ends. The attempts under way then go on
// until stopNotices waits for them.
func runNotices(ctx context.Context, c *composedNotices) { go c.svc.Run(ctx) }

// noticesStopMax bounds a stop's wait for the notices' attempts under way:
// shorter than stopMax, and waited for while the server and the
// connections stop, so the stop keeps its budget.
const noticesStopMax = 15 * time.Second

// stopNotices ends the queue's work at a stop (the code review of ADR
// 0041's pull request 7, 1): it admits no attempt more, and waits, within
// noticesStopMax, for the runner and for the attempts under way, so a send
// SES accepted is marked and not sent again. It returns an error, and logs
// it by its kind, when they did not finish: those are abandoned, and sent
// again once their leases end (at least once).
func stopNotices(c *composedNotices, log *slog.Logger) error {
	return stopNoticesWithin(c, log, noticesStopMax)
}

func stopNoticesWithin(c *composedNotices, log *slog.Logger, within time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), within)
	defer cancel()
	if c.svc.Stop(ctx) != nil {
		log.Error("notices: the attempts under way did not finish at the stop", "kind", "notices")
		return errors.New("notices: the attempts under way did not finish at the stop")
	}
	return nil
}

// errNoDeliverer is an attempt made before accounts were given to the
// queue: tried again, as one that could not send now.
var errNoDeliverer = errors.New("the queue of notices has no Deliverer yet")

// lateDeliverer is accounts' Deliver once it is given (deliverBy).
type lateDeliverer struct {
	a atomic.Pointer[accounts.Service]
}

var _ notices.Deliverer = (*lateDeliverer)(nil)

// Deliver implements notices.Deliverer.
func (d *lateDeliverer) Deliver(ctx context.Context, n notices.Notice) error {
	a := d.a.Load()
	if a == nil {
		return errNoDeliverer
	}
	return a.Deliver(ctx, n)
}
