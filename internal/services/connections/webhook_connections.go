package connections

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/envelope"
	"github.com/permaily-org/permaily/internal/inbox"
	"github.com/permaily-org/permaily/internal/oauth"
	"github.com/permaily-org/permaily/internal/query"
	"github.com/permaily-org/permaily/internal/rules"
	"github.com/permaily-org/permaily/internal/services/receipts"
	"github.com/permaily-org/permaily/internal/services/webhooks"
	"github.com/permaily-org/permaily/internal/store"
	"github.com/permaily-org/permaily/internal/webhook"
)

// *Service implements webhooks.Connections (ADR 0039's pull request 2):
// every answer is read from the connection's strict record (at most
// oauth.ConnectionFresh old in this enclave, at once after a change made
// through it), the account's standing, the model's gate and the account's
// rules; nothing of the queue decides anything here.

var (
	_ webhooks.Connections = webhookConnections{}
	_ WebhookAPI           = (*Service)(nil)
)

// WebhookConnections is the service as services/webhooks reads it. *Service
// has the methods but one: its Stop is the service's own (refusals.go), so
// the vendor's stop is StopWebhook, and this is the type that names it
// Stop.
func (s *Service) WebhookConnections() webhooks.Connections { return webhookConnections{s} }

type webhookConnections struct{ s *Service }

func (w webhookConnections) Subscription(ctx context.Context, id string) (*webhooks.Subscription, error) {
	return w.s.Subscription(ctx, id)
}

func (w webhookConnections) Admit(ctx context.Context, id string, m *webhooks.Match) (*webhooks.Subscription, webhooks.Permit, error) {
	return w.s.Admit(ctx, id, m)
}

func (w webhookConnections) Pending(ctx context.Context, id string, after webhooks.Progress) (*webhooks.Evaluation, error) {
	return w.s.Pending(ctx, id, after)
}

func (w webhookConnections) Recheck(ctx context.Context, id string, m webhooks.Match) (bool, error) {
	return w.s.Recheck(ctx, id, m)
}

func (w webhookConnections) Webhooks(ctx context.Context, after string, limit int) ([]string, error) {
	return w.s.Webhooks(ctx, after, limit)
}

func (w webhookConnections) Stop(ctx context.Context, id string) error {
	return w.s.StopWebhook(ctx, id)
}

// WebhookStates is what the person's page shows of the queue's state of a
// connection's webhook (services/webhooks' States: the next run, the last
// notice taken, since when and why calls fail). It decides nothing; an
// error shows the webhook without them.
type WebhookStates interface {
	States(ctx context.Context, connection string) (*contracts.ConnectionWebhook, error)
}

// connFreshAt is connFresh with the record's mark.
func (s *Service) connFreshAt(ctx context.Context, id string) (*connDoc, store.Mark, time.Time, error) {
	s.mu.Lock()
	c, ok := s.conns[id]
	s.mu.Unlock()
	if ok && s.now().Sub(c.read) < oauthFresh && c.err == nil {
		return c.doc.clone(), c.at, c.read, nil
	}
	return s.readConnAt(ctx, id)
}

// webhookConn is a connection with a webhook, read as Subscription reads
// it (from a read at most ConnectionFresh old, or now when fresh):
// webhooks.ErrNoWebhook for one that has none or was removed.
func (s *Service) webhookConn(ctx context.Context, id string, fresh bool) (*connDoc, store.Mark, time.Time, error) {
	get := s.connFreshAt
	if fresh {
		get = s.readConnAt
	}
	d, at, read, err := get(ctx, id)
	if err != nil {
		return nil, at, read, err
	}
	if d == nil || d.Webhook == nil || d.Webhook.private == nil {
		return nil, at, read, webhooks.ErrNoWebhook
	}
	return d, at, read, nil
}

// ---- the rules, as a read applies them ----

