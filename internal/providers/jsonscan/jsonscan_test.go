package jsonscan

import (
	"encoding/json"
	"errors"
	"io"
	"runtime"
	"strings"
	"testing"
)

var errOver = errors.New("over")

func scan(in string) *Scanner { return New(strings.NewReader(in), 1<<20, errOver, nil) }

// skipAll skips one value and checks nothing follows it.
func skipAll(in string) error {
	s := scan(in)
	if err := s.Skip(); err != nil {
		return err
	}
	return s.End()
}

var valid = []string{
	`0`, `-0`, `1.5e+3`, `-12.0E-1`, `true`, `false`, `null`, `""`, `"a\"\\\/\b\f\n\r\t\u00e9"`, `[]`, `{}`, `[[],{}]`,
	`{"a":{"b":[1,2,{"c":null}]},"d":"e"}`, " \t\r\n[ 1 , 2 ] ", `{"":0}`, `"\ud83d\ude00"`,
}

var invalid = []string{
	``, ` `, `{`, `}`, `[`, `]`, `[1,]`, `[,1]`, `{"a"}`, `{"a":}`, `{"a":1,}`, `{a:1}`, `{"a" 1}`, `[1 2]`, `01`, `-`, `1.`, `.5`, `1e`, `1e+`,
	`+1`, `tru`, `nul`, `fals`, `"a`, `"\q"`, `"\u12g4"`, "\"\x01\"", `[}`, `{]`, `{"a":1]`, `[1}`, `"a"x`, `{} {}`, `{"a":[1,2}`,
	`{"a":1 "b":2}`, `[{"a":1},]`, `{,}`, `[,]`,
}

// Skip takes exactly what encoding/json takes, within its bounds.
func TestSkipIsJSON(t *testing.T) {
	for _, in := range valid {
		if !json.Valid([]byte(in)) {
			t.Fatalf("%q is not JSON", in)
		}
		if err := skipAll(in); err != nil {
			t.Errorf("%q: %v", in, err)
		}
	}
	for _, in := range invalid {
		if json.Valid([]byte(in)) {
			t.Fatalf("%q is JSON", in)
		}
		if err := skipAll(in); err == nil {
			t.Errorf("%q taken", in)
		}
	}
}

// Skip's bounds: nesting past MaxDepth and a number past MaxNumber are
// ErrBound, at their limit they are taken.
func TestSkipBounds(t *testing.T) {
	deep := func(n int) string { return strings.Repeat("[", n) + strings.Repeat("]", n) }
	if err := skipAll(deep(MaxDepth + 1)); err != nil {
		t.Fatalf("an empty container at depth %d: %v", MaxDepth, err)
	}
	if err := skipAll(strings.Repeat("[", MaxDepth) + "1" + strings.Repeat("]", MaxDepth)); err != nil {
		t.Fatalf("a value at depth %d: %v", MaxDepth, err)
	}
	if err := skipAll(strings.Repeat("[", MaxDepth+1) + "1" + strings.Repeat("]", MaxDepth+1)); !errors.Is(err, ErrBound) {
		t.Fatalf("a value past depth %d: %v", MaxDepth, err)
	}
	if err := skipAll(strings.Repeat(`{"a":`, MaxDepth+1) + "1" + strings.Repeat("}", MaxDepth+1)); !errors.Is(err, ErrBound) {
		t.Fatalf("an object past depth %d: %v", MaxDepth, err)
	}
	if err := skipAll(strings.Repeat("1", MaxNumber)); err != nil {
		t.Fatalf("a number of %d bytes: %v", MaxNumber, err)
	}
	if err := skipAll(strings.Repeat("1", MaxNumber+1)); !errors.Is(err, ErrBound) {
		t.Fatalf("a number past %d bytes: %v", MaxNumber, err)
	}
}

// Skipping allocates nothing whatever the value's shape: no answer can make
// a decoder allocate by what it drops. runtime.MemStats counts the whole
// process, the runtime's own background work included, so noise can only
// add: each shape is measured five times on fresh scanners and the least
// count is judged, which a decoder that allocates once per value passes
// none of the times.
func TestSkipAllocatesNothing(t *testing.T) {
	for name, in := range map[string]string{
		"wide":    `[` + strings.TrimSuffix(strings.Repeat(`[],{},"",0,true,null,{"a":[1]},`, 20000), ",") + `]`,
		"members": `{` + strings.TrimSuffix(strings.Repeat(`"a\u0062c":-1.5e3,`, 20000), ",") + `}`,
		"deep":    strings.Repeat(`[{"a":`, 16) + `"x"` + strings.Repeat(`}]`, 16),
		"strings": `["` + strings.Repeat(`\u0041\n`, 50000) + `"]`,
	} {
		least := ^uint64(0)
		for range 5 {
			s := New(strings.NewReader(in), 1<<30, errOver, nil)
			var before, after runtime.MemStats
			runtime.GC()
			runtime.ReadMemStats(&before)
			err := s.Skip()
			runtime.ReadMemStats(&after)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			least = min(least, after.Mallocs-before.Mallocs)
		}
		if least > 4 {
			t.Errorf("%s: %d allocations at least", name, least)
		}
	}
}

