package graph

import (
	"bytes"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/graph/graphtest"
	"github.com/permaily-org/permaily/internal/providers/providerstest"
)

// T140 (evidence): a 404 ErrorItemNotFound is a FactNotFound; a 404 of
// another code, a 400 and a 403 are no evidence; a 200 is the message's
// parent only when it names the same id and a well-formed parent.
func TestT140EvidenceTranslation(t *testing.T) {
	cases := []struct {
		a     graphtest.Answer
		fact  providers.Fact
		proof string
	}{
		{graphtest.Answer{Status: http.StatusNotFound, Code: "ErrorItemNotFound"}, providers.FactNotFound, providers.ProofNotFound},
		{graphtest.Answer{Status: http.StatusNotFound, Code: "MailboxNotEnabledForRESTAPI"}, providers.FactNone, ""},
		{graphtest.Answer{Status: http.StatusNotFound, Code: "ErrorInvalidMailboxItemId"}, providers.FactNone, ""},
		{graphtest.Answer{Status: http.StatusNotFound, Body: []byte(`not json`)}, providers.FactNone, ""},
		{graphtest.Answer{Status: http.StatusNotFound, Body: []byte(`{"error":{"message":"ErrorItemNotFound"}}`)}, providers.FactNone, ""},
		{graphtest.Answer{Status: http.StatusBadRequest, Code: "ErrorInvalidIdMalformed"}, providers.FactNone, ""},
		{graphtest.Answer{Status: http.StatusForbidden, Code: "ErrorAccessDenied"}, providers.FactNone, ""},
		{graphtest.Answer{Status: http.StatusOK, Body: []byte(`{"id":"AAMkOther=","parentFolderId":"AQMk-junkemail=="}`)}, providers.FactNone, ""},
		{graphtest.Answer{Status: http.StatusOK, Body: []byte(`{"id":"AAMkImm000001="}`)}, providers.FactNone, ""},
		{graphtest.Answer{Status: http.StatusOK, Body: []byte(`{"id":"AAMkImm000001=","parentFolderId":"a/b"}`)}, providers.FactNone, ""},
		{graphtest.Answer{Status: http.StatusOK, Body: []byte(`{"id":"AAMkImm000001=","pad":"` + strings.Repeat("x", errorBodyBytes) + `"}`)}, providers.FactNone, ""},
		{graphtest.Answer{Status: http.StatusOK, Body: []byte(`{`)}, providers.FactNone, ""},
	}
	for i, c := range cases {
		r := newRig(t)
		o := r.deliver("inbox", 1)
		r.srv.Respond(graphtest.OpMessage, 1, c.a)
		ev := r.evidence(r.s, o)
		if ev[0].Fact != c.fact || ev[0].Proof != c.proof || ev[0].Parent != "" || ev[0].Occurrence != o {
			t.Fatalf("case %d: %+v", i, ev[0])
		}
	}
	// A failure of the call returns no evidence at all.
	for _, a := range []graphtest.Answer{
		{Status: http.StatusUnauthorized}, {Status: http.StatusTooManyRequests}, {Status: http.StatusInternalServerError},
		{Status: http.StatusGone},
	} {
		r := newRig(t)
		o := r.deliver("inbox", 1)
		r.srv.Respond(graphtest.OpMessage, 1, a)
		if ev, err := r.s.Evidence(bg, r.scope("inbox"), []providers.Occurrence{o, o}); err == nil || ev != nil {
			t.Fatalf("%d: %+v %v", a.Status, ev, err)
		}
	}
	// Occurrences that are not Graph messages, or a scope that is not a
	// folder: refused before anything is sent.
	r := newRig(t)
	before := r.srv.Requests()
	for _, os := range [][]providers.Occurrence{{{Kind: "gmail", ID: "x"}}, {{Kind: "outlook", ID: "a/b"}}, {{Kind: "outlook"}}} {
		if _, err := r.s.Evidence(bg, r.scope("inbox"), os); !isFailure(err, providers.ErrInvalid) {
			t.Fatalf("%+v: %v", os, err)
		}
	}
	if _, err := r.s.Evidence(bg, providers.Scope{Kind: "outlook"}, nil); !isFailure(err, providers.ErrInvalid) || r.srv.Requests() != before {
		t.Fatalf("a scope with no folder: %v", err)
	}
}

