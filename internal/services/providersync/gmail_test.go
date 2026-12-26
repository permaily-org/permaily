package providersync_test

import (
	"strconv"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/inbox"
	"github.com/permaily-org/permaily/internal/services/providersync/providersynctest"
	"github.com/permaily-org/permaily/internal/store"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/providerstest"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/services/providersync"
)

// T27: Gmail's history of added, SPAM, TRASH, archived, deleted and
// restored from trash: stored, deleted, deleted, kept, deleted, a new copy.
func TestT27GmailHistory(t *testing.T) {
	w := newWorld(t, contracts.MailboxGmail)
	w.history = 0
	a := w.enclave()
	w.fill()
	id := w.connect(a)
	w.poll(a, id, providers.OutcomeOK)

	spam := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	trash := w.fake.Add(t, providerstest.Message(2), w.clock.Now())
	archived := w.fake.Add(t, providerstest.Message(3), w.clock.Now())
	deleted := w.fake.Add(t, providerstest.Message(4), w.clock.Now())
	restored := w.fake.Add(t, providerstest.Message(5), w.clock.Now())
	w.settle(a, id, 2)
	for i, o := range []providers.Occurrence{spam, trash, archived, deleted, restored} {
		if !w.stored(a, id, o) {
			t.Fatalf("message %d not stored", i+1)
		}
	}
	first := w.claim(a, id, restored).Message

	w.fake.Relabel(spam, "SPAM")
	w.fake.Relabel(trash, "TRASH")
	w.fake.Relabel(archived) // no label: archived
	w.fake.Delete(t, deleted)
	w.fake.Relabel(restored, "TRASH")
	w.settle(a, id, 2)
	w.fake.Relabel(restored, "INBOX")
	w.settle(a, id, 2)

	for _, c := range []struct {
		name string
		o    providers.Occurrence
		kept bool
	}{{"spam", spam, false}, {"trash", trash, false}, {"archived", archived, true}, {"deleted", deleted, false}, {"restored", restored, true}} {
		if got := w.stored(a, id, c.o); got != c.kept {
			t.Errorf("%s: stored %v, want %v", c.name, got, c.kept)
		}
	}
	if c := w.claim(a, id, restored); c.Message == first {
		t.Error("the restored message kept its first copy's identifier: want a new copy")
	}
	if got := len(w.messages(id)); got != 2 {
		t.Errorf("%d copies, want 2", got)
	}
	_ = time.Second
	_ = mailboxes.ClaimStored
	_ = providersync.PollEvery
}

// oneRecord makes the next history page from the cursor before last one
// record holding every message added after the cursor (ADR 0042, T136: a
// record naming thousands of messages), its id the last record's.
func oneRecord(w *world) {
	w.hooks.set(func(h *hooks) {
		h.live = func(src providers.Source, ctx ctxT, r providers.LiveRequest) (providers.Page, error) {
			page, err := src.Live(ctx, providers.LiveRequest{Scope: r.Scope, From: providers.Position{HistoryID: r.From.HistoryID}, Limit: providers.GmailHistoryMax})
			if err != nil {
				return page, err
			}
			for !page.Done {
				more, err := src.Live(ctx, providers.LiveRequest{Scope: r.Scope, From: page.Next, Limit: providers.GmailHistoryMax})
				if err != nil {
					return more, err
				}
				more.Units = append(page.Units, more.Units...)
				page = more
			}
			if len(page.Units) < 2 {
				return page, nil
			}
			one := providers.Unit{ID: page.Units[len(page.Units)-1].ID}
			for _, u := range page.Units {
				one.Changes = append(one.Changes, u.Changes...)
			}
			page.Units = []providers.Unit{one}
			return page, nil
		}
	})
}

// T29: Gmail's 404 on the history position: a new baseline first, the live
// stream from it and the enumeration beside it; copies missing added; each
// held copy not listed checked by its own evidence; a message arriving
// between the old position and the new baseline stored.
func TestT29GmailLosesThePosition(t *testing.T) {
	w, a, _, id := gmailWorld(t)
	kept := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	gone := w.fake.Add(t, providerstest.Message(2), w.clock.Now())
	w.settle(a, id, 2)
	w.fake.LosePosition(t)
	w.fake.Delete(t, gone)
	between := w.fake.Add(t, providerstest.Message(3), w.clock.Now())
	w.poll(a, id)
	s := readSync(w, a, id)
	if s.Phase != providersync.PhaseResyncing && s.Reconcile != nil {
		t.Fatalf("phase %q", s.Phase)
	}
	after := w.fake.Add(t, providerstest.Message(4), w.clock.Now())
	w.settle(a, id, 4)
	for _, c := range []struct {
		o    providers.Occurrence
		want bool
	}{{kept, true}, {gone, false}, {between, true}, {after, true}} {
		if got := w.stored(a, id, c.o); got != c.want {
			t.Fatalf("%v: stored %v", c.o, got)
		}
	}
	s = readSync(w, a, id)
	if s.Phase != providersync.PhaseSyncing || s.Reconcile != nil || !s.CaughtUp {
		t.Fatalf("the resync did not end: %+v", s)
	}
	m, err := a.mb.Get(bg, caller(), id)
	must(t, err)
	if !m.Sync.CaughtUp {
		t.Fatal("the person is not told a reset ran")
	}
}