// Object compares names in place and gives a reader the names it acts on:
// once each, never a duplicate or the same name in another case (as
// strings.EqualFold folds it, Unicode included), escapes decoded as
// encoding/json decodes them.
func TestMembers(t *testing.T) {
	read := func(in string, names ...string) ([]string, error) {
		s := scan(in)
		var got []string
		err := s.Object(Names(names...), func(known string) error {
			got = append(got, known)
			return s.Skip()
		})
		if err == nil {
			err = s.End()
		}
		return got, err
	}
	for in, want := range map[string]string{
		`{"code":1}`:                   "code",
		`{"\u0063ode":1}`:              "code",
		`{"x":1,"code":2,"y":3}`:       ",code,",
		`{"x":1,"x":2,"code":3}`:       ",,code",
		`{"codes":1,"cod":2}`:          ",",
		`{"\ud83d\ude00":1,"code":1}`:  ",code",
		`{"\ud83d":1,"code":1}`:        ",code",
		`{"\ud83dx":1,"code":1}`:       ",code",
		`{"\ud83d\u0041":1,"code":1}`:  ",code",
		`{"\b\f\n\r\t\/\\\"":1}`:       "",
		`null`:                         "",
		`{}`:                           "",
		`{"code":{"code":1,"code":2}}`: "code",
		`{"a":{"Code":1},"code":[{}]}`: ",code",
	} {
		got, err := read(in, "code", "key")
		if err != nil || strings.Join(got, ",") != want {
			t.Errorf("%s: %q %v, want %q", in, got, err, want)
		}
	}
	for _, in := range []string{
		`{"code":1,"code":2}`, `{"code":1,"Code":2}`, `{"CODE":1}`, `{"\u0043ode":1}`, `{"\u212Aey":1,"key":2}`, `{"KEY":1}`,
		`{"\u212Aey":1}`, `{"key":1,"\u212aEY":2}`, `{"x":1,"cOdE":2}`,
	} {
		if got, err := read(in, "code", "key"); !errors.Is(err, ErrShape) {
			t.Errorf("%s: %q %v", in, got, err)
		}
	}
	// A name past MaxKey is ErrBound; at MaxKey it is read.
	if _, err := read(`{"` + strings.Repeat("a", MaxKey) + `":1}`); err != nil {
		t.Fatalf("a name of MaxKey: %v", err)
	}
	if _, err := read(`{"` + strings.Repeat("a", MaxKey+1) + `":1}`); !errors.Is(err, ErrBound) {
		t.Fatalf("a name past MaxKey: %v", err)
	}
	if _, err := read(`{"` + strings.Repeat(`\u00e9`, MaxKey/2+1) + `":1}`); !errors.Is(err, ErrBound) {
		t.Fatalf("an escaped name past MaxKey: %v", err)
	}
	for _, in := range []string{`{"a\q":1}`, `{"a\u12":1}`, `{"a` + "\x01" + `":1}`, `{"a`, `{"a\`, `{"a\u`} {
		if _, err := read(in); err == nil {
			t.Errorf("%q taken", in)
		}
	}
}

func TestNamesBound(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("65 names taken")
		}
	}()
	Names(make([]string, 65)...)
}

