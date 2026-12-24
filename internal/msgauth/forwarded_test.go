package msgauth

import (
	"context"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/emersion/go-msgauth/dkim"

	"github.com/permaily-org/permaily/internal/inbox"
)

// allocatedWithCollector is what f allocated in all, the collector running.
func allocatedWithCollector(f func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	f()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// The signed messages fastSign makes for the shapes Preflight refuses.
func pastTheBounds(t *testing.T) (LookupTXT, map[string][]byte) {
	t.Helper()
	signers := newSigners(t, MaxSignatures)
	limit := inbox.MaxMessageBytes - 64<<10
	subject := "Subject: a" + strings.Repeat("\r\n "+strings.Repeat("a ", 1990), (1<<20)/3982)
	return lookupOf(signers), map[string][]byte{
		"a blank run up to SMTP's limit, two simple signatures": fastSign(t,
			[]byte(headerOf(false)+"x\r\n"+strings.Repeat("\r\n", limit/2)+"y\r\n"), signers[:2], dkim.CanonicalizationSimple),
		"an LF blank run up to SMTP's limit, one relaxed signature": fastSign(t,
			[]byte(headerOf(true)+"x\n"+strings.Repeat("\n", limit)+"y\n"), signers[:1], dkim.CanonicalizationRelaxed),
		"a folded field of 1 MiB, five relaxed signatures": fastSign(t,
			[]byte(strings.Replace(headerOf(false), "Subject: Hi", subject, 1)+"Hello there.\r\n"), signers, dkim.CanonicalizationRelaxed),
	}
}

// The work one forwarded message can cause is bounded (ADR 0042, "Changed
// while building pull request 1"): past Preflight's bounds go-msgauth reads
// nothing of it, no key is looked up, and its one result says it was not
// checked. Before, the first shape took the verifier tens of seconds of CPU
// and tens of GiB of allocations, and the others hundreds of MiB held.
func TestForwardedMailPastTheBoundsIsNotChecked(t *testing.T) {
	keys, cases := pastTheBounds(t)
	rec := instrument(t)
	for name, raw := range cases {
		if Preflight(raw) == nil {
			t.Fatalf("%s is within the bounds", name)
		}
		lookups := 0
		lookup := func(ctx context.Context, name string) ([]string, error) { lookups++; return keys(ctx, name) }
		var got []inbox.AuthResult
		n := allocatedWithCollector(func() { got = DKIM(lookup)(context.Background(), raw) })
		if want := []inbox.AuthResult{{Method: "dkim", Result: NotChecked}}; !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %+v", name, got)
		}
		if bodies := rec.take(); len(bodies) != 0 || lookups != 0 {
			t.Errorf("%s: %d canonicalizers, %d lookups", name, len(bodies), lookups)
		}
		t.Logf("%s (%d bytes): %d bytes allocated", name, len(raw), n)
		if n > 64<<10 {
			t.Errorf("%s: %d bytes allocated, past 64 KiB", name, n)
		}
	}
}

// "Not checked" is never a pass, and never names a domain.
func TestNotCheckedIsNoPass(t *testing.T) {
	if NotChecked == "pass" || !strings.HasPrefix(NotChecked, "fail: ") {
		t.Fatalf("%q", NotChecked)
	}
}
