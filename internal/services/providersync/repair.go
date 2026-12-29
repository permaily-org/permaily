package providersync

import (
	"context"
	"errors"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/envelope"
	"github.com/permaily-org/permaily/internal/inbox"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/services/notices"
	"github.com/permaily-org/permaily/internal/store"
)

// indexPage is how many identifiers a page of the repair's walk reads.
const indexPage = 1000

// Repair is the hourly repair (ADR 0042, "The repair", G13, H10): it walks
// ADR 0026's index of mailboxes, reads each provider mailbox's record and
// its account's list strictly (Importer.OpenProvider: active and listed),
// remakes a missing schedule entry, or a due minute of now for a schedule
// whose next_due has passed and whose due minute is not there, only for a
// mailbox that passes both, deletes the schedule entry of one that has
// ended, and queues a broken grant's notice not yet queued. It dispatches as
// it goes, and makes the ordinary passes that fall due during its walk.
func (e *Engine) Repair(ctx context.Context) {
	if e.cfg.Index == nil {
		return
	}
	after, passed := "", e.now()
	for ctx.Err() == nil {
		ids, err := e.cfg.Index(ctx, after, indexPage)
		if err != nil {
			e.count("repair_failed")
			return
		}
		for _, id := range ids {
			if ctx.Err() != nil {
				return
			}
			e.repairOne(ctx, id)
			after = id
			// What it held ready runs now, not once the whole index is
			// walked; and a walk longer than passEvery gives way to the
			// ordinary pass that Run would make meanwhile, for the mail due
			// since and the leases that ended (the twelfth review, R12.1:
			// 2,000 overdue mailboxes at 500 ms a read, first poll after 34
			// minutes), a deep pass left unfinished going on in them as in
			// Run's (the thirteenth, R13.2).
			e.dispatch(ctx)
			if e.now().Sub(passed) >= passEvery {
				e.Pass(ctx, e.deepPending())
				passed = e.now()
			}
		}
		if len(ids) < indexPage {
			return
		}
	}
}

func (e *Engine) repairOne(parent context.Context, id string) {
	if !validMailbox(id) {
		return
	}
	ctx, cancel := withDeadline(parent, e.clock, e.now().Add(ingestDeadline))
	defer cancel()
	se, err := e.readSchedule(ctx, id)
	missing := errors.Is(err, store.ErrNotFound)
	if err != nil && !missing && !errors.Is(err, ErrCodec) {
		return
	}
	box, err := e.cfg.Importer.OpenProvider(ctx, id)
	switch {
	case errors.Is(err, mailboxes.ErrProviderEnded):
		// Not a provider mailbox, or one that ended: its schedule goes.
		if !missing {
			_ = e.Unschedule(ctx, id)
			e.count("repair_dropped")
		}
		return
	case err != nil:
		// Paused, off, or not read now: nothing remade.
		return
	}
	switch {
	case missing:
		if e.Schedule(ctx, id, box.Kind) == nil {
			e.count("repair_scheduled")
		}
	case se != nil && !se.s.NextDue.After(e.now()):
		// Overdue: its due entry, or a due minute of now written for it,
		// is weighed at once as a pass's scan would (R11.3: the repair
		// reads every schedule hourly and at start, so a mailbox whose due
		// minute no scan reaches, or which has none, waits at most this
		// pass, and its lease, not a walk of the due index).
		now := e.now()
		ent, err := e.cfg.Entries.GetEntry(ctx, DuePartition(se.s.NextDue), id)
		if errors.Is(err, store.ErrNotFound) {
			if e.putDue(ctx, id, now) == nil {
				e.count("repair_due")
				ent, err = e.cfg.Entries.GetEntry(ctx, DuePartition(now), id)
			}
		}
		if err == nil && ent != nil {
			// Its account, read here, so the admission counts it before
			// the mailbox's first poll in this enclave (R13.3).
			e.mu.Lock()
			e.accounts[id], e.seen[id] = box.Account, now
			e.mu.Unlock()
			e.weigh(ctx, *ent, se)
		}
	}
	if g, err := e.cfg.Grants.Grant(ctx, box); err == nil && g.State == mailboxes.GrantBroken && !g.Noticed {
		e.findBroken(ctx, box, g)
	}
}