// Str, Number and Null read their values, and refuse others.
func TestValues(t *testing.T) {
	s := scan(`["ab",null,"a\u00e9",12,null,-1.5,"abc",x]`)
	var got []any
	err := s.Array(func() error {
		switch len(got) {
		case 0, 1, 2:
			v, ok, err := s.Str(3)
			got = append(got, v, ok)
			return err
		case 6, 8:
			v, ok, err := s.Number()
			got = append(got, v, ok)
			return err
		case 10:
			null, err := s.Null()
			got = append(got, null)
			if err != nil || !null {
				return errors.New("not null")
			}
			got = append(got, nil)
			return nil
		}
		_, _, err := s.Str(2)
		return err
	})
	if !errors.Is(err, ErrBound) {
		t.Fatalf("%v %v", got, err)
	}
	for in, want := range map[string]error{`1`: ErrShape, `"a`: ErrShape, `"\u00e9\u00e9"`: ErrBound, `nul`: ErrShape} {
		if _, _, err := scan(in).Str(3); !errors.Is(err, want) {
			t.Errorf("Str(%q): %v", in, err)
		}
	}
	for in, want := range map[string]error{`"1"`: ErrShape, `01`: ErrShape, strings.Repeat("9", MaxNumber+1): ErrBound, `-`: ErrShape} {
		if _, _, err := scan(in).Number(); !errors.Is(err, want) {
			t.Errorf("Number(%q): %v", in, err)
		}
	}
	if v, ok, err := scan(`null`).Number(); v != "" || ok || err != nil {
		t.Errorf("Number(null): %q %v %v", v, ok, err)
	}
	if null, err := scan(`1`).Null(); null || err != nil {
		t.Errorf("Null(1): %v %v", null, err)
	}
	for _, in := range []string{`[1`, `[1 2]`, `{`, `1`, `[`, `nul`} {
		s := scan(in)
		if err := s.Array(func() error { return s.Skip() }); err == nil {
			t.Errorf("Array(%q) taken", in)
		}
	}
	for _, in := range []string{`{"a":1 "b":2}`, `[`, `{1:2}`, `{"a" 1}`, `{"a":1`, `nul`} {
		s := scan(in)
		if err := s.Object(nil, func(string) error { return s.Skip() }); err == nil {
			t.Errorf("Object(%q) taken", in)
		}
	}
	if err := scan(` `).Expect('{'); err == nil {
		t.Error("Expect at the end")
	}
}

// failAfter answers s, then fails with err.
type failAfter struct {
	s   string
	err error
}

func (f *failAfter) Read(p []byte) (int, error) {
	if f.s == "" {
		return 0, f.err
	}
	n := copy(p, f.s)
	f.s = f.s[n:]
	return n, nil
}

// The bound: an answer of its bound exactly is whole; one byte past it is
// over; the transport's own bound at that byte is over; any other failure
// there, or before it, is the read's, never over.
func TestTheBound(t *testing.T) {
	reset := errors.New("reset")
	transportOver := errors.New("transport over")
	isOver := func(err error) bool { return errors.Is(err, transportOver) }
	run := func(r io.Reader) (*Scanner, error) {
		s := New(r, 8, errOver, isOver)
		err := s.Skip()
		if err == nil {
			err = s.End()
		}
		return s, err
	}
	if _, err := run(strings.NewReader(`"123456"`)); err != nil {
		t.Fatalf("at its bound: %v", err)
	}
	if _, err := run(strings.NewReader(`"123456" `)); !errors.Is(err, errOver) {
		t.Fatalf("past its bound: %v", err)
	}
	if _, err := run(&failAfter{s: `"123456"`, err: transportOver}); !errors.Is(err, errOver) {
		t.Fatalf("the transport's bound: %v", err)
	}
	s, err := run(&failAfter{s: `"123456"`, err: reset})
	if !errors.Is(err, reset) || !errors.Is(s.ReadErr(), reset) {
		t.Fatalf("a reset at the bound: %v %v", err, s.ReadErr())
	}
	s, err = run(&failAfter{s: `"12`, err: reset})
	if !errors.Is(err, reset) || !errors.Is(s.ReadErr(), reset) {
		t.Fatalf("a reset before the bound: %v %v", err, s.ReadErr())
	}
	if s.Read(8) != 3 {
		t.Fatalf("read %d", s.Read(8))
	}
	if s.Buffer() == nil {
		t.Fatal("no buffer")
	}
}

// FuzzSkip: Skip never takes what encoding/json refuses, and refuses what it
// takes only past a bound; Object with Names never gives a name twice.
func FuzzSkip(f *testing.F) {
	for _, in := range append(valid, invalid...) {
		f.Add(in)
	}
	f.Add(`{"code":1,"Code":2}`)
	f.Add(`{"\u212Aode":1,"code":2,"x":{"code":3}}`)
	f.Add(`{"error":{"code":"ErrorAccessDenied","code":"ErrorItemNotFound"}}`)
	f.Fuzz(func(t *testing.T, in string) {
		err := skipAll(in)
		ok := json.Valid([]byte(in))
		if err == nil && !ok {
			t.Fatalf("took %q", in)
		}
		if err != nil && ok && !errors.Is(err, ErrBound) {
			t.Fatalf("refused %q: %v", in, err)
		}
		s := scan(in)
		seen := map[string]int{}
		if s.Object(Names("code", "id", "error"), func(known string) error {
			seen[known]++
			return s.Skip()
		}) == nil {
			for name, n := range seen {
				if name != "" && n > 1 {
					t.Fatalf("%q given %d times in %q", name, n, in)
				}
			}
		}
	})
}

