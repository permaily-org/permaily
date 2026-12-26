package providersync

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/store"
)

func TestEleventhDeep500msRecoveryWithinHour(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mem := &dueWaitStore{Memory: store.NewMemory(), latency: 500 * time.Millisecond, mailbox: "mbx_abcdefghijklmnopqrstuvwxyz"}
		e, err := New(Config{Entries: mem, Keys: keysFunc{}, Importer: noImporter{}, Grants: noGrants{}})
		must(t, err)
		began := time.Now()
		due := began.Add(-2 * time.Hour)
		_, err = e.putSchedule(context.Background(), mem.mailbox, &Schedule{V: 1, Kind: contracts.MailboxGmail, NextDue: due, Lease: &Lease{Holder: "dead", Until: began.Add(5 * time.Minute)}}, 0)
		must(t, err)
		must(t, e.putDue(context.Background(), mem.mailbox, due))
		mem.read = time.Time{}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { e.Run(ctx); close(done) }()
		time.Sleep(100 * time.Minute)
		cancel()
		<-done
		if mem.read.IsZero() {
			t.Fatal("still unread after 100 minutes at 500ms a due query")
		}
		t.Logf("first read after %v", mem.read.Sub(began))
		if mem.read.Sub(began) > time.Hour {
			t.Fatalf("mailbox was unpolled for %v after the other enclave died, with index calls inside the 500ms row", mem.read.Sub(began))
		}
	})
}

func TestEleventhFourLinkFoldFits(t *testing.T) {
	link := "https://graph.microsoft.com/v1.0/me/" + strings.Repeat("\"", providers.MaxLinkBytes-len("https://graph.microsoft.com/v1.0/me/"))
	at := time.Date(9999, 12, 31, 23, 59, 59, 999999999, time.UTC)
	u := &UnitStart{ID: strings.Repeat("a", 64), Digest: strings.Repeat("b", 64), Nonce: strings.Repeat("c", 32), StartedAt: at, After: link, AfterDone: true, Prefix: providers.MaxUnitChanges}
	c := &FolderCursor{V: 1, FolderID: strings.Repeat("\"", providers.MaxIDBytes), Role: roleGone, Delta: link, Backfill: link, Round: true, Unit: u, LiveUnit: u, GoneIn: strings.Repeat("d", 32), RoundOwed: true, PassedOver: at, ResetIn: strings.Repeat("e", 32), OwedAt: at}
	b, err := MarshalFold(c)
	must(t, err)
	if _, err := UnmarshalFold(b); err != nil {
		t.Fatal(err)
	}
	t.Logf("four-link fold bytes=%d bound=%d", len(b), MaxFoldBytes)
}

// Legacy layouts are the exact current exported layouts minus the two
// fields absent from e9f3d685. Strict decoding is the same function that
// revision uses. This checks the wire schemas, not a pair of old/new polls.
// TestEleventhRollingCodecReadsOldText (R11.5, turned to the direction that
// must hold): nothing of this engine was ever deployed, so no older reader
// exists; from the first release that turns it on, a new field needs a
// reader that accepts it one release before the writer. What holds now:
// text written before a field was added (no prefix, no live_unit) is read
// by today's strict readers, the field at its zero value.
func TestEleventhRollingCodecReadsOldText(t *testing.T) {
	legacyType := func(typ reflect.Type, remove string, unit reflect.Type) reflect.Type {
		var fs []reflect.StructField
		for i := 0; i < typ.NumField(); i++ {
			f := typ.Field(i)
			if f.Name == remove {
				continue
			}
			if unit != nil && f.Name == "Unit" {
				f.Type = reflect.PointerTo(unit)
			}
			fs = append(fs, f)
		}
		return reflect.StructOf(fs)
	}
	oldUnit := legacyType(reflect.TypeFor[UnitStart](), "Prefix", nil)
	oldSync := legacyType(reflect.TypeFor[SyncState](), "", oldUnit)
	oldFold := legacyType(reflect.TypeFor[FolderCursor](), "LiveUnit", oldUnit)
	// old writes v's fields the old shape has, as an old writer would.
	old := func(v any, typ reflect.Type) []byte {
		b, err := json.Marshal(v)
		must(t, err)
		o := reflect.New(typ).Interface()
		must(t, json.Unmarshal(b, o))
		b, err = json.Marshal(o)
		must(t, err)
		return b
	}
	t.Run("sync without prefix", func(t *testing.T) {
		s := goodSync()
		s.Unit.Prefix = 7
		got, err := UnmarshalSyncOf(old(s, oldSync), s.Kind)
		must(t, err)
		if got.Unit == nil || got.Unit.Prefix != 0 || got.Unit.Nonce != s.Unit.Nonce {
			t.Fatalf("old sync text read as %+v", got.Unit)
		}
	})
	t.Run("fold without live_unit", func(t *testing.T) {
		c := graphCursor()
		c.LiveUnit = unit()
		got, err := UnmarshalFold(old(c, oldFold))
		must(t, err)
		if got.LiveUnit != nil || got.FolderID != c.FolderID {
			t.Fatalf("old fold text read as %+v", got)
		}
	})
}
