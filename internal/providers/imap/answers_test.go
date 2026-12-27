package imap

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
)

// The answers of the 2026-12-24 review: a search's answer read without
// expanding it, a search without its own answer no evidence, an empty
// answer an answer, and a size fetch's fields gathered per UID.

const answerDate = `INTERNALDATE "24-Dec-2026 10:00:00 +0000"`

// answering is a host with INBOX (UIDVALIDITY 9, UIDNEXT 20) and Junk, whose
// answer to a command starting with a key of by is by's, "{tag}" replaced
// by the command's tag and the tagged OK added.
func answering(by map[string]string) *scripted {
	return &scripted{caps: "IMAP4rev1 AUTH=PLAIN SPECIAL-USE", answer: func(tag, line string) string {
		for prefix, a := range by {
			if strings.HasPrefix(line, prefix) {
				return strings.ReplaceAll(a, "{tag}", tag) + tag + " OK done\r\n"
			}
		}
		switch {
		case strings.HasPrefix(line, "EXAMINE"):
			return examineOK(tag, 9, 20)
		case strings.HasPrefix(line, "LIST"):
			return "* LIST () \"/\" INBOX\r\n* LIST (\\Junk) \"/\" Junk\r\n" + tag + " OK\r\n"
		case strings.HasPrefix(line, "UID FETCH"):
			// A fetch that names no UID: what a host holding none of them
			// answers.
			return tag + " OK done\r\n"
		}
		return standard
	}}
}

func occ(uid uint32) providers.Occurrence {
	return providers.Occurrence{Kind: contracts.MailboxIMAP, Folder: "INBOX", UIDValidity: 9, UID: uid}
}

// within runs f, failing the test if it has not returned in five seconds:
// an answer that makes the adapter loop never ends it.
func within(t *testing.T, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		f()
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the call did not return")
	}
}

// Finding 1 (P1): a search's answer is compared with the bounded set that
// was asked, never expanded: a range past it, to the last UID, or the last
// UID alone is refused at once, whatever its cardinality.
func TestSearchAnswerNeverExpanded(t *testing.T) {
	for name, answer := range map[string]string{
		"a range far past what was asked": "* ESEARCH (TAG \"{tag}\") UID ALL 1:200000\r\n",
		"a range to the last UID":         "* ESEARCH (TAG \"{tag}\") UID ALL 15:4294967295\r\n",
		"the last UID in ESEARCH":         "* ESEARCH (TAG \"{tag}\") UID ALL 4294967295\r\n",
		"the last UID in SEARCH":          "* SEARCH 4294967295\r\n",
		"every UID":                       "* ESEARCH (TAG \"{tag}\") UID ALL 1:4294967295\r\n",
	} {
		t.Run(name, func(t *testing.T) {
			s := mustOpen(t, answering(map[string]string{"UID SEARCH": answer}))
			within(t, func() {
				if _, err := s.Evidence(bg, inbox, []providers.Occurrence{occ(15)}); !errors.Is(err, providers.ErrInvalid) {
					t.Errorf("evidence: %v", err)
				}
			})
			s = mustOpen(t, answering(map[string]string{"UID SEARCH": answer}))
			within(t, func() {
				_, err := s.Enumerate(bg, providers.EnumerateRequest{Scope: inbox, From: providers.Position{UIDValidity: 9, UIDNext: 1}, Limit: 50})
				if !errors.Is(err, providers.ErrInvalid) {
					t.Errorf("enumerate: %v", err)
				}
			})
		})
	}
	t.Run("within what was asked", func(t *testing.T) {
		s := mustOpen(t, answering(map[string]string{"UID SEARCH": "* ESEARCH (TAG \"{tag}\") UID ALL 15,17\r\n"}))
		ev, err := s.Evidence(bg, inbox, []providers.Occurrence{occ(15), occ(16), occ(17)})
		if err != nil || ev[0].Fact != providers.FactPresent || ev[1].Fact != providers.FactNotFound || ev[2].Fact != providers.FactPresent {
			t.Fatalf("%+v %v", ev, err)
		}
	})
}

