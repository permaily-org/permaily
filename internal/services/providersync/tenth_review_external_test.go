package providersync_test

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/gmail/gmailtest"
	"github.com/permaily-org/permaily/internal/providers/graph/graphtest"
	"github.com/permaily-org/permaily/internal/providers/imap/imaptest"
	"github.com/permaily-org/permaily/internal/providers/providerstest"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/services/providersync"
	"github.com/permaily-org/permaily/internal/store"
)

func tenthPace(w *world, kind contracts.MailboxKind, pace time.Duration) {
	switch kind {
	case contracts.MailboxGmail:
		w.real.gm.Configure(func(o *gmailtest.Options) {
			o.Hook = func(*http.Request) *gmailtest.Answer { w.clock.Advance(pace); return nil }
		})
	case contracts.MailboxOutlook:
		w.real.gr.OnRequest(func(graphtest.Request) { w.clock.Advance(pace) })
	case contracts.MailboxIMAP:
		w.real.im.SetScript(func(imaptest.Command) *imaptest.Reply { w.clock.Advance(pace); return nil })
	}
}

func TestTenthNewGmailRestoredWithUnprovableDate(t *testing.T) {
	for _, shape := range []string{"missing", "future", "old"} {
		t.Run(shape, func(t *testing.T) {
			w := newWorld(t, contracts.MailboxGmail)
			w.history = 0
			a := w.enclave()
			w.fill()
			id := w.connect(a)
			w.settle(a, id, 3)
			date := time.Time{}
			if shape == "future" {
				date = w.clock.Now().AddDate(0, 0, 3)
			}
			if shape == "old" {
				date = w.clock.Now().AddDate(0, 0, -3)
			}
			o := w.fake.AddLabelled(providerstest.Message(1), date, "SPAM")
			w.settle(a, id, 2)
			w.fake.Relabel(o, "INBOX")
			w.settle(a, id, 5)
			if shape == "old" {
				// The owner's ruling (R10.3, d): a label's change of a
				// message no copy holds, dated older than the admission
				// rule's bounds, no claim ever told live, is not copied (the
				// accepted cost: mail that came into spam with an old date
				// and was rescued).
				if w.stored(a, id, o) {
					t.Fatalf("an old message rescued from spam, never told live, was copied: %+v", w.claim(a, id, o))
				}
				return
			}
			if !w.stored(a, id, o) {
				t.Fatalf("new mail delivered after connection then rescued from spam never copied: date=%s claim=%+v", shape, w.claim(a, id, o))
			}
		})
	}
}

func TestTenthGmailToldLiveSurvivesRestoration(t *testing.T) {
	w := newWorld(t, contracts.MailboxGmail)
	w.history = 0
	a := w.enclave()
	w.fill()
	id := w.connect(a)
	w.settle(a, id, 3)
	o := w.fake.Add(t, providerstest.Message(1), w.clock.Now().AddDate(0, 0, -3))
	flipped := false
	w.fake.Before = func(c providerstest.Call) error {
		if c.Method == "raw" && !flipped {
			flipped = true
			w.fake.Relabel(o, "SPAM")
		}
		return nil
	}
	w.settle(a, id, 3)
	w.fake.Before = nil
	c := w.claim(a, id, o)
	if c == nil || c.State != mailboxes.ClaimExcluded || c.Origin != mailboxes.OriginLive {
		t.Fatalf("setup: not an excluded claim already told live: %+v", c)
	}
	w.fake.Relabel(o, "INBOX")
	w.settle(a, id, 5)
	if !w.stored(a, id, o) {
		t.Fatalf("a claim already told live lost admission on restoration: %+v", w.claim(a, id, o))
	}
}

func TestTenthGraphLiveMissingAndFutureDates(t *testing.T) {
	for _, shape := range []string{"missing", "future"} {
		t.Run(shape, func(t *testing.T) {
			w := realWorld(t, contracts.MailboxOutlook)
			w.history = 0
			a := w.enclave()
			w.fill()
			id := w.connect(a)
			w.settle(a, id, 4)
			date := time.Time{}
			if shape == "future" {
				date = w.clock.Now().AddDate(0, 0, 3)
			}
			o := w.real.gr.Add(t, providerstest.Message(1), date)
			w.settle(a, id, 4)
			if !w.stored(a, id, o) {
				t.Fatalf("Graph live %s date not copied: %+v", shape, w.claim(a, id, o))
			}
		})
	}
}

