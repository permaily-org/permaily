package imap

import (
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/permaily-org/permaily/internal/providers"
)

// The second review of the adapters (2026-12-24): answers that are never
// evidence of a deletion.

// nextTag is the tag go-imap's client gives the command after the one of
// tag: "T5" then "T6".
func nextTag(tag string) string {
	n, _ := strconv.Atoi(strings.TrimPrefix(tag, "T"))
	return "T" + strconv.Itoa(n+1)
}

// noDeletion fails the test when an evidence says a message is gone.
func noDeletion(t *testing.T, ev []providers.Evidence, err error) {
	t.Helper()
	for _, e := range ev {
		if e.Fact == providers.FactNotFound {
			t.Fatalf("evidence of a deletion: %+v (%v)", ev, err)
		}
	}
}

// A (P1): a result whose bytes began before its command was written is
// never that command's: the host had not been asked. The EXAMINE's answer
// ends with the first bytes of a result, read before the search is
// written; its end comes with the search's tagged OK.
func TestReview2AResultBegunBeforeItsCommand(t *testing.T) {
	for name, early := range map[string]string{
		"a SEARCH":                       "* SEARCH",
		"an ESEARCH of the next tag":     "* ESEARCH (TAG \"{next}\") UID",
		"an ESEARCH cut in its tag":      "* ESEARCH (TAG \"{next}",
		"a SEARCH cut before its number": "* SEARCH ",
	} {
		t.Run(name, func(t *testing.T) {
			h := answering(nil)
			h.answer = func(tag, line string) string {
				switch {
				case strings.HasPrefix(line, "EXAMINE"):
					return examineOK(tag, 9, 20) + strings.ReplaceAll(early, "{next}", nextTag(tag))
				case strings.HasPrefix(line, "UID SEARCH"):
					rest := "\r\n"
					if strings.HasSuffix(early, "{next}") {
						rest = "\") UID\r\n"
					}
					return rest + tag + " OK done\r\n"
				case strings.HasPrefix(line, "LIST"):
					return "* LIST () \"/\" INBOX\r\n" + tag + " OK\r\n"
				}
				return standard
			}
			s := mustOpen(t, h)
			ev, err := s.Evidence(bg, inbox, []providers.Occurrence{occ(15), occ(16)})
			noDeletion(t, ev, err)
		})
	}
}

// A, in the preflight: every answer that must fall in its command's window
// (a search's result, a LIST, an EXAMINE's numbers, a FETCH's data) is
// refused when it began before that command was written.
func TestReview2APreflightWindowsStartAtTheFirstByte(t *testing.T) {
	for _, tc := range []struct{ name, before, after string }{
		{"UID SEARCH", "* SEARCH 15", "\r\n"},
		{"UID SEARCH", "*", " SEARCH\r\n"},
		{"UID SEARCH", "* ESEARCH (TAG \"T1\") UID", "\r\n"},
		{"LIST", "* LIST () \"/\" INB", "OX\r\n"},
		{"EXAMINE", "* OK [UIDVALIDITY 10", "] v\r\n"},
		{"EXAMINE", "* OK [UIDNEXT 99] n", "\r\n"},
		{"UID FETCH", "* 1 FETCH (UID 15 RFC822.SIZE 9", ")\r\n"},
	} {
		w, _ := newRecorded()
		w.commands = []string{"CAPABILITY"}
		if err := w.scan.feed([]byte(tc.before)); err != nil {
			t.Fatalf("%q: %v", tc.before, err)
		}
		w.begin(pending{tag: "T1", name: tc.name, uids: "15:19"})
		if err := w.scan.feed([]byte(tc.after)); err == nil {
			t.Errorf("%s: %q begun before it was taken as its answer", tc.name, tc.before+tc.after)
		}
	}
	// Begun inside the window, cut anywhere: still its answer.
	w, _ := newRecorded()
	w.commands = []string{"CAPABILITY"}
	w.begin(pending{tag: "T1", name: "UID SEARCH"})
	for _, c := range []byte("* SEARCH 15\r\n") {
		if err := w.scan.feed([]byte{c}); err != nil {
			t.Fatal(err)
		}
	}
	if w.last("UID SEARCH").results != 1 {
		t.Fatal("a result read a byte at a time not counted")
	}
}