// webhookBasis is what an evaluation of d's new mail rests on: the version
// of d's record read (at) and of the account's rules a read of d applies
// now, read from the same Config.Source as every vendor's read and
// disclosureOf (rulesFor). An error, wrapping
// webhooks.ErrRulesUnavailable, when the rules cannot be read.
func (s *Service) webhookBasis(ctx context.Context, d *connDoc, at store.Mark) (webhooks.Basis, error) {
	basis := webhooks.Basis{Connection: at.Version()}
	ap, err := s.rulesFor(ctx, d.Account, d.ClientID)
	if err != nil {
		return basis, fmt.Errorf("%w: %w", webhooks.ErrRulesUnavailable, err)
	}
	basis.RulesEpoch, basis.RulesVersion = ap.Epoch, ap.Version
	return basis, nil
}

// ---- what a call rests on ----

// Subscription implements webhooks.Connections.
func (s *Service) Subscription(ctx context.Context, id string) (*webhooks.Subscription, error) {
	sub, _, err := s.subscription(ctx, id, false)
	return sub, err
}

// subscription is the connection's webhook as a call rests on it, from
// reads at most ConnectionFresh old, or made now when fresh.
func (s *Service) subscription(ctx context.Context, id string, fresh bool) (*webhooks.Subscription, *connDoc, error) {
	d, at, read, err := s.webhookConn(ctx, id, fresh)
	if err != nil {
		return nil, nil, err
	}
	w := d.Webhook
	sub := &webhooks.Subscription{
		Connection: id, Account: d.Account, ID: w.private.Subscription, ClientID: d.ClientID, URL: w.private.URL, NewMail: w.NewMail,
		Mailboxes: slices.Clone(d.Mailboxes), Schedule: copySchedule(w.Schedule), TimeZone: w.private.TimeZone, MadeAt: d.MadeAt,
		State: w.State, Delivery: s.delivery(ctx, d), ReadAt: read,
	}
	basis, rulesErr := s.webhookBasis(ctx, d, at)
	sub.Basis = basis
	readAt, why, err := s.webhookAuthority(ctx, d, fresh)
	if err != nil {
		return nil, nil, err
	}
	if why == "" {
		// What a call rests on is as old as the oldest of its reads.
		sub.ReadAt = earliest(sub.ReadAt, readAt)
	}
	switch {
	case why != "":
		sub.Why = why
	case s.callableDevices(d) == 0:
		sub.Why = webhooks.SkipNoDevice
	case w.State != contracts.WebhookOn || s.offHere(id):
		sub.Why = webhooks.SkipOff
	case sub.Delivery != contracts.DeliveryOn:
		sub.Why = webhooks.SkipModel
	case rulesErr != nil:
		sub.Why = webhooks.SkipRules
	}
	sub.Calls = sub.Why == ""
	return sub, d, nil
}

// webhookAuthority is a vendor's read's authority (authority) as a
// webhook's call, evaluation or recheck needs it, through the same
// accountAuthority: the connection live and not revoked here, its
// account's list read strictly and not closing, its standing open or not
// agreed. SkipEnded when it refuses; an error, never a skip, when the list
// cannot be read or its record is refused (ErrInvalidToken wrapping it):
// nothing calls either way. It answers the oldest instant what it used was
// read at.
func (s *Service) webhookAuthority(ctx context.Context, d *connDoc, fresh bool) (time.Time, webhooks.Skip, error) {
	if !d.live(s.now()) || s.revokedHere(d.ID, "") {
		return time.Time{}, webhooks.SkipEnded, nil
	}
	read, err := s.accountAuthority(ctx, d.Account, fresh)
	switch {
	case refusedRecord(err):
		s.count("webhook_list_refused")
		return time.Time{}, "", err
	case errors.Is(err, ErrInvalidToken):
		return time.Time{}, webhooks.SkipEnded, nil
	case err != nil:
		return time.Time{}, "", err
	}
	return read, "", nil
}

