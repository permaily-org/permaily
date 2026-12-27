package providersync_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/inbox"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/graph/graphtest"
	"github.com/permaily-org/permaily/internal/providers/providerstest"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/services/providersync"
	"github.com/permaily-org/permaily/internal/store"
)

type twentiethImporter struct {
	mailboxes.Importer
	before func(*mailboxes.ProviderClaim) error
}

func (i twentiethImporter) Import(ctx context.Context, b mailboxes.ProviderBox, c *mailboxes.ProviderClaim, m mailboxes.ImportMessage) error {
	if err := i.before(c); err != nil {
		return err
	}
	return i.Importer.Import(ctx, b, c, m)
}

// Move after the inbox page and the first parent read, while the body is
// read through real Graph and egress. Check the watcher before real Import.
func TestTwentiethWatchedImportLifecycle(t *testing.T) {
	for _, mode := range []string{"stored", "failed-taken-over", "refused", "person-deleted", "entry-conflict", "slow-store"} {
		t.Run(mode, func(t *testing.T) {
			w := realWorld(t, contracts.MailboxOutlook)
			w.history = 0
			var target providers.Occurrence
			var imports atomic.Int32
			makeEnclave := func() *enclave {
				return w.enclaveWith(func(cfg *providersync.Config) {
					cfg.Importer = twentiethImporter{Importer: cfg.Importer, before: func(c *mailboxes.ProviderClaim) error {
						if c.Occurrence != target {
							return nil
						}
						if len(w.away(w.realID)) == 0 {
							t.Error("real importer reached before its away entry")
						}
						if imports.Add(1) == 1 && mode == "failed-taken-over" {
							return errors.New("review: interrupted before copy")
						}
						return nil
					}}
				})
			}
			a, b := makeEnclave(), makeEnclave()
			w.fill()
			id := w.connect(a)
			w.realID = id
			w.settle(a, id, 8)
			raw := providerstest.Message(1)
			if mode == "refused" {
				field := "X-Pad: " + strings.Repeat("a", 15000) + "\r\n"
				raw = []byte("From: a@example.org\r\nTo: b@example.org\r\n" + strings.Repeat(field, inbox.MaxHeaderBytes/len(field)+2) + "\r\nbody\r\n")
			}
			target = providers.Occurrence{Kind: contracts.MailboxOutlook, ID: w.real.gr.Deliver("inbox", w.clock.Now(), raw)}
			var moved atomic.Bool
			w.real.gr.OnRequest(func(r graphtest.Request) {
				if r.Op == graphtest.OpValue && r.Message == target.ID && moved.CompareAndSwap(false, true) {
					w.real.gr.Move(target.ID, w.real.gr.CreateFolder("msgfolderroot", "new"))
				}
			})
			prev := w.st.Interrupt
			var conflicted atomic.Bool
			w.st.Interrupt = func(ctx context.Context, s store.Step, p, k string) error {
				if mode == "slow-store" {
					w.clock.Advance(500 * time.Millisecond)
				}
				if mode == "entry-conflict" && s == store.StepEntry && strings.HasPrefix(k, mailboxes.KeyAway) && conflicted.CompareAndSwap(false, true) {
					return store.ErrConflict
				}
				return prev(ctx, s, p, k)
			}
			w.poll(a, id)
			w.real.gr.OnRequest(nil)
			w.st.Interrupt = prev
			if !moved.Load() {
				t.Fatal("did not exercise move at body read")
			}
			if mode == "entry-conflict" && !conflicted.Load() {
				t.Fatal("did not exercise watcher conflict")
			}
			if mode == "failed-taken-over" {
				if imports.Load() != 1 || len(w.messages(id)) != 0 || len(w.away(id)) != 1 {
					t.Fatal("interrupted import did not leave exactly its watcher")
				}
			}
			if mode == "refused" {
				c := w.claim(a, id, target)
				if imports.Load() == 0 || c == nil || c.State != mailboxes.ClaimExcluded || c.ExcludedWhy != mailboxes.ExcludedTooComplex {
					t.Fatalf("refusal not exercised: %+v", c)
				}
			} else {
				for n := 0; n < 18 && !w.stored(b, id, target); n++ {
					w.clock.Advance(providersync.PollEvery)
					w.poll(b, id)
				}
				if !w.stored(b, id, target) || len(w.messages(id)) != 1 {
					t.Fatal("import never recovered, or duplicate copy")
				}
				if mode == "person-deleted" {
					w.personDeletes(b, id, target)
				}
			}
			// The watcher must eventually hand off or clean up, including an import
			// refused after preflight and a copy the person deleted locally.
			for n := 0; n < 30; n++ {
				w.clock.Advance(providersync.PollEvery)
				w.poll([]*enclave{a, b}[n%2], id)
				if len(w.away(id)) == 0 {
					want := 1
					if mode == "refused" || mode == "person-deleted" {
						want = 0
					}
					if len(w.messages(id)) != want {
						t.Fatal("wrong copy count after cleanup")
					}
					t.Logf("imports=%d, watcher cleaned after %d follow-up polls", imports.Load(), n+1)
					return
				}
			}
			if mode == "refused" && len(w.messages(id)) == 0 {
				// A later first-round attempt can allocate a fresh copy ID,
				// refuse it without writing a watcher, and leave the old
				// generation to expire. The pass must still advance.
				sync := readSync(w, b, id)
				if sync.Away == nil || sync.Away.After == "" {
					t.Fatal("refused watcher held the pass")
				}
				expiry := w.away(id)[0].ExpiresAt
				w.clock.Advance(expiry.Add(time.Second).Sub(w.clock.Now()))
				if len(w.away(id)) != 0 {
					t.Fatal("obsolete watcher did not expire")
				}
				t.Logf("obsolete refused-import watcher advanced past and expired; imports=%d", imports.Load())
				return
			}
			t.Fatalf("watcher never cleaned; imports=%d", imports.Load())
		})
	}
}