func TestTenthBusyRoundWithIncompleteLivePage(t *testing.T) {
	w, a, id, inbox, _ := ninthRound(t)
	g := w.real.gr
	var os []providers.Occurrence
	for i := range 8 {
		os = append(os, providers.Occurrence{Kind: contracts.MailboxOutlook, ID: g.Deliver("inbox", w.clock.Now(), providerstest.Message(10+i))})
	}
	liveReads, roundReads := 0, 0
	g.OnRequest(func(r graphtest.Request) {
		w.clock.Advance(20 * time.Second)
		if r.Op == graphtest.OpDelta && r.Folder == inbox {
			if strings.Contains(r.RawQuery, "deltatoken") {
				liveReads++
			} else {
				roundReads++
			}
		}
	})
	defer g.OnRequest(nil)
	for i := range 24 {
		w.poll(a, id)
		sc, err := a.ScheduleOf(bg, id)
		must(t, err)
		if sc.NextDue.After(w.clock.Now()) {
			w.clock.Advance(sc.NextDue.Sub(w.clock.Now()))
		}
		if i%4 == 0 {
			t.Logf("poll %d live reads %d round reads %d held %v", i, liveReads, roundReads, w.holds(id))
		}
	}
	for _, o := range os {
		if !w.stored(a, id, o) {
			t.Errorf("live mail remains uncopied at 20s a call during round: %+v", w.claim(a, id, o))
		}
	}
	if roundReads == 0 {
		t.Error("round got no share")
	}
}

func TestTenthPendingRoundUnitStillReadsLive(t *testing.T) {
	w := realWorld(t, contracts.MailboxOutlook)
	w.history = 30
	g := w.real.gr
	f := g.CreateFolder("inbox", "moving")
	a := w.enclave()
	w.fill()
	id := w.connect(a)
	w.settle(a, id, 5)
	must(t, g.MoveFolder(f, "junkemail"))
	w.settle(a, id, 5)
	for i := range 100 {
		g.Deliver(f, w.clock.Now(), providerstest.Message(10+i))
	}
	w.settle(a, id, 5)
	if len(w.holds(id)) != 0 {
		t.Fatal("setup: mail in excluded folder was copied")
	}
	must(t, g.MoveFolder(f, "inbox"))
	rounds, lives := 0, 0
	arrived := ""
	var inNewFolder providers.Occurrence
	g.OnRequest(func(r graphtest.Request) {
		w.clock.Advance(20 * time.Second)
		if r.Op == graphtest.OpDelta && r.Folder == f {
			if strings.Contains(r.RawQuery, "deltatoken") {
				lives++
			} else {
				rounds++
			}
		}
		if rounds > 0 && arrived == "" && r.Op == graphtest.OpValue {
			arrived = g.Deliver(f, w.clock.Now(), providerstest.Message(1))
			newFolder := g.CreateFolder("inbox", "created-during-round")
			inNewFolder = providers.Occurrence{Kind: contracts.MailboxOutlook, ID: g.Deliver(newFolder, w.clock.Now(), providerstest.Message(2))}
		}
	})
	defer g.OnRequest(nil)
	for i := range 12 {
		w.poll(a, id)
		sc, err := a.ScheduleOf(bg, id)
		must(t, err)
		if sc.NextDue.After(w.clock.Now()) {
			w.clock.Advance(sc.NextDue.Sub(w.clock.Now()))
		}
		t.Logf("poll %d rounds=%d live=%d held=%d", i, rounds, lives, len(w.holds(id)))
	}
	if arrived == "" {
		t.Fatal("setup: round never imported")
	}
	o := providers.Occurrence{Kind: contracts.MailboxOutlook, ID: arrived}
	if !w.stored(a, id, o) {
		t.Errorf("new mail waited 12 polls behind pending round unit, live reads %d round reads %d", lives, rounds)
	}
	if !w.stored(a, id, inNewFolder) {
		t.Errorf("new folder's mail also waited behind the kept round unit")
	}
}

