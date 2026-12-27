package msgauth

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	_ "unsafe" // go:linkname, for the pinned verifier's canonicalizers

	"github.com/emersion/go-msgauth/dkim"

	"github.com/permaily-org/permaily/internal/inbox"
)

// canonicalizer has the method set of go-msgauth's unexported interface of
// the same name, in the same order, so the map below can be read and written
// as the pinned library's own.
type canonicalizer interface {
	CanonicalizeBody(w io.Writer) io.WriteCloser
	CanonicalizeHeader(s string) string
}

// dkimCanonicalizers is go-msgauth's table of canonicalizers (v0.7.1,
// canonical.go): every body canonicalizer a verification makes comes from
// it, so a test that wraps its entries sees each write the real verifier
// makes to the real canonicalizer.
//
//go:linkname dkimCanonicalizers github.com/emersion/go-msgauth/dkim.canonicalizers
var dkimCanonicalizers map[dkim.Canonicalization]canonicalizer

// bodyRecord is what one body canonicalizer received and held.
type bodyRecord struct {
	writes []int
	// held is, before each write, an upper bound of the CR and LF bytes the
	// canonicalizer holds back, counted after CRLF normalization: those
	// since the last byte that is not CR, LF, SP or HTAB. The relaxed
	// canonicalizer holds exactly these; the simple one a part of them.
	maxHeld int
	// work is the sum over writes of the write and what was held before
	// it: the bytes a canonicalizer may scan or copy again.
	work  int
	input int
	run   int
	cr    bool
}

func (b *bodyRecord) see(p []byte) {
	b.writes = append(b.writes, len(p))
	b.maxHeld = max(b.maxHeld, b.run)
	b.work += len(p) + b.run
	b.input += len(p)
	for _, c := range p {
		prevCR := b.cr
		b.cr = c == '\r'
		switch c {
		case '\r':
			b.run++
		case '\n':
			b.run++
			if !prevCR {
				b.run++ // normalized to CRLF
			}
		case ' ', '\t':
		default:
			b.run = 0
		}
	}
	b.maxHeld = max(b.maxHeld, b.run)
}

// recorder records every body canonicalizer made while it is installed.
type recorder struct {
	mu     sync.Mutex
	bodies []*bodyRecord
	// meter, when set, measures every write (stageMeter).
	meter *stageMeter
	// restore puts the pinned canonicalizers back; it runs once.
	restore func()
}

func (r *recorder) take() []*bodyRecord {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.bodies
	r.bodies = nil
	return out
}

type recordingCanonicalizer struct {
	inner canonicalizer
	rec   *recorder
}

func (c recordingCanonicalizer) CanonicalizeHeader(s string) string {
	return c.inner.CanonicalizeHeader(s)
}

func (c recordingCanonicalizer) CanonicalizeBody(w io.Writer) io.WriteCloser {
	b := &bodyRecord{}
	c.rec.mu.Lock()
	c.rec.bodies = append(c.rec.bodies, b)
	c.rec.mu.Unlock()
	return recordingBody{inner: c.inner.CanonicalizeBody(w), rec: b, meter: c.rec.meter}
}

type recordingBody struct {
	inner io.WriteCloser
	rec   *bodyRecord
	meter *stageMeter
}

func (b recordingBody) Write(p []byte) (n int, err error) {
	b.rec.see(p)
	if b.meter == nil {
		return b.inner.Write(p)
	}
	b.meter.write(func() { n, err = b.inner.Write(p) })
	return n, err
}

func (b recordingBody) Close() error { return b.inner.Close() }

// instrument wraps the pinned verifier's canonicalizers for the rest of the
// test. A test that calls it never runs in parallel.
func instrument(t *testing.T) *recorder {
	t.Helper()
	rec := &recorder{}
	was := map[dkim.Canonicalization]canonicalizer{}
	for k, c := range dkimCanonicalizers {
		was[k] = c
		dkimCanonicalizers[k] = recordingCanonicalizer{inner: c, rec: rec}
	}
	if _, nested := was[dkim.CanonicalizationSimple].(recordingCanonicalizer); nested {
		t.Fatal("the canonicalizers are instrumented already")
	}
	if len(was) != 2 {
		t.Fatalf("go-msgauth has %d canonicalizers, want simple and relaxed", len(was))
	}
	var once sync.Once
	rec.restore = func() {
		once.Do(func() {
			for k, c := range was {
				dkimCanonicalizers[k] = c
			}
		})
	}
	t.Cleanup(rec.restore)
	return rec
}