// Every proper prefix of a value is refused by every reader, and a read
// that fails at any byte fails the value with that failure, never reads as
// a value or a bound.
func TestPrefixesAndFailures(t *testing.T) {
	samples := append([]string{
		`{"code":"a\u00e9\ud83d\ude00","key":[1,-2.5e3,true,false,null,{"x":"\n"}],"n":12}`,
		`["ab\u00e9",null,12,-0.5E+2,{"a":[]},"\ud83d"]`,
	}, valid...)
	reset := errors.New("reset")
	readers := map[string]func(s *Scanner) error{
		"skip": func(s *Scanner) error { return s.Skip() },
		"object": func(s *Scanner) error {
			return s.Object(Names("code", "key"), func(known string) error {
				if known == "code" {
					_, _, err := s.Str(64)
					return err
				}
				return s.Skip()
			})
		},
		"array": func(s *Scanner) error {
			return s.Array(func() error {
				if null, err := s.Null(); err != nil || null {
					return err
				}
				return s.Skip()
			})
		},
		"str":    func(s *Scanner) error { _, _, err := s.Str(64); return err },
		"number": func(s *Scanner) error { _, _, err := s.Number(); return err },
	}
	for _, in := range samples {
		for name, read := range readers {
			for i := 0; i < len(in); i++ {
				s := scan(in[:i])
				if err := read(s); err == nil {
					if err = s.End(); err == nil && strings.TrimSpace(in[:i]) != "" && json.Valid([]byte(in[:i])) {
						continue // a prefix that is itself a value
					}
					if err == nil {
						t.Errorf("%s took the prefix %q of %q", name, in[:i], in)
					}
				}
				s = New(&failAfter{s: in[:i], err: reset}, 1<<20, errOver, nil)
				if err := read(s); err != nil && !errors.Is(err, reset) && !errors.Is(err, ErrShape) && !errors.Is(err, ErrBound) {
					t.Errorf("%s of %q failing at %d: %v", name, in, i, err)
				}
			}
		}
	}
}

// A string value's own refusals: a control character, a raw run past six
// times its bound, an escape JSON does not have, and a decoded value past
// its bound with or without escapes.
func TestStringRefusals(t *testing.T) {
	for in, want := range map[string]error{
		"\"a\x01\"":                             ErrShape,
		`"` + strings.Repeat("a", 4) + `"`:      ErrBound,
		`"` + strings.Repeat(`\u0041`, 4) + `"`: ErrBound,
		`"` + strings.Repeat(`\u0041`, 3) + `"`: nil,
		`"\q"`:                                  ErrShape,
		`"\u00zz"`:                              ErrShape,
		`"\`:                                    ErrShape,
	} {
		if _, _, err := scan(in).Str(3); !errors.Is(err, want) && (want != nil || err != nil) {
			t.Errorf("Str(%q): %v, want %v", in, err, want)
		}
	}
	if _, _, err := scan(`"` + strings.Repeat(`\\`, 20) + `"`).Str(3); !errors.Is(err, ErrBound) {
		t.Errorf("a long escaped run: %v", err)
	}
	// Surrogates in a name: a pair in either case of hex, a high one before
	// another escape or a malformed one.
	for in, want := range map[string]string{
		`{"\ud83d\uDE00":1}`: "\U0001F600",
		`{"\ud83d\u00zz":1}`: "",
		`{"\ud83d\uZZZZ":1}`: "",
	} {
		s := scan(in)
		err := s.Object(Names(want), func(known string) error { return s.Skip() })
		if want == "\U0001F600" && err != nil {
			t.Errorf("%s: %v", in, err)
		}
		if want == "" && err == nil {
			t.Errorf("%s taken", in)
		}
	}
	for _, in := range []string{`[n]`, `[nu]`, `[t]`, `[fa]`, `[1,`, `[1`} {
		s := scan(in)
		if err := s.Array(func() error { return s.Skip() }); err == nil {
			t.Errorf("%q taken", in)
		}
	}
}