// errWebhookRefused is a connection whose authority no longer allows its
// webhook (webhookAuthority's SkipEnded): nothing of its mail is
// evaluated.
var errWebhookRefused error = &kind{"connections: the connection's webhook may no longer call"}

// callableDevices counts the devices that could fetch after a notice:
// active, not revoked here, and either exchanged or with a code that may
// still be.
func (s *Service) callableDevices(d *connDoc) int {
	now, n := s.now(), 0
	for _, dev := range d.Devices {
		if dev.State != contracts.ConnectionActive || s.revokedHere(d.ID, dev.ID) {
			continue
		}
		if dev.Code.Status != oauth.CodeExchanged && !now.Before(dev.Code.ExpiresAt) {
			continue
		}
		n++
	}
	return n
}

// admitTries bounds the reads of one Admit that a stop made meanwhile
// sends back to read again.
const admitTries = 3

// errAdmitBusy is an admission that kept meeting stops.
var errAdmitBusy error = &kind{"connections: the webhook kept changing"}

// admitCheckAtLeast is the least time Admit leaves a match's source check
// (ADR 0042, J6): a cached read that leaves it less, as one made seconds
// before by a vendor's read, is read again, so a check gets the four
// seconds of its permit's five that the record counts on, not a minute's
// deferral of a notice that goes today.
const admitCheckAtLeast = 3 * time.Second

// Admit implements webhooks.Connections: the permit is registered only if
// no stop came through this enclave since the read began, so a stop that
// returned cut every permit a call could start with. For a match, every
// one of its messages is checked again after that read and before the
// permit (ADR 0042, I3), inside the permit's freshness (J6): its WriteBy
// still counts from the read, which comes first.
func (s *Service) Admit(ctx context.Context, id string, m *webhooks.Match) (*webhooks.Subscription, webhooks.Permit, error) {
	for range admitTries {
		gen := s.permitGen(id)
		sub, d, err := s.subscription(ctx, id, false)
		if err == nil && sub.Calls && m != nil && webhookWriteBy(sub.ReadAt, d.EndsAt).Sub(s.now()) < admitSlack+admitCheckAtLeast {
			sub, d, err = s.subscription(ctx, id, true)
		}
		if err != nil || !sub.Calls {
			return sub, nil, err
		}
		writeBy := webhookWriteBy(sub.ReadAt, d.EndsAt)
		if m != nil {
			err := s.admitSources(ctx, d, m.Messages, writeBy)
			if errors.Is(err, errSourceChanged) {
				sub.Calls, sub.Why = false, webhooks.SkipChanged
				return sub, nil, nil
			}
			if err != nil {
				return nil, nil, err
			}
		}
		if p, ok := s.registerPermit(id, gen, writeBy); ok {
			return sub, p, nil
		}
	}
	return nil, nil, errAdmitBusy
}

// ---- stops ----

// StopWebhook is webhooks.Connections' Stop: the vendor's 410, written at
// the version read, its permits cut first. A connection replaced since is
// another one: nothing of the new one changes.
func (s *Service) StopWebhook(ctx context.Context, id string) error {
	return s.turnOff(ctx, id, contracts.WebhookStopped, nil, nil)
}

// WebhookOff implements WebhookAPI.
func (s *Service) WebhookOff(ctx context.Context, p Person, id string, version uint64) (*contracts.Connection, error) {
	d, at, err := s.owned(ctx, p, id)
	if err != nil {
		return nil, err
	}
	if d.Webhook == nil || d.Webhook.private == nil {
		return nil, contracts.ErrNotFound
	}
	if at.Version() != version {
		return nil, contracts.ErrConsentChanged
	}
	if err := s.turnOff(ctx, id, contracts.WebhookOff, &at, func(wctx context.Context, d *connDoc) error {
		return s.webhookOffReceipt(wctx, d)
	}); err != nil {
		return nil, err
	}
	s.count("webhook_off")
	return s.Get(ctx, p, id)
}