// sequences are the write sizes of each body canonicalizer, in an order that
// does not depend on which pipe's goroutine started first.
func sequences(bodies []*bodyRecord) [][]int {
	out := make([][]int, 0, len(bodies))
	for _, b := range bodies {
		out = append(out, b.writes)
	}
	slices.SortFunc(out, slices.Compare)
	return out
}

//go:linkname dkimNow github.com/emersion/go-msgauth/dkim.now
var dkimNow func() time.Time

// baselineDKIM is the forwarded verifier as it was before ADR 0042's pull
// request 1, kept to compare against: the same call, the same reader, the
// same results.
func baselineDKIM(lookup LookupTXT) inbox.Authenticator {
	return func(ctx context.Context, raw []byte) []inbox.AuthResult {
		ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		verifications, err := dkim.VerifyWithOptions(bytes.NewReader(raw), &dkim.VerifyOptions{
			LookupTXT:        func(name string) ([]string, error) { return lookup(ctx, name) },
			MaxVerifications: MaxSignatures,
		})
		if err != nil && !errors.Is(err, dkim.ErrTooManySignatures) {
			return []inbox.AuthResult{{Method: "dkim", Result: "fail: " + err.Error()}}
		}
		out := make([]inbox.AuthResult, 0, len(verifications))
		for _, v := range verifications {
			r := inbox.AuthResult{Method: "dkim", Domain: strings.ToLower(v.Domain), Result: "pass"}
			for _, k := range v.HeaderKeys {
				r.Headers = append(r.Headers, strings.ToLower(strings.TrimSpace(k)))
			}
			if v.Err != nil {
				r.Result = "fail: " + v.Err.Error()
				r.BodyLimited = strings.Contains(v.Err.Error(), "body length")
			}
			out = append(out, r)
		}
		return out
	}
}

// signer is one key of a test domain and the records that publish it.
type signer struct {
	selector string
	priv     ed25519.PrivateKey
	record   string
}

func newSigners(t testing.TB, n int) []signer {
	t.Helper()
	out := make([]signer, n)
	for i := range out {
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		out[i] = signer{
			selector: fmt.Sprintf("s%d", i+1),
			priv:     priv,
			record:   "v=DKIM1; k=ed25519; p=" + base64.StdEncoding.EncodeToString(pub),
		}
	}
	return out
}

// lookupOf answers each signer's record by its name.
func lookupOf(signers []signer) LookupTXT {
	records := map[string]string{}
	for _, s := range signers {
		records[s.selector+"._domainkey.example.org"] = s.record
	}
	return func(_ context.Context, name string) ([]string, error) {
		if r, ok := records[name]; ok {
			return []string{r}, nil
		}
		return nil, fmt.Errorf("no record")
	}
}

// signAll signs msg with every signer in turn, alternating simple and
// relaxed body canonicalization from the first canon given.
func signAll(t testing.TB, msg []byte, signers []signer, canons ...dkim.Canonicalization) []byte {
	t.Helper()
	for i, s := range signers {
		c := canons[i%len(canons)]
		var out bytes.Buffer
		err := dkim.Sign(&out, bytes.NewReader(msg), &dkim.SignOptions{
			Domain: "example.org", Selector: s.selector, Signer: s.priv, Hash: crypto.SHA256,
			HeaderKeys:             []string{"From", "To", "Subject", "Date"},
			HeaderCanonicalization: c, BodyCanonicalization: c,
		})
		if err != nil {
			t.Fatal(err)
		}
		msg = out.Bytes()
	}
	return msg
}

// headerOf is a short header, CRLF or LF only.
func headerOf(lf bool) string {
	h := "From: Sender <sender@example.org>\r\nTo: u@inbox.permaily.com\r\nSubject: Hi\r\nDate: Mon, 09 Nov 2026 10:00:00 +0000\r\n\r\n"
	if lf {
		h = strings.ReplaceAll(h, "\r\n", "\n")
	}
	return h
}

