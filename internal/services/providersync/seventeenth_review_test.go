package providersync_test

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/inbox"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/graph/graphtest"
	"github.com/permaily-org/permaily/internal/providers/providerstest"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/services/providersync"
	"github.com/permaily-org/permaily/internal/services/providersync/providersynctest"
	"github.com/permaily-org/permaily/internal/store"
)

func TestSeventeenthGoneMarkAfterChecks(t *testing.T) {
	w := realWorld(t, contracts.MailboxOutlook)
	w.history = 0
	f := w.real.gr.CreateFolder("msgfolderroot", "kept")
	hidden := w.real.gr.CreateHiddenFolder("msgfolderroot", "hidden")
	a := w.enclave()
	w.fill()
	id := w.connect(a)
	w.settle(a, id, 8)
	var old []providers.Occurrence
	for i := 0; i < 6; i++ {
		old = append(old, providers.Occurrence{Kind: contracts.MailboxOutlook, ID: w.real.gr.Deliver(f, w.clock.Now(), providerstest.Message(i+1))})
	}
	w.settle(a, id, 8)
	if len(w.messages(id)) != len(old) {
		t.Fatal("setup copies missing")
	}
	// Two provider resets; stop after the second fold write but before
	// its sync write. The first reset's durable resync is still running.
	resets := 0
	w.real.gr.OnRequest(func(r graphtest.Request) {
		if r.Op == graphtest.OpDelta && r.Folder != f && resets < 2 {
			w.real.gr.Respond(graphtest.OpDelta, 1, graphtest.Answer{Status: http.StatusGone, Code: "syncStateNotFound"})
			resets++
		}
	})
	cut := w.st.Cut(providersynctest.Match{Step: store.StepEntry, Partition: inbox.Partition(id), KeyPrefix: mailboxes.KeySync, Nth: 2})
	done := make(chan struct{})
	go func() { w.poll(a, id); close(done) }()
	cut.Wait(t)
	cut.Fail(errors.New("review: stop second reset checkpoint"))
	<-done
	s := readSync(w, a, id)
	t.Logf("after cut: reconcile=%+v resync=%+v", s.Reconcile, s.Resync)
	for _, c := range readFolds(w, a, id) {
		if c.ResetIn != "" {
			t.Logf("debt folder=%s nonce=%s", c.FolderID, c.ResetIn)
		}
	}
	for _, c := range readFolds(w, a, id) {
		if c.FolderID == f && c.ResetIn != "" {
			t.Fatal("setup reset target folder unexpectedly")
		}
	}
	if s.Resync == nil {
		t.Fatal("setup has no resync")
	}
	// A stale import found by the ordinary tally makes finishOwed read
	// the discovery before runGraph reads the reset debt.
	orphan := providers.Occurrence{Kind: contracts.MailboxOutlook, ID: w.real.gr.Deliver("junkemail", w.clock.Now(), providerstest.Message(100))}
	_, err := a.mb.Importer().ClaimAs(bg, w.box(a, id), orphan, mailboxes.OriginLive, w.clock.Now())
	must(t, err)
	w.clock.Advance(providersync.TallyEvery + time.Hour)
	must(t, w.real.gr.MoveFolder(f, hidden))
	a = w.enclave()
	w.fill()
	previous := w.st.Interrupt
	w.st.Interrupt = func(ctx context.Context, op store.Step, p, k string) error {
		w.clock.Advance(5 * time.Millisecond)
		return previous(ctx, op, p, k)
	}
	defer func() { w.st.Interrupt = previous }()
	restored, purged := false, false
	checked := map[string]bool{}
	w.real.gr.OnRequest(func(r graphtest.Request) {
		w.clock.Advance(200 * time.Millisecond)
		if !restored && r.Op == graphtest.OpFolder {
			must(t, w.real.gr.MoveFolder(f, "msgfolderroot"))
			restored = true
		}
		if r.Op == graphtest.OpMessage {
			for _, o := range old {
				if o.ID == r.Message {
					checked[o.ID] = true
				}
			}
		}
		if !purged && r.Op == graphtest.OpDelta && len(checked) == len(old) {
			must(t, w.real.gr.DeleteFolder(f))
			w.real.gr.EmptyDeletedItems()
			purged = true
		}
	})
	out := w.poll(a, id)
	w.st.Interrupt = previous
	s = readSync(w, a, id)
	t.Logf("target poll=%s restored=%v purged=%v checked=%d copies=%d reconcile=%+v resync=%+v away=%d", out, restored, purged, len(checked), len(w.messages(id)), s.Reconcile, s.Resync, len(w.away(id)))
	w.st.Interrupt = func(ctx context.Context, op store.Step, p, k string) error {
		w.clock.Advance(5 * time.Millisecond)
		return previous(ctx, op, p, k)
	}
	for i := 0; i < 12; i++ {
		if i == 6 {
			a = w.enclave()
			w.fill()
		}
		w.clock.Advance(providersync.PollEvery)
		w.poll(a, id)
	}
	w.st.Interrupt = previous
	s = readSync(w, a, id)
	t.Logf("settled copies=%d reconcile=%+v resync=%+v away=%d folds=%d", len(w.messages(id)), s.Reconcile, s.Resync, len(w.away(id)), len(readFolds(w, a, id)))
	if !purged {
		t.Fatal("setup: did not purge after checks")
	}
	if s.Reconcile != nil || s.Resync != nil || len(w.away(id)) != 0 {
		t.Fatal("setup did not reach the completed, unobserved state")
	}
	for _, c := range readFolds(w, a, id) {
		if c.FolderID == f {
			t.Fatal("setup target cursor was not retired")
		}
	}
	remaining := len(w.messages(id))
	fresh := w.real.gr.Add(t, providerstest.Message(200), w.clock.Now())
	w.poll(a, id)
	if !w.stored(a, id, fresh) {
		t.Fatal("fresh mail was not copied")
	}
	for _, o := range old {
		if w.stored(a, id, o) {
			c := w.claim(a, id, o)
			_, err := inbox.NewReaderAt(w.st, w.clock.Now).Raw(bg, w.box(a, id).Box, c.Message)
			must(t, err)
		}
	}
	if remaining != 0 {
		t.Fatalf("%d purged copies remain readable after 12 polls and replacement; no reconciliation or observer; fresh mail copied", remaining)
	}
}