// B (P1): one ESEARCH that says a return item twice says two things, of
// which go-imap's client keeps the last: the UIDs of the other would read
// as gone. Refused, whichever item it is and in any case.
func TestReview2BOneESearchSaysTwoThings(t *testing.T) {
	for name, answer := range map[string]string{
		"ALL twice":                  "* ESEARCH (TAG \"{tag}\") UID ALL 15 ALL 16\r\n",
		"ALL twice, in lower case":   "* ESEARCH (TAG \"{tag}\") UID ALL 15 all 16\r\n",
		"COUNT twice":                "* ESEARCH (TAG \"{tag}\") UID ALL 15:16 COUNT 2 COUNT 1\r\n",
		"MIN twice":                  "* ESEARCH (TAG \"{tag}\") UID ALL 15:16 MIN 15 MIN 16\r\n",
		"MAX twice":                  "* ESEARCH (TAG \"{tag}\") UID ALL 15:16 MAX 16 MAX 15\r\n",
		"MODSEQ twice":               "* ESEARCH (TAG \"{tag}\") UID ALL 15:16 MODSEQ 4 MODSEQ 5\r\n",
		"an unknown item between":    "* ESEARCH (TAG \"{tag}\") UID ALL 15 X-ITEM (1 2) ALL 16\r\n",
		"a MIN the list contradicts": "* ESEARCH (TAG \"{tag}\") UID ALL 15 MIN 16\r\n",
		"a MAX the list contradicts": "* ESEARCH (TAG \"{tag}\") UID ALL 15 MAX 16\r\n",
		// An item go-imap's client drops unread: what it said is lost, and
		// with no ALL the answer would read as empty.
		"PARTIAL alone":           "* ESEARCH (TAG \"{tag}\") UID PARTIAL (1:100 15:16)\r\n",
		"an unknown item after":   "* ESEARCH (TAG \"{tag}\") UID ALL 15 X-MORE 16\r\n",
		"an unknown item first":   "* ESEARCH (TAG \"{tag}\") UID X-ALL 16 ALL 15\r\n",
		"an unknown item, quoted": "* ESEARCH (TAG \"{tag}\") UID ALL 15 X \"16\"\r\n",
	} {
		t.Run(name, func(t *testing.T) {
			s := mustOpen(t, answering(map[string]string{"UID SEARCH": answer}))
			ev, err := s.Evidence(bg, inbox, []providers.Occurrence{occ(15), occ(16)})
			noDeletion(t, ev, err)
		})
	}
	// What a real host says, once each: an answer.
	for name, answer := range map[string]string{
		"ALL with MIN, MAX and COUNT": "* ESEARCH (TAG \"{tag}\") UID ALL 15 MIN 15 MAX 15 COUNT 1\r\n",
		"ALL and MODSEQ":              "* ESEARCH (TAG \"{tag}\") UID ALL 15 MODSEQ 7\r\n",
	} {
		t.Run(name, func(t *testing.T) {
			s := mustOpen(t, answering(map[string]string{"UID SEARCH": answer}))
			ev, err := s.Evidence(bg, inbox, []providers.Occurrence{occ(15), occ(16)})
			if err != nil || ev[0].Fact != providers.FactPresent || ev[1].Fact != providers.FactNotFound {
				t.Fatalf("%+v %v", ev, err)
			}
		})
	}
}

