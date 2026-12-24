package graph

import (
	"bytes"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/graph/graphtest"
	"github.com/permaily-org/permaily/internal/providers/providerstest"
)

// T30 (the adapter's half): a move between included folders keeps the
// immutable id: the old folder's delta removes it, the new one's lists it,
// in either order of reading and across two polls, and its evidence names
// the new folder; a move to junk: its evidence names junk itself.
func TestT30MovesKeepTheImmutableID(t *testing.T) {
	for _, order := range []string{"inbox first", "archive first"} {
		t.Run(order, func(t *testing.T) {
			r := newRig(t)
			inbox, archive := r.scope("inbox"), r.scope("archive")
			o := r.deliver("inbox", 1)
			inHead, arHead := r.head(inbox), r.head(archive)
			r.srv.Move(o.ID, "archive")
			s := r.open() // the next poll
			read := func(sc providers.Scope, h providers.Position) []providers.Change {
				cs, _ := r.drain(s, sc, h)
				return find(cs, o)
			}
			var fromInbox, fromArchive []providers.Change
			if order == "inbox first" {
				fromInbox, fromArchive = read(inbox, inHead), read(archive, arHead)
			} else {
				fromArchive, fromInbox = read(archive, arHead), read(inbox, inHead)
			}
			if len(fromInbox) != 1 || fromInbox[0].Kind != providers.ChangeRemoved {
				t.Fatalf("the inbox's delta: %+v", fromInbox)
			}
			if len(fromArchive) != 1 || fromArchive[0].Kind != providers.ChangeChanged || fromArchive[0].Parent != archive.Folder {
				t.Fatalf("the archive's delta: %+v", fromArchive)
			}
			l := r.folders(s)
			if ev := r.evidence(s, o); ev[0].Fact != providers.FactPresent || l.ClassOf(ev[0].Parent) != providers.ClassIncluded {
				t.Fatalf("evidence after the move: %+v", ev[0])
			}
			r.srv.Move(o.ID, "junkemail")
			l = r.folders(s)
			if ev := r.evidence(s, o); ev[0].Fact != providers.FactPresent || l.WellKnownOf(ev[0].Parent) != "junkemail" {
				t.Fatalf("evidence after junk: %+v", ev[0])
			}
		})
	}
}

// T32: syncStateNotFound under any status, resyncRequired, and a 410 with
// any code are a reset of that folder; the other folders' positions still
// read.
func TestT32ResetsAreThatFoldersOnly(t *testing.T) {
	answers := []graphtest.Answer{
		{Status: http.StatusBadRequest, Code: "syncStateNotFound"},
		{Status: http.StatusNotFound, Code: "syncStateNotFound"},
		{Status: http.StatusGone, Code: "resyncRequired"},
		{Status: http.StatusGone},
		{Status: http.StatusBadRequest, Code: "resyncRequired"},
	}
	for _, a := range answers {
		r := newRig(t)
		inbox, archive := r.scope("inbox"), r.scope("archive")
		inHead, arHead := r.head(inbox), r.head(archive)
		r.srv.Respond(graphtest.OpDelta, 1, a)
		if _, err := r.s.Live(bg, providers.LiveRequest{Scope: inbox, From: inHead}); !isFailure(err, providers.ErrReset) {
			t.Fatalf("%d %s: %v", a.Status, a.Code, err)
		}
		if _, err := r.s.Live(bg, providers.LiveRequest{Scope: archive, From: arHead}); err != nil {
			t.Fatalf("the archive after the inbox's reset: %v", err)
		}
	}
	// The played server's own: a lost position, and a reset.
	r := newRig(t)
	inbox := r.scope("inbox")
	h := r.head(inbox)
	r.srv.ResetSync()
	if _, err := r.s.Live(bg, providers.LiveRequest{Scope: inbox, From: h}); !isFailure(err, providers.ErrReset) {
		t.Fatalf("410: %v", err)
	}
	// A folder gone is not a reset: ErrNotFound.
	gone := r.srv.CreateFolder("inbox", "G")
	if _, err := r.s.Live(bg, providers.LiveRequest{Scope: folderScope("AQMk-nothing==")}); !isFailure(err, providers.ErrNotFound) {
		t.Fatalf("a folder gone: %v", err)
	}
	_ = gone
}

