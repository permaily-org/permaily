package msgauth

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/emersion/go-msgauth/dkim"

	"github.com/permaily-org/permaily/internal/inbox"
)

// bodyCase is one message of T180's corpus.
type bodyCase struct {
	name string
	raw  []byte
	// within says the message is within Preflight's bounds.
	within bool
}

// t180Corpus is T180's corpus (ADR 0042, "Tests"): simple and relaxed body
// canonicalization, one signature and three through pipes, LF only and
// CRLF, bodies crossing 4 KiB and 32 KiB boundaries, a body leaving exactly
// 4,096 bytes after the reader's buffered prefix, and blank runs of 64 KiB,
// 64 KiB and a byte, 1 MiB and up to SMTP's message limit.
func t180Corpus(t *testing.T, large bool) ([]signer, []bodyCase) {
	t.Helper()
	corpusOnce.Do(func() {
		corpusSigners = newSigners(t, 3)
		corpus = buildCorpus(t, corpusSigners)
	})
	if !large {
		return corpusSigners, corpus
	}
	// Up to SMTP's message limit, the header and signatures aside: three
	// relaxed signatures through pipes. Signing it with simple
	// canonicalization would rescan the held run at each write of the
	// signer, quadratic in the run.
	run := strings.Repeat("\r\n", (inbox25MiB-64<<10)/2)
	raw := signAll(t, []byte(headerOf(false)+"x\r\n"+run+"y\r\n"), corpusSigners, dkim.CanonicalizationRelaxed)
	return corpusSigners, append(slices.Clip(corpus), bodyCase{name: "a blank run up to SMTP's limit", raw: raw, within: false})
}

var (
	corpusOnce    sync.Once
	corpusSigners []signer
	corpus        []bodyCase
)

func buildCorpus(t *testing.T, signers []signer) []bodyCase {
	t.Helper()
	text := func(n int) string {
		line := "The quick brown fox jumps over the lazy dog, again and again.\r\n"
		return strings.Repeat(line, n/len(line)+1)[:n]
	}
	type body struct {
		name   string
		body   string
		within bool
	}
	var bodies []body
	for _, n := range []int{0, 1, 4095, 4096, 4097, 32767, 32768, 32769, 100_000} {
		bodies = append(bodies, body{fmt.Sprintf("%d bytes of text", n), text(n) + "\r\n", true})
	}
	run := func(n int, unit string) string { return strings.Repeat(unit, n/len(unit)+1)[:n] }
	for _, c := range []struct {
		name   string
		n      int
		within bool
	}{
		{"a blank run of 64 KiB", MaxBlankRun, true},
		{"a blank run of 64 KiB and a byte", MaxBlankRun + 1, false},
		{"a blank run of 1 MiB", 1 << 20, false},
	} {
		if c.n > MaxBlankRun+1 && !heavy() {
			continue
		}
		for _, unit := range []string{"\r\n", "\n", " \t\r\n", "\t \n"} {
			bodies = append(bodies, body{
				fmt.Sprintf("%s of %q", c.name, unit),
				"before" + run(c.n, unit) + "after" + run(c.n, unit) + "end\r\n", c.within,
			})
		}
	}
	var out []bodyCase
	for _, lf := range []bool{false, true} {
		header := headerOf(lf)
		for _, b := range bodies {
			bb := b.body
			if lf {
				if strings.Contains(b.name, `\r`) {
					continue // a run with CR has no LF-only form of its length
				}
				bb = strings.ReplaceAll(bb, "\r\n", "\n")
			}
			for _, sigs := range []int{1, 3} {
				for _, canon := range []dkim.Canonicalization{dkim.CanonicalizationSimple, dkim.CanonicalizationRelaxed} {
					out = append(out, bodyCase{
						name:   fmt.Sprintf("%s, LF %v, %d signatures, %s", b.name, lf, sigs, canon),
						raw:    signAll(t, []byte(header+bb), signers[:sigs], canon),
						within: b.within,
					})
				}
			}
		}
	}
	// A body that leaves exactly 4,096 bytes after what the reader buffered
	// with the header (L7).
	for _, canon := range []dkim.Canonicalization{dkim.CanonicalizationSimple, dkim.CanonicalizationRelaxed} {
		h := bodyOffset(signAll(t, []byte(headerOf(false)+"x"), signers[:1], canon))
		raw := signAll(t, []byte(headerOf(false)+text(2*4096-h-2)+"\r\n"), signers[:1], canon)
		if bodyOffset(raw) != h || len(raw) != 2*4096 {
			t.Fatalf("the body does not leave 4,096 bytes after the buffered prefix")
		}
		out = append(out, bodyCase{name: "4,096 bytes after the buffered prefix, " + string(canon), raw: raw, within: true})
	}
	return out
}