// T158, T171, T183 (the adapter's half, with graphtest's barriers): each read
// answers the mailbox at its own instant. A live addition moved to junk
// before its first parent read is found in junk; moved while its $value is
// in flight, the body still arrives and the read after it finds junk; a
// round's addition reads two message requests, a live one three; a message
// in C under deleted items names C, and still names C once C moved to the
// inbox, the earlier listing placing C excluded and the later included.
func TestT158T171T183Barriers(t *testing.T) {
	r := newRig(t)
	junk := r.srv.WellKnownID("junkemail")
	inbox := r.scope("inbox")
	h := r.head(inbox)

	// (d) A live addition moved before its first parent read.
	o := r.deliver("inbox", 1)
	live, _ := r.drain(r.s, inbox, h)
	if c := find(live, o); len(c) != 1 || c[0].Kind != providers.ChangeChanged {
		t.Fatalf("the live addition: %+v", c)
	}
	moved := false
	r.srv.OnRequest(func(q graphtest.Request) {
		if q.Op == graphtest.OpMessage && !moved {
			moved = true
			r.srv.Move(o.ID, "junkemail")
		}
	})
	l := r.folders(r.s)
	if ev := r.evidence(r.s, o); ev[0].Parent != junk || l.WellKnownOf(ev[0].Parent) != "junkemail" {
		t.Fatalf("the first parent read: %+v", ev[0])
	}

	// The same move while $value is in flight: the body arrives, the read
	// after it finds junk.
	p := r.deliver("inbox", 2)
	r.srv.OnRequest(func(q graphtest.Request) {
		if q.Op == graphtest.OpValue {
			r.srv.Move(p.ID, "junkemail")
		}
	})
	before := r.srv.Count(graphtest.OpMessage) + r.srv.Count(graphtest.OpValue)
	if ev := r.evidence(r.s, p); ev[0].Parent != inbox.Folder {
		t.Fatalf("before the body: %+v", ev[0])
	}
	got, err := r.s.Raw(bg, p, make([]byte, 1<<16))
	if err != nil || !bytes.Equal(got.Body, providerstest.Message(2)) {
		t.Fatalf("the body in flight: %v", err)
	}
	if ev := r.evidence(r.s, p); ev[0].Parent != junk {
		t.Fatalf("after the body: %+v", ev[0])
	}
	if n := r.srv.Count(graphtest.OpMessage) + r.srv.Count(graphtest.OpValue) - before; n != 3 {
		t.Fatalf("a live addition: %d message requests", n)
	}
	r.srv.OnRequest(nil)

	// A round's addition: $value then its parent, two requests.
	q := r.deliver("inbox", 3)
	before = r.srv.Count(graphtest.OpMessage) + r.srv.Count(graphtest.OpValue)
	if _, err := r.s.Raw(bg, q, make([]byte, 1<<16)); err != nil {
		t.Fatal(err)
	}
	r.evidence(r.s, q)
	if n := r.srv.Count(graphtest.OpMessage) + r.srv.Count(graphtest.OpValue) - before; n != 2 {
		t.Fatalf("a round's addition: %d message requests", n)
	}

	// T171: C under deleted items, then moved to the inbox after the
	// listing and before the message's read: its parent is still C.
	c := r.srv.CreateFolder("deleteditems", "C")
	m := r.deliver(c, 4)
	earlier := r.folders(r.s)
	if err := r.srv.MoveFolder(c, "inbox"); err != nil {
		t.Fatal(err)
	}
	ev := r.evidence(r.s, m)
	if ev[0].Parent != c || earlier.ClassOf(c) != providers.ClassExcluded || earlier.WellKnownOf(c) != "" {
		t.Fatalf("C moved after the listing: %+v", ev[0])
	}
	if later := r.folders(r.s); later.ClassOf(c) != providers.ClassIncluded {
		t.Fatalf("C's next listing: %d", later.ClassOf(c))
	}
}