// The comparison allocates nothing for the answer's size: a range of
// 200,000 UIDs against one asked costs what one UID does.
func TestFoundAllocatesNothingForTheAnswer(t *testing.T) {
	var asked, small, large imap.UIDSet
	asked.AddNum(15)
	small.AddNum(15)
	large.AddRange(15, 200_000)
	if _, ok := found(large, asked); ok {
		t.Fatal("a range past what was asked accepted")
	}
	if got, ok := found(small, asked); !ok || len(got) != 1 || got[0] != 15 {
		t.Fatalf("%v %v", got, ok)
	}
	var last imap.UIDSet
	last.AddNum(4294967295)
	asked.AddNum(4294967295)
	if got, ok := found(last, asked); !ok || len(got) != 1 || got[0] != 4294967295 {
		t.Fatalf("the last UID: %v %v", got, ok)
	}
	var star imap.UIDSet
	star.AddNum(0) // '*'
	if _, ok := found(nil, star); ok {
		t.Fatal("a '*' asked")
	}
	if _, ok := found(star, asked); ok {
		t.Fatal("a '*' answered")
	}
	if n := testing.AllocsPerRun(100, func() { _, _ = found(large, asked) }); n > 2 {
		t.Fatalf("%v allocations", n)
	}
}

// Finding 2 (P1): absence needs a complete search result of this very
// command. A tagged OK alone, an ESEARCH of another tag, without a tag or
// without UID, two results merged, and a result sent before the command
// are never evidence that a message is gone.
func TestSearchWithoutItsAnswerIsNoEvidence(t *testing.T) {
	for name, by := range map[string]map[string]string{
		"only its tagged OK":           {"UID SEARCH": ""},
		"an ESEARCH of another tag":    {"UID SEARCH": "* ESEARCH (TAG \"X9\") UID ALL 16\r\n"},
		"an ESEARCH without a tag":     {"UID SEARCH": "* ESEARCH UID ALL 16\r\n"},
		"an ESEARCH without UID":       {"UID SEARCH": "* ESEARCH (TAG \"{tag}\") ALL 16\r\n"},
		"an empty ESEARCH without UID": {"UID SEARCH": "* ESEARCH (TAG \"{tag}\")\r\n"},
		"two SEARCH results":           {"UID SEARCH": "* SEARCH 16\r\n* SEARCH\r\n"},
		"a SEARCH and an ESEARCH":      {"UID SEARCH": "* SEARCH 16\r\n* ESEARCH (TAG \"{tag}\") UID\r\n"},
		"two ESEARCH results":          {"UID SEARCH": "* ESEARCH (TAG \"{tag}\") UID ALL 16\r\n* ESEARCH (TAG \"{tag}\") UID\r\n"},
		"a numbered SEARCH":            {"UID SEARCH": "* 1 SEARCH 16\r\n"},
		// go-imap's client reads TAG and UID in upper case only.
		"an ESEARCH in lower case":   {"UID SEARCH": "* esearch (tag \"{tag}\") uid all 16\r\n"},
		"a result before the search": {"UID SEARCH": "", "EXAMINE": "* 3 EXISTS\r\n* OK [UIDVALIDITY 9] v\r\n* OK [UIDNEXT 20] n\r\n{tag} OK [READ-ONLY] done\r\n* SEARCH 16\r\n"},
	} {
		t.Run(name, func(t *testing.T) {
			h := answering(by)
			if a, ok := by["EXAMINE"]; ok {
				// The EXAMINE's answer as given, its result after its tagged OK.
				inner := h.answer
				h.answer = func(tag, line string) string {
					if strings.HasPrefix(line, "EXAMINE") {
						return strings.ReplaceAll(a, "{tag}", tag)
					}
					return inner(tag, line)
				}
			}
			s := mustOpen(t, h)
			ev, err := s.Evidence(bg, inbox, []providers.Occurrence{occ(15), occ(16)})
			for _, e := range ev {
				if e.Fact == providers.FactNotFound {
					t.Fatalf("a missing answer is evidence: %+v (%v)", ev, err)
				}
			}
			s = mustOpen(t, h)
			p, err := s.Enumerate(bg, providers.EnumerateRequest{Scope: inbox, From: providers.Position{UIDValidity: 9, UIDNext: 1}, Limit: 50})
			if err == nil {
				t.Fatalf("an enumeration went past a window it did not get: %+v", p)
			}
		})
	}
}

