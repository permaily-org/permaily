package connections

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/inbox"
	"github.com/permaily-org/permaily/internal/services/webhooks"
)

// The sources of a webhook's notice (ADR 0042, "A frozen webhook notice and
// its sources"): a notice's body is frozen at its first attempt from the
// messages of its match, so it is sent only while every one of them still
// opens for the connection, under the image's policy, with no deletion
// committed. Recheck checks them before every attempt and Admit again after
// the read that admits it (G8, H5, I3); only a confirmed change discards the
// notice, and any other failure keeps it for a minute later (I5, J6).

// Sources is what those checks, and the evaluation that makes a match, read
// of a stored message besides what the discloser gives: inbox.Reader's Gone,
// Mirrored and History (ADR 0042's pull request 1). Each
// reads one message of an opened box and answers an error only when it
// could not read; contracts.ErrNotFound is the message's absence.
type Sources interface {
	// Gone says whether the message's deletion mark is there (J1): a
	// person's delete commits at it, before the item goes.
	Gone(ctx context.Context, b inbox.Box, id string) (bool, error)
	// Mirrored says whether a provider message's copy is deleted by its
	// claim (K3): the claim its StoredMeta.Claim names deleting, gone,
	// excluded, another copy's, or missing. A forwarded message names no
	// provider claim: false, and no claim is read.
	Mirrored(ctx context.Context, b inbox.Box, id string) (bool, error)
	// History says whether the message's StoredMeta.Origin is history: a
	// provider's past, which never notifies (choice 7). A forwarded
	// message's is not.
	History(ctx context.Context, b inbox.Box, id string) (bool, error)
}

// inbox's Reader on the deployment's one table is the Sources the image
// composes.
var _ Sources = inbox.Reader(nil)

// sourceReadsAtOnce bounds the store reads one check makes at once (ADR
// 0042, J6): marks, items and claims, four at a time.
const sourceReadsAtOnce = 4

// admitSlack is how long before a permit's WriteBy Admit's check must end
// (J6): a check that passes leaves the send at least that.
const admitSlack = time.Second

// errSourceChanged is a source confirmed changed: its mailbox no longer the
// connection's, gone (contracts.ErrNotFound) or closed to it
// (contracts.ErrSourceClosed), or its message marked deleted, gone, past
// its retention, or deleted by its claim.
var errSourceChanged error = &kind{"connections: a source of the match changed"}

// unavailable wraps an error reading a source as webhooks'
// ErrSourceUnavailable: a frozen notice is kept, not discarded.
func unavailable(err error) error {
	return fmt.Errorf("%w: %w", webhooks.ErrSourceUnavailable, err)
}

// checkSources checks every message of msgs for d's connection: nil when
// every one still opens with no deletion committed; errSourceChanged when
// one is confirmed changed, which wins over any that could not be read;
// webhooks.ErrSourceUnavailable when none changed and one could not be
// checked. Each mailbox is opened once (at most an account's
// mailboxes.MaxMailboxes, K9), after the caller's read of the connection,
// and each message read in order: its mark, its item, its claim (J1, K3),
// sourceReadsAtOnce at a time. An empty match never stands.
func (s *Service) checkSources(ctx context.Context, d *connDoc, msgs []webhooks.Cursor) error {
	if len(msgs) == 0 {
		return errSourceChanged
	}
	if s.cfg.Sources == nil {
		return unavailable(errNoSources)
	}
	// Every mailbox is tried once, whether its opening succeeds or not: a
	// mailbox that fails for now is not asked again for each of its
	// contributors (each try holding the check), and the others are still
	// opened, so a confirmed change in one of them is found.
	boxes := map[string]inbox.Box{}
	tried := map[string]bool{}
	var failed error
	for _, c := range msgs {
		if !slices.Contains(d.Mailboxes, c.Mailbox) {
			return errSourceChanged
		}
		if tried[c.Mailbox] {
			continue
		}
		tried[c.Mailbox] = true
		box, err := s.cfg.Mailboxes.OpenForConnection(ctx, d.Account, c.Mailbox)
		switch {
		case errors.Is(err, contracts.ErrNotFound), errors.Is(err, contracts.ErrSourceClosed):
			return errSourceChanged
		case err != nil:
			failed = cmpErr(failed, err)
			continue
		}
		boxes[c.Mailbox] = box
	}
	var (
		mu      sync.Mutex
		changed bool
		wg      sync.WaitGroup
	)
	sem := make(chan struct{}, sourceReadsAtOnce)
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	for _, c := range msgs {
		box, ok := boxes[c.Mailbox]
		if !ok {
			continue
		}
		wg.Go(func() {
			select {
			case sem <- struct{}{}:
			case <-cctx.Done():
				mu.Lock()
				failed = cmpErr(failed, cctx.Err())
				mu.Unlock()
				return
			}
			defer func() { <-sem }()
			err := s.checkSource(cctx, box, d.Account, c.Message)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case errors.Is(err, errSourceChanged):
				changed = true
				cancel() // the others need not finish: the notice is remade
			case err != nil:
				failed = cmpErr(failed, err)
			}
		})
	}
	wg.Wait()
	switch {
	case changed:
		return errSourceChanged
	case failed != nil:
		return unavailable(failed)
	case ctx.Err() != nil:
		return unavailable(ctx.Err())
	}
	return nil
}

