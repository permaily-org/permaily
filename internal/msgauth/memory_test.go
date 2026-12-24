package msgauth

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"runtime"
	"strings"
	"testing"

	"github.com/emersion/go-msgauth/dkim"
)

// The allowances of ADR 0042's "Memory" for DKIM in the raw class, which
// these tests measure (T181, T190): the header parse, each verification's
// body stage, each reply, and DKIM in all.
const (
	headerAllowance = 5 << 20
	bodyAllowance   = 640 << 10
	replyAllowance  = 1 << 20
	dkimAllowance   = 16 << 20
	// otherHeap is the heap T190 measures beside: the raw class's other 69
	// MiB, retained, so no collection is due.
	otherHeap = 69 << 20
)

// keyedTransport answers each name's lookup with its reply, its length
// undeclared so the reader takes its whole bound.
type keyedTransport map[string][]byte

func (k keyedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	body, ok := k[req.URL.Query().Get("name")]
	if !ok {
		body = []byte(`{"Status":3}`)
	}
	return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(body)), ContentLength: -1, Header: http.Header{}}, nil
}

// nearLimitResolver answers each signer's key in a reply at the 256 KiB
// bound, shaped to the decoder's worst case (worstReply).
func nearLimitResolver(signers []signer) LookupTXT {
	k := keyedTransport{}
	for _, s := range signers {
		k[s.selector+"._domainkey.example.org"] = worstReply(s.record)
	}
	return DoH{Client: &http.Client{Transport: k}, Endpoint: "https://doh.invalid/dns-query"}.LookupTXT
}

// headerShapes are T190's accepted header shapes, each the most of its
// family Preflight lets in beside the signed header given.
func headerShapes(signedHeader string) map[string]string {
	extend := func(next func(int) string) string {
		h, _ := fill(signedHeader, next)
		return h[len(signedHeader):]
	}
	return map[string]string{
		"2,000 lines of short fields": extend(func(i int) string { return fmt.Sprintf("X-%d: a\r\n", i) }),
		"a 16 KiB field folded at 78": field("X-Folded", MaxHeaderFieldBytes, 78),
		"near the fold cap":           extend(nearFoldCapLines),
		"M5's family, the largest":    extend(m5Family),
		"short folds under the cap":   extend(shortFolds),
		"256 KiB of 16 KiB lines": extend(func(i int) string {
			return fmt.Sprintf("X-L%03d: ", i) + strings.Repeat("a", MaxHeaderFieldBytes-8-2) + "\r\n"
		}),
	}
}

// nearFoldCapLines is nearFoldCap's family as lines: a 16 KiB field folded
// at 78, then fields folded at 1,024.
func nearFoldCapLines(i int) string {
	first := strings.SplitAfter(field("X-Folded", MaxHeaderFieldBytes, 78), "\n")
	first = first[:len(first)-1]
	if i < len(first) {
		return first[i]
	}
	i -= len(first)
	if i%16 == 0 {
		return fmt.Sprintf("X-N%03d: ", i/16) + strings.Repeat("a", 1024-8-2) + "\r\n"
	}
	return " " + strings.Repeat("a", 1024-3) + "\r\n"
}

// blankBody is a body of text and blank runs of exactly MaxBlankRun, LF only
// or CRLF, n runs in all, each straddling many 4 KiB writes.
func blankBody(n int, lf bool) string {
	unit := "\r\n"
	if lf {
		unit = "\n"
	}
	run := strings.Repeat(unit, MaxBlankRun/len(unit))
	var b strings.Builder
	for i := range n {
		// Each run starts at another offset within the 4 KiB writes.
		fmt.Fprintf(&b, "paragraph %d:%s", i, strings.Repeat("x", i*1031%4096))
		b.WriteString(run)
	}
	b.WriteString("end")
	b.WriteString(unit)
	return b.String()
}

// worstImport is a message within every bound with sigs signatures (simple
// and relaxed in turn), the header shape given, and body.
func worstImport(t *testing.T, signers []signer, shape func(string) string, body string, lf bool) []byte {
	t.Helper()
	signed := signAll(t, []byte(headerOf(lf)+body), signers, dkim.CanonicalizationSimple, dkim.CanonicalizationRelaxed)
	raw := insertHeader(signed, shape(string(signed[:headerEnd(signed)])))
	if err := Preflight(raw); err != nil {
		t.Fatalf("the worst import is refused: %v", err)
	}
	return raw
}

// unsigned is raw with its signatures renamed, the same length: go-msgauth
// then parses the header and verifies nothing, so what it allocates is the
// header parse's.
func unsigned(raw []byte) []byte {
	at := bodyOffset(raw)
	return append(bytes.ReplaceAll(raw[:at], []byte("DKIM-Signature:"), []byte("DKIM-Signaturx:")), raw[at:]...)
}

// stageBuffers are the body stage's buffers allocated before its first
// write, which stageMeter's base holds: the verifier's 4 KiB line reader
// and, through pipes, io.Copy's 32 KiB buffer.
const stageBuffers = 4<<10 + 32<<10

// bodyStage is the most one verification's body stage holds over raw (one
// signature), by stageMeter, its buffers added. Past its first 64 KiB runs,
// a body longer than 1 MiB is measured over its last 1 MiB only.
func bodyStage(t *testing.T, lookup LookupTXT, raw []byte) uint64 {
	t.Helper()
	rec := instrument(t)
	defer rec.restore()
	rec.meter = &stageMeter{}
	if n := len(raw) - bodyOffset(raw); n > 1<<20 {
		rec.meter.skipFrom, rec.meter.skipTo = 64, (n-1<<20)/4096
	}
	res, err := importResults(lookup, raw)
	if err != nil || len(res) != 1 || res[0] != "pass" {
		t.Fatalf("%v, %v", res, err)
	}
	return rec.meter.peak + stageBuffers
}

