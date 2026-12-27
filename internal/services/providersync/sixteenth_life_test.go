package providersync_test

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/inbox"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/gmail/gmailtest"
	"github.com/permaily-org/permaily/internal/providers/graph/graphtest"
	"github.com/permaily-org/permaily/internal/providers/imap/imaptest"
	"github.com/permaily-org/permaily/internal/providers/providerstest"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/services/providersync"
	"github.com/permaily-org/permaily/internal/store"
)

func TestSixteenthOrdinaryLife(t *testing.T) {
	t.Parallel()
	for _, kind := range contracts.MailboxProviderKinds {
		t.Run(string(kind), func(t *testing.T) {
			w := realWorld(t, kind)
			w.history = 0
			var folders []string
			for i := 0; i < 15; i++ {
				name := fmt.Sprintf("life-%02d", i)
				switch kind {
				case contracts.MailboxOutlook:
					name = w.real.gr.CreateFolder("msgfolderroot", name)
				case contracts.MailboxIMAP:
					w.real.im.AddFolder(name, "")
				}
				folders = append(folders, name)
			}
			previous := w.st.Interrupt
			w.st.Interrupt = func(ctx context.Context, s store.Step, p, k string) error {
				w.clock.Advance(5 * time.Millisecond)
				return previous(ctx, s, p, k)
			}
			defer func() { w.st.Interrupt = previous }()
			rawCalls := 0
			pace := func() {
				switch kind {
				case contracts.MailboxGmail:
					w.real.gm.Configure(func(o *gmailtest.Options) {
						o.Hook = func(r *http.Request) *gmailtest.Answer {
							w.clock.Advance(200 * time.Millisecond)
							if r.URL.Query().Get("format") == "raw" {
								rawCalls++
							}
							return nil
						}
					})
				case contracts.MailboxOutlook:
					w.real.gr.OnRequest(func(r graphtest.Request) {
						w.clock.Advance(200 * time.Millisecond)
						if r.Op == graphtest.OpValue {
							rawCalls++
						}
					})
				case contracts.MailboxIMAP:
					w.real.im.SetScript(func(c imaptest.Command) *imaptest.Reply {
						d := 200 * time.Millisecond
						if c.Name == "EXAMINE" || strings.HasPrefix(c.Name, "UID ") {
							d = 100 * time.Millisecond
						}
						w.clock.Advance(d)
						if strings.Contains(c.Args, "BODY.PEEK") {
							rawCalls++
						}
						return nil
					})
				}
			}
			pace()
			a, b := w.enclave(), w.enclave()
			w.fill()
			id := w.connect(a)
			turn := 0
			poll := func() providers.Outcome {
				e := []*enclave{a, b}[turn%2]
				turn++
				out := w.poll(e, id)
				w.clock.Advance(providersync.PollEvery)
				return out
			}
			drain := func(n int) {
				for i := 0; i < n; i++ {
					poll()
				}
			}
			drain(6)
			beginning := w.clock.Now()
			day := func(n int) {
				if next := beginning.AddDate(0, 0, n); next.After(w.clock.Now()) {
					w.clock.Advance(next.Sub(w.clock.Now()))
				}
			}
			wanted := map[int]bool{}
			occs := map[int]providers.Occurrence{}
			add := func(n int, folder int) providers.Occurrence {
				var o providers.Occurrence
				raw := providerstest.Message(n)
				switch {
				case folder < 0:
					o = w.real.box.Add(t, raw, w.clock.Now())
				case kind == contracts.MailboxOutlook:
					o = providers.Occurrence{Kind: kind, ID: w.real.gr.Deliver(folders[folder], w.clock.Now(), raw)}
				case kind == contracts.MailboxIMAP:
					o = w.real.im.AddTo(folders[folder], raw, w.clock.Now())
				default:
					o = w.real.gm.AddLabelled(raw, w.clock.Now(), folders[folder], "UNREAD")
				}
				wanted[n] = true
				occs[n] = o
				return o
			}
			check := func(phase string) {
				t.Helper()
				got := map[int]int{}
				box := w.box(a, id)
				for _, m := range w.messages(id) {
					raw, err := inbox.NewReaderAt(w.st, w.clock.Now).Raw(bg, box.Box, m.ID)
					must(t, err)
					j := bytes.LastIndex(raw, []byte("body "))
					var n int
					if j < 0 {
						t.Fatalf("%s: unrecognised message", phase)
					}
					if _, err := fmt.Sscanf(string(raw[j:]), "body %d", &n); err != nil {
						t.Fatal(err)
					}
					got[n]++
				}
				for n, yes := range wanted {
					want := 0
					if yes {
						want = 1
					}
					if got[n] != want {
						t.Fatalf("%s: message %d has %d copies, want %d (total %d)", phase, n, got[n], want, len(got))
					}
					delete(got, n)
				}
				if len(got) != 0 {
					t.Fatalf("%s: unexpected copies %v", phase, got)
				}
				t.Logf("%s: %d copies verified", phase, len(w.messages(id)))
			}
			// A first live batch and mail in every user folder.
			for n := 1; n <= 500; n++ {
				add(n, -1)
			}
			for i := range folders {
				add(600+i, i)
			}
			drain(30)
			check("initial 515 messages")
			day(1)
			// Read flags and a 500-message bulk filing action.
			for n := 1; n <= 500; n++ {
				o := occs[n]
				switch kind {
				case contracts.MailboxGmail:
					w.real.gm.Relabel(o, []string{folders[0]}, []string{"INBOX", "UNREAD"})
				case contracts.MailboxOutlook:
					w.real.gr.MarkRead(o.ID)
					w.real.gr.Move(o.ID, folders[0])
				case contracts.MailboxIMAP:
					w.real.im.SetFlags(o, imap.FlagSeen)
					occs[n] = w.real.im.Move(o, folders[0])
				}
			}
			drain(30)
			check("read and bulk filed")
			day(2)
			// New mail, an excluded message rescued, and an already published copy removed by spam evidence.
			add(700, -1)
			rescued := w.real.box.AddExcluded(t, providerstest.Message(701), w.clock.Now())
			excluded := w.real.box.Exclude(t, occs[2])
			wanted[2] = false
			drain(12)
			check("spam exclusion")
			switch kind {
			case contracts.MailboxGmail:
				w.real.gm.Relabel(rescued, []string{"INBOX"}, []string{"SPAM"})
			case contracts.MailboxOutlook:
				w.real.gr.Move(rescued.ID, "inbox")
			case contracts.MailboxIMAP:
				rescued = w.real.im.Move(rescued, "INBOX")
			}
			occs[701] = rescued
			wanted[701] = true
			drain(12)
			check("spam rescue")
			_ = excluded
			day(3)
			// Delete a populated folder. Graph's deleted folder remains a retained place until purged; Gmail label deletion leaves All Mail.
			switch kind {
			case contracts.MailboxOutlook:
				must(t, w.real.gr.DeleteFolder(folders[14]))
				drain(12)
				check("Graph folder in deleted items")
				w.real.gr.EmptyDeletedItems()
				wanted[614] = false
			case contracts.MailboxIMAP:
				w.real.im.DeleteFolder(folders[14])
				wanted[614] = false
			case contracts.MailboxGmail:
				w.real.gm.Relabel(occs[614], nil, []string{folders[14]})
			}
			drain(18)
			check("folder deleted")
			day(4)
			// One hour of failed network; published copies stay and every poll reports failure.
			w.real.setDown(true)
			late := w.real.box.Add(t, providerstest.Message(702), w.clock.Now())
			for i := 0; i < 12; i++ {
				out := poll()
				if out == providers.OutcomeOK {
					t.Fatal("network outage reported OK")
				}
			}
			check("hour unreachable")
			w.real.setDown(false)
			wanted[702] = true
			occs[702] = late
			drain(15)
			check("network restored")
			day(5)
			a = w.enclave()
			w.fill()
			add(703, -1)
			drain(12)
			check("enclave replaced")
			day(6)
			seven := 7
			_, err := a.mb.Update(bg, caller(), id, contracts.MailboxUpdate{RetentionDays: &seven})
			must(t, err)
			add(704, -1)
			drain(8)
			check("retention shortened")
			day(8)
			thirty := 30
			_, err = a.mb.Update(bg, caller(), id, contracts.MailboxUpdate{RetentionDays: &thirty})
			must(t, err)
			add(705, -1)
			drain(8)
			check("retention lengthened")
			day(10)
			// Reconnection through the public service boundary after the provider refuses the old grant.
			heal := lifeOf(t, w).breakGrant()
			for i := 0; i < 6; i++ {
				poll()
			}
			if g := w.grantOf(a, id); g.State != mailboxes.GrantBroken {
				t.Fatalf("grant state=%s", g.State)
			}
			o706 := w.real.box.Add(t, providerstest.Message(706), w.clock.Now())
			r := heal()
			pace()
			rc := mailboxes.Reconnection{Subject: w.subject(), Scopes: w.grant().Scopes, Standing: func(context.Context) error { return nil }}
			if r.refresh != "" {
				rc.RefreshToken = providers.NewSecret(r.refresh)
			} else {
				rc.AppPassword = providers.NewSecret(r.password)
			}
			_, err = a.mb.ReconnectProvider(bg, caller(), id, rc)
			must(t, err)
			wanted[706] = true
			occs[706] = o706
			drain(15)
			check("reconnected")
			day(15)
			wanted[704] = false
			drain(12)
			check("seven-day copy expired")
			for d := 16; d <= 21; d++ {
				day(d)
				if d%2 == 0 {
					add(800+d, -1)
				}
				drain(6)
				check(fmt.Sprintf("day %d", d))
			}
			// Let presence, tally and ancestry refresh finish on both enclaves before the quiet measurement.
			for i := 0; i < 4; i++ {
				w.clock.Advance(time.Hour)
				drain(6)
			}
			check("final")
			s := readSync(w, a, id)
			if s.Phase != providersync.PhaseSyncing || s.Reconcile != nil || s.Resync != nil {
				t.Fatalf("not settled: %+v", s)
			}
			writes := w.st.Count(store.StepEntry, inbox.Partition(id), inbox.KeySeenProvider)
			rawBefore := rawCalls
			reqBefore := w.real.box.Requests()
			drain(6)
			if n := w.st.Count(store.StepEntry, inbox.Partition(id), inbox.KeySeenProvider) - writes; n != 0 {
				t.Fatalf("quiet claims rewritten %d times", n)
			}
			if rawCalls != rawBefore {
				t.Fatalf("quiet body reads=%d", rawCalls-rawBefore)
			}
			calls := w.real.box.Requests() - reqBefore
			// Quiet Gmail is one history request per poll; Graph also discovers/refreshes places, and IMAP lists and checks presence. Bound those by folders, independent of the 500-message bulk.
			maxCalls := 6 * 6 * (len(folders) + 10)
			if kind == contracts.MailboxGmail {
				maxCalls = 18
			}
			if calls > maxCalls {
				t.Fatalf("quiet provider requests=%d bound=%d", calls, maxCalls)
			}
			t.Logf("quiet six polls: provider requests=%d raw reads=%d claim writes=0; played=%v", calls, rawCalls-rawBefore, w.clock.Now().Sub(beginning))
			check("quiet final")
		})
	}
}