const inbox25MiB = 25 << 20

// heavy says the cases of megabytes of blank runs run: not with -short, nor
// under the race detector.
func heavy() bool { return !testing.Short() && !raceEnabled }

// T180, this package's half: forwarded mail's DKIM is what it was within
// Preflight's bounds. Over the corpus within them, DKIM's results and the
// write sizes each canonicalizer of the pinned verifier receives equal the
// pre-change verifier's over the same bytes, whatever sizes they hold. Past
// them (ADR 0042, "Changed while building pull request 1"), the message is
// not verified: its one result is NotChecked and no canonicalizer is made.
func TestT180ForwardedDKIMIsUnchanged(t *testing.T) {
	signers, corpus := t180Corpus(t, heavy())
	lookup := lookupOf(signers)
	rec := instrument(t)
	for _, c := range corpus {
		if !c.within {
			got := DKIM(lookup)(context.Background(), c.raw)
			if want := []inbox.AuthResult{{Method: "dkim", Result: NotChecked}}; !reflect.DeepEqual(got, want) || len(rec.take()) != 0 {
				t.Errorf("%s: %+v, want not checked", c.name, got)
			}
			continue
		}
		want := baselineDKIM(lookup)(context.Background(), c.raw)
		wantWrites := sequences(rec.take())
		got := DKIM(lookup)(context.Background(), c.raw)
		gotWrites := sequences(rec.take())
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: results %+v, before the change %+v", c.name, got, want)
		}
		for _, r := range got {
			if r.Result != "pass" {
				t.Errorf("%s: %+v", c.name, r)
			}
		}
		if !reflect.DeepEqual(gotWrites, wantWrites) {
			t.Errorf("%s: writes %v, before the change %v", c.name, gotWrites, wantWrites)
		}
	}
}

// T180: and its allocations stay within the pre-change verifier's, measured
// on the same bytes, one signature and three.
func TestT180ForwardedDKIMAllocatesAsBefore(t *testing.T) {
	signers := newSigners(t, 3)
	lookup := lookupOf(signers)
	for _, sigs := range []int{1, 3} {
		raw := signAll(t, []byte(headerOf(false)+strings.Repeat("Hello there.\r\n", 50_000)), signers[:sigs], dkim.CanonicalizationRelaxed)
		before := leastAllocatedBy(func() { baselineDKIM(lookup)(context.Background(), raw) })
		after := leastAllocatedBy(func() { DKIM(lookup)(context.Background(), raw) })
		t.Logf("%d signatures over %d bytes: %d bytes allocated, %d before the change", sigs, len(raw), after, before)
		if after > before+before/20 {
			t.Errorf("%d signatures: %d bytes allocated, %d before the change", sigs, after, before)
		}
	}
}

// T180: the forwarded verifier's results over the Gmail messages received in
// production (internal/inbox/testdata/gmail), Google's signature on each, equal the
// pre-change verifier's, and so do the provider path's.
func TestT180CapturedMessagesVerifyAsBefore(t *testing.T) {
	dir := filepath.Join("..", "inbox", "testdata", "gmail")
	lookup := capturedDNS(t, filepath.Join(dir, "dkim-dns.txt"))
	was := dkimNow
	dkimNow = func() time.Time { return time.Unix(1794686434+60, 0) } // when Google signed them
	t.Cleanup(func() { dkimNow = was })
	for _, name := range []string{"confirmation-en.eml", "confirmation-es.eml"} {
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		want := baselineDKIM(lookup)(context.Background(), raw)
		if len(want) != 1 || want[0].Result != "pass" {
			t.Fatalf("%s: the fixture no longer verifies: %+v", name, want)
		}
		if got := DKIM(lookup)(context.Background(), raw); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: forwarded %+v, before %+v", name, got, want)
		}
		got, err := ImportDKIM(lookup)(context.Background(), raw)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: imported %+v, %v; before %+v", name, got, err, want)
		}
	}
}

