package providerstest

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
)

// Mailbox is a played mailbox as the Contract changes it, whatever its
// kind: Fake is one, and each adapter's played server (gmailtest,
// graphtest, imaptest) gives another.
type Mailbox interface {
	// Scope is the scope of its included place: Gmail's whole mailbox,
	// Graph's inbox, IMAP's INBOX.
	Scope() providers.Scope
	// Add puts a message in the included place as new mail; AddExcluded in
	// spam (Gmail SPAM, Graph's junk, IMAP's Junk).
	Add(tb testing.TB, raw []byte, date time.Time) providers.Occurrence
	AddExcluded(tb testing.TB, raw []byte, date time.Time) providers.Occurrence
	// Delete deletes a message for good.
	Delete(tb testing.TB, o providers.Occurrence)
	// Exclude moves a message to spam and answers where it is now: the same
	// occurrence in Gmail and Graph, a new one in IMAP.
	Exclude(tb testing.TB, o providers.Occurrence) providers.Occurrence
	// LosePosition makes the provider lose every position: Gmail's history
	// (404), Graph's delta tokens (syncStateNotFound), IMAP's UIDVALIDITY.
	LosePosition(tb testing.TB)
	// Requests counts what the played server was sent.
	Requests() int
}

// Unanswering is a Mailbox whose played server can complete a presence
// check without its result: IMAP's UID SEARCH answered by its tagged OK
// alone. With one, the Contract asks that such an answer is never evidence
// that a message is gone.
type Unanswering interface {
	// Unanswer makes the presence checks after it complete without their
	// result, until restore is called.
	Unanswer(tb testing.TB) (restore func())
}

// Contradicting is a Mailbox whose played server can answer a presence
// check with a result that says two things in one answer: IMAP's ESEARCH
// with two ALL items, the second naming only what the first left out. With
// one, the Contract asks that such an answer never says a message that
// exists is gone.
type Contradicting interface {
	// Contradict makes the presence checks after it answer so, until
	// restore is called.
	Contradict(tb testing.TB) (restore func())
}

// Harness makes what the Contract reads: a new, empty played mailbox, and
// an adapter and a credential that reach it.
type Harness struct {
	Kind contracts.MailboxKind
	New  func(tb testing.TB) (providers.Adapter, providers.Credential, Mailbox)
}