// turnOff writes a webhook off or stopped: marked in memory and its
// permits cut before the record is written, so no call starts writing
// after it returns. With at, only at that version (contracts
// .ErrConsentChanged otherwise, the mark taken back); without, at the
// version read, read again when another write won. A webhook already off
// or stopped stays as it is. receipt, when set, is written before the
// record, as consent is.
func (s *Service) turnOff(ctx context.Context, id string, state contracts.WebhookState, at *store.Mark, receipt func(context.Context, *connDoc) error) error {
	undo := s.markOff(id)
	for range RecordTries {
		d, mark, err := s.readConn(ctx, id)
		if err != nil {
			undo()
			return err
		}
		if d == nil || d.Webhook == nil {
			undo()
			return webhooks.ErrNoWebhook
		}
		if at != nil && mark.Version() != at.Version() {
			undo()
			return contracts.ErrConsentChanged
		}
		if d.Webhook.State != contracts.WebhookOn {
			return nil
		}
		d.Webhook.State = state
		if receipt != nil {
			if err := receipt(ctx, d); err != nil {
				undo()
				return err
			}
		}
		err = s.writeConn(ctx, d, mark, false)
		if retry(err) && at == nil {
			continue
		}
		if retry(err) {
			undo()
			return contracts.ErrConsentChanged
		}
		if err != nil {
			return err
		}
		// What an admission registered while the record was being written
		// is cut too: the mark refuses every later one.
		s.cutPermits(id)
		if s.cfg.Webhooks != nil {
			s.cfg.Webhooks.Ended(id)
		}
		return nil
	}
	return errBusy
}

// webhookOffReceipt records the person turning a webhook off, as consent,
// with the rules the connection's client applies now (Config.Source). When
// they cannot be read it names none: turning a webhook off only narrows
// what leaves, so it does not wait for them.
func (s *Service) webhookOffReceipt(ctx context.Context, d *connDoc) error {
	sc, _ := d.scope()
	var refs []rules.Ref
	if ap, err := s.rulesFor(ctx, d.Account, d.ClientID); err == nil {
		refs = refsOf(ap.Rules)
	}
	r := &receipts.Receipt{
		V: receipts.Version, Kind: receipts.KindConsent, Connection: d.ID, ClientID: d.ClientID, Vendor: d.Vendor, Resource: d.Resource,
		Formulas: consentedFormulas(sc), Rules: refs,
		Consent: &receipts.Consent{
			Allowed: true, Sentences: d.private.Shown.Sentences, Parts: d.Parts, Since: d.private.Since, EndsAt: d.EndsAt,
			Mailboxes: d.Mailboxes, ModelNotice: d.ModelNotice,
			Webhook: &receipts.ConsentWebhook{
				Host: webhookHost(d.Webhook.private.URL), NewMail: d.Webhook.NewMail, Schedule: copySchedule(d.Webhook.Schedule),
				TimeZone: d.Webhook.private.TimeZone, State: contracts.WebhookOff,
			},
		},
	}
	return s.writeReceipt(ctx, d.Account, r, time.Time{})
}

// subscribe tells the queue of a connection just made with a webhook,
// after its record and before its code: an error fails the approval.
func (s *Service) subscribe(ctx context.Context, d *connDoc) error {
	if d.Webhook == nil {
		return nil
	}
	w := d.Webhook
	return s.cfg.Webhooks.Subscribe(ctx, webhooks.Subscription{
		Connection: d.ID, Account: d.Account, ID: w.private.Subscription, ClientID: d.ClientID, URL: w.private.URL, NewMail: w.NewMail,
		Mailboxes: slices.Clone(d.Mailboxes), Schedule: copySchedule(w.Schedule), TimeZone: w.private.TimeZone, MadeAt: d.MadeAt,
		State: w.State, Calls: true, Delivery: s.delivery(ctx, d), ReadAt: s.now(),
	})
}