// T91: the cursor moves to each history record once its effects are done;
// a cut resumes after the last record done; a page larger than a step's
// budget, and a stream advancing faster than one step, still reach the
// head.
func TestT91TheGmailCursor(t *testing.T) {
	w, a, _, id := gmailWorld(t)
	base := readSync(w, a, id).GmailHistory
	var os []providers.Occurrence
	for i := range 5 {
		os = append(os, w.fake.Add(t, providerstest.Message(i), w.clock.Now()))
	}
	n := 0
	w.fake.Before = func(c providerstest.Call) error {
		if c.Method == "raw" {
			if n++; n == 3 {
				return providers.ErrUnavailable
			}
		}
		return nil
	}
	w.poll(a, id)
	if got := readSync(w, a, id).GmailHistory; got != base+2 {
		t.Fatalf("the cursor is at %d, want after the second record (%d)", got, base+2)
	}
	w.fake.Before = nil
	w.settle(a, id, 2)
	for _, o := range os {
		if !w.stored(a, id, o) {
			t.Fatal("a record after the cut was not done")
		}
	}
	// A stream advancing faster than one step, on a slow provider.
	adds := 0
	w.fake.Before = func(c providerstest.Call) error {
		w.clock.Advance(3 * time.Second)
		if c.Method == "live" && adds < 60 {
			adds++
			// Added as the call is made, in its goroutine: the same run
			// every time.
			w.fake.Add(t, providerstest.Message(100+adds), w.clock.Now())
		}
		return nil
	}
	w.settle(a, id, 20)
	w.fake.Before = nil
	w.settle(a, id, 10)
	head := readSync(w, a, id).GmailHistory
	src, err := w.fake.Adapter().Open(bg, w.fake.Credential(), &providerstest.Budget{})
	must(t, err)
	p, err := src.Baseline(bg, providers.Scope{Kind: contracts.MailboxGmail})
	must(t, err)
	if head != p.HistoryID {
		t.Fatalf("the cursor %d did not reach the head %d", head, p.HistoryID)
	}
	if got := len(w.messages(id)); got != 5+adds {
		t.Fatalf("%d copies, want %d", got, 5+adds)
	}
}

// T123 (Gmail): a history page past 4 MiB is asked again with a smaller
// maxResults, and at maxResults=1 still past it is a reset.
func TestT123AGmailPagePastItsBound(t *testing.T) {
	t.Parallel()
	w, a, _, id := gmailWorld(t)
	o := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	var limits []int
	w.hooks.set(func(h *hooks) {
		h.live = func(src providers.Source, ctx ctxT, r providers.LiveRequest) (providers.Page, error) {
			limits = append(limits, r.Limit)
			if r.Limit > 100 {
				return providers.Page{}, providers.ErrPageTooLarge
			}
			return src.Live(ctx, r)
		}
	})
	w.poll(a, id)
	if !w.stored(a, id, o) || len(limits) < 3 || limits[0] != providers.GmailHistoryMax || limits[len(limits)-1] > 100 {
		t.Fatalf("limits asked %v", limits)
	}
	w.hooks.set(func(h *hooks) {
		h.live = func(src providers.Source, ctx ctxT, r providers.LiveRequest) (providers.Page, error) {
			return providers.Page{}, providers.ErrPageTooLarge
		}
	})
	w.poll(a, id)
	if s := readSync(w, a, id); s.Phase != providersync.PhaseResyncing || s.Reconcile == nil {
		t.Fatalf("a page no smaller request reads did not reset: %+v", s)
	}
}