// T80 and T143 (the adapter's half): a message delivered before the first
// round is in it as added, with its provider date as given (a backdated one
// too); one delivered during the round, after its first page, is in the
// round's rest or in the next delta, never lost, with its date; the round
// runs to its deltaLink whatever the dates.
func TestT80T143DuringTheFirstRound(t *testing.T) {
	r := newRig(t)
	inbox := r.scope("inbox")
	old := at.AddDate(-1, 0, 0)
	backdated := r.occ(r.srv.Deliver("inbox", old, providerstest.Message(0)))
	for i := range 150 {
		r.srv.Deliver("inbox", at.Add(-time.Duration(i)*time.Minute), providerstest.Message(i+1))
	}
	first, err := r.s.Live(bg, providers.LiveRequest{Scope: inbox})
	if err != nil || first.Done || len(first.Units[0].Changes) != providers.GraphPageSize || first.Units[0].ID != "" {
		t.Fatalf("the round's first page: %v", err)
	}
	arriving := r.occ(r.srv.Deliver("inbox", at.Add(time.Hour), providerstest.Message(999)))
	// The round's rest, read as the engine reads a round: Enumerate from
	// its continuation, every item added.
	all := slices.Clone(first.Units[0].Changes)
	p := first.Next
	var head providers.Position
	for {
		page, err := r.s.Enumerate(bg, providers.EnumerateRequest{Scope: inbox, From: p})
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, page.Units[0].Changes...)
		if page.Done {
			head = page.Head
			break
		}
		p = page.Next
	}
	if c := find(all, backdated); len(c) != 1 || c[0].Kind != providers.ChangeAdded || !c[0].Date.Equal(old) {
		t.Fatalf("the backdated message: %+v", c)
	}
	live, _ := r.drain(r.s, inbox, head)
	got := append(find(all, arriving), find(live, arriving)...)
	if len(got) == 0 || got[0].Kind == providers.ChangeRemoved || !got[0].Date.Equal(at.Add(time.Hour)) {
		t.Fatalf("the message that arrived during the round: %+v", got)
	}
	if len(all) < 151 {
		t.Fatalf("the round listed %d", len(all))
	}
}

// T92: a folder of 6,000 messages is read whole by the unfiltered round, in
// pages of 100, every message once.
func TestT92SixThousandMessages(t *testing.T) {
	r := newRig(t)
	inbox := r.scope("inbox")
	for i := range 6000 {
		r.srv.Deliver("inbox", at.Add(-time.Duration(i)*time.Second), []byte("m"))
	}
	var all []providers.Change
	p := providers.Position{}
	pages := 0
	for {
		page, err := r.s.Enumerate(bg, providers.EnumerateRequest{Scope: inbox, From: p, Limit: 1})
		if err != nil {
			t.Fatal(err)
		}
		pages++
		all = append(all, page.Units[0].Changes...)
		if page.Done {
			break
		}
		p = page.Next
	}
	seen := map[string]bool{}
	for _, c := range all {
		if c.Kind != providers.ChangeAdded || seen[c.Occurrence.ID] {
			t.Fatalf("a change: %+v", c)
		}
		seen[c.Occurrence.ID] = true
	}
	if len(seen) != 6000 || pages != 60 {
		t.Fatalf("%d messages in %d pages", len(seen), pages)
	}
	for _, q := range r.srv.Log() {
		if q.Op == graphtest.OpDelta && (strings.Contains(strings.ToLower(q.RawQuery), "filter") || !slices.Contains(q.Prefer, "odata.maxpagesize=100")) {
			t.Fatalf("a delta request: %+v", q)
		}
	}
}