// webhookEnded hints the queue that a connection ended here.
func (s *Service) webhookEnded(id string) {
	if s.cfg.Webhooks != nil {
		s.cfg.Webhooks.Ended(id)
	}
}

// ---- every webhook, from the records ----

// webhooksListedFor is how long the listing Webhooks made for its first
// page serves the pages after it.
const webhooksListedFor = 10 * time.Minute

// Webhooks implements webhooks.Connections: every connection whose strict
// record holds a webhook, found from the connections' own records (the
// service's index of accounts, which the queue never writes, each
// account's strict list, each connection's strict record), in the order of
// their identifiers. The first page ("" after) lists them again; the
// pages after it are cut from that listing while it is younger than
// webhooksListedFor, and list again after.
func (s *Service) Webhooks(ctx context.Context, after string, limit int) ([]string, error) {
	if limit < 1 {
		return nil, nil
	}
	s.mu.Lock()
	all, read := s.hooks.listed, s.hooks.listedRead
	s.mu.Unlock()
	if after == "" || all == nil || s.now().Sub(read) >= webhooksListedFor {
		var err error
		if all, err = s.listWebhooks(ctx); err != nil {
			return nil, err
		}
		s.mu.Lock()
		s.hooks.listed, s.hooks.listedRead = all, s.now()
		s.mu.Unlock()
	}
	i, _ := slices.BinarySearch(all, after)
	if i < len(all) && all[i] == after {
		i++
	}
	return slices.Clone(all[i:min(len(all), i+limit)]), nil
}