// Item 4: a UID is gone only when a second answer, of another form and read
// by another path, agrees: UID FETCH (UID) of the UIDs the search left out,
// gathered by the preflight, names none of them. One the fetch names, a
// fetch refused, or a FETCH in its window that names no UID, is no
// evidence; nothing is asked again when the search left nothing out.
func TestReview2AbsenceAskedTwice(t *testing.T) {
	run := func(t *testing.T, fetch string) ([]providers.Evidence, []string, error) {
		h := answering(map[string]string{"UID SEARCH": "* SEARCH 15\r\n"})
		inner := h.answer
		h.answer = func(tag, line string) string {
			if strings.HasPrefix(line, "UID FETCH") && fetch != "" {
				return strings.ReplaceAll(fetch, "{tag}", tag)
			}
			return inner(tag, line)
		}
		s := mustOpen(t, h)
		ev, err := s.Evidence(bg, inbox, []providers.Occurrence{occ(15), occ(16), occ(17)})
		return ev, h.commands(), err
	}
	t.Run("the fetch agrees", func(t *testing.T) {
		ev, cmds, err := run(t, "")
		if err != nil || ev[0].Fact != providers.FactPresent || ev[1].Fact != providers.FactNotFound || ev[2].Fact != providers.FactNotFound {
			t.Fatalf("%+v %v", ev, err)
		}
		if !slices.Contains(cmds, "UID FETCH 16:17 (UID)") {
			t.Fatalf("%q", cmds)
		}
	})
	for name, fetch := range map[string]string{
		"the fetch names one":         "* 2 FETCH (UID 16)\r\n{tag} OK done\r\n",
		"the fetch names one's flags": "* 2 FETCH (UID 17 FLAGS ())\r\n* 3 FETCH (FLAGS (\\Seen) UID 16)\r\n{tag} OK done\r\n",
		"the fetch refused":           "{tag} NO busy\r\n",
		"a FETCH that names no UID":   "* 2 FETCH (FLAGS ())\r\n{tag} OK done\r\n",
	} {
		t.Run(name, func(t *testing.T) {
			ev, _, err := run(t, fetch)
			if err != nil {
				t.Fatal(err)
			}
			if ev[0].Fact != providers.FactPresent || ev[1].Fact == providers.FactNotFound {
				t.Fatalf("%+v", ev)
			}
			if name != "the fetch names one" {
				noDeletion(t, ev, err)
			}
		})
	}
	t.Run("nothing left out, nothing asked again", func(t *testing.T) {
		s := mustOpen(t, answering(map[string]string{"UID SEARCH": "* SEARCH 15 16\r\n"}))
		ev, err := s.Evidence(bg, inbox, []providers.Occurrence{occ(15), occ(16)})
		if err != nil || ev[0].Fact != providers.FactPresent || ev[1].Fact != providers.FactPresent {
			t.Fatalf("%+v %v", ev, err)
		}
		for _, c := range s.w.commands {
			if c == "UID FETCH" {
				t.Fatal("asked again")
			}
		}
	})
}

// Item 4, the folder: NO [NONEXISTENT], which proves every UID of the folder
// gone, is evidence only when a complete LIST of the same step, asked then,
// agrees that the folder is not there. A listing that still names it, an
// incomplete one, or one refused is no evidence.
func TestReview2NonexistentAskedTwice(t *testing.T) {
	for name, tc := range map[string]struct {
		list string
		gone bool
	}{
		"the listing agrees":             {"* LIST () \"/\" INBOX\r\n", true},
		"the listing names it":           {"* LIST () \"/\" INBOX\r\n* LIST () \"/\" Old\r\n", false},
		"a listing without INBOX":        {"* LIST () \"/\" Other\r\n", false},
		"the listing refused":            {"\x00NO", false},
		"a name the listing cannot take": {"* LIST () \"/\" INBOX\r\n* LIST () \"/\" \"a\x01b\"\r\n", false},
	} {
		t.Run(name, func(t *testing.T) {
			h := answering(nil)
			h.answer = func(tag, line string) string {
				switch {
				case strings.HasPrefix(line, "EXAMINE"):
					return tag + " NO [NONEXISTENT] no such folder\r\n"
				case strings.HasPrefix(line, "LIST"):
					if tc.list == "\x00NO" {
						return tag + " NO busy\r\n"
					}
					return tc.list + tag + " OK\r\n"
				}
				return standard
			}
			s := mustOpen(t, h)
			o := occ(15)
			o.Folder = "Old"
			ev, err := s.Evidence(bg, providers.Scope{Kind: inbox.Kind, Folder: "Old"}, []providers.Occurrence{o})
			if tc.gone {
				if err != nil || ev[0].Fact != providers.FactNotFound || ev[0].Proof != providers.ProofNonexistent {
					t.Fatalf("%+v %v", ev, err)
				}
				return
			}
			noDeletion(t, ev, err)
		})
	}
}