// Contract is what every providers.Adapter keeps (ADR 0042, "Per provider",
// "Deletions", "Units and progress"), run against the adapter's played
// server: Kind and Capabilities as compiled; a wrong credential reads
// nothing; every request charged before it is sent, and nothing sent when
// the charge is refused or the context has ended; new mail after a
// baseline in the live stream, the same page read twice the same units;
// Raw's bytes exact, in the buffer it was given and never past it; evidence
// that tells present, excluded and deleted apart, and a deleted message's
// Raw ErrNotFound; a presence check completed without its result never
// evidence (Unanswering), nor one that says two things (Contradicting); a
// lost position ErrReset; an add-only enumeration;
// folders listed and classified; every value within its bounds; every
// method failing after Close, and Close during a call sending nothing more
// and answering ErrClosed; and no secret in any error. Every method of
// Source is tried with its context ended, with the budget refusing and
// after Close, and sends nothing in each.
func Contract(t *testing.T, h Harness) {
	ctx := context.Background()
	at := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	open := func(t *testing.T) (providers.Adapter, providers.Credential, Mailbox, providers.Source, *Budget) {
		t.Helper()
		a, c, m := h.New(t)
		b := &Budget{}
		s, err := a.Open(ctx, c, b)
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		t.Cleanup(func() { _ = s.Close() })
		return a, c, m, s, b
	}

	t.Run("kind and capabilities", func(t *testing.T) {
		a, _, _ := h.New(t)
		caps := a.Capabilities()
		if a.Kind() != h.Kind || (h.Kind != contracts.MailboxOutlook && (!caps.NotFoundIsEvidence || caps.WellKnownIsEvidence)) ||
			(h.Kind != contracts.MailboxIMAP && caps.CondStore) {
			t.Fatalf("%s: %+v", a.Kind(), caps)
		}
	})

	t.Run("a wrong credential reads nothing", func(t *testing.T) {
		a, c, m := h.New(t)
		const wrong = "wrong-secret-k7q2"
		c.AccessToken, c.IMAP.AppPassword = providers.NewSecret(wrong), providers.NewSecret(wrong)
		s, err := a.Open(ctx, c, &Budget{})
		if err == nil {
			_, err = s.Baseline(ctx, m.Scope())
			if h.Kind == contracts.MailboxOutlook {
				_, err = s.Live(ctx, providers.LiveRequest{Scope: m.Scope(), Limit: 1})
			}
			_ = s.Close()
		}
		if !errors.Is(err, providers.ErrUnauthorized) && !errors.Is(err, providers.ErrAuthenticationFailed) {
			t.Fatalf("a wrong credential: %v", err)
		}
		if strings.Contains(err.Error(), wrong) {
			t.Fatal("the secret in the error")
		}
	})

	t.Run("new mail after a baseline, read twice the same", func(t *testing.T) {
		_, _, m, s, b := open(t)
		base := toHead(t, s, m.Scope(), baseline(t, s, m.Scope()))
		before := m.Requests()
		o := m.Add(t, Message(1), at)
		p, err := s.Live(ctx, providers.LiveRequest{Scope: m.Scope(), From: base, Limit: liveLimit(h.Kind)})
		if err != nil {
			t.Fatal(err)
		}
		checkPage(t, h.Kind, p)
		if c := find(p, o); c == nil || c.Kind == providers.ChangeRemoved {
			t.Fatalf("the new message is not in the live stream: %+v", p)
		}
		again, err := s.Live(ctx, providers.LiveRequest{Scope: m.Scope(), From: base, Limit: liveLimit(h.Kind)})
		if err != nil || len(again.Units) != len(p.Units) {
			t.Fatalf("read again: %+v %v", again, err)
		}
		for i := range p.Units {
			if p.Units[i].ID != again.Units[i].ID || len(p.Units[i].Changes) != len(again.Units[i].Changes) {
				t.Fatalf("unit %d read twice differs", i)
			}
		}
		if sent := m.Requests() - before; sent == 0 || b.Count() < sent {
			t.Fatalf("%d requests sent, %d charges", sent, b.Count())
		}
	})

	t.Run("raw bytes, in the buffer given", func(t *testing.T) {
		_, _, m, s, _ := open(t)
		raw := Message(2)
		o := m.Add(t, raw, at)
		buf := make([]byte, providers.MaxMessageBytes+1)
		got, err := s.Raw(ctx, o, buf)
		if err != nil || !bytes.Equal(got.Body, raw) || &got.Body[0] != &buf[0] || cap(got.Body) > len(buf) {
			t.Fatalf("raw: %q %v", got.Body, err)
		}
		if h.Kind == contracts.MailboxGmail && (got.Class != providers.ClassIncluded || got.HistoryID == 0) {
			t.Fatalf("gmail's labels and history: %+v", got)
		}
		small := make([]byte, len(raw)-1)
		if _, err := s.Raw(ctx, o, small); !errors.Is(err, providers.ErrTooLarge) {
			t.Fatalf("a buffer too small: %v", err)
		}
	})

	t.Run("evidence: present, excluded, deleted", func(t *testing.T) {
		_, _, m, s, _ := open(t)
		kept := m.Add(t, Message(3), at)
		moved := m.Add(t, Message(4), at)
		gone := m.Add(t, Message(5), at)
		m.Delete(t, gone)
		movedTo := m.Exclude(t, moved)
		ev, err := s.Evidence(ctx, m.Scope(), []providers.Occurrence{kept, moved, gone})
		if err != nil || len(ev) != 3 {
			t.Fatalf("%+v %v", ev, err)
		}
		for i, o := range []providers.Occurrence{kept, moved, gone} {
			if ev[i].Occurrence != o {
				t.Fatalf("evidence %d is of %+v", i, ev[i].Occurrence)
			}
		}
		folders, err := s.Folders(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if ev[0].Fact != providers.FactPresent || (h.Kind == contracts.MailboxOutlook && folders.ClassOf(ev[0].Parent) != providers.ClassIncluded) ||
			(h.Kind != contracts.MailboxOutlook && ev[0].Class != providers.ClassIncluded) {
			t.Fatalf("kept: %+v", ev[0])
		}
		switch h.Kind {
		case contracts.MailboxGmail:
			if ev[1].Fact != providers.FactPresent || ev[1].Class != providers.ClassExcluded {
				t.Fatalf("moved to spam: %+v", ev[1])
			}
		case contracts.MailboxOutlook:
			if ev[1].Fact != providers.FactPresent || folders.WellKnownOf(ev[1].Parent) != "junkemail" {
				t.Fatalf("moved to junk: %+v", ev[1])
			}
		case contracts.MailboxIMAP:
			if ev[1].Fact != providers.FactNotFound || ev[1].Proof != providers.ProofAbsent || movedTo == moved {
				t.Fatalf("moved to Junk: %+v", ev[1])
			}
		}
		if ev[2].Fact != providers.FactNotFound || (ev[2].Proof != providers.ProofNotFound && ev[2].Proof != providers.ProofAbsent) {
			t.Fatalf("deleted: %+v", ev[2])
		}
		if _, err := s.Raw(ctx, gone, make([]byte, 1<<16)); !errors.Is(err, providers.ErrNotFound) {
			t.Fatalf("a deleted message's raw: %v", err)
		}
	})

	t.Run("a missing answer is never evidence", func(t *testing.T) {
		_, _, m, s, _ := open(t)
		u, ok := m.(Unanswering)
		if !ok {
			t.Skip("the played server cannot leave a result out")
		}
		kept := m.Add(t, Message(10), at)
		gone := m.Add(t, Message(11), at)
		m.Delete(t, gone)
		restore := u.Unanswer(t)
		ev, err := s.Evidence(ctx, m.Scope(), []providers.Occurrence{kept, gone})
		restore()
		for _, e := range ev {
			if e.Fact == providers.FactNotFound {
				t.Fatalf("an answer without its result is evidence: %+v (%v)", ev, err)
			}
		}
		ev, err = s.Evidence(ctx, m.Scope(), []providers.Occurrence{kept, gone})
		if err != nil || len(ev) != 2 || ev[0].Fact != providers.FactPresent || ev[1].Fact != providers.FactNotFound {
			t.Fatalf("answered again: %+v %v", ev, err)
		}
	})

	t.Run("an answer that says two things is never evidence", func(t *testing.T) {
		_, _, m, s, _ := open(t)
		c, ok := m.(Contradicting)
		if !ok {
			t.Skip("the played server cannot contradict itself")
		}
		kept := m.Add(t, Message(12), at)
		gone := m.Add(t, Message(13), at)
		m.Delete(t, gone)
		restore := c.Contradict(t)
		ev, err := s.Evidence(ctx, m.Scope(), []providers.Occurrence{kept, gone})
		restore()
		if len(ev) > 0 && ev[0].Fact == providers.FactNotFound {
			t.Fatalf("a message that exists is gone: %+v (%v)", ev, err)
		}
	})

	t.Run("a lost position is a reset", func(t *testing.T) {
		_, _, m, s, _ := open(t)
		m.Add(t, Message(6), at)
		base := toHead(t, s, m.Scope(), baseline(t, s, m.Scope()))
		m.LosePosition(t)
		if _, err := s.Live(ctx, providers.LiveRequest{Scope: m.Scope(), From: base, Limit: liveLimit(h.Kind)}); !errors.Is(err, providers.ErrReset) {
			t.Fatalf("a lost position: %v", err)
		}
		fresh := toHead(t, s, m.Scope(), baseline(t, s, m.Scope()))
		if _, err := s.Live(ctx, providers.LiveRequest{Scope: m.Scope(), From: fresh, Limit: liveLimit(h.Kind)}); err != nil {
			t.Fatalf("from a new baseline: %v", err)
		}
	})

	t.Run("an enumeration lists what is held, adds only", func(t *testing.T) {
		_, _, m, s, _ := open(t)
		in := m.Add(t, Message(7), at)
		spam := m.AddExcluded(t, Message(8), at)
		var all []providers.Change
		from := providers.Position{}
		if h.Kind == contracts.MailboxIMAP {
			from = baseline(t, s, m.Scope())
			from.UIDNext = 1
		}
		for range 100 {
			p, err := s.Enumerate(ctx, providers.EnumerateRequest{Scope: m.Scope(), From: from, After: at.Add(-24 * time.Hour), Limit: liveLimit(h.Kind)})
			if err != nil {
				t.Fatal(err)
			}
			checkPage(t, h.Kind, p)
			for _, u := range p.Units {
				all = append(all, u.Changes...)
			}
			if p.Done {
				break
			}
			from = p.Next
		}
		found := false
		for _, c := range all {
			if c.Kind == providers.ChangeRemoved {
				t.Fatalf("an enumeration removed %+v", c)
			}
			found = found || c.Occurrence == in
			if c.Occurrence == spam && h.Kind == contracts.MailboxGmail {
				t.Fatal("gmail's enumeration lists spam")
			}
		}
		if !found {
			t.Fatal("the enumeration did not list the message held")
		}
	})

	t.Run("folders", func(t *testing.T) {
		_, _, m, s, _ := open(t)
		l, err := s.Folders(ctx)
		if err != nil || !l.Complete {
			t.Fatalf("%+v %v", l, err)
		}
		switch h.Kind {
		case contracts.MailboxGmail:
			if len(l.Folders) != 0 {
				t.Fatalf("gmail's folders: %+v", l)
			}
		default:
			if l.ClassOf(m.Scope().Folder) != providers.ClassIncluded {
				t.Fatalf("the included place: %+v", l)
			}
			excluded := false
			for _, f := range l.Folders {
				excluded = excluded || f.Class == providers.ClassExcluded
				if f.ID == "" || len(l.Folders) > providers.MaxFolders {
					t.Fatalf("a folder: %+v", f)
				}
			}
			if !excluded {
				t.Fatal("no excluded folder")
			}
		}
	})

	// A session lives as long as the context it was opened with (Adapter
	// .Open): once that ends, every method fails and sends nothing, and an
	// IMAP mailbox's next session opens; a call's own context ending fails
	// that call alone.
	t.Run("a session ends with its opening context", func(t *testing.T) {
		a, c, m := h.New(t)
		step, end := context.WithCancel(ctx)
		s, err := a.Open(step, c, &Budget{})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		call, cancel := context.WithCancel(ctx)
		cancel()
		if _, err := s.Live(call, providers.LiveRequest{Scope: m.Scope(), Limit: liveLimit(h.Kind)}); err == nil {
			t.Fatal("a call with an ended context answered")
		}
		if _, err := s.Baseline(ctx, m.Scope()); err != nil {
			t.Fatalf("the session ended with a call's context: %v", err)
		}
		end()
		before := m.Requests()
		if _, err := s.Folders(ctx); err == nil || m.Requests() != before {
			t.Fatalf("the ended session answered: %v", err)
		}
		next, err := a.Open(ctx, c, &Budget{})
		if err != nil {
			t.Fatalf("the next session: %v", err)
		}
		_ = next.Close()
	})

	// Every method, not only Raw: with its context ended, with the budget
	// refusing, and after Close, it sends the provider nothing; ended or
	// closed, it fails. Only what is documented to send nothing at all
	// (Graph's Baseline, Gmail's Folders) may answer while the budget
	// refuses.
	t.Run("every method: no request when it may not", func(t *testing.T) {
		for _, way := range []string{"context ended", "budget refuses", "after close"} {
			t.Run(way, func(t *testing.T) {
				a, c, m := h.New(t)
				b := &Budget{}
				s, err := a.Open(ctx, c, b)
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				o := m.Add(t, Message(9), at)
				from := baseline(t, s, m.Scope())
				enumFrom := providers.Position{}
				if h.Kind == contracts.MailboxIMAP {
					enumFrom = from
					enumFrom.UIDNext = 1
				}
				callCtx := ctx
				switch way {
				case "context ended":
					ended, cancel := context.WithCancel(ctx)
					cancel()
					callCtx = ended
				case "budget refuses":
					b.Refuse(errors.New("no budget"))
				case "after close":
					if err := s.Close(); err != nil {
						t.Fatal(err)
					}
					if err := s.Close(); err != nil {
						t.Fatalf("a second close: %v", err)
					}
				}
				calls := map[string]func() error{
					"Folders":  func() error { _, err := s.Folders(callCtx); return err },
					"Baseline": func() error { _, err := s.Baseline(callCtx, m.Scope()); return err },
					"Live": func() error {
						_, err := s.Live(callCtx, providers.LiveRequest{Scope: m.Scope(), From: from, Limit: liveLimit(h.Kind)})
						return err
					},
					"Enumerate": func() error {
						_, err := s.Enumerate(callCtx, providers.EnumerateRequest{Scope: m.Scope(), From: enumFrom, After: at.Add(-24 * time.Hour), Limit: liveLimit(h.Kind)})
						return err
					},
					"Evidence": func() error { _, err := s.Evidence(callCtx, m.Scope(), []providers.Occurrence{o}); return err },
					"Raw":      func() error { _, err := s.Raw(callCtx, o, make([]byte, 1<<16)); return err },
				}
				for name, call := range calls {
					before := m.Requests()
					err := call()
					if sent := m.Requests() - before; sent != 0 {
						t.Errorf("%s, %s: %d requests sent", name, way, sent)
					}
					// Only what is documented to send nothing may answer
					// while the budget refuses: Graph's Baseline, Gmail's
					// Folders.
					sendsNothing := (h.Kind == contracts.MailboxOutlook && name == "Baseline") || (h.Kind == contracts.MailboxGmail && name == "Folders")
					if err == nil && (way != "budget refuses" || !sendsNothing) {
						t.Errorf("%s, %s: answered", name, way)
					}
					if way == "context ended" && err != nil && !errors.Is(err, context.Canceled) {
						t.Errorf("%s, %s: %v, not the context's error", name, way, err)
					}
				}
			})
		}
		if h.Kind == contracts.MailboxIMAP {
			// A closed session frees the mailbox: another opens.
			a, c, _ := h.New(t)
			s, err := a.Open(ctx, c, &Budget{})
			if err != nil {
				t.Fatal(err)
			}
			_ = s.Close()
			s2, err := a.Open(ctx, c, &Budget{})
			if err != nil {
				t.Fatalf("a session after close: %v", err)
			}
			_ = s2.Close()
		}
	})

	// Review of #304, finding 5: Close during a call, between a charge and
	// the request it pays for, sends neither that request nor any after it,
	// and the call answers ErrClosed, never what it read before (Evidence of
	// two messages, closed at the second charge, answers neither). Every
	// method that charges is tried, closed at its first and at its second
	// charge; one that never reaches a charge is not.
	t.Run("close during a call: nothing more sent, nothing answered", func(t *testing.T) {
		for _, name := range []string{"Folders", "Live", "Enumerate", "Evidence", "Raw"} {
			for _, k := range []int{1, 2} {
				a, c, m := h.New(t)
				b := &Budget{}
				s, err := a.Open(ctx, c, b)
				if err != nil {
					t.Fatal(err)
				}
				os := []providers.Occurrence{m.Add(t, Message(10), at), m.Add(t, Message(11), at)}
				from := baseline(t, s, m.Scope())
				enumFrom := providers.Position{}
				if h.Kind == contracts.MailboxIMAP {
					enumFrom = from
					enumFrom.UIDNext = 1
				}
				calls := map[string]func() error{
					"Folders": func() error { _, err := s.Folders(ctx); return err },
					"Live": func() error {
						_, err := s.Live(ctx, providers.LiveRequest{Scope: m.Scope(), From: from, Limit: liveLimit(h.Kind)})
						return err
					},
					"Enumerate": func() error {
						_, err := s.Enumerate(ctx, providers.EnumerateRequest{Scope: m.Scope(), From: enumFrom, After: at.Add(-24 * time.Hour), Limit: liveLimit(h.Kind)})
						return err
					},
					"Evidence": func() error { _, err := s.Evidence(ctx, m.Scope(), os); return err },
					"Raw":      func() error { _, err := s.Raw(ctx, os[0], make([]byte, 1<<16)); return err },
				}
				base := b.Count()
				b.OnCharge(func(n int) {
					if n == base+k {
						_ = s.Close()
					}
				})
				before := m.Requests()
				err = calls[name]()
				b.OnCharge(nil)
				sent, charged := m.Requests()-before, b.Count()-base
				_ = s.Close()
				if charged < k {
					continue
				}
				if !errors.Is(err, providers.ErrClosed) {
					t.Errorf("%s closed at its charge %d: %v", name, k, err)
				}
				if sent > k-1 {
					t.Errorf("%s closed at its charge %d: %d requests sent", name, k, sent)
				}
			}
		}
	})
}

// liveLimit is the largest page each kind may ask.
func liveLimit(k contracts.MailboxKind) int {
	switch k {
	case contracts.MailboxGmail:
		return providers.GmailHistoryMax
	case contracts.MailboxIMAP:
		return providers.IMAPSlice
	}
	return providers.GraphPageSize
}

func baseline(t *testing.T, s providers.Source, sc providers.Scope) providers.Position {
	t.Helper()
	p, err := s.Baseline(context.Background(), sc)
	if err != nil || p.Check(sc.Kind) != nil {
		t.Fatalf("baseline: %+v %v", p, err)
	}
	return p
}

// toHead reads a scope's live stream from p to its head (Graph: its first
// round), and answers the head.
func toHead(t *testing.T, s providers.Source, sc providers.Scope, p providers.Position) providers.Position {
	t.Helper()
	for range 1000 {
		page, err := s.Live(context.Background(), providers.LiveRequest{Scope: sc, From: p, Limit: liveLimit(sc.Kind)})
		if err != nil {
			t.Fatalf("to the head: %v", err)
		}
		checkPage(t, sc.Kind, page)
		if page.Done {
			return page.Head
		}
		p = page.Next
	}
	t.Fatal("the live stream never reached its head")
	return p
}

// checkPage fails a page holding a value outside its bounds.
func checkPage(t *testing.T, k contracts.MailboxKind, p providers.Page) {
	t.Helper()
	if p.Done && p.Head.Check(k) != nil || !p.Done && p.Next.Check(k) != nil {
		t.Fatalf("a page's position: %+v", p)
	}
	for _, u := range p.Units {
		if len(u.Changes) > providers.MaxUnitChanges {
			t.Fatalf("a unit of %d changes", len(u.Changes))
		}
		for _, c := range u.Changes {
			if c.Occurrence.Check() != nil || c.Occurrence.Kind != k || c.Kind < providers.ChangeAdded || c.Kind > providers.ChangeRemoved || len(c.Labels) > providers.MaxLabels {
				t.Fatalf("a change: %+v", c)
			}
		}
	}
}

func find(p providers.Page, o providers.Occurrence) *providers.Change {
	for _, u := range p.Units {
		for i := range u.Changes {
			if u.Changes[i].Occurrence == o {
				return &u.Changes[i]
			}
		}
	}
	return nil
}