// T135, T136, T156, T170, T179 (the adapter's half): a unit is named by the
// continuation it was read from, and read again from it gives the same
// bytes, so the engine's digest binds its progress; a page of 100 items is
// one unit; each call is exactly one request, charged before it is sent,
// with nothing retried inside the adapter.
func TestUnitsReplayAndCosts(t *testing.T) {
	r := newRig(t)
	inbox := r.scope("inbox")
	for i := range 250 {
		r.srv.Deliver("inbox", at.Add(-time.Duration(i)*time.Second), providerstest.Message(i))
	}
	first, err := r.s.Live(bg, providers.LiveRequest{Scope: inbox})
	if err != nil {
		t.Fatal(err)
	}
	again, err := r.s.Live(bg, providers.LiveRequest{Scope: inbox})
	if err != nil || !bytes.Equal(first.Units[0].Canonical(), again.Units[0].Canonical()) {
		t.Fatalf("a round's first page read twice differs: %v", err)
	}
	second, err := r.s.Live(bg, providers.LiveRequest{Scope: inbox, From: first.Next})
	if err != nil || second.Units[0].ID != first.Next.Link || len(second.Units[0].Changes) != providers.GraphPageSize {
		t.Fatalf("the second page: %v", err)
	}
	s2 := r.open() // the replay, in the next step
	replay, err := s2.Live(bg, providers.LiveRequest{Scope: inbox, From: first.Next})
	if err != nil || !bytes.Equal(replay.Units[0].Canonical(), second.Units[0].Canonical()) {
		t.Fatalf("the page replayed under its continuation differs: %v", err)
	}

	// One request each, charged first.
	o := r.occ(first.Units[0].Changes[0].Occurrence.ID)
	type call struct {
		name string
		op   string
		n    int
		do   func() error
	}
	calls := []call{
		{"live", graphtest.OpDelta, 1, func() error {
			_, err := r.s.Live(bg, providers.LiveRequest{Scope: inbox, From: first.Next})
			return err
		}},
		{"enumerate", graphtest.OpDelta, 1, func() error {
			_, err := r.s.Enumerate(bg, providers.EnumerateRequest{Scope: inbox})
			return err
		}},
		{"raw", graphtest.OpValue, 1, func() error { _, err := r.s.Raw(bg, o, make([]byte, 1<<16)); return err }},
		{"evidence of three", graphtest.OpMessage, 3, func() error { _, err := r.s.Evidence(bg, inbox, []providers.Occurrence{o, o, o}); return err }},
		{"baseline", graphtest.OpDelta, 0, func() error { _, err := r.s.Baseline(bg, inbox); return err }},
	}
	for _, c := range calls {
		before, charges, ops := r.srv.Requests(), r.b.Count(), r.srv.Count(c.op)
		if err := c.do(); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if sent := r.srv.Requests() - before; sent != c.n || r.srv.Count(c.op)-ops != c.n || r.b.Count()-charges != c.n {
			t.Fatalf("%s: %d requests, %d charges, want %d", c.name, sent, r.b.Count()-charges, c.n)
		}
	}
	// A transient answer is not retried inside the adapter.
	for _, a := range []graphtest.Answer{{Status: http.StatusTooManyRequests}, {Status: http.StatusInternalServerError}} {
		before := r.srv.Requests()
		r.srv.Respond(graphtest.OpValue, 1, a)
		if _, err := r.s.Raw(bg, o, make([]byte, 1<<16)); err == nil || r.srv.Requests()-before != 1 {
			t.Fatalf("%d: %v after %d requests", a.Status, err, r.srv.Requests()-before)
		}
	}
}