// T41 and T42: history. With 0 days nothing dated before connected_at less
// the margin is imported; 30 and 90 days import within the window, never
// clamped; a message dated outside it is not imported. Every identifier is
// from when the message was copied; origin is live for the live stream or a
// provider date at or after connected_at, history otherwise.
func TestT41T42History(t *testing.T) {
	for _, days := range []int{0, 30, 90} {
		t.Run(strconv.Itoa(days), func(t *testing.T) {
			w := newWorld(t, contracts.MailboxGmail)
			w.history = days
			a := w.enclave()
			w.fill()
			now := w.clock.Now()
			inside := w.fake.Add(t, providerstest.Message(1), now.AddDate(0, 0, -days).Add(time.Hour))
			margin := w.fake.Add(t, providerstest.Message(2), now.Add(-5*time.Minute))
			outside := w.fake.Add(t, providerstest.Message(3), now.AddDate(0, 0, -days).Add(-time.Hour))
			id := w.connect(a)
			live := w.fake.Add(t, providerstest.Message(4), now.AddDate(-1, 0, 0)) // backdated, from the live stream
			w.settle(a, id, 4)
			// With 0 days Gmail reads no listing: the live stream starts at
			// the baseline read in the trip.
			want := map[providers.Occurrence]bool{inside: days > 0, margin: days > 0, outside: false, live: true}
			if days == 0 {
				want[inside] = false
			}
			for o, ok := range want {
				if got := w.stored(a, id, o); got != ok {
					t.Errorf("%v dated: stored %v, want %v", o, got, ok)
				}
			}
			box, err := a.mb.Open(bg, caller(), id, mailboxes.AccessReadMessage)
			must(t, err)
			reader := inbox.NewReaderAt(w.st, w.clock.Now)
			origins := map[providers.Occurrence]bool{live: false}
			if days > 0 {
				origins[margin] = true
			}
			for o, origin := range origins {
				c := w.claim(a, id, o)
				if c == nil || c.ReceivedAt.Before(now) {
					t.Fatalf("an identifier from before the copy: %+v", c)
				}
				hist, err := reader.History(bg, box, c.Message)
				must(t, err)
				if hist != origin {
					t.Errorf("%v: history %v, want %v", o, hist, origin)
				}
			}
		})
	}
}

// T41 (bounds): a bound of the history import ends the backfill with its
// counts; live mail is stored meanwhile.
func TestT41TheBoundsEndTheBackfill(t *testing.T) {
	w := newWorld(t, contracts.MailboxGmail)
	w.history = 30
	a := w.enclave()
	w.fill()
	for i := range 5 {
		w.fake.Add(t, providerstest.Message(i), w.clock.Now().AddDate(0, 0, -2))
	}
	id := w.connect(a)
	// Its first page only, then the import's time bound reached.
	w.hooks.set(func(h *hooks) {
		h.enumerate = func(src providers.Source, ctx ctxT, r providers.EnumerateRequest) (providers.Page, error) {
			r.Limit = 2
			return src.Enumerate(ctx, r)
		}
	})
	w.fake.Before = func(c providerstest.Call) error {
		if c.Method == "enumerate" && c.From.PageToken != "" {
			return providers.ErrUnavailable
		}
		return nil
	}
	w.poll(a, id)
	w.fake.Before = nil
	w.clock.Advance(providersync.HistoryTimeMax)
	live := w.fake.Add(t, providerstest.Message(99), w.clock.Now())
	w.settle(a, id, 6)
	s := readSync(w, a, id)
	if s.Import.StoppedWhy != providersync.StoppedTime || s.Phase != providersync.PhaseSyncing {
		t.Fatalf("the bound did not end the backfill: %+v", s.Import)
	}
	if !w.stored(a, id, live) {
		t.Fatal("live mail was not stored past a bound")
	}
	m, err := a.mb.Get(bg, caller(), id)
	must(t, err)
	if !m.Sync.Imported.Bounded || m.Sync.Imported.Stored != s.Import.Stored {
		t.Fatalf("shown %+v", m.Sync.Imported)
	}
}

// T43: a message over 25 MiB is not stored and is counted, found by bytes
// read when the size was absent; the cursor moves past it.
func TestT43TooLarge(t *testing.T) {
	w, a, _, id := gmailWorld(t)
	big := make([]byte, providers.MaxMessageBytes+10)
	copy(big, providerstest.Message(1))
	o := w.fake.Add(t, big, w.clock.Now())
	next := w.fake.Add(t, providerstest.Message(2), w.clock.Now())
	w.settle(a, id, 2)
	if w.stored(a, id, o) || !w.stored(a, id, next) {
		t.Fatal("a message past 25 MiB was stored, or blocked the cursor")
	}
	c := w.claim(a, id, o)
	if c == nil || c.State != mailboxes.ClaimExcluded || c.ExcludedWhy != mailboxes.ExcludedTooLarge {
		t.Fatalf("claim %+v", c)
	}
	if s := readSync(w, a, id); s.TooLarge != 1 {
		t.Fatalf("too_large %d", s.TooLarge)
	}
}