// Finding 3 (P2): an explicit, correlated empty answer is an answer: ESEARCH
// with UID and no ALL (RFC 9051, section 6.4.4), its tag quoted or an atom,
// and an empty SEARCH.
func TestSearchEmptyAnswers(t *testing.T) {
	for name, answer := range map[string]string{
		"ESEARCH, its tag quoted":  "* ESEARCH (TAG \"{tag}\") UID\r\n",
		"ESEARCH, its tag an atom": "* ESEARCH (TAG {tag}) UID\r\n",
		"ESEARCH with a MODSEQ":    "* ESEARCH (TAG \"{tag}\") UID MODSEQ 5\r\n",
		"SEARCH":                   "* SEARCH\r\n",
	} {
		t.Run(name, func(t *testing.T) {
			s := mustOpen(t, answering(map[string]string{"UID SEARCH": answer}))
			ev, err := s.Evidence(bg, inbox, []providers.Occurrence{occ(15), occ(16)})
			if err != nil || len(ev) != 2 {
				t.Fatalf("%+v %v", ev, err)
			}
			for _, e := range ev {
				if e.Fact != providers.FactNotFound || e.Proof != providers.ProofAbsent {
					t.Fatalf("%+v", e)
				}
			}
			s = mustOpen(t, answering(map[string]string{"UID SEARCH": answer}))
			p, err := s.Enumerate(bg, providers.EnumerateRequest{Scope: inbox, From: providers.Position{UIDValidity: 9, UIDNext: 1}, Limit: 50})
			if err != nil || !p.Done || len(p.Units) != 1 || len(p.Units[0].Changes) != 0 {
				t.Fatalf("an empty window: %+v %v", p, err)
			}
		})
	}
	for name, answer := range map[string]string{
		"an ESEARCH that counts what it does not list": "* ESEARCH (TAG \"{tag}\") UID COUNT 2\r\n",
		"an ESEARCH with a MIN and no ALL":             "* ESEARCH (TAG \"{tag}\") UID MIN 15\r\n",
		"an ESEARCH that counts more than it lists":    "* ESEARCH (TAG \"{tag}\") UID ALL 16 COUNT 2\r\n",
	} {
		t.Run(name, func(t *testing.T) {
			s := mustOpen(t, answering(map[string]string{"UID SEARCH": answer}))
			ev, err := s.Evidence(bg, inbox, []providers.Occurrence{occ(15), occ(16)})
			for _, e := range ev {
				if e.Fact == providers.FactNotFound {
					t.Fatalf("%+v %v", ev, err)
				}
			}
		})
	}
}