// allocatedBy is what f allocated on the heap in all, whatever it gave back,
// with the collector off: the most f can hold at once when no collection
// comes (ADR 0042, "Memory": every allocation counted as live until one).
func allocatedBy(f func()) uint64 {
	runtime.GC()
	was := debug.SetGCPercent(-1)
	defer debug.SetGCPercent(was)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	f()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// leastAllocatedBy is the least of eight runs of allocatedBy. One run is not a
// steady measure: go-msgauth checks each signature in a goroutine of its own,
// and the same code over the same bytes was seen to allocate up to two steps of
// 37,104 bytes more in one run than in another, more often under the race
// detector. What every run allocates is the code's own.
func leastAllocatedBy(f func()) uint64 {
	least := allocatedBy(f)
	for range 7 {
		least = min(least, allocatedBy(f))
	}
	return least
}

// liveHeap collects and says the heap the collection marked live.
func liveHeap() uint64 {
	runtime.GC()
	s := []metrics.Sample{{Name: "/gc/heap/live:bytes"}}
	metrics.Read(s)
	return s[0].Value.Uint64()
}

// stageMeter measures a body stage at each write: the live heap above where
// the first write found it, collected exactly before the write, and all the
// write allocates, counted with the collector off, as if all of it were live
// at once. Their sum at the worst write is an upper bound of the stage's
// peak: between writes a canonicalizer carries only its held run.
type stageMeter struct {
	mu         sync.Mutex
	base, peak uint64
	started    bool
	// Writes skipFrom to skipTo, counted from 0, are not measured: a long
	// body is measured at its start and its end, its middle unmeasured.
	skipFrom, skipTo, writes int
}

func (m *stageMeter) write(f func()) {
	m.mu.Lock()
	defer m.mu.Unlock()
	i := m.writes
	m.writes++
	if i >= m.skipFrom && i < m.skipTo {
		f()
		return
	}
	live := liveHeap()
	if !m.started {
		m.base, m.started = live, true
	}
	was := debug.SetGCPercent(-1)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	f()
	runtime.ReadMemStats(&after)
	debug.SetGCPercent(was)
	m.peak = max(m.peak, live-min(live, m.base)+after.TotalAlloc-before.TotalAlloc)
}

func mib(n uint64) string { return fmt.Sprintf("%.2f MiB", float64(n)/(1<<20)) }

// fastSimple writes what go-msgauth's simple body canonicalizer writes for a
// body that ends in a byte other than CR and LF followed by CRLF: CRLF
// normalized, trailing CRLFs dropped, one CRLF added: the same bytes in
// linear time, where the pinned one rescans what it holds at each write.
// Signing only (fastSign); every verification uses the pinned one.
type fastSimple struct {
	inner canonicalizer
}

func (f fastSimple) CanonicalizeHeader(s string) string { return f.inner.CanonicalizeHeader(s) }
func (f fastSimple) CanonicalizeBody(w io.Writer) io.WriteCloser {
	return &fastBody{w: w}
}

type fastBody struct {
	w   io.Writer
	buf bytes.Buffer
}

func (b *fastBody) Write(p []byte) (int, error) { return b.buf.Write(p) }
func (b *fastBody) Close() error {
	in := b.buf.Bytes()
	out := make([]byte, 0, len(in)+len(in)/8)
	prevCR := false
	for _, c := range in {
		if c == '\n' && !prevCR {
			out = append(out, '\r')
		}
		out = append(out, c)
		prevCR = c == '\r'
	}
	for len(out) >= 2 && out[len(out)-2] == '\r' && out[len(out)-1] == '\n' {
		out = out[:len(out)-2]
	}
	out = append(out, '\r', '\n')
	_, err := b.w.Write(out)
	return err
}

// fastRelaxed hands the pinned relaxed canonicalizer the body in one write.
type fastRelaxed struct{ inner canonicalizer }

func (f fastRelaxed) CanonicalizeHeader(s string) string { return f.inner.CanonicalizeHeader(s) }
func (f fastRelaxed) CanonicalizeBody(w io.Writer) io.WriteCloser {
	return &fastRelaxedBody{inner: f.inner.CanonicalizeBody(w)}
}

type fastRelaxedBody struct {
	inner io.WriteCloser
	buf   bytes.Buffer
}

func (b *fastRelaxedBody) Write(p []byte) (int, error) { return b.buf.Write(p) }
func (b *fastRelaxedBody) Close() error {
	if _, err := b.inner.Write(b.buf.Bytes()); err != nil {
		return err
	}
	return b.inner.Close()
}

// fastSign is signAll with the canonicalizers above: a message of megabytes
// of blank lines is signed in linear time.
func fastSign(t testing.TB, msg []byte, signers []signer, canon dkim.Canonicalization) []byte {
	was := map[dkim.Canonicalization]canonicalizer{}
	for k, c := range dkimCanonicalizers {
		was[k] = c
	}
	dkimCanonicalizers[dkim.CanonicalizationSimple] = fastSimple{was[dkim.CanonicalizationSimple]}
	dkimCanonicalizers[dkim.CanonicalizationRelaxed] = fastRelaxed{was[dkim.CanonicalizationRelaxed]}
	defer func() {
		for k, c := range was {
			dkimCanonicalizers[k] = c
		}
	}()
	return signAll(t, msg, signers, canon)
}
