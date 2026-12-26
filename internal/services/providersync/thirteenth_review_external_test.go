package providersync_test

import (
	"fmt"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/providerstest"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
)

func TestThirteenthDeletedExcludedFoldersDoNotExhaustMailbox(t *testing.T) {
	for _, kind := range []contracts.MailboxKind{contracts.MailboxOutlook, contracts.MailboxIMAP} {
		t.Run(string(kind), func(t *testing.T) {
			w := newWorld(t, kind)
			w.history = 0
			a, b := w.enclave(), w.enclave()
			w.fill()
			id := w.connect(a)
			w.settle(a, id, 3)
			// Only twenty temporary folders coexist, safely below MaxFolders.
			// Every one is excluded at its first discovery, so none is baselined.
			for batch := range 10 {
				var temporary []string
				for i := range 20 {
					name := providerstest.GraphJunk
					if kind == contracts.MailboxIMAP {
						name = fmt.Sprintf("Junk/review-%02d-%02d", batch, i)
					}
					temporary = append(temporary, w.fake.AddFolder(name, ""))
				}
				w.settle(a, id, 2)
				if s := readSync(w, a, id); s.PartialFolders {
					t.Fatal("provider folder bound was exceeded")
				}
				for _, f := range temporary {
					w.fake.DeleteFolder(f)
				}
				w.settle(a, id, 2)
			}
			s := readSync(w, a, id)
			withoutCursor := 0
			for _, f := range s.Folders {
				if !f.Cursor {
					withoutCursor++
				}
			}
			t.Logf("after deletion: %d stored folders (%d never baselined), bound %d", len(s.Folders), withoutCursor, providers.MaxFolders)
			name := ""
			if kind == contracts.MailboxIMAP {
				name = "Fresh"
			}
			folder := w.fake.AddFolder(name, "")
			occ := w.fake.AddTo(folder, providerstest.Message(1), w.clock.Now())
			// Alternate enclaves, then discard both in-memory schedulers.
			for i := range 12 {
				w.clock.Advance(5 * time.Minute)
				w.poll([]*enclave{a, b}[i%2], id)
			}
			a = w.enclave()
			w.fill()
			w.settle(a, id, 12)
			if !w.stored(a, id, occ) {
				s = readSync(w, a, id)
				t.Fatalf("new included folder's admitted message remains uncopied after 24 polls and restart; phase=%s partial=%v folders=%d claim=%+v", s.Phase, s.PartialFolders, len(s.Folders), w.claim(a, id, occ))
			}
		})
	}
}

func TestThirteenthRealAdaptersRecoverDeletedExcludedFolders(t *testing.T) {
	for _, kind := range []contracts.MailboxKind{contracts.MailboxOutlook, contracts.MailboxIMAP} {
		t.Run(string(kind), func(t *testing.T) {
			w := realWorld(t, kind)
			w.history = 0
			a := w.enclave()
			w.fill()
			id := w.connect(a)
			w.settle(a, id, 4)
			for batch := range 10 {
				var temporary []string
				for i := range 20 {
					name := fmt.Sprintf("temporary-%02d-%02d", batch, i)
					if kind == contracts.MailboxOutlook {
						temporary = append(temporary, w.real.gr.CreateFolder("junkemail", name))
					} else {
						name = "Junk/" + name
						w.real.im.AddFolder(name, "")
						temporary = append(temporary, name)
					}
				}
				w.settle(a, id, 4)
				if s := readSync(w, a, id); s.PartialFolders {
					t.Fatal("provider folder bound was exceeded")
				}
				for _, f := range temporary {
					if kind == contracts.MailboxOutlook {
						must(t, w.real.gr.DeleteFolder(f))
					} else {
						w.real.im.DeleteFolder(f)
					}
				}
				if kind == contracts.MailboxOutlook {
					w.real.gr.EmptyDeletedItems()
				}
				w.settle(a, id, 4)
			}
			t.Logf("stored folder count after temporary folders were removed: %d", len(readSync(w, a, id).Folders))
			var occ providers.Occurrence
			if kind == contracts.MailboxOutlook {
				folder := w.real.gr.CreateFolder("msgfolderroot", "Fresh")
				mid := w.real.gr.Deliver(folder, w.clock.Now(), providerstest.Message(1))
				occ = providers.Occurrence{Kind: kind, ID: mid}
			} else {
				w.real.im.AddFolder("Fresh", "")
				occ = w.real.im.AddTo("Fresh", providerstest.Message(1), w.clock.Now())
			}
			w.settle(a, id, 12)
			a = w.enclave()
			w.fill()
			w.settle(a, id, 12)
			if !w.stored(a, id, occ) {
				s := readSync(w, a, id)
				t.Fatalf("real adapter leaves new included folder's mail uncopied after 24 polls and restart: folders=%d phase=%s partial=%v claim=%+v", len(s.Folders), s.Phase, s.PartialFolders, w.claim(a, id, occ))
			}
		})
	}
}

