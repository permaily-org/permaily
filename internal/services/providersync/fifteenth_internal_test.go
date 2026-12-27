package providersync

import (
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
)

func TestFifteenthEnumerationSkipEdges(t *testing.T) {
	for _, what := range []string{"already", "aged", "shorter", "longer", "passed-over", "partial-unit"} {
		t.Run(what, func(t *testing.T) {
			st, _ := boxStep(t, contracts.MailboxIMAP)
			st.box.RetentionDays = 30
			now := st.e.now()
			began := now.Add(-59 * time.Minute)
			c := &FolderCursor{V: 1, Name: "INBOX", UIDValidity: 9, UIDNext: 5, BaselineUIDNext: 5, EnumRetention: 30, EnumBegan: began, Reset: true}
			fe := &foldEntry{key: foldKey(st.folderHMAC("INBOX")), c: c}
			switch what {
			case "aged":
				c.EnumBegan = now.Add(-KeepFor)
			case "shorter":
				st.box.RetentionDays = 7
			case "longer":
				st.box.RetentionDays = 90
			case "passed-over":
				c.PassedOver = now.Add(-time.Minute)
			case "partial-unit":
				c.Unit = &UnitStart{ID: "pending", Prefix: 1}
			}
			skip := what == "already" || what == "partial-unit"
			st.enumerateAgain(fe)
			if fe.dirty == skip {
				t.Fatalf("dirty=%v expected skip=%v", fe.dirty, skip)
			}
			if skip && c.EnumBegan != began {
				t.Fatal("skip changed its start")
			}
			if !skip && (c.EnumBegan != now || c.EnumRetention != st.box.RetentionDays || !c.PassedOver.IsZero()) {
				t.Fatal("new enumeration did not keep its new bounds")
			}
			// An old start is conservative for an older epoch: a provider date
			// after it is retained, even after this enumeration is complete.
			if skip {
				c.BackfillDone = true
				h := st.folderHMAC("INBOX")
				st.folds = map[string]*foldEntry{h: fe}
				st.sync.Folders = []FolderState{{Folder: h, Included: true, Cursor: true}}
				st.box.ConnectedAt = now.Add(-24 * time.Hour)
				st.box.HistoryDays = 30
				old := &mailboxes.ProviderClaim{Occurrence: providers.Occurrence{Kind: contracts.MailboxIMAP, Folder: "INBOX", UIDValidity: 3, UID: 1}, Date: now.Add(-30 * time.Minute)}
				fate, err := st.oldEpoch(old, 9)
				must(t, err)
				if fate != fateKeep {
					t.Fatalf("older enumeration start removed its younger dated old copy: %d", fate)
				}
			}
		})
	}
}

func TestFifteenthReserveAtOrdinaryAndSlowPaces(t *testing.T) {
	st, _ := boxStep(t, contracts.MailboxOutlook)
	for i := range providers.MaxFolders {
		if st.folds == nil {
			st.folds = map[string]*foldEntry{}
		}
		st.folds[string(rune(i))] = &foldEntry{c: &FolderCursor{V: 1}, dirty: true}
	}
	st.e.writePace.Store(int64(5 * time.Millisecond))
	st.reserveWrites()
	if st.cutoff() != StepCutoff {
		t.Fatal("ordinary storage changed the cutoff")
	}
	st.e.writePace.Store(int64(100 * time.Millisecond))
	st.reserveWrites()
	if st.cutoff() != 21900*time.Millisecond { // 204 writes, and the wait for Graph's rate
		t.Fatalf("slow-row reserve: %v", st.cutoff())
	}
	st.e.writePace.Store(int64(500 * time.Millisecond))
	st.reserveWrites()
	if st.cutoff() != WritesReserve {
		t.Fatalf("wide-row cap: %v", st.cutoff())
	}
}