// Finding 4 (P2): a size fetch's fields are gathered per UID until the
// command ends, whatever flag updates come before or between them; a UID
// answered without what was asked stops the page.
func TestSizesGatheredPerUID(t *testing.T) {
	live := providers.LiveRequest{Scope: inbox, From: providers.Position{UIDValidity: 9, UIDNext: 15}, Limit: 5}
	for name, answer := range map[string]string{
		"a flag update first":     "* 1 FETCH (UID 15 FLAGS (\\Seen))\r\n* 1 FETCH (UID 15 " + answerDate + " RFC822.SIZE 12)\r\n",
		"the fields apart":        "* 1 FETCH (UID 15 RFC822.SIZE 12)\r\n* 1 FETCH (UID 15 FLAGS ())\r\n* 1 FETCH (UID 15 " + answerDate + ")\r\n",
		"a flag update after":     "* 1 FETCH (UID 15 " + answerDate + " RFC822.SIZE 12)\r\n* 1 FETCH (UID 15 FLAGS (\\Seen))\r\n",
		"the same fields twice":   "* 1 FETCH (UID 15 " + answerDate + " RFC822.SIZE 12)\r\n* 1 FETCH (UID 15 RFC822.SIZE 12 " + answerDate + ")\r\n",
		"another UID's flag only": "* 2 FETCH (UID 16 FLAGS ())\r\n* 1 FETCH (UID 15 " + answerDate + " RFC822.SIZE 12)\r\n* 2 FETCH (UID 16 " + answerDate + " RFC822.SIZE 7)\r\n",
	} {
		t.Run(name, func(t *testing.T) {
			s := mustOpen(t, answering(map[string]string{"UID FETCH": answer}))
			p, err := s.Live(bg, live)
			if err != nil || len(p.Units) != 1 {
				t.Fatalf("%+v %v", p, err)
			}
			c := p.Units[0].Changes
			if len(c) == 0 || c[0].Occurrence.UID != 15 || c[0].Size != 12 || !c[0].Date.Equal(time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)) {
				t.Fatalf("%+v", c)
			}
		})
	}
	for name, tc := range map[string]struct {
		answer string
		want   error
	}{
		"flags alone":           {"* 1 FETCH (UID 15 FLAGS (\\Seen))\r\n", providers.ErrUnavailable},
		"no size":               {"* 1 FETCH (UID 15 " + answerDate + ")\r\n", providers.ErrUnavailable},
		"no date":               {"* 1 FETCH (UID 15 RFC822.SIZE 12)\r\n", providers.ErrUnavailable},
		"two sizes":             {"* 1 FETCH (UID 15 " + answerDate + " RFC822.SIZE 12)\r\n* 1 FETCH (UID 15 RFC822.SIZE 13)\r\n", providers.ErrInvalid},
		"two dates":             {"* 1 FETCH (UID 15 " + answerDate + " RFC822.SIZE 12)\r\n* 1 FETCH (UID 15 INTERNALDATE \"25-Dec-2026 10:00:00 +0000\")\r\n", providers.ErrInvalid},
		"two UIDs in one":       {"* 1 FETCH (UID 15 UID 16 " + answerDate + " RFC822.SIZE 12)\r\n", providers.ErrInvalid},
		"a date not a date":     {"* 1 FETCH (UID 15 INTERNALDATE \"yesterday\" RFC822.SIZE 12)\r\n", providers.ErrUnavailable},
		"a size past int64":     {"* 1 FETCH (UID 15 " + answerDate + " RFC822.SIZE 99999999999999999999)\r\n", providers.ErrInvalid},
		"a date as a literal":   {"* 1 FETCH (UID 15 INTERNALDATE {26}\r\n24-Dec-2026 10:00:00 +0000 RFC822.SIZE 12)\r\n", providers.ErrUnavailable},
		"a negative size":       {"* 1 FETCH (UID 15 " + answerDate + " RFC822.SIZE -1)\r\n", providers.ErrInvalid},
		"an escaped date quote": {"* 1 FETCH (UID 15 INTERNALDATE \"24-Dec-2026 10:00:00 \\\"0000\" RFC822.SIZE 12)\r\n", providers.ErrUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			s := mustOpen(t, answering(map[string]string{"UID FETCH": tc.answer}))
			p, err := s.Live(bg, live)
			if err == nil {
				t.Fatalf("a page past metadata asked and not got: %+v", p)
			}
			if !errors.Is(err, tc.want) {
				t.Fatalf("%v, want %v", err, tc.want)
			}
		})
	}
	t.Run("a flag update sent before the fetch", func(t *testing.T) {
		h := answering(map[string]string{"UID FETCH": "* 1 FETCH (UID 15 " + answerDate + " RFC822.SIZE 12)\r\n"})
		inner := h.answer
		h.answer = func(tag, line string) string {
			if strings.HasPrefix(line, "EXAMINE") {
				return examineOK(tag, 9, 20) + "* 1 FETCH (UID 15 FLAGS (\\Seen))\r\n"
			}
			return inner(tag, line)
		}
		s := mustOpen(t, h)
		p, err := s.Live(bg, live)
		if err != nil || len(p.Units[0].Changes) != 1 || p.Units[0].Changes[0].Size != 12 {
			t.Fatalf("%+v %v", p, err)
		}
	})
	t.Run("data sent before the fetch", func(t *testing.T) {
		h := answering(map[string]string{"UID FETCH": "* 1 FETCH (UID 15 " + answerDate + " RFC822.SIZE 12)\r\n"})
		inner := h.answer
		h.answer = func(tag, line string) string {
			if strings.HasPrefix(line, "EXAMINE") {
				return examineOK(tag, 9, 20) + "* 1 FETCH (UID 15 " + answerDate + " RFC822.SIZE 99)\r\n"
			}
			return inner(tag, line)
		}
		s := mustOpen(t, h)
		if p, err := s.Live(bg, live); err == nil && (len(p.Units[0].Changes) != 1 || p.Units[0].Changes[0].Size != 12) {
			t.Fatalf("data no command asked taken: %+v", p)
		}
	})
	t.Run("enumerate: a flag update first", func(t *testing.T) {
		s := mustOpen(t, answering(map[string]string{
			"UID SEARCH": "* SEARCH 15\r\n",
			"UID FETCH":  "* 1 FETCH (UID 15 FLAGS (\\Seen))\r\n* 1 FETCH (UID 15 " + answerDate + " RFC822.SIZE 12)\r\n",
		}))
		p, err := s.Enumerate(bg, providers.EnumerateRequest{Scope: inbox, From: providers.Position{UIDValidity: 9, UIDNext: 1}, Limit: 50})
		if err != nil || len(p.Units[0].Changes) != 1 || p.Units[0].Changes[0].Size != 12 || p.Units[0].Changes[0].Date.IsZero() {
			t.Fatalf("%+v %v", p, err)
		}
	})
	t.Run("enumerate: flags alone", func(t *testing.T) {
		s := mustOpen(t, answering(map[string]string{
			"UID SEARCH": "* SEARCH 15\r\n",
			"UID FETCH":  "* 1 FETCH (UID 15 FLAGS (\\Seen))\r\n",
		}))
		if p, err := s.Enumerate(bg, providers.EnumerateRequest{Scope: inbox, From: providers.Position{UIDValidity: 9, UIDNext: 1}, Limit: 50}); err == nil {
			t.Fatalf("%+v", p)
		}
	})
}

