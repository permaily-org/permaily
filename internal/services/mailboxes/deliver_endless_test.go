package mailboxes_test

import (
	"bytes"
	"context"
	"errors"
	"runtime"
	"strings"
	"testing"

	"github.com/permaily-org/permaily/internal/inbox"
	"github.com/permaily-org/permaily/internal/msgauth"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
)

// A forwarded message with a part past the limits is taken (the sender is told
// 250 and does not send it again) in a bounded amount of memory, stored once
// with its original whole, and opens.
func TestAMessageWithAnEndlessPartHeaderIsStoredOnceAndWhole(t *testing.T) {
	w := newWorld(t)
	w.auth = msgauth.DKIM(func(context.Context, string) ([]string, error) { return nil, errors.New("no DNS in this test") })
	a := w.enclave()
	me := caller("acc_me", w.clock)
	m := a.mustCreate(t, me)
	raw := []byte("From: a@example.org\r\nSubject: endless\r\nContent-Type: multipart/mixed; boundary=b\r\n\r\n" +
		"--b\r\nContent-Type: text/plain\r\n\r\nread me\r\n--b\r\n" + strings.Repeat("a:\r\n", 512<<10))

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	err := a.deliver(t, raw, m.Address)
	runtime.ReadMemStats(&after)
	if err != nil {
		t.Fatalf("refused, so its sender tries again: %v", err)
	}
	if n := after.TotalAlloc - before.TotalAlloc; n > uint64(20*len(raw)) {
		t.Errorf("a message of %d KiB took %d KiB", len(raw)>>10, n>>10)
	}
	// Its sender lost the answer and sends it again: still one message.
	if err := a.deliver(t, raw, m.Address); err != nil {
		t.Fatal(err)
	}
	stored := w.messages(m.ID)
	if len(stored) != 1 {
		t.Fatalf("%d messages stored", len(stored))
	}
	b, err := a.Open(ctx, me, m.ID, mailboxes.AccessReadMessage)
	if err != nil {
		t.Fatal(err)
	}
	r := inbox.NewReader(w.mem)
	got, err := r.Get(context.Background(), b, stored[0].ID)
	if err != nil || got.Unparsed || got.Subject != "endless" || !strings.Contains(got.Text, "read me") {
		t.Fatalf("it does not open as a partial message: %+v %v", got, err)
	}
	original, err := r.Raw(context.Background(), b, stored[0].ID)
	if err != nil || !bytes.Equal(original, raw) {
		t.Fatalf("its original is %d bytes of %d: %v", len(original), len(raw), err)
	}
}
