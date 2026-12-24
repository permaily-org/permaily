package providersync_test

import (
	"testing"

	"github.com/permaily-org/permaily/internal/envelope"
	"github.com/permaily-org/permaily/internal/inbox"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/services/providersync"
	"github.com/permaily-org/permaily/internal/store"
)

// readSync opens a mailbox's sync entry: nil when there is none.
func readSync(w *world, e *enclave, id string) *providersync.SyncState {
	w.t.Helper()
	b := w.box(e, id)
	ent, err := w.st.Memory.GetEntry(bg, inbox.Partition(id), mailboxes.KeySync)
	if err != nil {
		return nil
	}
	plain, err := envelope.OpenText(b.Box.Key, ent.Value, envelope.AAD(providersync.PurposeSync, id, mailboxes.KeySync))
	if err != nil {
		w.t.Fatalf("sync does not open: %v", err)
	}
	s, err := providersync.UnmarshalSync(plain)
	if err != nil {
		w.t.Fatalf("sync does not read: %v", err)
	}
	return s
}

// readFolds opens every fold# entry of a mailbox, by key.
func readFolds(w *world, e *enclave, id string) map[string]*providersync.FolderCursor {
	w.t.Helper()
	b := w.box(e, id)
	out := map[string]*providersync.FolderCursor{}
	page, err := w.st.Memory.ListEntries(bg, inbox.Partition(id), mailboxes.KeyFold, "", 1000)
	if err != nil {
		w.t.Fatal(err)
	}
	for _, ent := range page {
		plain, err := envelope.OpenText(b.Box.Key, ent.Value, envelope.AAD(providersync.PurposeFold, id, ent.Key))
		if err != nil {
			w.t.Fatalf("fold does not open: %v", err)
		}
		c, err := providersync.UnmarshalFold(plain)
		if err != nil {
			w.t.Fatal(err)
		}
		out[ent.Key] = c
	}
	return out
}

// entries are a mailbox's partition's entries whose key starts with prefix.
func entries(w *world, id, prefix string) []store.Entry {
	w.t.Helper()
	page, err := w.st.Memory.ListEntries(bg, inbox.Partition(id), prefix, "", 10000)
	if err != nil {
		w.t.Fatal(err)
	}
	return page
}

// claims are a mailbox's provider claims.
func claims(w *world, e *enclave, id string) []mailboxes.ProviderClaim {
	w.t.Helper()
	var out []mailboxes.ProviderClaim
	after := ""
	for {
		page, err := e.mb.Importer().List(bg, w.box(e, id), "", after, 100)
		if err != nil {
			w.t.Fatal(err)
		}
		out = append(out, page...)
		if len(page) < 100 {
			return out
		}
		after = page[len(page)-1].Key
	}
}

func countState(cs []mailboxes.ProviderClaim, s mailboxes.ClaimState) int {
	n := 0
	for _, c := range cs {
		if c.State == s {
			n++
		}
	}
	return n
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// writeSync seals s as a mailbox's sync entry at the version there.
func writeSync(w *world, e *enclave, id string, s *providersync.SyncState) {
	w.t.Helper()
	b := w.box(e, id)
	ent, err := w.st.Memory.GetEntry(bg, inbox.Partition(id), mailboxes.KeySync)
	if err != nil {
		w.t.Fatal(err)
	}
	plain, err := providersync.MarshalSync(s)
	if err != nil {
		w.t.Fatal(err)
	}
	sealed, err := envelope.SealText(b.Box.Key, plain, envelope.AAD(providersync.PurposeSync, id, mailboxes.KeySync))
	if err != nil {
		w.t.Fatal(err)
	}
	next := *ent
	next.Value = sealed
	if err := w.st.Memory.PutEntry(bg, &next); err != nil {
		w.t.Fatal(err)
	}
}

// stopImport records the history import stopped by a bound.
func stopImport(w *world, e *enclave, id, why string) {
	w.t.Helper()
	s := readSync(w, e, id)
	s.Import.StoppedWhy = why
	writeSync(w, e, id, s)
}

// mailboxCounts are a mailbox's counts as they are kept: sync's own and
// every fold#'s (G6).
func mailboxCounts(w *world, e *enclave, id string) providersync.FoldCounts {
	w.t.Helper()
	s := readSync(w, e, id)
	t := providersync.FoldCounts{Examined: s.Import.Examined, Stored: s.Import.Stored, Skipped: s.Import.Skipped, Bytes: s.Import.Bytes, TooLarge: s.TooLarge, TooComplex: s.TooComplex}
	for _, c := range readFolds(w, e, id) {
		if c.Counts != nil {
			t.Examined += c.Counts.Examined
			t.Stored += c.Counts.Stored
			t.Skipped += c.Counts.Skipped
			t.Bytes += c.Counts.Bytes
			t.TooLarge += c.Counts.TooLarge
			t.TooComplex += c.Counts.TooComplex
		}
	}
	return t
}