// Siblings: EXAMINE's numbers belong to that EXAMINE (a UIDVALIDITY or a
// UIDNEXT sent outside it, or twice in it, is refused), and a body's fetch
// answered for its UID without the body, or after a flag update, is never
// a message the host does not hold.
func TestAnswersBelongToTheirCommand(t *testing.T) {
	for name, examine := range map[string]string{
		"a UIDVALIDITY after its tagged OK": "* 3 EXISTS\r\n* OK [UIDNEXT 20] n\r\n{tag} OK [READ-ONLY] done\r\n* OK [UIDVALIDITY 10] v\r\n",
		"a UIDNEXT after its tagged OK":     "* 3 EXISTS\r\n* OK [UIDVALIDITY 9] v\r\n{tag} OK [READ-ONLY] done\r\n* OK [UIDNEXT 99] n\r\n",
		"two UIDVALIDITYs":                  "* OK [UIDVALIDITY 9] v\r\n* OK [UIDVALIDITY 10] v\r\n* OK [UIDNEXT 20] n\r\n{tag} OK [READ-ONLY] done\r\n",
		"two UIDNEXTs":                      "* OK [UIDVALIDITY 9] v\r\n* OK [UIDNEXT 20] n\r\n* OK [UIDNEXT 99] n\r\n{tag} OK [READ-ONLY] done\r\n",
	} {
		t.Run(name, func(t *testing.T) {
			h := answering(map[string]string{"UID SEARCH": "* SEARCH 15\r\n"})
			inner := h.answer
			h.answer = func(tag, line string) string {
				if strings.HasPrefix(line, "EXAMINE") {
					return strings.ReplaceAll(examine, "{tag}", tag)
				}
				return inner(tag, line)
			}
			s := mustOpen(t, h)
			// The first EXAMINE's late number reaches the second.
			if _, err := s.Baseline(bg, inbox); err == nil {
				ev, err := s.Evidence(bg, inbox, []providers.Occurrence{occ(15), occ(16)})
				for _, e := range ev {
					if e.Fact == providers.FactNotFound {
						t.Fatalf("a number of another EXAMINE is evidence: %+v %v", ev, err)
					}
				}
				p, err := s.Live(bg, providers.LiveRequest{Scope: inbox, From: providers.Position{UIDValidity: 9, UIDNext: 20}, Limit: 50})
				if err == nil && p.Head.UIDNext != 20 {
					t.Fatalf("a UIDNEXT of another EXAMINE: %+v", p)
				}
			}
		})
	}
	t.Run("a body after a flag update", func(t *testing.T) {
		s := mustOpen(t, answering(map[string]string{"UID FETCH": "* 1 FETCH (UID 15 FLAGS (\\Seen))\r\n* 1 FETCH (UID 15 BODY[] {5}\r\nhello)\r\n"}))
		if _, err := s.Raw(bg, occ(15), make([]byte, 9)); errors.Is(err, providers.ErrNotFound) {
			t.Fatalf("a body sent is a message gone: %v", err)
		}
	})
	t.Run("a search result after its tagged OK", func(t *testing.T) {
		h := answering(nil)
		inner := h.answer
		h.answer = func(tag, line string) string {
			if strings.HasPrefix(line, "UID SEARCH") {
				return "* SEARCH 15\r\n" + tag + " OK done\r\n* SEARCH\r\n"
			}
			return inner(tag, line)
		}
		s := mustOpen(t, h)
		ev, err := s.Evidence(bg, inbox, []providers.Occurrence{occ(15), occ(16)})
		if err == nil {
			ev2, err2 := s.Evidence(bg, inbox, []providers.Occurrence{occ(15)})
			for _, e := range append(ev, ev2...) {
				if e.Occurrence.UID == 15 && e.Fact == providers.FactNotFound {
					t.Fatalf("a late result is evidence: %+v %+v %v", ev, ev2, err2)
				}
			}
		}
	})
}