// T181: each verification's body stage stays within 640 KiB, simple and
// relaxed, LF only and CRLF, over a body of two blank runs of MaxBlankRun and
// over one of 25 MiB of them: the body's length does not raise it. The test
// also reports what one run's writes, hold and flush allocate in all,
// garbage included, counted with the collector off: the stage's churn,
// which the collector takes back and the reservation does not hold.
func TestT181BodyStageWithinItsAllowance(t *testing.T) {
	signers := newSigners(t, 1)
	lookup := lookupOf(signers)
	for _, lf := range []bool{false, true} {
		for _, canon := range []dkim.Canonicalization{dkim.CanonicalizationSimple, dkim.CanonicalizationRelaxed} {
			short := signAll(t, []byte(headerOf(lf)+"paragraph 0end\r\n"), signers, canon)
			one := signAll(t, []byte(headerOf(lf)+blankBody(1, lf)), signers, canon)
			churn := allocatedBy(func() { _, _ = importResults(lookup, one) }) -
				allocatedBy(func() { _, _ = importResults(lookup, short) })
			sizes := []int{2, 24}
			if heavy() {
				sizes = append(sizes, (inbox25MiB-1<<20)/(MaxBlankRun+2048))
			}
			for _, runs := range sizes {
				raw := signAll(t, []byte(headerOf(lf)+blankBody(runs, lf)), signers, canon)
				stage := bodyStage(t, lookup, raw)
				t.Logf("LF %v, %s, %d runs (%d bytes): the body stage holds at most %d bytes (%s); one 64 KiB run allocates %d bytes (%s) in all",
					lf, canon, runs, len(raw), stage, mib(stage), churn, mib(churn))
				if stage > bodyAllowance {
					t.Errorf("LF %v, %s, %d runs: %d bytes, past 640 KiB", lf, canon, runs, stage)
				}
			}
		}
	}
}

// T190: each accepted header shape is verified with five signatures, and its
// header parse allocates within the 5 MiB allowance, counted with the
// collector off and 69 MiB of other heap retained. T181: DKIM in all within
// 16 MiB, with five resolvers answering near-limit replies at once: what a
// verification of the shape allocates with the collector off, the five
// replies, canonical headers and header parse all counted as live at once,
// and five body stages at the worst measured above.
func TestDKIMStageWithinItsAllowance(t *testing.T) {
	other := make([]byte, otherHeap)
	for i := range other {
		other[i] = byte(i)
	}
	defer runtime.KeepAlive(other)

	signers := newSigners(t, MaxSignatures)
	lookup := nearLimitResolver(signers)
	one := newSigners(t, 1)
	var stage uint64
	for _, lf := range []bool{false, true} {
		for _, canon := range []dkim.Canonicalization{dkim.CanonicalizationSimple, dkim.CanonicalizationRelaxed} {
			stage = max(stage, bodyStage(t, lookupOf(one), signAll(t, []byte(headerOf(lf)+blankBody(2, lf)), one, canon)))
		}
	}
	var worstHeader, worstTotal uint64
	for _, lf := range []bool{false, true} {
		s := signAll(t, []byte(headerOf(lf)+"Hello there.\r\n"), signers, dkim.CanonicalizationSimple, dkim.CanonicalizationRelaxed)
		for name, extra := range headerShapes(string(s[:headerEnd(s)])) {
			raw := worstImport(t, signers, func(string) string { return extra }, "Hello there.\r\n", lf)
			parse := allocatedBy(func() { _, _ = dkim.Verify(bytes.NewReader(unsigned(raw))) })
			var got []string
			var err error
			rest := allocatedBy(func() { got, err = importResults(lookup, raw) })
			total := rest + MaxSignatures*stage
			t.Logf("LF %v, %s (%d header bytes): header parse %d bytes (%s); DKIM in all %d bytes (%s), %s of it five body stages",
				lf, name, bodyOffset(raw), parse, mib(parse), total, mib(total), mib(MaxSignatures*stage))
			if err != nil || len(got) != MaxSignatures {
				t.Fatalf("%s: %v, %+v", name, err, got)
			}
			for _, r := range got {
				if r != "pass" {
					t.Errorf("%s: %s", name, r)
				}
			}
			if parse > headerAllowance {
				t.Errorf("%s: the header parse allocates %d bytes, past 5 MiB", name, parse)
			}
			if total > dkimAllowance {
				t.Errorf("%s: DKIM holds %d bytes, past 16 MiB", name, total)
			}
			worstHeader, worstTotal = max(worstHeader, parse), max(worstTotal, total)
		}
	}
	t.Logf("worst header parse %s of 5 MiB; worst body stage %s of 640 KiB; worst DKIM in all %s of 16 MiB", mib(worstHeader), mib(stage), mib(worstTotal))
}

// importResults is ImportDKIM's results, each signature's Result.
func importResults(lookup LookupTXT, raw []byte) ([]string, error) {
	res, err := ImportDKIM(lookup)(context.Background(), raw)
	out := make([]string, len(res))
	for i, r := range res {
		out[i] = r.Result
	}
	return out, err
}