// listWebhooks walks every account the service's index names.
func (s *Service) listWebhooks(ctx context.Context) ([]string, error) {
	out := []string{}
	after := ""
	for {
		entries, err := s.cfg.Entries.ListEntries(ctx, partitionAccounts, "", after, sweepPage)
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			after = e.Key
			raw, err := envelope.Verified(s.signKey, e.Value, entryAAD(partitionAccounts, e.Key))
			if err != nil || string(raw) != strconv.Quote(e.Key) {
				continue // not written by this deployment
			}
			ids, err := s.accountWebhooks(ctx, e.Key)
			if err != nil {
				return nil, err
			}
			out = append(out, ids...)
		}
		if len(entries) < sweepPage {
			break
		}
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// accountWebhooks are the connections of an account's list whose records
// hold a webhook. Storage that cannot be read fails the listing (the
// repair tries again); a record refused (lost, rolled back, forked) gives
// no mail and makes no notice, and is not listed. Not listed drops nothing
// by itself: the repair drops a queue's entry only once a strict read of
// its connection finds it no longer calls.
func (s *Service) accountWebhooks(ctx context.Context, account string) ([]string, error) {
	l, _, err := s.readList(ctx, account)
	if err != nil || l == nil {
		return nil, err
	}
	var out []string
	for _, m := range l.Members {
		if m.Pending {
			continue
		}
		d, _, err := s.readConn(ctx, m.ID)
		if refusedRecord(err) {
			s.count("webhook_record_refused")
			continue
		}
		if err != nil {
			return nil, err
		}
		if d != nil && d.Account == account && d.Webhook != nil {
			out = append(out, d.ID)
		}
	}
	return out, nil
}

// ---- new mail ----

// Pending implements webhooks.Connections: the connection's new mail after
// the progress, oldest first, each message evaluated once as a read of the
// connection would evaluate it (inbox.Discloser.Message with the
// disclosure Service.Disclosure builds, disclosureOf), at most webhook.ArrivalPage, the late sweep's first.
// Nothing is evaluated while the model cannot be asked for the account or
// its rules cannot be read.
func (s *Service) Pending(ctx context.Context, id string, after webhooks.Progress) (*webhooks.Evaluation, error) {
	d, at, _, err := s.webhookConn(ctx, id, false)
	if err != nil {
		return nil, err
	}
	if _, why, err := s.webhookAuthority(ctx, d, false); err != nil {
		return nil, err
	} else if why != "" {
		return nil, errWebhookRefused
	}
	if s.delivery(ctx, d) != contracts.DeliveryOn {
		return nil, contracts.ErrModelUnavailable
	}
	// The disclosure a read of the connection applies now (Service.Disclosure):
	// a notice is told only of mail the vendor's fetch would get.
	disc, ap, err := s.disclosureOf(ctx, d)
	if errors.Is(err, ErrUnavailable) { // the rules could not be read
		return nil, fmt.Errorf("%w: %w", webhooks.ErrRulesUnavailable, err)
	}
	if err != nil {
		return nil, err
	}
	basis := webhooks.Basis{Connection: at.Version(), RulesEpoch: ap.Epoch, RulesVersion: ap.Version}
	floor := after.Cursor.Received.Add(-webhook.ArrivalLag)
	if after.LateFrom.After(floor) {
		floor = after.LateFrom
	}
	boxes := map[string]inbox.Box{}
	var cands []webhooks.Cursor
	for _, mbx := range d.Mailboxes {
		box, err := s.cfg.Mailboxes.OpenForConnection(ctx, d.Account, mbx)
		if errors.Is(err, contracts.ErrNotFound) || errors.Is(err, contracts.ErrSourceClosed) {
			// The mailbox was removed, or the image closes it to vendors
			// (ADR 0042, "The owner's legal gate"): nothing of it is told,
			// and the connection's other mailboxes go on.
			continue
		}
		if err != nil {
			return nil, err
		}
		boxes[mbx] = box
		found, err := s.arrivals(ctx, box, after, floor)
		if err != nil {
			return nil, err
		}
		cands = append(cands, found...)
	}
	slices.SortFunc(cands, webhooks.Cursor.Compare)
	more := len(cands) > webhook.ArrivalPage
	cands = cands[:min(len(cands), webhook.ArrivalPage)]
	through := after.Cursor
	recent := slices.Clone(after.Recent)
	var leave []webhooks.Cursor
	ask := s.asking(ctx, disc)
	for _, c := range cands {
		box := boxes[c.Mailbox]
		// A provider's history never notifies, and a message whose deletion
		// committed is passed over as not found (ADR 0042, choice 7, J1),
		// before anything of it is evaluated.
		over, err := s.passedOver(ctx, box, c.Message)
		if err != nil {
			return nil, err
		}
		var o inbox.Outcome
		if !over {
			o, err = s.cfg.Discloser.Message(ask, box, disc, c.Message)
		}
		switch {
		case over, errors.Is(err, contracts.ErrNotFound):
		case err != nil:
			return nil, err
		case o.Disclosed != nil:
			// A provider message whose mirrored deletion committed is passed
			// over too (K3), so the rewind never remakes a notice from it.
			mirrored, err := s.cfg.Sources.Mirrored(ctx, box, c.Message)
			if errors.Is(err, contracts.ErrNotFound) {
				mirrored, err = true, nil // gone since: as not found
			}
			if err != nil {
				return nil, err
			}
			if !mirrored {
				leave = append(leave, c)
			}
		}
		if c.Compare(through) > 0 {
			through = c
		}
		recent = append(recent, c)
	}
	e := &webhooks.Evaluation{More: more, Through: webhooks.Progress{Cursor: through}}
	e.Through.Recent, e.Through.LateFrom = webhooks.Window(through, recent, after.LateFrom)
	if len(leave) > 0 {
		from := after
		from.Recent = slices.Clone(after.Recent)
		e.Match = &webhooks.Match{Basis: basis, From: from, Messages: leave[:min(len(leave), webhook.MatchMessagesMax)]}
	}
	return e, nil
}

// arrivalWindow is the first span arrivals reads at once, doubled while it
// finds too few; arrivalWalkMax bounds the messages one span reads, halved
// below it (never under a millisecond) when a burst fills it.
const (
	arrivalWindow  = time.Minute
	arrivalWalkMax = 1000
)

// everythingDisclosure lists a mailbox's messages without evaluating
// anything of a connection: every message leaves it, with no part read.
func everythingDisclosure(account string) inbox.Disclosure {
	return inbox.Disclosure{Formulas: []*query.Canonical{everything()}, Account: account}
}

// arrivals are a mailbox's messages a pass of Pending evaluates: received
// at or after floor, and either after the progress's cursor or within the
// late sweep and not in its Recent, oldest first, at most
// webhook.ArrivalPage + 1 (enough to say More). Messages are found by
// their identifiers, which begin with their received time
// (inbox.NewMessageID): spans of time from floor up, each read newest
// first below its end.
func (s *Service) arrivals(ctx context.Context, box inbox.Box, after webhooks.Progress, floor time.Time) ([]webhooks.Cursor, error) {
	list := everythingDisclosure("")
	if epoch := time.Unix(0, 0); floor.Before(epoch) {
		floor = epoch
	}
	end := s.now().Add(webhook.ArrivalLag)
	var out []webhooks.Cursor
	lo, span := floor, arrivalWindow
	for !lo.After(end) && len(out) <= webhook.ArrivalPage {
		hi := lo.Add(span)
		bound := arrivalWalkMax
		if span <= time.Millisecond {
			bound = 0 // a millisecond is never split: read it whole
		}
		got, full, err := s.arrivalSpan(ctx, box, list, lo, hi, bound)
		if err != nil {
			return nil, err
		}
		if full {
			span /= 2
			continue
		}
		for _, c := range got {
			if c.Compare(after.Cursor) > 0 || !slices.Contains(after.Recent, c) {
				out = append(out, c)
			}
		}
		lo, span = hi, span*2
	}
	return out, nil
}

// idBefore is the smallest message identifier of the instant t
// (inbox.NewMessageID): every message received before t is below it.
func idBefore(t time.Time) string {
	return fmt.Sprintf("%016x%016x", uint64(t.UnixNano()), 0) //nolint:gosec // after 1970
}

// arrivalSpan is a mailbox's messages received in [lo, hi), oldest first,
// and whether the span held more than bound (0: no bound).
func (s *Service) arrivalSpan(ctx context.Context, box inbox.Box, list inbox.Disclosure, lo, hi time.Time, bound int) ([]webhooks.Cursor, bool, error) {
	var got []webhooks.Cursor
	before := idBefore(hi)
	for {
		page, err := s.cfg.Discloser.Page(ctx, box, list, before, inbox.DiscloseMaxLimit)
		if err != nil {
			return nil, false, err
		}
		for _, it := range page.Items {
			if it.Disclosed == nil {
				continue
			}
			at := it.Disclosed.Message.ReceivedAt
			if at.Before(lo) {
				slices.Reverse(got)
				return got, false, nil
			}
			if !at.Before(hi) {
				continue
			}
			got = append(got, webhooks.Cursor{Received: at, Mailbox: box.MailboxID, Message: it.Disclosed.ID})
			if bound > 0 && len(got) > bound {
				return nil, true, nil
			}
		}
		if page.Next == "" {
			break
		}
		before = page.Next
	}
	slices.Reverse(got)
	return got, false, nil
}

// Recheck implements webhooks.Connections: the basis read now, then every
// message of the match (checkSources).
func (s *Service) Recheck(ctx context.Context, id string, m webhooks.Match) (bool, error) {
	d, at, _, err := s.webhookConn(ctx, id, false)
	if err != nil {
		return false, err
	}
	if _, why, err := s.webhookAuthority(ctx, d, false); err != nil || why != "" {
		return false, err
	}
	basis, err := s.webhookBasis(ctx, d, at)
	if err != nil {
		return false, err
	}
	if basis != m.Basis {
		return false, nil
	}
	switch err := s.checkSources(ctx, d, m.Messages); {
	case errors.Is(err, errSourceChanged):
		return false, nil
	case err != nil:
		return false, err
	}
	return true, nil
}