// The preflight refuses an answer outside its command's window, which
// go-imap's client would give to whichever command of its kind waits when
// it decodes it: a SEARCH, a LIST, a UIDVALIDITY or UIDNEXT, data of a
// FETCH; and a UIDVALIDITY or UIDNEXT twice in one EXAMINE. A flag update
// and a HIGHESTMODSEQ pass anywhere.
func TestPreflightAnswersInTheirWindow(t *testing.T) {
	feed := func(name, data string) error {
		w, _ := newRecorded()
		w.commands = []string{"CAPABILITY"}
		if name != "" {
			w.begin(pending{tag: "T1", name: name, uids: "15:19"})
		}
		return w.scan.feed([]byte(data))
	}
	for _, tc := range []struct {
		name, data string
		ok         bool
	}{
		{"", "* SEARCH 15\r\n", false},
		{"", "* ESEARCH (TAG \"T1\") UID ALL 15\r\n", false},
		{"EXAMINE", "* SEARCH 15\r\n", false},
		{"", "* LIST () \"/\" INBOX\r\n", false},
		{"UID SEARCH", "* LIST () \"/\" INBOX\r\n", false},
		{"", "* OK [UIDVALIDITY 10] v\r\n", false},
		{"", "* OK [UIDNEXT 10] n\r\n", false},
		{"LIST", "* OK [UIDNEXT 10] n\r\n", false},
		{"", "* 1 FETCH (UID 15 RFC822.SIZE 9)\r\n", false},
		{"EXAMINE", "* 1 FETCH (UID 15 " + answerDate + ")\r\n", false},
		{"EXAMINE", "* OK [UIDVALIDITY 9] v\r\n* OK [UIDVALIDITY 9] v\r\n", false},
		{"EXAMINE", "* OK [UIDNEXT 9] v\r\n* OK [UIDNEXT 9] v\r\n", false},
		{"UID SEARCH", "* SEARCH 15\r\n* SEARCH 16\r\n", false},
		{"UID SEARCH", "* ESEARCH (TAG \"T2\") UID ALL 15\r\n", false},
		{"UID SEARCH", "* ESEARCH (TAG \"" + strings.Repeat("T", maxCapture+1) + "\") UID\r\n", false},
		{"UID SEARCH", "* ESEARCH (TAG \"T\\1\") UID\r\n", false},
		{"UID FETCH", "* 1 FETCH (UID 15 RFC822.SIZE 9)\r\n* 1 FETCH (UID 15 RFC822.SIZE 8)\r\n", false},
		{"UID FETCH", "* 1 FETCH (UID 15 RFC822.SIZE 9 RFC822.SIZE 8)\r\n", false},
		{"", "* 1 FETCH (UID 15 FLAGS (\\Seen))\r\n", true},
		{"EXAMINE", "* 1 FETCH (UID 15 FLAGS (\\Seen))\r\n", true},
		{"", "* OK [HIGHESTMODSEQ 5] h\r\n", true},
		{"EXAMINE", "* OK [UIDVALIDITY 9] v\r\n* OK [UIDNEXT 20] n\r\n* OK [HIGHESTMODSEQ 5] h\r\n* OK [HIGHESTMODSEQ 6] h\r\n", true},
		{"LIST", "* LIST () \"/\" INBOX\r\n", true},
		{"UID SEARCH", "* SEARCH 15\r\n", true},
		{"UID SEARCH", "* ESEARCH (TAG \"T1\") UID ALL 15\r\n", true},
		{"UID SEARCH", "* ESEARCH (TAG T1) UID\r\n", true},
		{"UID FETCH", "* 1 FETCH (UID 15 RFC822.SIZE 9)\r\n* 1 FETCH (UID 15 FLAGS ())\r\n* 1 FETCH (UID 15 RFC822.SIZE 9 " + answerDate + ")\r\n", true},
	} {
		if err := feed(tc.name, tc.data); (err == nil) != tc.ok {
			t.Errorf("%q under %q: %v", tc.data, tc.name, err)
		}
	}
	// What the session decides from: the fields gathered, the results
	// counted, once the tagged answer is read.
	w, _ := newRecorded()
	w.begin(pending{tag: "T1", name: "UID FETCH", uids: "15:19"})
	if err := w.scan.feed([]byte("* 1 FETCH (UID 15 RFC822.SIZE 9)\r\n* 1 FETCH (UID 15 FLAGS ())\r\n* 2 FETCH (UID 16 FLAGS ())\r\n* 1 FETCH (UID 15 " + answerDate + ")\r\nT1 OK\r\n")); err != nil {
		t.Fatal(err)
	}
	rd := w.last("UID FETCH")
	if g := rd.uids[15]; g == nil || !g.hasDate || !g.hasSize || g.size != 9 || g.date != "24-Dec-2026 10:00:00 +0000" || !g.data {
		t.Fatalf("%+v", rd.uids[15])
	}
	if g := rd.uids[16]; g == nil || g.data || g.hasDate || g.hasSize {
		t.Fatalf("%+v", rd.uids[16])
	}
	w.begin(pending{tag: "T2", name: "UID SEARCH"})
	if rd := w.last("UID SEARCH"); rd.results != 0 {
		t.Fatalf("%+v", rd)
	}
	if err := w.scan.feed([]byte("* ESEARCH (TAG \"T2\") UID\r\nT2 OK\r\n")); err != nil || w.last("UID SEARCH").results != 1 {
		t.Fatalf("%v %+v", err, w.last("UID SEARCH"))
	}
	if w.last("EXAMINE") != nil {
		t.Fatal("a reading of a command never begun")
	}
}

// Sibling: a listing without INBOX, which every mailbox holds (RFC 9051,
// section 5.1), is not a complete listing: LIST answered by its tagged OK
// alone lists nothing, and says so.
func TestListingWithoutInboxIsIncomplete(t *testing.T) {
	for name, answer := range map[string]string{
		"only its tagged OK": "",
		"no INBOX":           "* LIST (\\Junk) \"/\" Junk\r\n",
	} {
		t.Run(name, func(t *testing.T) {
			s := mustOpen(t, answering(map[string]string{"LIST": answer}))
			l, err := s.Folders(bg)
			if err != nil || l.Complete {
				t.Fatalf("%+v %v", l, err)
			}
		})
	}
	s := mustOpen(t, answering(map[string]string{"LIST": "* LIST () \"/\" inbox\r\n"}))
	if l, err := s.Folders(bg); err != nil || !l.Complete || l.ClassOf("INBOX") != providers.ClassIncluded {
		t.Fatalf("INBOX in any case: %+v %v", l, err)
	}
}