// T189 and T179 (the adapter's half): discovery of a root page and three
// parents with childFolders costs D = 4 requests besides the nine lookups,
// so with the delta page F = 10 + D; every request is charged.
func TestT189DiscoveryCost(t *testing.T) {
	r := newRig(t)
	inbox := r.scope("inbox")
	for _, p := range []string{"inbox", "archive"} {
		r.srv.CreateFolder(p, "child")
	}
	r.srv.CreateFolder(r.srv.CreateFolder("archive", "parent"), "grandchild")
	before, charges := r.srv.Requests(), r.b.Count()
	r.folders(r.s)
	if _, err := r.s.Live(bg, providers.LiveRequest{Scope: inbox}); err != nil {
		t.Fatal(err)
	}
	const d = 4 // the root's page; inbox, archive and archive/parent's childFolders
	if sent := r.srv.Requests() - before; sent != 10+d || r.b.Count()-charges != sent {
		t.Fatalf("F = %d requests, %d charges; want %d", sent, r.b.Count()-charges, 10+d)
	}
	if r.srv.Count(graphtest.OpChildFolders) != 3 || r.srv.Count(graphtest.OpFolders) != 1 {
		t.Fatalf("listings: %d root, %d childFolders", r.srv.Count(graphtest.OpFolders), r.srv.Count(graphtest.OpChildFolders))
	}
}

// T157 (the adapter's half): a delta read again after a later change gives
// other bytes, and read again unchanged the same; a message deleted for good
// answers ErrNotFound at its fetch; a 429, a 5xx and a timeout are not
// ErrNotFound.
func TestT157ReplaysAndOutcomes(t *testing.T) {
	r := newRig(t)
	inbox := r.scope("inbox")
	o := r.deliver("inbox", 1)
	h := r.head(inbox)
	r.srv.MarkRead(o.ID)
	a, err := r.s.Live(bg, providers.LiveRequest{Scope: inbox, From: h})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := r.s.Live(bg, providers.LiveRequest{Scope: inbox, From: h})
	if !bytes.Equal(a.Units[0].Canonical(), b.Units[0].Canonical()) {
		t.Fatal("the same delta read twice differs")
	}
	r.srv.Deliver("inbox", at, providerstest.Message(2))
	c, _ := r.s.Live(bg, providers.LiveRequest{Scope: inbox, From: h})
	if bytes.Equal(a.Units[0].Canonical(), c.Units[0].Canonical()) || c.Units[0].ID != a.Units[0].ID {
		t.Fatal("a later change read under the same continuation gives the same bytes")
	}

	r.srv.Purge(o.ID)
	if _, err := r.s.Raw(bg, o, make([]byte, 1<<16)); !isFailure(err, providers.ErrNotFound) {
		t.Fatalf("a message deleted for good: %v", err)
	}
	p := r.deliver("inbox", 3)
	for _, tc := range []struct {
		a    graphtest.Answer
		want error
	}{
		{graphtest.Answer{Status: http.StatusTooManyRequests, Code: "TooManyRequests", RetryAfter: "7"}, providers.ErrThrottled},
		{graphtest.Answer{Status: http.StatusServiceUnavailable, RetryAfter: "Wed, 21 Oct 2099 07:28:00 GMT"}, providers.ErrThrottled},
		{graphtest.Answer{Status: http.StatusGatewayTimeout}, providers.ErrThrottled},
		{graphtest.Answer{Status: http.StatusInternalServerError}, providers.ErrUnavailable},
		{graphtest.Answer{Status: http.StatusNotFound, Code: "MailboxNotEnabledForRESTAPI"}, providers.ErrUnavailable},
		{graphtest.Answer{Status: http.StatusForbidden, Code: "ErrorQuotaExceeded"}, providers.ErrUnavailable},
		{graphtest.Answer{Status: http.StatusForbidden, Code: "Forbidden"}, providers.ErrForbidden},
		{graphtest.Answer{Status: http.StatusUnauthorized}, providers.ErrUnauthorized},
	} {
		r.srv.Respond(graphtest.OpValue, 1, tc.a)
		_, err := r.s.Raw(bg, p, make([]byte, 1<<16))
		if !isFailure(err, tc.want) || isFailure(err, providers.ErrNotFound) {
			t.Fatalf("%d %s: %v", tc.a.Status, tc.a.Code, err)
		}
		noSecrets(t, err)
	}
	r.srv.Respond(graphtest.OpValue, 1, graphtest.Answer{Status: http.StatusTooManyRequests, RetryAfter: "7"})
	_, err = r.s.Raw(bg, p, make([]byte, 1<<16))
	var f *providers.Failure
	if !asFailure(err, &f) || f.RetryAfter != 7*time.Second {
		t.Fatalf("Retry-After as given: %v", err)
	}
}