func TestTenthGmailNoopPrefixDoesNotHoldNewMail(t *testing.T) {
	w := newWorld(t, contracts.MailboxGmail)
	w.history = 0
	a := w.enclave()
	w.fill()
	id := w.connect(a)
	w.settle(a, id, 3)
	var os []providers.Occurrence
	for i := range 200 {
		os = append(os, w.fake.Add(t, providerstest.Message(10+i), w.clock.Now()))
	}
	w.settle(a, id, 12)
	for _, o := range os {
		if !w.stored(a, id, o) {
			t.Fatal("setup: initial message not stored")
		}
	}
	base := readSync(w, a, id).GmailHistory
	for _, o := range os {
		w.fake.Relabel(o, "INBOX", "Label_1")
	}
	arrived := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	w.hooks.set(func(h *hooks) {
		h.live = func(src providers.Source, ctx ctxT, r providers.LiveRequest) (providers.Page, error) {
			pg, err := src.Live(ctx, r)
			if err != nil || len(pg.Units) < 2 {
				return pg, err
			}
			last := pg.Units[len(pg.Units)-1]
			bulk := providers.Unit{ID: pg.Units[len(pg.Units)-2].ID}
			for _, u := range pg.Units[:len(pg.Units)-1] {
				bulk.Changes = append(bulk.Changes, u.Changes...)
			}
			pg.Units = []providers.Unit{bulk, last}
			return pg, nil
		}
	})
	previous := w.st.Interrupt
	delayed := func(ctx context.Context, s store.Step, p, k string) error {
		w.clock.Advance(500 * time.Millisecond)
		return previous(ctx, s, p, k)
	}
	w.fake.Before = func(providerstest.Call) error { w.clock.Advance(5 * time.Second); return nil }
	for i := range 16 {
		w.st.Interrupt = delayed
		w.poll(a, id)
		w.st.Interrupt = previous
		sc, err := a.ScheduleOf(bg, id)
		must(t, err)
		if sc.NextDue.After(w.clock.Now()) {
			w.clock.Advance(sc.NextDue.Sub(w.clock.Now()))
		}
		if i%4 == 0 {
			t.Logf("poll %d outcome=%s history=%d", i, sc.LastOutcome, readSync(w, a, id).GmailHistory)
		}
	}
	if !w.stored(a, id, arrived) {
		t.Errorf("new mail behind an included-label no-op prefix is not copied; baseline=%d final=%d", base, readSync(w, a, id).GmailHistory)
	}
	w.fake.Before = nil
	w.settle(a, id, 4)
	if !w.stored(a, id, arrived) {
		t.Fatal("still not copied after store delay ends")
	}
}

func TestTenthMutantAnchorsMatch(t *testing.T) {
	for _, m := range simMutants {
		sources := map[string]string{}
		for _, e := range m.edits {
			src, ok := sources[e.file]
			if !ok {
				b, err := os.ReadFile(e.file)
				must(t, err)
				src = string(b)
			}
			if n := strings.Count(src, e.old); n != 1 {
				t.Errorf("%s anchor in %s occurs %d times", m.name, e.file, n)
				break
			}
			sources[e.file] = strings.Replace(src, e.old, e.new, 1)
		}
	}
}

func TestTenthGraphTerminalRefusalStillMarksItsPlace(t *testing.T) {
	w := realWorld(t, contracts.MailboxOutlook)
	w.history = 0
	g := w.real.gr
	f := g.CreateFolder("inbox", "moving")
	a := w.enclave()
	w.fill()
	id := w.connect(a)
	w.settle(a, id, 4)
	m := g.Deliver(f, w.clock.Now(), providerstest.Message(1))
	moved := false
	g.OnRequest(func(r graphtest.Request) {
		if !moved && r.Op == graphtest.OpValue {
			moved = true
			g.Move(m, "junkemail")
		}
	})
	w.settle(a, id, 3)
	g.OnRequest(nil)
	o := providers.Occurrence{Kind: contracts.MailboxOutlook, ID: m}
	if c := w.claim(a, id, o); c == nil || c.State != mailboxes.ClaimExcluded {
		t.Fatalf("setup: not excluded: %+v", c)
	}
	g.Move(m, f)
	w.clock.Advance(providersync.KeepFor + time.Second)
	down, read, back := false, false, false
	g.OnRequest(func(r graphtest.Request) {
		if read && !back {
			must(t, g.MoveFolder(f, "inbox"))
			back = true
		}
		if !down && r.Op == graphtest.OpDelta && r.Folder == f {
			must(t, g.MoveFolder(f, "junkemail"))
			down = true
		}
		if down && !read && r.Op == graphtest.OpFolder && r.Folder == f {
			read = true
		}
	})
	w.poll(a, id)
	g.OnRequest(nil)
	if !back {
		must(t, g.MoveFolder(f, "inbox"))
	}
	if !down || !read {
		t.Fatalf("setup: did not judge temporary exclusion: down=%v read=%v back=%v", down, read, back)
	}
	w.settle(a, id, 12)
	if !w.stored(a, id, o) {
		t.Errorf("message still absent after folder returned before discovery: back=%v claim=%+v", back, w.claim(a, id, o))
	}
	g.MarkRead(m)
	w.settle(a, id, 4)
	if !w.stored(a, id, o) {
		t.Fatal("setup check: even a later message event did not recover the copy")
	}
}