// A pre-existing watcher is rewritten, rather than waiting for its expiry.
// A cut at real raw storage leaves no readable copy; another enclave finishes.
func TestTwentiethExistingWatcherSurvivesRawFailure(t *testing.T) {
	w := realWorld(t, contracts.MailboxOutlook)
	w.history = 0
	a, b := w.enclave(), w.enclave()
	w.fill()
	id := w.connect(a)
	w.settle(a, id, 8)
	o := providers.Occurrence{Kind: contracts.MailboxOutlook, ID: w.real.gr.Deliver("inbox", w.clock.Now(), providerstest.Message(1))}
	w.real.gr.OnRequest(func(r graphtest.Request) {
		if r.Op == graphtest.OpValue && r.Message == o.ID {
			w.real.gr.Move(o.ID, w.real.gr.CreateFolder("msgfolderroot", "new"))
		}
	})
	prev := w.st.Interrupt
	failed := false
	w.st.Interrupt = func(ctx context.Context, s store.Step, p, k string) error {
		if !failed && s == store.StepRaw {
			failed = true
			return fmt.Errorf("review: raw write failed")
		}
		return prev(ctx, s, p, k)
	}
	w.poll(a, id)
	w.st.Interrupt = prev
	w.real.gr.OnRequest(nil)
	if !failed || len(w.away(id)) != 1 || len(w.messages(id)) != 0 {
		t.Fatal("did not leave a pre-copy observer at storage failure")
	}
	before := w.away(id)[0]
	for n := 0; n < 18; n++ {
		w.clock.Advance(providersync.PollEvery)
		w.poll(b, id)
		if w.stored(b, id, o) {
			if len(w.messages(id)) != 1 {
				t.Fatal("duplicate copy")
			}
			t.Logf("recovered after %d polls; original observer version %d", n+1, before.Version)
			return
		}
	}
	t.Fatal("failed import with an existing watcher did not recover")
}