// Delta's answers of the wrong shape or past a bound are refused, whole.
func TestDeltaBounds(t *testing.T) {
	long := strings.Repeat("A", providers.MaxIDBytes+1)
	items := make([]string, providers.GraphPageSize+1)
	for i := range items {
		items[i] = fmt.Sprintf(`{"id":"m%d"}`, i)
	}
	link := `"@odata.deltaLink":"https://graph.microsoft.com/v1.0/me/mailFolders/AQMk-inbox==/messages/delta?$deltatoken=x"`
	cases := []struct {
		body string
		want error
	}{
		{`{"value":[],` + link + `,"pad":"` + strings.Repeat("x", providers.MaxPageBytes) + `"}`, providers.ErrPageTooLarge},
		{`{"value":[` + strings.Join(items, ",") + `],` + link + `}`, providers.ErrBounds},
		{`{"value":[{"id":"` + long + `"}],` + link + `}`, providers.ErrBounds},
		{`{"value":[{"id":"a/b"}],` + link + `}`, providers.ErrBounds},
		{`{"value":[{"id":"ok","parentFolderId":"a b"}],` + link + `}`, providers.ErrBounds},
		{`{"value":[]}`, providers.ErrInvalid},
		{`{"value":[],` + link + `,"@odata.nextLink":"https://graph.microsoft.com/v1.0/me/mailFolders/AQMk-inbox==/messages/delta?$skiptoken=y"}`, providers.ErrInvalid},
		{`{"value":null,` + link + `}`, providers.ErrInvalid},
		{`{"value":[}`, providers.ErrInvalid},
		{`{"value":[],"@odata.deltaLink":"https://graph.microsoft.com/v1.0/me/mailFolders/AQMk-archive==/messages/delta?$deltatoken=x"}`, providers.ErrContinuationRefused},
		{`{"value":[],"@odata.nextLink":"https://graph.microsoft.com/v1.0/me/mailFolders/AQMk-inbox==/messages/delta?$skiptoken=x&$top=5"}`, providers.ErrContinuationRefused},
	}
	for i, c := range cases {
		r := newRig(t)
		r.srv.Respond(graphtest.OpDelta, 1, graphtest.Answer{Status: http.StatusOK, Body: []byte(c.body)})
		p, err := r.s.Live(bg, providers.LiveRequest{Scope: r.scope("inbox")})
		if !isFailure(err, c.want) || len(p.Units) != 0 {
			t.Fatalf("case %d: %v", i, err)
		}
		noSecrets(t, err)
	}
	// What is kept: dates unreadable are zero, removals carry no parent.
	r := newRig(t)
	r.srv.Respond(graphtest.OpDelta, 1, graphtest.Answer{Status: http.StatusOK, Body: []byte(
		`{"value":[{"id":"m1","receivedDateTime":"yesterday","parentFolderId":"AQMk-inbox=="},{"id":"m2","parentFolderId":"p","@removed":{"reason":"deleted"}},{"id":"m3","@removed":null}],` + link + `}`)})
	p, err := r.s.Live(bg, providers.LiveRequest{Scope: r.scope("inbox")})
	if err != nil {
		t.Fatal(err)
	}
	cs := p.Units[0].Changes
	if !cs[0].Date.IsZero() || cs[0].Kind != providers.ChangeAdded || cs[1].Kind != providers.ChangeRemoved || cs[1].Parent != "" || cs[2].Kind != providers.ChangeAdded {
		t.Fatalf("%+v", cs)
	}
}