// bodyOffset is where go-msgauth's reader starts the body: after the first
// empty line, a CR before its LF dropped.
func bodyOffset(raw []byte) int {
	for pos := 0; pos < len(raw); {
		i := bytes.IndexByte(raw[pos:], '\n')
		if i < 0 {
			break
		}
		if i == 0 || (i == 1 && raw[pos] == '\r') {
			return pos + i + 1
		}
		pos += i + 1
	}
	return len(raw)
}

// capturedDNS answers the TXT records dkim-dns.txt holds.
func capturedDNS(t *testing.T, path string) LookupTXT {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	records := map[string]string{}
	name := ""
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "$ dig +short TXT "):
			name = strings.Fields(line)[4]
		case strings.HasPrefix(line, `"`) && name != "":
			records[name] = joinTXT(line)
			name = ""
		}
	}
	return func(_ context.Context, name string) ([]string, error) {
		if r, ok := records[name]; ok {
			return []string{r}, nil
		}
		return nil, errors.New("no record")
	}
}

// T180, the provider half within this package: over the same corpus within
// Preflight's bounds, ImportDKIM's results equal the pre-change verifier's,
// every write a canonicalizer receives is at most 4 KiB on the
// single-signature path and on the multi-signature path through pipes, what
// it holds stays within 128 KiB normalized, and its work within 34 times the
// body. Past the bounds it verifies nothing and says too complex.
func TestT180ImportsWriteAtMost4KiB(t *testing.T) {
	signers, corpus := t180Corpus(t, false)
	lookup := lookupOf(signers)
	rec := instrument(t)
	for _, c := range corpus {
		want := baselineDKIM(lookup)(context.Background(), c.raw)
		rec.take()
		got, err := ImportDKIM(lookup)(context.Background(), c.raw)
		bodies := rec.take()
		if !c.within {
			if !errors.Is(err, ErrTooComplex) || got != nil || len(bodies) != 0 {
				t.Errorf("%s: %+v, %v, %d canonicalizers; want too complex before DKIM", c.name, got, err, len(bodies))
			}
			continue
		}
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %+v, %v; before the change %+v", c.name, got, err, want)
			continue
		}
		body := len(c.raw) - bodyOffset(c.raw)
		for _, b := range bodies {
			for _, n := range b.writes {
				if n > 4096 {
					t.Errorf("%s: a canonicalizer received a write of %d bytes", c.name, n)
					break
				}
			}
			if b.maxHeld > 2*MaxBlankRun {
				t.Errorf("%s: %d bytes held, past 128 KiB", c.name, b.maxHeld)
			}
			if b.work > 34*max(body, 4096) {
				t.Errorf("%s: work %d, past 34 times the body's %d bytes", c.name, b.work, body)
			}
			if b.input != body {
				t.Errorf("%s: a canonicalizer read %d bytes of a %d-byte body", c.name, b.input, body)
			}
		}
	}
}

// What the provider path changes is the reader, and only that: the
// forwarded one offers io.WriterTo and the imported one does not.
func TestOnlyImportsHideWriterTo(t *testing.T) {
	signers := newSigners(t, 1)
	raw := signAll(t, []byte(headerOf(false)+strings.Repeat("Hello there.\r\n", 10_000)), signers, dkim.CanonicalizationSimple)
	rec := instrument(t)
	DKIM(lookupOf(signers))(context.Background(), raw)
	forwarded := rec.take()
	if _, err := ImportDKIM(lookupOf(signers))(context.Background(), raw); err != nil {
		t.Fatal(err)
	}
	imported := rec.take()
	if len(forwarded) != 1 || len(forwarded[0].writes) != 2 {
		t.Errorf("forwarded writes %v, want the buffered prefix and one bulk write", sequences(forwarded))
	}
	if len(imported) != 1 || len(imported[0].writes) < len(raw)/4096 {
		t.Errorf("imported writes %v, want writes of at most 4 KiB", sequences(imported))
	}
}