// NoticeCurrent is notices.Config.Current: right before a "Permaily can't
// read one of your mailboxes" is delivered, whether its mailbox's grant is
// still broken by the same break (ADR 0042, "Notices by mail"). A grant
// mended or broken again, and a mailbox that ended, say false: the notice
// is dropped. Anything that cannot be read now is an error: tried again.
func (e *Engine) NoticeCurrent(ctx context.Context, n notices.Notice) (bool, error) {
	if n.Kind != notices.KindMailboxNeedsReauth {
		return false, notices.ErrInvalid
	}
	box, err := e.cfg.Importer.OpenProvider(ctx, n.Facts.Mailbox)
	switch {
	case errors.Is(err, mailboxes.ErrProviderEnded):
		return false, nil
	case err != nil:
		return false, err
	}
	if box.Account != n.Account {
		return false, nil
	}
	g, err := e.cfg.Grants.Grant(ctx, box)
	if errors.Is(err, mailboxes.ErrNoGrant) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return g.State == mailboxes.GrantBroken && g.BreakID == n.Facts.Break, nil
}

// SyncView implements mailboxes.SyncViewer: how a provider mailbox's
// reading stands, from its sync state and its schedule (ADR 0042,
// "States"). The state is backoff while the schedule's backoff_until is
// later than now, else the sync state's phase (importing before the first
// poll); provider_off while this enclave cannot read the kind (its
// operator secret removed).
func (e *Engine) SyncView(ctx context.Context, b inbox.Box, kind contracts.MailboxKind) (contracts.MailboxState, contracts.MailboxSync, error) {
	var out contracts.MailboxSync
	if !e.kindReady(kind) {
		return contracts.MailboxProviderOff, out, nil
	}
	state := contracts.MailboxImporting
	ent, err := e.cfg.Entries.GetEntry(ctx, inbox.Partition(b.MailboxID), mailboxes.KeySync)
	switch {
	case errors.Is(err, store.ErrNotFound):
	case err != nil:
		return "", out, err
	default:
		plain, err := envelope.OpenText(b.Key, ent.Value, envelope.AAD(PurposeSync, b.MailboxID, mailboxes.KeySync))
		if err == nil {
			if s, err := UnmarshalSyncOf(plain, kind); err == nil {
				state = map[Phase]contracts.MailboxState{
					PhaseImporting: contracts.MailboxImporting, PhaseSyncing: contracts.MailboxSyncing, PhaseResyncing: contracts.MailboxResyncing,
				}[s.Phase]
				// The running estimate; once the import ended, its result,
				// frozen, and never fewer messages not copied than it
				// counted (ImportCounts).
				out.Imported = contracts.MailboxImported{Stored: s.Import.Stored, Bounded: s.Import.StoppedWhy != ""}
				out.TooLarge, out.TooComplex, out.PartialFolders, out.CaughtUp = s.TooLarge, s.TooComplex, s.PartialFolders, s.CaughtUp
				if r := s.Import.Result; r != nil {
					out.Imported.Stored = r.Stored
					out.TooLarge, out.TooComplex = max(out.TooLarge, r.TooLarge), max(out.TooComplex, r.TooComplex)
				}
			}
		}
	}
	se, err := e.readSchedule(ctx, b.MailboxID)
	switch {
	case errors.Is(err, store.ErrNotFound), errors.Is(err, ErrCodec):
	case err != nil:
		return "", out, err
	default:
		out.CheckedAt = se.s.LastOK
		out.DeletionsDeferred = se.s.DeletionsDeferred
		if se.s.BackoffUntil.After(e.now()) {
			state, out.BackoffUntil = contracts.MailboxBackoff, se.s.BackoffUntil
		}
	}
	return state, out, nil
}