// The owner's decision (second review): a body sent as a quoted string, ""
// included, is legal (RFC 9051's nstring), and is handed to go-imap's
// client as the literal it is equivalent to, within the same bounds; NIL
// stays ErrInvalid. BODY[] is the only nstring the adapter asks for.
func TestReview2QuotedBodyIsItsLiteral(t *testing.T) {
	raw := func(t *testing.T, answer string, buf int) (providers.Fetched, error) {
		s := mustOpen(t, answering(map[string]string{"UID FETCH": answer}))
		return s.Raw(bg, occ(15), make([]byte, buf))
	}
	for name, tc := range map[string]struct {
		quoted, literal string
		buf             int
	}{
		"a short body":     {`"hello"`, "{5}\r\nhello", 9},
		"escapes":          {`"a\"b\\c"`, "{5}\r\na\"b\\c", 9},
		"empty":            {`""`, "{0}\r\n", 9},
		"eight-bit":        {"\"caf\xc3\xa9\"", "{5}\r\ncaf\xc3\xa9", 9},
		"too large":        {`"hello"`, "{5}\r\nhello", 4},
		"exactly its room": {`"hello"`, "{5}\r\nhello", 5},
	} {
		t.Run(name, func(t *testing.T) {
			q, qerr := raw(t, "* 1 FETCH (UID 15 BODY[] "+tc.quoted+" "+answerDate+")\r\n", tc.buf)
			l, lerr := raw(t, "* 1 FETCH (UID 15 BODY[] "+tc.literal+" "+answerDate+")\r\n", tc.buf)
			if !errors.Is(qerr, lerr) && (qerr != nil || lerr != nil) || string(q.Body) != string(l.Body) || !q.Date.Equal(l.Date) {
				t.Fatalf("quoted %q %+v %v; literal %+v %v", tc.quoted, q, qerr, l, lerr)
			}
			if name == "a short body" && (qerr != nil || string(q.Body) != "hello" || q.Date.IsZero()) {
				t.Fatalf("%+v %v", q, qerr)
			}
		})
	}
	for name, tc := range map[string]struct {
		answer string
		want   error
	}{
		"NIL":                          {"* 1 FETCH (UID 15 BODY[] NIL)\r\n", providers.ErrInvalid},
		"a quoted body before its UID": {"* 1 FETCH (BODY[] \"hello\" UID 15)\r\n", providers.ErrInvalid},
		"an escape of another byte":    {"* 1 FETCH (UID 15 BODY[] \"a\\nb\")\r\n", providers.ErrInvalid},
		"a NUL":                        {"* 1 FETCH (UID 15 BODY[] \"a\x00b\")\r\n", providers.ErrInvalid},
		"two bodies, one quoted":       {"* 1 FETCH (UID 15 BODY[] \"a\" BODY[] {1}\r\nb)\r\n", providers.ErrInvalid},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := raw(t, tc.answer, 9); !errors.Is(err, tc.want) {
				t.Fatalf("%v, want %v", err, tc.want)
			}
		})
	}
	t.Run("not in a size fetch", func(t *testing.T) {
		s := mustOpen(t, answering(map[string]string{"UID FETCH": "* 1 FETCH (UID 15 " + answerDate + " RFC822.SIZE 5 BODY[] \"hello\")\r\n"}))
		if p, err := s.Live(bg, providers.LiveRequest{Scope: inbox, From: providers.Position{UIDValidity: 9, UIDNext: 15}, Limit: 5}); err == nil {
			t.Fatalf("%+v", p)
		}
	})
	// What go-imap's decoder is handed, the answer cut at every byte: the
	// literal, byte for byte, and nothing of the quoted form.
	const in = "* 1 FETCH (UID 15 BODY[] \"a\\\"b\") x\r\n"
	const want = "* 1 FETCH (UID 15 BODY[] {3}\r\na\"b) x\r\n"
	for size := 1; size <= len(in); size++ {
		w, _ := newRecorded()
		w.commands = []string{"UID FETCH"}
		w.begin(pending{tag: "T1", name: "UID FETCH", body: true, uids: "15"})
		var got []byte
		for b := []byte(in); len(b) > 0; {
			n := min(size, len(b))
			if err := w.scan.feed(b[:n]); err != nil {
				t.Fatalf("cut every %d: %v", size, err)
			}
			got = append(got, w.scan.out...)
			b = b[n:]
		}
		if string(got) != want {
			t.Fatalf("cut every %d: %q", size, got)
		}
	}
}