// cmpErr keeps the first error.
func cmpErr(first, next error) error {
	if first != nil {
		return first
	}
	return next
}

// errNoSources is a service given no Sources: nothing can be checked, so
// nothing is told.
var errNoSources error = &kind{"connections: no sources to check"}

// checkSource is one message's check, in the order the record sets (J1,
// K3): the deletion mark first (written before the item goes, swept only
// after it), then the item as the discloser reads it (there, and within
// its retention), then, for a provider message, its claim.
func (s *Service) checkSource(ctx context.Context, box inbox.Box, account, id string) error {
	gone, err := s.cfg.Sources.Gone(ctx, box, id)
	switch {
	case errors.Is(err, contracts.ErrNotFound):
		return errSourceChanged
	case err != nil:
		return err
	case gone:
		return errSourceChanged
	}
	o, err := s.cfg.Discloser.Message(ctx, box, everythingDisclosure(account), id)
	switch {
	case errors.Is(err, contracts.ErrNotFound):
		return errSourceChanged
	case err != nil:
		return err
	case o.Disclosed == nil:
		return errSourceChanged
	}
	mirrored, err := s.cfg.Sources.Mirrored(ctx, box, id)
	switch {
	case errors.Is(err, contracts.ErrNotFound):
		return errSourceChanged
	case err != nil:
		return err
	case mirrored:
		return errSourceChanged
	}
	return nil
}

// admitSources is checkSources inside Admit (J6): under a context that ends
// admitSlack before the permit's writeBy, on the service's clock and on the
// machine's, so a check that passes leaves the send at least that; one that
// does not finish by then is webhooks.ErrSourceUnavailable.
func (s *Service) admitSources(ctx context.Context, d *connDoc, msgs []webhooks.Cursor, writeBy time.Time) error {
	by := writeBy.Add(-admitSlack)
	left := by.Sub(s.now())
	if left <= 0 {
		return unavailable(context.DeadlineExceeded)
	}
	cctx, cancel := context.WithTimeout(ctx, left)
	defer cancel()
	if err := s.checkSources(cctx, d, msgs); err != nil {
		return err
	}
	if !s.now().Before(by) {
		return unavailable(context.DeadlineExceeded)
	}
	return nil
}

// passedOver says whether the evaluation passes a message over before it
// is evaluated (ADR 0042): one from a provider's history (choice 7), or one
// whose deletion mark is there (J1), as if it were not found. An error when
// either could not be read.
func (s *Service) passedOver(ctx context.Context, box inbox.Box, id string) (bool, error) {
	if s.cfg.Sources == nil {
		return false, errNoSources
	}
	history, err := s.cfg.Sources.History(ctx, box, id)
	if err == nil && !history {
		history, err = s.cfg.Sources.Gone(ctx, box, id)
	}
	if errors.Is(err, contracts.ErrNotFound) {
		return true, nil
	}
	return history, err
}