func TestTenthOldGraphPageMustAdvance(t *testing.T) {
	w := realWorld(t, contracts.MailboxOutlook)
	w.history = 0
	g := w.real.gr
	for i := range 100 {
		g.Deliver("inbox", w.clock.Now().AddDate(-3, 0, 0), providerstest.Message(1000+i))
	}
	a := w.enclave()
	w.fill()
	id := w.connect(a)
	previous := w.st.Interrupt
	g.OnRequest(func(graphtest.Request) { w.clock.Advance(5 * time.Second) })
	delayed := func(ctx context.Context, step store.Step, p, k string) error {
		w.clock.Advance(500 * time.Millisecond)
		return previous(ctx, step, p, k)
	}
	var arrived providers.Occurrence
	for i := range 24 {
		w.st.Interrupt = delayed
		w.poll(a, id)
		w.st.Interrupt = previous
		if i == 1 {
			arrived = g.Add(t, providerstest.Message(1), w.clock.Now())
		}
		sc, err := a.ScheduleOf(bg, id)
		must(t, err)
		if sc.NextDue.After(w.clock.Now()) {
			w.clock.Advance(sc.NextDue.Sub(w.clock.Now()))
		}
		if i%4 == 0 {
			t.Logf("poll %d outcome=%s sync=%+v", i, sc.LastOutcome, readSync(w, a, id))
		}
	}
	g.OnRequest(nil)
	if !w.stored(a, id, arrived) {
		t.Errorf("new mail remains uncopied behind a page of old excluded messages within 5s provider / 500ms store: holds=%v", w.holds(id))
	}
	// The provider and storage recover: ensure this is the sustained shape,
	// not an invalid occurrence or an unimportable message.
	w.settle(a, id, 8)
	if !w.stored(a, id, arrived) {
		t.Fatal("new mail still uncopied after delay ends")
	}
}

func TestTenthJointSeveralFolders(t *testing.T) {
	for _, row := range jointRows {
		for _, initial := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s-%s-initial%t", row.kind, row.pace, initial), func(t *testing.T) {
				w := realWorld(t, row.kind)
				if initial {
					w.history = 30
				} else {
					w.history = 0
				}
				var folders []string
				switch row.kind {
				case contracts.MailboxOutlook:
					for j := range 4 {
						folders = append(folders, w.real.gr.CreateFolder("inbox", fmt.Sprint("f", j)))
					}
				case contracts.MailboxIMAP:
					w.withIMAPBound(providers.CallTimeout)
					for j := range 4 {
						name := fmt.Sprint("f", j)
						w.real.im.AddFolder(name, "")
						folders = append(folders, name)
					}
				default:
					folders = []string{"INBOX", "INBOX", "INBOX", "INBOX"}
				}
				a := w.enclave()
				w.fill()
				var os []providers.Occurrence
				add := func() {
					for j, f := range folders {
						raw := providerstest.Message(10 + j)
						at := w.clock.Now()
						if initial {
							at = at.Add(-24 * time.Hour)
						}
						var o providers.Occurrence
						switch row.kind {
						case contracts.MailboxOutlook:
							o = providers.Occurrence{Kind: row.kind, ID: w.real.gr.Deliver(f, at, raw)}
						case contracts.MailboxIMAP:
							o = w.real.im.AddTo(f, raw, at)
						default:
							o = w.real.box.Add(t, raw, at)
						}
						os = append(os, o)
					}
				}
				if initial {
					add()
				}
				id := w.connect(a)
				if !initial {
					w.settle(a, id, 5)
					add()
				}
				previous := w.st.Interrupt
				// Use the same provider-latency seams as ninthJoint.
				tenthPace(w, row.kind, row.pace)
				delayed := func(ctx context.Context, s store.Step, p, k string) error {
					w.clock.Advance(row.store)
					return previous(ctx, s, p, k)
				}
				copied := false
				for i := range 40 {
					w.st.Interrupt = delayed
					w.poll(a, id)
					w.st.Interrupt = previous
					sc, err := a.ScheduleOf(bg, id)
					must(t, err)
					if sc.NextDue.After(w.clock.Now()) {
						w.clock.Advance(sc.NextDue.Sub(w.clock.Now()))
					}
					copied = true
					for _, o := range os {
						copied = copied && w.stored(a, id, o)
					}
					if copied {
						t.Logf("copied in %d polls", i+1)
						break
					}
				}
				if !copied {
					t.Fatalf("four folders fail sustained row; holds=%v sync=%+v", w.holds(id), readSync(w, a, id))
				}
			})
		}
	}
}