// T178, T184, T185, T192 (the adapter's half): copies kept away. A message
// in C under junk names C; deleted for good, it is not found; restored from
// deleted items into the inbox, its immutable id names the inbox again; a
// folder with a delta moved under deleted items still answers its delta,
// with the purge of a message there as a removal and a message added there
// listed; a folder B made after the last discovery is named by the
// evidence of a message moved there, and its first round, after that
// message is deleted for good, is empty; B's position lost is B's reset
// alone.
func TestT178T184T185T192KeptAway(t *testing.T) {
	r := newRig(t)
	inbox := r.scope("inbox")
	c := r.srv.CreateFolder("junkemail", "C")
	o := r.deliver("inbox", 1)
	r.srv.Move(o.ID, c)
	l := r.folders(r.s)
	if ev := r.evidence(r.s, o); ev[0].Parent != c || l.ClassOf(c) != providers.ClassExcluded || l.WellKnownOf(c) != "" {
		t.Fatalf("in C: %+v", ev[0])
	}
	for range 10 { // ten passes: still C
		if ev := r.evidence(r.open(), o); ev[0].Parent != c {
			t.Fatalf("a later pass: %+v", ev[0])
		}
	}
	// T184: deleted (to deleted items), restored into the inbox: one id.
	r.srv.Move(o.ID, "deleteditems")
	r.srv.Move(o.ID, "inbox")
	if ev := r.evidence(r.s, o); ev[0].Parent != inbox.Folder {
		t.Fatalf("restored: %+v", ev[0])
	}
	r.srv.Purge(o.ID)
	if ev := r.evidence(r.s, o); ev[0].Fact != providers.FactNotFound {
		t.Fatalf("deleted for good: %+v", ev[0])
	}

	// T178: a folder with a delta moved under deleted items.
	d := r.srv.CreateFolder("inbox", "D")
	in := r.deliver(d, 2)
	dh := r.head(folderScope(d))
	if err := r.srv.DeleteFolder(d); err != nil {
		t.Fatal(err)
	}
	r.srv.Purge(in.ID)
	added := r.deliver(d, 3)
	cs, _ := r.drain(r.s, folderScope(d), dh)
	if x := find(cs, in); len(x) != 1 || x[0].Kind != providers.ChangeRemoved {
		t.Fatalf("the purge under deleted items: %+v", cs)
	}
	if x := find(cs, added); len(x) != 1 || x[0].Kind != providers.ChangeChanged {
		t.Fatalf("an addition under deleted items: %+v", cs)
	}

	// T185: B made after the last discovery.
	before := r.folders(r.s)
	b := r.srv.CreateFolder("inbox", "B")
	if _, ok := folderOf(before, b); ok {
		t.Fatal("B listed before it was made")
	}
	m := r.deliver("inbox", 4)
	r.srv.Move(m.ID, b)
	if ev := r.evidence(r.s, m); ev[0].Parent != b || before.ClassOf(b) != providers.ClassUnknown {
		t.Fatalf("moved into B: %+v", ev[0])
	}
	r.srv.Purge(m.ID)
	round, bh := r.drain(r.s, folderScope(b), providers.Position{})
	if len(round) != 0 {
		t.Fatalf("B's first round: %+v", round)
	}
	// T192: B's position lost: B's reset; the inbox's position still reads.
	ih := r.head(inbox)
	r.srv.Respond(graphtest.OpDelta, 1, graphtest.Answer{Status: http.StatusBadRequest, Code: "syncStateNotFound"})
	if _, err := r.s.Live(bg, providers.LiveRequest{Scope: folderScope(b), From: bh}); !isFailure(err, providers.ErrReset) {
		t.Fatalf("B's position lost: %v", err)
	}
	if _, err := r.s.Live(bg, providers.LiveRequest{Scope: inbox, From: ih}); err != nil {
		t.Fatal(err)
	}
	if ev := r.evidence(r.s, m); ev[0].Fact != providers.FactNotFound {
		t.Fatalf("after B's round: %+v", ev[0])
	}
}