// T94: Gmail's answer without internalDate is unknown, not zero: a listed
// message without one is not admitted; the bytes bound holds without a
// size.
func TestT94AnAnswerWithoutADate(t *testing.T) {
	w := newWorld(t, contracts.MailboxGmail)
	w.history = 30
	a := w.enclave()
	w.fill()
	o := w.fake.Add(t, providerstest.Message(1), w.clock.Now().AddDate(0, 0, -1))
	id := w.connect(a)
	w.hooks.set(func(h *hooks) {
		h.raw = func(src providers.Source, ctx ctxT, x providers.Occurrence, buf []byte) (providers.Fetched, error) {
			f, err := src.Raw(ctx, x, buf)
			f.Date = time.Time{}
			return f, err
		}
	})
	w.settle(a, id, 3)
	if w.stored(a, id, o) {
		t.Fatal("a listed message without a date was admitted")
	}
}

// T160 and T143 (Gmail): backdated messages. One added after the trip's
// profile read is stored as live whatever its date; the backfill leaves to
// the live stream a message whose historyId is above the baseline. With
// the grant's write lost after the commit the mailbox shows "Connect
// again" and no poll calls the provider; connected again, its first poll
// starts from the record's baseline.
func TestT160T143GmailsBaseline(t *testing.T) {
	w := newWorld(t, contracts.MailboxGmail)
	w.history = 30
	a := w.enclave()
	w.fill()
	before := w.fake.Add(t, providerstest.Message(1), w.clock.Now().AddDate(-1, 0, 0)) // history, too old
	cut := w.st.Cut(providersynctest.Match{Step: store.StepEntry, KeyPrefix: mailboxes.KeyGrant})
	go func() {
		cut.Wait(t)
		cut.Fail(providersynctest.ErrCut) // the grant's write lost
	}()
	n := mailboxes.NewProvider{Kind: w.kind, Subject: w.subject(), HistoryDays: w.history, Label: "Mail", Grant: w.grant(), Standing: func(ctxT) error { return nil }}
	n.Baseline = func(ctxT) (uint64, error) { return 1001, nil }
	_, _ = a.mb.ConnectProvider(bg, caller(), n)
	list, err := a.mb.List(bg, caller()) // the person's list remakes the schedule (G13)
	must(t, err)
	id := list.Mailboxes[0].ID
	afterCommit := w.fake.Add(t, providerstest.Message(2), w.clock.Now().AddDate(-1, 0, 0))
	w.clock.Advance(10 * time.Minute) // the first poll delayed
	calls := len(w.fake.Calls())
	if got := w.poll(a, id); got != providers.OutcomeBroken {
		t.Fatalf("outcome %q", got)
	}
	if len(w.fake.Calls()) != calls {
		t.Fatal("a poll without a grant called the provider")
	}
	m, err := a.mb.Get(bg, caller(), id)
	must(t, err)
	if m.State != contracts.MailboxNeedsReauth {
		t.Fatalf("shown %q", m.State)
	}
	g := w.grant()
	g.Subject, g.Kind, g.State = w.subject(), w.kind, mailboxes.GrantOK
	must(t, a.mb.PutGrant(bg, w.box(a, id), &g)) // connected again: the grant is new
	w.settle(a, id, 4)
	if w.stored(a, id, before) {
		t.Fatal("a message older than the window, added before the baseline, was stored")
	}
	if !w.stored(a, id, afterCommit) {
		t.Fatal("a backdated message added after the baseline was not stored")
	}
	box, err := a.mb.Open(bg, caller(), id, mailboxes.AccessReadMessage)
	must(t, err)
	hist, err := inbox.NewReaderAt(w.st, w.clock.Now).History(bg, box, w.claim(a, id, afterCommit).Message)
	must(t, err)
	if hist {
		t.Fatal("the backdated live message is history")
	}
}