func TestThirteenthUndatedRescueOraclePrecedence(t *testing.T) {
	for _, tc := range []struct {
		name  string
		alter func(*simOracle, *simOcc, *mailboxes.ProviderClaim, *contracts.MailboxSync)
		want  simExpect
	}{
		{"history bound", func(_ *simOracle, _ *simOcc, _ *mailboxes.ProviderClaim, v *contracts.MailboxSync) {
			v.Imported.Bounded = true
		}, expMust},
		{"lost position then served rescue", func(_ *simOracle, oc *simOcc, _ *mailboxes.ProviderClaim, _ *contracts.MailboxSync) { oc.lost = true }, expMust},
		{"person deleted", func(_ *simOracle, _ *simOcc, c *mailboxes.ProviderClaim, _ *contracts.MailboxSync) { c.Deleted = true }, expMustNot},
		{"copy retention ended", func(o *simOracle, oc *simOcc, _ *mailboxes.ProviderClaim, _ *contracts.MailboxSync) {
			o.heldN[oc.n] = true
			oc.arrived = time.Now().AddDate(0, 0, -100)
		}, expEither},
		{"stored copy already expired", func(_ *simOracle, _ *simOcc, c *mailboxes.ProviderClaim, _ *contracts.MailboxSync) {
			c.State = mailboxes.ClaimStored
			c.ExpiresAt = time.Now().Add(-time.Hour)
		}, expEither},
		{"undated listing only", func(_ *simOracle, oc *simOcc, _ *mailboxes.ProviderClaim, _ *contracts.MailboxSync) {
			oc.labelServed = false
			oc.arrived = time.Now().Add(-2 * time.Hour)
		}, expMustNot},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &simRun{script: &simScript{Kind: contracts.MailboxGmail, RetentionDays: 90}}
			o := newSimOracle(r)
			o.box = &mailboxes.ProviderBox{ConnectedAt: time.Now().Add(-time.Hour), HistoryDays: 30, RetentionDays: 90}
			oc := &simOcc{n: 1, status: stIncluded, arrived: time.Now().Add(-30 * time.Minute), labelServed: true}
			var c mailboxes.ProviderClaim
			var view contracts.MailboxSync
			tc.alter(o, oc, &c, &view)
			if got, why := o.expect(oc, c, view); got != tc.want {
				t.Fatalf("expectation %v (%s), want %v", got, why, tc.want)
			}
		})
	}
}

func TestThirteenthColdRepairRealMailboxesHonorAccountLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, contracts.MailboxGmail)
		w.history = 0
		a := w.enclave()
		w.fill()
		w.connect(a)
		n := mailboxes.NewProvider{Kind: w.kind, Subject: providers.Subject{Kind: w.kind, ID: "second-subject"}, Label: "Mail", Grant: w.grant(), Standing: func(ctxT) error { return nil }}
		n.Grant.Subject = n.Subject
		n.Baseline = func(ctxT) (uint64, error) { return 1000, nil }
		_, err := a.mb.ConnectProvider(bg, caller(), n)
		must(t, err)
		w.clock.setAuto(false)
		release := make(chan struct{})
		var atProvider atomic.Int32
		w.fake.Before = func(c providerstest.Call) error {
			if c.Method == "live" {
				atProvider.Add(1)
				<-release
				atProvider.Add(-1)
			}
			return nil
		}
		a.Repair(bg)
		synctest.Wait()
		running := atProvider.Load()
		close(release)
		a.Wait()
		if running > 1 {
			t.Fatalf("cold repair has %d simultaneous provider history reads for one Permaily account, limit 1", running)
		}
	})
}