// T207 (the adapter's half): Capabilities are the compiled constants, true
// as the record assumes until T201; the translation does not depend on
// them, so the engine applies the fail-safe of each one switched off to
// facts read the same way.
func TestT207Capabilities(t *testing.T) {
	if !NotFoundIsEvidence || !WellKnownIsEvidence {
		t.Fatal("the compiled evidences are not the record's assumption")
	}
	srv := graphtest.New(t)
	on := New(srv.Transport())
	if c := on.Capabilities(); c != (providers.Capabilities{NotFoundIsEvidence: NotFoundIsEvidence, WellKnownIsEvidence: WellKnownIsEvidence}) {
		t.Fatalf("%+v", c)
	}
	off := New(srv.Transport())
	off.caps = providers.Capabilities{}
	o := providers.Occurrence{Kind: "outlook", ID: srv.Deliver("junkemail", at, []byte("m"))}
	gone := providers.Occurrence{Kind: "outlook", ID: srv.Deliver("inbox", at, []byte("m"))}
	srv.Purge(gone.ID)
	var got [2][]providers.Evidence
	for i, a := range []*Adapter{on, off} {
		s, err := a.Open(bg, srv.Credential(), &providerstest.Budget{})
		if err != nil {
			t.Fatal(err)
		}
		if got[i], err = s.Evidence(bg, srv.Scope(), []providers.Occurrence{o, gone}); err != nil {
			t.Fatal(err)
		}
	}
	if !reflect.DeepEqual(got[0], got[1]) || got[1][0].Parent != srv.WellKnownID("junkemail") || got[1][1].Fact != providers.FactNotFound {
		t.Fatalf("the translation depends on the capabilities: %+v", got)
	}
}

// Raw: the body in the buffer given, never past it or MaxMessageBytes,
// announced or streamed; what was read is cleared when it is too large; a
// body cut short is not a message.
func TestRawBounds(t *testing.T) {
	for _, chunked := range []bool{false, true} {
		r := newRig(t)
		r.srv.SetChunkedValue(chunked)
		raw := bytes.Repeat([]byte("x"), 1000)
		o := r.occ(r.srv.Deliver("inbox", at, raw))
		buf := make([]byte, 1000)
		got, err := r.s.Raw(bg, o, buf)
		if err != nil || !bytes.Equal(got.Body, raw) || &got.Body[0] != &buf[0] || cap(got.Body) != 1000 || got.Class != providers.ClassUnknown {
			t.Fatalf("chunked %v: %v", chunked, err)
		}
		small := make([]byte, 999)
		if _, err := r.s.Raw(bg, o, small); !isFailure(err, providers.ErrTooLarge) {
			t.Fatalf("chunked %v, a buffer too small: %v", chunked, err)
		}
		if chunked && bytes.Count(small, []byte("x")) != 0 {
			t.Fatal("what was read was kept")
		}
	}
	r := newRig(t)
	if _, err := r.s.Raw(bg, r.occ("AAMkImm000001="), nil); !isFailure(err, providers.ErrInvalid) || r.srv.Requests() != 0 {
		t.Fatalf("no room: %v", err)
	}
	// A body past MaxMessageBytes, announced: refused before it is read.
	big := r.occ(r.srv.Deliver("inbox", at, make([]byte, providers.MaxMessageBytes+1)))
	if _, err := r.s.Raw(bg, big, make([]byte, providers.MaxMessageBytes+1)); !isFailure(err, providers.ErrTooLarge) {
		t.Fatalf("past MaxMessageBytes: %v", err)
	}
	// A body exactly MaxMessageBytes fits.
	exact := r.occ(r.srv.Deliver("inbox", at, make([]byte, providers.MaxMessageBytes)))
	if got, err := r.s.Raw(bg, exact, make([]byte, providers.MaxMessageBytes+1)); err != nil || len(got.Body) != providers.MaxMessageBytes {
		t.Fatalf("exactly MaxMessageBytes: %v", err)
	}
}