// T136 and T156 (Gmail): a history record of 5,000 messages, cut at its
// middle again and again: each retry skips the items whose terminal claims
// hold the unit's nonce, makes progress, and the unit completes; the
// provider calls over all retries are at most the unit's items plus one
// step's worth; the cursor passes the unit only once its last addition is
// stored.
func TestT136T156AHugeRecordCutAgainAndAgain(t *testing.T) {
	t.Parallel()
	w, a, b, id := gmailWorld(t)
	// Under the race detector a fifth of the record, cut as often: the
	// cuts and their replays are its point there, not the record's size.
	n, every := 5000, 700
	if raceOn || testing.Short() {
		n, every = 1000, 140
	}
	var os []providers.Occurrence
	for i := range n {
		os = append(os, w.fake.AddLabelled(providerstest.Message(i), w.clock.Now(), "INBOX"))
	}
	oneRecord(w)
	base := readSync(w, a, id).GmailHistory
	raws := 0
	w.fake.Before = func(c providerstest.Call) error {
		if c.Method == "raw" {
			raws++
			if raws%every == 0 {
				// A step cut at its middle: the step's deadline passes.
				w.clock.Advance(mailboxes.IngestDeadline)
			}
		}
		return nil
	}
	for i := 0; i < 400; i++ {
		e := a
		if i%2 == 1 {
			e = b
		}
		w.poll(e, id)
		if readSync(w, a, id).GmailHistory != base {
			break
		}
		if i == 399 {
			t.Fatal("the unit never completed")
		}
		w.clock.Advance(mailboxes.ClaimStale)
	}
	for _, o := range os {
		if !w.stored(a, id, o) {
			t.Fatal("the cursor passed the unit before its last addition was stored")
		}
	}
	// Each cut leaves at most one item read again whole.
	cuts := raws / every
	if raws > n+cuts+1 {
		t.Fatalf("%d bodies read for %d items over %d cuts", raws, n, cuts)
	}
}

// Gmail's history entries usually carry no labels (the adapter's finding):
// every change is then ClassUnknown, and the engine reads the provider (a
// message not held is fetched, one held is checked). This measures what
// that costs in units against entries that carry their labels: 100 label
// changes of held messages, and 100 arrivals straight into spam.
func TestGmailsUnknownLabelsCost(t *testing.T) {
	measure := func(unknown bool) int {
		w, a, _, id := gmailWorld(t)
		var held []providers.Occurrence
		for i := range 100 {
			held = append(held, w.fake.Add(t, providerstest.Message(i), w.clock.Now()))
		}
		w.settle(a, id, 30)
		if unknown {
			w.hooks.set(func(h *hooks) {
				h.live = func(src providers.Source, ctx ctxT, r providers.LiveRequest) (providers.Page, error) {
					p, err := src.Live(ctx, r)
					for i := range p.Units {
						for j := range p.Units[i].Changes {
							p.Units[i].Changes[j].Labels, p.Units[i].Changes[j].Class = nil, providers.ClassUnknown
						}
					}
					return p, err
				}
			})
		}
		b := a.MailboxBudget(id, contracts.MailboxGmail, false)
		_ = b
		units := 0
		w.fake.Before = func(c providerstest.Call) error {
			switch c.Method {
			case "live":
				units += providerstest.GmailUnitsHistory
			case "evidence":
				units += providerstest.GmailUnitsGet * len(c.Occurrences)
			case "raw":
				units += providerstest.GmailUnitsRaw
			}
			return nil
		}
		for _, o := range held {
			w.fake.Relabel(o, "INBOX", "STARRED")
		}
		for i := range 100 {
			w.fake.AddExcluded(t, providerstest.Message(1000+i), w.clock.Now())
		}
		w.settle(a, id, 60)
		if n := len(w.messages(id)); n != 100 {
			t.Fatalf("%d copies", n)
		}
		return units
	}
	with, without := measure(false), measure(true)
	t.Logf("200 history records: %d units with labels, %d without (ADR 0042, \"Changed while building pull request 7\")", with, without)
	if without < with+100*providerstest.GmailUnitsGet+100*providerstest.GmailUnitsRaw {
		t.Fatalf("without labels %d, with %d: the unknown class did not read the provider", without, with)
	}
}

// A history page that names records at or before the cursor passes them;
// a last page whose historyId is past its records moves the cursor there.
func TestGmailRecordsBehindTheCursor(t *testing.T) {
	w, a, _, id := gmailWorld(t)
	cursor := readSync(w, a, id).GmailHistory
	w.hooks.set(func(h *hooks) {
		h.live = func(src providers.Source, ctx ctxT, r providers.LiveRequest) (providers.Page, error) {
			return providers.Page{Done: true, Units: []providers.Unit{{ID: strconv.FormatUint(cursor, 10)}}, Head: providers.Position{HistoryID: cursor + 7}}, nil
		}
	})
	w.poll(a, id)
	if got := readSync(w, a, id).GmailHistory; got != cursor+7 {
		t.Fatalf("cursor %d, want %d", got, cursor+7)
	}
}
