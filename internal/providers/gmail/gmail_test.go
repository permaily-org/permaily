package gmail_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/gmail"
	"github.com/permaily-org/permaily/internal/providers/gmail/gmailtest"
	"github.com/permaily-org/permaily/internal/providers/providerstest"
)

var (
	ctx   = context.Background()
	at    = time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	scope = providers.Scope{Kind: contracts.MailboxGmail}
)

func credential(token string) providers.Credential {
	return providers.Credential{Kind: contracts.MailboxGmail, AccessToken: providers.NewSecret(token)}
}

func TestContract(t *testing.T) {
	providerstest.Contract(t, providerstest.Harness{Kind: contracts.MailboxGmail, New: func(tb testing.TB) (providers.Adapter, providers.Credential, providerstest.Mailbox) {
		s := gmailtest.New(tb)
		a, err := gmail.New(s.Transport().Bearer)
		if err != nil {
			tb.Fatal(err)
		}
		return a, credential(gmailtest.AccessToken), s
	}})
}

// world is a played mailbox and a session reading it.
type world struct {
	s      *gmailtest.Server
	src    providers.Source
	budget *providerstest.Budget
}

func newWorld(t *testing.T, opts ...func(*gmailtest.Options)) *world {
	t.Helper()
	s := gmailtest.New(t)
	for _, o := range opts {
		s.Configure(o)
	}
	return &world{s: s, src: open(t, s.Transport().Bearer), budget: lastBudget}
}

var lastBudget *providerstest.Budget

func open(t *testing.T, bearer gmail.Bearer) providers.Source {
	t.Helper()
	a, err := gmail.New(bearer)
	if err != nil {
		t.Fatal(err)
	}
	lastBudget = &providerstest.Budget{}
	src, err := a.Open(ctx, credential(gmailtest.AccessToken), lastBudget)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = src.Close() })
	return src
}

func (w *world) baseline(t *testing.T) providers.Position {
	t.Helper()
	p, err := w.src.Baseline(ctx, scope)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// live reads the stream from p to its head, answering every unit and the
// head.
func (w *world) live(t *testing.T, p providers.Position, limit int) ([]providers.Unit, providers.Position) {
	t.Helper()
	var units []providers.Unit
	for range 1000 {
		page, err := w.src.Live(ctx, providers.LiveRequest{Scope: scope, From: p, Limit: limit})
		if err != nil {
			t.Fatal(err)
		}
		units = append(units, page.Units...)
		if page.Done {
			return units, page.Head
		}
		p = page.Next
	}
	t.Fatal("never reached the head")
	return nil, p
}

func changesOf(units []providers.Unit) []providers.Change {
	var cs []providers.Change
	for _, u := range units {
		cs = append(cs, u.Changes...)
	}
	return cs
}

func (w *world) evidence(t *testing.T, os ...providers.Occurrence) []providers.Evidence {
	t.Helper()
	ev, err := w.src.Evidence(ctx, scope, os)
	if err != nil || len(ev) != len(os) {
		t.Fatalf("evidence: %+v %v", ev, err)
	}
	return ev
}

func buffer() []byte { return make([]byte, providers.MaxMessageBytes+1) }

// T27's translation: added, moved to spam, to trash, archived, deleted and
// restored from trash read as the changes and evidence the engine decides
// stored, deleted, deleted, kept, deleted, a new copy from.
func TestT27HistoryOfEachMoveTranslates(t *testing.T) {
	for _, labelled := range []bool{false, true} {
		t.Run(fmt.Sprintf("history labels %v", labelled), func(t *testing.T) {
			w := newWorld(t, func(o *gmailtest.Options) { o.HistoryLabels = labelled })
			base := w.baseline(t)
			added := w.s.Add(t, providerstest.Message(1), at)
			spam := w.s.Add(t, providerstest.Message(2), at)
			trash := w.s.Add(t, providerstest.Message(3), at)
			archived := w.s.Add(t, providerstest.Message(4), at)
			deleted := w.s.Add(t, providerstest.Message(5), at)
			restored := w.s.Add(t, providerstest.Message(6), at)
			w.s.Exclude(t, spam)
			w.s.Relabel(trash, []string{"TRASH"}, []string{"INBOX"})
			w.s.Relabel(archived, nil, []string{"INBOX"})
			w.s.Delete(t, deleted)
			w.s.Relabel(restored, []string{"TRASH"}, []string{"INBOX"})
			w.s.Relabel(restored, []string{"INBOX"}, []string{"TRASH"})

			units, _ := w.live(t, base, providers.GmailHistoryMax)
			if len(units) != 12 {
				t.Fatalf("%d units, one a record: %+v", len(units), units)
			}
			kinds := map[string][]providers.ChangeKind{}
			classes := map[string][]providers.Class{}
			for _, c := range changesOf(units) {
				kinds[c.Occurrence.ID] = append(kinds[c.Occurrence.ID], c.Kind)
				classes[c.Occurrence.ID] = append(classes[c.Occurrence.ID], c.Class)
			}
			want := map[providers.Occurrence][]providers.ChangeKind{
				added:    {providers.ChangeAdded},
				spam:     {providers.ChangeAdded, providers.ChangeChanged, providers.ChangeChanged},
				trash:    {providers.ChangeAdded, providers.ChangeChanged, providers.ChangeChanged},
				archived: {providers.ChangeAdded, providers.ChangeChanged},
				deleted:  {providers.ChangeAdded, providers.ChangeRemoved},
				restored: {providers.ChangeAdded, providers.ChangeChanged, providers.ChangeChanged, providers.ChangeChanged, providers.ChangeChanged},
			}
			for o, k := range want {
				if !slices.Equal(kinds[o.ID], k) {
					t.Fatalf("%s: kinds %v, want %v", o.ID, kinds[o.ID], k)
				}
			}
			if !labelled {
				// Documented: entries carry only id and threadId. A label added
				// that excludes alone says excluded; anything else is unknown.
				if got := classes[spam.ID]; got[1] != providers.ClassExcluded || got[2] != providers.ClassUnknown {
					t.Fatalf("spam's classes: %v", got)
				}
				if got := classes[added.ID]; got[0] != providers.ClassUnknown {
					t.Fatalf("an added message without labels: %v", got)
				}
			} else if got := classes[spam.ID]; got[0] != providers.ClassExcluded {
				// The played labels are the message's now: SPAM.
				t.Fatalf("spam's classes with labels: %v", got)
			}

			ev := w.evidence(t, added, spam, trash, archived, deleted, restored)
			type fact struct {
				f providers.Fact
				c providers.Class
			}
			wantEv := []fact{
				{providers.FactPresent, providers.ClassIncluded},
				{providers.FactPresent, providers.ClassExcluded},
				{providers.FactPresent, providers.ClassExcluded},
				{providers.FactPresent, providers.ClassIncluded},
				{providers.FactNotFound, providers.ClassUnknown},
				{providers.FactPresent, providers.ClassIncluded},
			}
			for i, e := range ev {
				if (fact{e.Fact, e.Class}) != wantEv[i] {
					t.Fatalf("evidence %d: %+v", i, e)
				}
			}
			if ev[4].Proof != providers.ProofNotFound {
				t.Fatalf("a deleted message's proof: %+v", ev[4])
			}
			got, err := w.src.Raw(ctx, restored, buffer())
			if err != nil || !bytes.Equal(got.Body, providerstest.Message(6)) || got.Class != providers.ClassIncluded {
				t.Fatalf("the restored message's raw: %+v %v", got.Class, err)
			}
		})
	}
}

// T28: Gmail's precedence, through the adapter's Raw and Evidence.
func TestT28GmailsPrecedenceThroughTheAdapter(t *testing.T) {
	w := newWorld(t)
	cases := []struct {
		labels []string
		want   providers.Class
	}{
		{[]string{"SENT"}, providers.ClassExcluded},
		{[]string{"SENT", "INBOX"}, providers.ClassIncluded},
		{[]string{"DRAFT"}, providers.ClassExcluded},
		{[]string{"CHAT"}, providers.ClassExcluded},
		{[]string{"Label_7", "SPAM"}, providers.ClassExcluded},
		{[]string{"TRASH", "INBOX"}, providers.ClassExcluded},
		{[]string{"Label_7"}, providers.ClassIncluded},
		{[]string{"CATEGORY_SOCIAL", "UNREAD"}, providers.ClassIncluded},
		{[]string{"IMPORTANT", "STARRED"}, providers.ClassIncluded},
	}
	for i, c := range cases {
		o := w.s.AddLabelled(providerstest.Message(i), at, c.labels...)
		got, err := w.src.Raw(ctx, o, buffer())
		if err != nil || got.Class != c.want || !slices.Equal(got.Labels, c.labels) {
			t.Fatalf("%v: raw %v %v %v", c.labels, got.Class, got.Labels, err)
		}
		if e := w.evidence(t, o)[0]; e.Fact != providers.FactPresent || e.Class != c.want || !slices.Equal(e.Labels, c.labels) {
			t.Fatalf("%v: evidence %+v", c.labels, e)
		}
	}
}

// C3: a message with no label at all is unknown while the answer leaves its
// labelIds out, and included once it answers [] (absentLabelsAreNone).
func TestC3AMessageWithoutLabelsIsUnknownUntilConfirmed(t *testing.T) {
	for _, empty := range []bool{false, true} {
		w := newWorld(t, func(o *gmailtest.Options) { o.EmptyLabels = empty })
		o := w.s.AddLabelled(providerstest.Message(1), at, "INBOX")
		w.s.Relabel(o, nil, []string{"INBOX"})
		want := providers.ClassUnknown
		if empty {
			want = providers.ClassIncluded
		}
		got, err := w.src.Raw(ctx, o, buffer())
		if err != nil || got.Class != want {
			t.Fatalf("empty %v: raw %v %v", empty, got.Class, err)
		}
		if e := w.evidence(t, o)[0]; e.Fact != providers.FactPresent || e.Class != want {
			t.Fatalf("empty %v: evidence %+v", empty, e)
		}
	}
}

// T29's translation: a 404 on the history position is a reset; a new
// baseline reads the stream from now, and the enumeration lists what is
// held and what arrived meanwhile, each checked by its own evidence.
func TestT29ALostHistoryPositionIsAReset(t *testing.T) {
	w := newWorld(t)
	held := w.s.Add(t, providerstest.Message(1), at)
	base := w.baseline(t)
	gone := w.s.Add(t, providerstest.Message(2), at)
	w.s.Delete(t, gone)
	w.s.LosePosition(t)
	between := w.s.Add(t, providerstest.Message(3), at)
	if _, err := w.src.Live(ctx, providers.LiveRequest{Scope: scope, From: base, Limit: 10}); !errors.Is(err, providers.ErrReset) {
		t.Fatalf("a lost position: %v", err)
	}
	// Any 404 of history.list is the reset, whatever its body.
	w.s.Configure(func(o *gmailtest.Options) {
		o.Hook = func(*http.Request) *gmailtest.Answer {
			return &gmailtest.Answer{Status: http.StatusNotFound, Header: http.Header{"Content-Type": {"text/html"}}, Body: []byte("<html>")}
		}
	})
	if _, err := w.src.Live(ctx, providers.LiveRequest{Scope: scope, From: base, Limit: 10}); !errors.Is(err, providers.ErrReset) {
		t.Fatalf("a 404 of another body: %v", err)
	}
	w.s.Configure(func(o *gmailtest.Options) { o.Hook = nil })
	fresh := w.baseline(t)
	if fresh.HistoryID <= base.HistoryID {
		t.Fatalf("the new baseline %d is not after %d", fresh.HistoryID, base.HistoryID)
	}
	after := w.s.Add(t, providerstest.Message(4), at)
	units, _ := w.live(t, fresh, providers.GmailHistoryMax)
	if cs := changesOf(units); len(cs) != 1 || cs[0].Occurrence != after {
		t.Fatalf("the live stream from the new baseline: %+v", cs)
	}
	page, err := w.src.Enumerate(ctx, providers.EnumerateRequest{Scope: scope, After: at.Add(-24 * time.Hour), Limit: providers.GmailHistoryMax})
	if err != nil || !page.Done {
		t.Fatal(page, err)
	}
	listed := map[providers.Occurrence]bool{}
	for _, c := range changesOf(page.Units) {
		listed[c.Occurrence] = true
	}
	if !listed[held] || !listed[between] || listed[gone] {
		t.Fatalf("the enumeration: %v", listed)
	}
	ev := w.evidence(t, held, gone)
	if ev[0].Fact != providers.FactPresent || ev[1].Fact != providers.FactNotFound {
		t.Fatalf("the reconciliation's evidence: %+v", ev)
	}
}

// T80's translation: with a baseline read at connecting, a message that
// arrives before the first poll is in the live stream, added.
func TestT80MailBeforeTheFirstPollIsInTheLiveStream(t *testing.T) {
	w := newWorld(t)
	base := w.baseline(t) // the trip's getProfile, sealed in the record
	o := w.s.Add(t, providerstest.Message(1), at)
	units, _ := w.live(t, base, providers.GmailHistoryMax)
	cs := changesOf(units)
	if len(cs) != 1 || cs[0].Occurrence != o || cs[0].Kind != providers.ChangeAdded {
		t.Fatalf("the first poll: %+v", cs)
	}
	got, err := w.src.Raw(ctx, o, buffer())
	if err != nil || got.HistoryID <= base.HistoryID {
		t.Fatalf("its history id %d against the baseline %d: %v", got.HistoryID, base.HistoryID, err)
	}
}

// T91's translation: one unit a record, its id the record's; a cursor at a
// record's id reads only what follows it; paging and a stream that grows
// while it is read still reach the head.
func TestT91TheCursorMovesRecordByRecord(t *testing.T) {
	w := newWorld(t)
	base := w.baseline(t)
	for i := range 5 {
		w.s.Add(t, providerstest.Message(i), at)
	}
	page, err := w.src.Live(ctx, providers.LiveRequest{Scope: scope, From: base, Limit: 2})
	if err != nil || len(page.Units) != 2 || page.Done || page.Next.PageToken == "" || page.Next.HistoryID != base.HistoryID {
		t.Fatalf("the first page: %+v %v", page, err)
	}
	// A cut after the first record: the cursor at its id.
	cursor := providers.Position{HistoryID: parse(t, page.Units[0].ID)}
	units, _ := w.live(t, cursor, providers.GmailHistoryMax)
	if len(units) != 4 || units[0].ID != page.Units[1].ID {
		t.Fatalf("from the first record: %+v", units)
	}
	prev := cursor.HistoryID
	for _, u := range units {
		if id := parse(t, u.ID); id <= prev {
			t.Fatalf("records out of order: %d after %d", id, prev)
		} else {
			prev = id
		}
	}
	// The stream grows faster than one page a step.
	p := base
	seen := 0
	for step := 0; ; step++ {
		w.s.Add(t, providerstest.Message(100+step), at)
		w.s.Add(t, providerstest.Message(200+step), at)
		page, err := w.src.Live(ctx, providers.LiveRequest{Scope: scope, From: p, Limit: 1})
		if err != nil {
			t.Fatal(err)
		}
		seen += len(page.Units)
		if page.Done {
			p = page.Head
			break
		}
		if step > 100 {
			t.Fatal("a page token's listing never ended")
		}
		p = page.Next
	}
	rest, head := w.live(t, p, providers.GmailHistoryMax)
	if seen+len(rest) < 5 || head.HistoryID != w.s.Head() {
		t.Fatalf("the head: %d units, %d at %d, server %d", seen, len(rest), head.HistoryID, w.s.Head())
	}
}

func parse(t *testing.T, v string) uint64 {
	t.Helper()
	var n uint64
	if _, err := fmt.Sscan(v, &n); err != nil {
		t.Fatal(err)
	}
	return n
}

// T94's translation: a message answer without internalDate or sizeEstimate
// gives an unknown date, not 1970; the bytes bound holds whatever the
// estimate says.
func TestT94AMissingDateIsUnknownAndTheBytesBoundHolds(t *testing.T) {
	w := newWorld(t, func(o *gmailtest.Options) { o.OmitInternalDate, o.OmitSizeEstimate = true, true })
	o := w.s.Add(t, providerstest.Message(1), at)
	got, err := w.src.Raw(ctx, o, buffer())
	if err != nil || !got.Date.IsZero() {
		t.Fatalf("no internalDate: %v %v", got.Date, err)
	}
	if e := w.evidence(t, o)[0]; e.Fact != providers.FactPresent {
		t.Fatalf("metadata without its estimate: %+v", e)
	}
	w.s.Configure(func(o *gmailtest.Options) { o.OmitInternalDate = false })
	epoch := w.s.Add(t, providerstest.Message(2), time.UnixMilli(0))
	if got, err := w.src.Raw(ctx, epoch, buffer()); err != nil || got.Date.IsZero() || got.Date.UnixMilli() != 0 {
		t.Fatalf("an internalDate of 0 is a date: %v %v", got.Date, err)
	}
	// The estimate says small; the body passes the bound.
	big := bytes.Repeat([]byte("a"), providers.MaxMessageBytes+1)
	large := w.s.Add(t, big, at)
	buf := buffer()
	if _, err := w.src.Raw(ctx, large, buf); !errors.Is(err, providers.ErrTooLarge) {
		t.Fatalf("25 MiB and one byte: %v", err)
	}
	if bytes.IndexByte(buf, 'a') >= 0 {
		t.Fatal("what was read past the bound is kept in the buffer")
	}
	exact := w.s.Add(t, big[:providers.MaxMessageBytes], at)
	if got, err := w.src.Raw(ctx, exact, buf); err != nil || len(got.Body) != providers.MaxMessageBytes {
		t.Fatalf("exactly 25 MiB: %d %v", len(got.Body), err)
	}
}

// T135 and T156's translation: the same record read again, by the same
// session or another enclave's, is the same unit with the same Canonical
// bytes; a later change is a later unit, never a change of this one.
func TestT135TheSameRecordIsTheSameUnit(t *testing.T) {
	w := newWorld(t)
	base := w.baseline(t)
	o := w.s.Add(t, providerstest.Message(1), at)
	first, _ := w.live(t, base, providers.GmailHistoryMax)
	other := open(t, w.s.Transport().Bearer)
	page, err := other.Live(ctx, providers.LiveRequest{Scope: scope, From: base, Limit: providers.GmailHistoryMax})
	if err != nil || len(page.Units) != 1 || page.Units[0].ID != first[0].ID || !bytes.Equal(page.Units[0].Canonical(), first[0].Canonical()) {
		t.Fatalf("read by the other enclave: %+v %v", page, err)
	}
	w.s.Relabel(o, []string{"STARRED"}, nil)
	again, _ := w.live(t, base, providers.GmailHistoryMax)
	if len(again) != 2 || !bytes.Equal(again[0].Canonical(), first[0].Canonical()) || again[1].ID == first[0].ID {
		t.Fatalf("a later change: %+v", again)
	}
}

// T136's translation: a record of 5,000 messages is one unit, read whole
// by one request at maxResults=1, the same each time; one past
// MaxUnitChanges is a page too large, which the engine answers with a
// reset at maxResults=1.
func TestT136ARecordOfThousandsIsOneUnit(t *testing.T) {
	w := newWorld(t)
	base := w.baseline(t)
	os := w.s.Bulk(5000, at)
	before := w.s.Calls("history")
	page, err := w.src.Live(ctx, providers.LiveRequest{Scope: scope, From: base, Limit: 1})
	if err != nil || len(page.Units) != 1 || len(page.Units[0].Changes) != 5000 || !page.Done {
		t.Fatalf("%d units %v", len(page.Units), err)
	}
	if w.s.Calls("history")-before != 1 {
		t.Fatal("a record read in more than one request")
	}
	for i, c := range page.Units[0].Changes {
		if c.Occurrence != os[i] || c.Kind != providers.ChangeAdded {
			t.Fatalf("change %d: %+v", i, c)
		}
	}
	again, err := w.src.Live(ctx, providers.LiveRequest{Scope: scope, From: base, Limit: 1})
	if err != nil || !bytes.Equal(again.Units[0].Canonical(), page.Units[0].Canonical()) {
		t.Fatal("read again, another unit", err)
	}
	w.s.Bulk(providers.MaxUnitChanges+1, at)
	if _, err := w.src.Live(ctx, providers.LiveRequest{Scope: scope, From: page.Head, Limit: 1}); !errors.Is(err, providers.ErrPageTooLarge) {
		t.Fatalf("a record past MaxUnitChanges: %v", err)
	}
}

// T143 and T160's translation: a message added after the baseline carries a
// historyId above it whatever its date, so the backfill leaves it to the
// live stream; one added before is at or below it, and only history.
func TestT143T160HistoryIDsAgainstTheBaseline(t *testing.T) {
	w := newWorld(t)
	lastYear := at.AddDate(-1, 0, 0)
	before := w.s.Add(t, providerstest.Message(1), lastYear)
	base := w.baseline(t)
	backdated := w.s.Add(t, providerstest.Message(2), lastYear)
	units, _ := w.live(t, base, providers.GmailHistoryMax)
	if cs := changesOf(units); len(cs) != 1 || cs[0].Occurrence != backdated || cs[0].Kind != providers.ChangeAdded {
		t.Fatalf("the live stream: %+v", cs)
	}
	got, err := w.src.Raw(ctx, backdated, buffer())
	if err != nil || got.HistoryID <= base.HistoryID || !got.Date.Equal(lastYear.Truncate(time.Millisecond)) {
		t.Fatalf("the backdated message: %d against %d, %v %v", got.HistoryID, base.HistoryID, got.Date, err)
	}
	old, err := w.src.Raw(ctx, before, buffer())
	if err != nil || old.HistoryID > base.HistoryID {
		t.Fatalf("the message from before: %d against %d %v", old.HistoryID, base.HistoryID, err)
	}
	page, err := w.src.Enumerate(ctx, providers.EnumerateRequest{Scope: scope, After: lastYear.Add(-24 * time.Hour), Limit: 10})
	if err != nil || len(changesOf(page.Units)) != 2 {
		t.Fatalf("the backfill lists both: %+v %v", page, err)
	}
	if q := w.s.Queries()[len(w.s.Queries())-1]; q.Get("q") != fmt.Sprintf("after:%d", lastYear.Add(-24*time.Hour).Unix()) || q.Get("includeSpamTrash") != "false" {
		t.Fatalf("the backfill's query: %v", q)
	}
	// A relabelled message of before moves above the baseline too.
	w.s.Relabel(before, []string{"STARRED"}, nil)
	if got, _ := w.src.Raw(ctx, before, buffer()); got.HistoryID <= base.HistoryID {
		t.Fatal("a relabelled message's history id stays below the baseline")
	}
}

// T156 and T170's translation: a call cut while its answer streams returns
// the cut and no part of a page; read again, the same unit.
func TestT156ACutCallLeavesNothing(t *testing.T) {
	w := newWorld(t)
	base := w.baseline(t)
	w.s.Bulk(3, at)
	want, _ := w.live(t, base, providers.GmailHistoryMax)
	cut, cancel := context.WithCancel(ctx)
	w.s.Configure(func(o *gmailtest.Options) {
		o.Hook = func(r *http.Request) *gmailtest.Answer {
			cancel()
			<-r.Context().Done()
			return &gmailtest.Answer{Status: http.StatusOK}
		}
	})
	page, err := w.src.Live(cut, providers.LiveRequest{Scope: scope, From: base, Limit: 10})
	if !errors.Is(err, context.Canceled) || len(page.Units) != 0 {
		t.Fatalf("a cut call: %+v %v", page, err)
	}
	w.s.Configure(func(o *gmailtest.Options) { o.Hook = nil })
	again, _ := w.live(t, base, providers.GmailHistoryMax)
	if len(again) != 1 || !bytes.Equal(again[0].Canonical(), want[0].Canonical()) {
		t.Fatal("read again after the cut, another unit")
	}
}

// counting is an egress that counts the bytes of every answer read.
type counting struct {
	bearer gmail.Bearer
	read   atomic.Int64
}

func (c *counting) Bearer(token string) http.RoundTripper {
	rt := c.bearer(token)
	return roundTripper(func(r *http.Request) (*http.Response, error) {
		resp, err := rt.RoundTrip(r)
		if err == nil {
			resp.Body = &countingBody{ReadCloser: resp.Body, n: &c.read}
		}
		return resp, err
	})
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type countingBody struct {
	io.ReadCloser
	n *atomic.Int64
}

func (b *countingBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.n.Add(int64(n))
	return n, err
}

// T170's translation: a body found too large by its bytes stops being read
// at the bound, and what was read is dropped.
func TestT170ABodyTooLargeStopsAtItsBound(t *testing.T) {
	s := gmailtest.New(t)
	c := &counting{bearer: s.Transport().Bearer}
	src := open(t, c.Bearer)
	o := s.Add(t, bytes.Repeat([]byte("b"), 30<<20), at)
	buf := make([]byte, 1<<20)
	if _, err := src.Raw(ctx, o, buf); !errors.Is(err, providers.ErrTooLarge) {
		t.Fatalf("a body past the buffer: %v", err)
	}
	// 1 MiB decoded is about 1.34 MiB of base64url; the answer is 40 MiB.
	if n := c.read.Load(); n > 4<<20 {
		t.Fatalf("%d bytes read of a body refused at 1 MiB", n)
	}
	if bytes.IndexByte(buf, 'b') >= 0 {
		t.Fatal("what was read is kept")
	}
}

// T179's translation: each call makes exactly the provider requests its
// kind counts (a history page 1, a check 1, a fetch 1), each charged its
// units before it is sent.
func TestT179EveryRequestCountedAndChargedBeforeItIsSent(t *testing.T) {
	w := newWorld(t)
	held := []providers.Occurrence{w.s.Add(t, providerstest.Message(1), at), w.s.Add(t, providerstest.Message(2), at)}
	base := w.baseline(t)
	w.s.Add(t, providerstest.Message(3), at)
	steps := []struct {
		name     string
		call     func() error
		requests int
		units    int
	}{
		{"folders", func() error { _, err := w.src.Folders(ctx); return err }, 0, 0},
		{"baseline", func() error { _, err := w.src.Baseline(ctx, scope); return err }, 1, gmail.UnitsProfile},
		{"live", func() error {
			_, err := w.src.Live(ctx, providers.LiveRequest{Scope: scope, From: base, Limit: 10})
			return err
		}, 1, gmail.UnitsHistory},
		{"enumerate", func() error {
			_, err := w.src.Enumerate(ctx, providers.EnumerateRequest{Scope: scope, Limit: 10})
			return err
		}, 1, gmail.UnitsList},
		{"evidence", func() error { _, err := w.src.Evidence(ctx, scope, held); return err }, 2, 2 * gmail.UnitsGet},
		{"no evidence", func() error { _, err := w.src.Evidence(ctx, scope, nil); return err }, 0, 0},
		{"raw", func() error { _, err := w.src.Raw(ctx, held[0], buffer()); return err }, 1, gmail.UnitsRaw},
	}
	for _, st := range steps {
		reqs, charges, spent := w.s.Requests(), w.budget.Count(), w.budget.Spent()
		if err := st.call(); err != nil {
			t.Fatalf("%s: %v", st.name, err)
		}
		if got := w.s.Requests() - reqs; got != st.requests || w.budget.Count()-charges != st.requests || w.budget.Spent()-spent != st.units {
			t.Fatalf("%s: %d requests, %d charges, %d units", st.name, got, w.budget.Count()-charges, w.budget.Spent()-spent)
		}
	}
	// A refusal at the second check sends neither it nor anything after.
	var n atomic.Int32
	b := &refusing{after: 1, n: &n}
	a, _ := gmail.New(w.s.Transport().Bearer)
	src, _ := a.Open(ctx, credential(gmailtest.AccessToken), b)
	reqs := w.s.Requests()
	if _, err := src.Evidence(ctx, scope, held); !errors.Is(err, errNoBudget) || w.s.Requests()-reqs != 1 {
		t.Fatalf("a refused charge: %v, %d sent", err, w.s.Requests()-reqs)
	}
}

var errNoBudget = errors.New("no budget left")

type refusing struct {
	after int32
	n     *atomic.Int32
}

func (r *refusing) Charge(ctx context.Context, _ int) error {
	if r.n.Add(1) > r.after {
		return errNoBudget
	}
	return ctx.Err()
}

// ---- Failures ----

func TestFailuresAreTheSeamsAndCarryNoProviderText(t *testing.T) {
	date := time.Now().Add(90 * time.Second).UTC().Format(http.TimeFormat)
	cases := []struct {
		name   string
		answer gmailtest.Answer
		want   error
		retry  time.Duration
	}{
		{"401", gmailtest.ErrorAnswer(401, "global", "authError"), providers.ErrUnauthorized, 0},
		{"403 daily", gmailtest.ErrorAnswer(403, "usageLimits", "dailyLimitExceeded"), providers.ErrDailyLimit, 0},
		{"403 rate", withRetry(gmailtest.ErrorAnswer(403, "usageLimits", "rateLimitExceeded"), "7"), providers.ErrThrottled, 7 * time.Second},
		{"403 user rate", gmailtest.ErrorAnswer(403, "usageLimits", "userRateLimitExceeded"), providers.ErrThrottled, 0},
		{"403 domain policy", gmailtest.ErrorAnswer(403, "global", "domainPolicy"), providers.ErrForbidden, 0},
		{"403 not json", gmailtest.Answer{Status: 403, Header: http.Header{"Content-Type": {"text/plain"}}, Body: []byte(`{"error":{"errors":[{"reason":"dailyLimitExceeded"}]}}`)}, providers.ErrForbidden, 0},
		{"429 date", withRetry(gmailtest.Answer{Status: 429}, date), providers.ErrThrottled, -1},
		{"429 malformed retry", withRetry(gmailtest.Answer{Status: 429}, "soon"), providers.ErrThrottled, 0},
		{"500", gmailtest.ErrorAnswer(500, "global", "backendError"), providers.ErrUnavailable, 0},
		{"503", gmailtest.Answer{Status: 503}, providers.ErrUnavailable, 0},
		{"400", gmailtest.ErrorAnswer(400, "global", "badRequest"), providers.ErrInvalid, 0},
		{"404 profile", gmailtest.ErrorAnswer(404, "global", "notFound"), providers.ErrUnavailable, 0},
		{"302", gmailtest.Answer{Status: 302, Header: http.Header{"Location": {"https://example.org/"}}}, providers.ErrUnavailable, 0},
		{"200 not json", gmailtest.Answer{Status: 200, Header: http.Header{"Content-Type": {"text/html"}}, Body: []byte(`{"historyId":"1"}`)}, providers.ErrInvalid, 0},
		{"200 truncated", gmailtest.Answer{Status: 200, Body: []byte(`{"historyId":"1"`)}, providers.ErrInvalid, 0},
		{"200 trailing", gmailtest.Answer{Status: 200, Body: []byte(`{"historyId":"1"} {}`)}, providers.ErrInvalid, 0},
		{"200 no history id", gmailtest.Answer{Status: 200, Body: []byte(`{"emailAddress":"` + gmailtest.Address + `"}`)}, providers.ErrInvalid, 0},
		{"200 history id a number", gmailtest.Answer{Status: 200, Body: []byte(`{"historyId":1}`)}, providers.ErrInvalid, 0},
		{"200 history id twice", gmailtest.Answer{Status: 200, Body: []byte(`{"historyId":"1","historyId":"2"}`)}, providers.ErrInvalid, 0},
		{"200 profile past its bound", gmailtest.Answer{Status: 200, Body: []byte(`{"historyId":"1","x":"` + strings.Repeat("x", 70<<10) + `"}`)}, providers.ErrBounds, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := newWorld(t, func(o *gmailtest.Options) {
				o.Hook = func(*http.Request) *gmailtest.Answer { a := c.answer; return &a }
			})
			_, err := w.src.Baseline(ctx, scope)
			if !errors.Is(err, c.want) {
				t.Fatalf("%v, want %v", err, c.want)
			}
			var f *providers.Failure
			if errors.As(err, &f) && c.retry >= 0 && f.RetryAfter != c.retry {
				t.Fatalf("retry after %v, want %v", f.RetryAfter, c.retry)
			}
			if c.retry < 0 && (f.RetryAfter < 80*time.Second || f.RetryAfter > 90*time.Second) {
				t.Fatalf("a date's retry after %v", f.RetryAfter)
			}
			if strings.Contains(err.Error(), "gmailtest") || strings.Contains(err.Error(), "@") {
				t.Fatalf("the provider's text in the error: %v", err)
			}
		})
	}
}

func withRetry(a gmailtest.Answer, v string) gmailtest.Answer {
	if a.Header == nil {
		a.Header = http.Header{}
	}
	a.Header.Set("Retry-After", v)
	return a
}

// A 404 of messages.get is the message's absence; any other failure of a
// check fails Evidence whole, never a fact.
func TestAMessagesFailuresAreNotEvidence(t *testing.T) {
	w := newWorld(t)
	o := w.s.Add(t, providerstest.Message(1), at)
	w.s.Configure(func(opt *gmailtest.Options) {
		opt.Hook = func(*http.Request) *gmailtest.Answer {
			a := gmailtest.ErrorAnswer(500, "global", "backendError")
			return &a
		}
	})
	if ev, err := w.src.Evidence(ctx, scope, []providers.Occurrence{o}); !errors.Is(err, providers.ErrUnavailable) || ev != nil {
		t.Fatalf("a 500 is no fact: %+v %v", ev, err)
	}
	if _, err := w.src.Raw(ctx, o, buffer()); !errors.Is(err, providers.ErrUnavailable) {
		t.Fatalf("a 500 to raw: %v", err)
	}
	w.s.Configure(func(opt *gmailtest.Options) {
		opt.Hook = func(*http.Request) *gmailtest.Answer {
			a := gmailtest.ErrorAnswer(403, "usageLimits", "rateLimitExceeded")
			return &a
		}
	})
	if _, err := w.src.Evidence(ctx, scope, []providers.Occurrence{o}); !errors.Is(err, providers.ErrThrottled) {
		t.Fatalf("throttled: %v", err)
	}
}

// ---- Answers refused ----

func hooked(t *testing.T, body string) *world {
	t.Helper()
	return newWorld(t, func(o *gmailtest.Options) {
		o.Hook = func(*http.Request) *gmailtest.Answer {
			return &gmailtest.Answer{Status: http.StatusOK, Body: []byte(body)}
		}
	})
}

func TestHistoryPagesOutOfShapeAreRefused(t *testing.T) {
	rec := func(id string, entries string) string { return `{"id":"` + id + `","messagesAdded":[` + entries + `]}` }
	added := func(id string) string { return `{"message":{"id":"` + id + `","threadId":"t"}}` }
	from := providers.Position{HistoryID: 100}
	var many []string
	for i := range 600 {
		var es []string
		for range 50 {
			es = append(es, `{"message":{"id":"a"}}`)
		}
		many = append(many, rec(fmt.Sprint(101+i), strings.Join(es, ",")))
	}
	cases := []struct {
		name  string
		body  string
		limit int
		want  error
	}{
		{"records out of order", `{"history":[` + rec("105", added("a")) + `,` + rec("103", added("b")) + `],"historyId":"110"}`, 10, providers.ErrInvalid},
		{"a record at the start", `{"history":[` + rec("100", added("a")) + `],"historyId":"110"}`, 10, providers.ErrInvalid},
		{"more records than asked", `{"history":[` + rec("101", added("a")) + `,` + rec("102", added("b")) + `],"historyId":"110"}`, 1, providers.ErrInvalid},
		{"a record without its id", `{"history":[{"messagesAdded":[` + added("a") + `]}],"historyId":"110"}`, 10, providers.ErrInvalid},
		{"no history id", `{"history":[]}`, 10, providers.ErrInvalid},
		{"an id not of the alphabet", `{"history":[` + rec("101", added("a/b")) + `],"historyId":"110"}`, 10, providers.ErrInvalid},
		{"an id escaped into another", `{"history":[` + rec("101", `{"message":{"id":"a\u002fb"}}`) + `],"historyId":"110"}`, 10, providers.ErrInvalid},
		{"an entry without its message", `{"history":[` + rec("101", `{"labelIds":["SPAM"]}`) + `],"historyId":"110"}`, 10, providers.ErrInvalid},
		{"a message named twice in one entry", `{"history":[` + rec("101", `{"message":{"id":"a"},"message":{"id":"b"}}`) + `],"historyId":"110"}`, 10, providers.ErrInvalid},
		{"a list named twice in one record", `{"history":[{"id":"101","messagesAdded":[` + added("a") + `],"messagesAdded":[]}],"historyId":"110"}`, 10, providers.ErrInvalid},
		{"a label of a space", `{"history":[` + rec("101", `{"message":{"id":"a","labelIds":["IN BOX"]}}`) + `],"historyId":"110"}`, 10, providers.ErrInvalid},
		{"too many labels", `{"history":[` + rec("101", `{"message":{"id":"a","labelIds":[`+strings.TrimSuffix(strings.Repeat(`"L",`, providers.MaxLabels+1), ",")+`]}}`) + `],"historyId":"110"}`, 10, providers.ErrBounds},
		{"a page token past its bound", `{"history":[],"nextPageToken":"` + strings.Repeat("1", providers.MaxTokenBytes+1) + `","historyId":"110"}`, 10, providers.ErrBounds},
		{"a page token of a space", `{"history":[],"nextPageToken":"a b","historyId":"110"}`, 10, providers.ErrInvalid},
		{"decoded past the page's bound", `{"history":[` + strings.Join(many, ",") + `],"historyId":"9999"}`, 500, providers.ErrPageTooLarge},
		{"read past the page's bound", `{"history":[],"historyId":"110","x":"` + strings.Repeat("x", providers.MaxPageBytes) + `"}`, 10, providers.ErrPageTooLarge},
		{"nested past its depth", `{"history":[],"historyId":"110","x":` + strings.Repeat("[", 40) + strings.Repeat("]", 40) + `}`, 10, providers.ErrBounds},
		{"history id with a sign", `{"history":[],"historyId":"+110"}`, 10, providers.ErrInvalid},
		{"history id zero-padded", `{"history":[],"historyId":"0110"}`, 10, providers.ErrInvalid},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := hooked(t, c.body)
			if _, err := w.src.Live(ctx, providers.LiveRequest{Scope: scope, From: from, Limit: c.limit}); !errors.Is(err, c.want) {
				t.Fatalf("%v, want %v", err, c.want)
			}
		})
	}
}

// What history.list may answer that the adapter takes: members it does not
// know, nulls, escapes, an entry in messages[] alone (read as changed,
// unknown), a labelsAdded's own labels.
func TestHistoryPagesTheAdapterTakes(t *testing.T) {
	w := hooked(t, `{"history":[{"id":"101","extra":{"a":[1,2.5e3,true,false,null,"x\"y"]},`+
		`"messages":[{"id":"m1"},{"id":"m2","threadId":"t"}],"messagesAdded":[{"message":{"id":"m1","labelIds":null}}]},`+
		`{"id":"102","labelsAdded":[{"message":{"id":"m3","labelIds":["CATEGORY_\u0053OCIAL"]},"labelIds":["TRASH"]}],`+
		`"labelsRemoved":[{"message":{"id":"m4"},"labelIds":["INBOX"]}],"messagesDeleted":[{"message":{"id":"m5"}}]}],`+
		`"nextPageToken":"0123","historyId":"110"}`)
	page, err := w.src.Live(ctx, providers.LiveRequest{Scope: scope, From: providers.Position{HistoryID: 100}, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if page.Done || page.Next != (providers.Position{HistoryID: 100, PageToken: "0123"}) || len(page.Units) != 2 {
		t.Fatalf("%+v", page)
	}
	type got struct {
		id    string
		kind  providers.ChangeKind
		class providers.Class
	}
	var all []got
	for _, c := range changesOf(page.Units) {
		all = append(all, got{c.Occurrence.ID, c.Kind, c.Class})
	}
	want := []got{
		{"m1", providers.ChangeAdded, providers.ClassUnknown},
		{"m2", providers.ChangeChanged, providers.ClassUnknown},
		{"m3", providers.ChangeChanged, providers.ClassIncluded}, // its own labels decide, not the ones added
		{"m4", providers.ChangeChanged, providers.ClassUnknown},
		{"m5", providers.ChangeRemoved, providers.ClassUnknown},
	}
	if !slices.Equal(all, want) {
		t.Fatalf("%+v", all)
	}
	if l := page.Units[1].Changes[0].Labels; !slices.Equal(l, []string{"CATEGORY_SOCIAL"}) {
		t.Fatalf("the message's labels: %v", l)
	}
}

func TestMessageAnswersOutOfShapeAreRefused(t *testing.T) {
	const id = "19abc"
	o := providers.Occurrence{Kind: contracts.MailboxGmail, ID: id}
	head := `{"id":"` + id + `","labelIds":["INBOX"],"historyId":"5","internalDate":"1700000000000"`
	cases := []struct {
		name string
		body string
		raw  bool
		want error
	}{
		{"another message", `{"id":"19abd","labelIds":["INBOX"],"raw":"YQ"}`, true, providers.ErrInvalid},
		{"no id", `{"labelIds":["INBOX"],"raw":"YQ"}`, true, providers.ErrInvalid},
		{"no raw", head + `}`, true, providers.ErrInvalid},
		{"raw twice", head + `,"raw":"YQ","raw":"Yg"}`, true, providers.ErrInvalid},
		{"labels twice", head + `,"labelIds":["SPAM"],"raw":"YQ"}`, true, providers.ErrInvalid},
		{"raw of the standard alphabet", head + `,"raw":"YQ+/"}`, true, providers.ErrInvalid},
		{"raw with an escaped plus", head + `,"raw":"YQ\u002b"}`, true, providers.ErrInvalid},
		{"raw with another escape", head + `,"raw":"Y\nQ"}`, true, providers.ErrInvalid},
		{"raw with a newline", head + ",\"raw\":\"Y\nQ\"}", true, providers.ErrInvalid},
		{"raw with data after padding", head + `,"raw":"YQ==YQ"}`, true, providers.ErrInvalid},
		{"raw of a lone character", head + `,"raw":"YWFhY"}`, true, providers.ErrInvalid},
		{"raw not a string", head + `,"raw":12}`, true, providers.ErrInvalid},
		{"raw truncated", head + `,"raw":"YWFh`, true, providers.ErrInvalid},
		{"other members past 64 KiB", head + `,"snippet":"` + strings.Repeat("s", 65<<10) + `","raw":"YQ"}`, true, providers.ErrBounds},
		{"an answer past its read bound", head + `,"snippet":"` + strings.Repeat("s", 34<<20) + `","raw":"YQ"}`, true, providers.ErrTooLarge},
		{"a date past the year 9999", `{"id":"` + id + `","internalDate":"999999999999999","raw":"YQ"}`, true, providers.ErrInvalid},
		{"a date not a decimal", `{"id":"` + id + `","internalDate":"-1","raw":"YQ"}`, true, providers.ErrInvalid},
		{"metadata of another message", `{"id":"19abd","labelIds":["INBOX"]}`, false, providers.ErrInvalid},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := hooked(t, c.body)
			var err error
			if c.raw {
				_, err = w.src.Raw(ctx, o, buffer())
			} else {
				_, err = w.src.Evidence(ctx, scope, []providers.Occurrence{o})
			}
			if !errors.Is(err, c.want) {
				t.Fatalf("%v, want %v", err, c.want)
			}
		})
	}
}

// What a raw answer may hold that the adapter takes: padding or none, an
// escaped padding character, its members in any order, and a body exactly
// the buffer's size.
func TestRawAnswersTheAdapterTakes(t *testing.T) {
	o := providers.Occurrence{Kind: contracts.MailboxGmail, ID: "19abc"}
	for name, body := range map[string]string{
		"padded":          `{"raw":"YWI=","id":"19abc","labelIds":["INBOX"]}`,
		"unpadded":        `{"id":"19abc","raw":"YWI","labelIds":["INBOX"],"payload":{"headers":[]}}`,
		"escaped padding": `{"id":"19abc","labelIds":["INBOX"],"raw":"YWI\u003d"}`,
		"escaped letter":  `{"id":"19abc","labelIds":["INBOX"],"raw":"Y\u0057I="}`,
	} {
		t.Run(name, func(t *testing.T) {
			w := hooked(t, body)
			buf := make([]byte, 2)
			got, err := w.src.Raw(ctx, o, buf)
			if err != nil || string(got.Body) != "ab" || got.Class != providers.ClassIncluded || got.HistoryID != 0 || !got.Date.IsZero() {
				t.Fatalf("%+v %v", got, err)
			}
		})
	}
	// An empty raw is no message (review of #304's siblings): it would be
	// stored as one, and never asked again.
	w := hooked(t, `{"id":"19abc","raw":""}`)
	if got, err := w.src.Raw(ctx, o, make([]byte, 4)); !errors.Is(err, providers.ErrInvalid) || got.Body != nil {
		t.Fatalf("an empty raw: %+v %v", got, err)
	}
}

func TestEnumeratePagesOutOfShapeAreRefused(t *testing.T) {
	for name, c := range map[string]struct {
		body  string
		limit int
		want  error
	}{
		"more than asked":  {`{"messages":[{"id":"a"},{"id":"b"}]}`, 1, providers.ErrInvalid},
		"an id with a dot": {`{"messages":[{"id":"a.b"}]}`, 5, providers.ErrInvalid},
		"no id":            {`{"messages":[{"threadId":"a"}]}`, 5, providers.ErrInvalid},
		"a long token":     {`{"messages":[],"nextPageToken":"` + strings.Repeat("t", providers.MaxTokenBytes+1) + `"}`, 5, providers.ErrBounds},
		"a bad token":      {`{"messages":[],"nextPageToken":"\u0000"}`, 5, providers.ErrInvalid},
		"messages twice":   {`{"messages":[],"messages":[]}`, 5, providers.ErrInvalid},
		"not an object":    {`[]`, 5, providers.ErrInvalid},
	} {
		t.Run(name, func(t *testing.T) {
			w := hooked(t, c.body)
			if _, err := w.src.Enumerate(ctx, providers.EnumerateRequest{Scope: scope, Limit: c.limit}); !errors.Is(err, c.want) {
				t.Fatalf("%v, want %v", err, c.want)
			}
		})
	}
	w := hooked(t, `{"messages":[{"id":"a","threadId":"a"}],"nextPageToken":"n1","resultSizeEstimate":3}`)
	page, err := w.src.Enumerate(ctx, providers.EnumerateRequest{Scope: scope, From: providers.Position{PageToken: "n0"}, Limit: 5})
	if err != nil || page.Done || page.Next.PageToken != "n1" || page.Units[0].ID != "n0" || page.Units[0].Changes[0].Class != providers.ClassUnknown {
		t.Fatalf("%+v %v", page, err)
	}
	if q := w.s.Queries()[0]; q.Get("pageToken") != "n0" || q.Has("q") {
		t.Fatalf("the query: %v", q)
	}
}

// ---- Requests refused before anything is sent ----

func TestRequestsOutsideTheSeamSendNothing(t *testing.T) {
	w := newWorld(t)
	o := w.s.Add(t, providerstest.Message(1), at)
	before := w.s.Requests()
	imap := providers.Occurrence{Kind: contracts.MailboxIMAP, Folder: "INBOX", UIDValidity: 1, UID: 1}
	slash := providers.Occurrence{Kind: contracts.MailboxGmail, ID: "a/b"}
	folder := providers.Scope{Kind: contracts.MailboxGmail, Folder: "INBOX"}
	calls := map[string]func() error{
		"baseline of a folder": func() error { _, err := w.src.Baseline(ctx, folder); return err },
		"live of a folder": func() error {
			_, err := w.src.Live(ctx, providers.LiveRequest{Scope: folder, From: providers.Position{HistoryID: 1}, Limit: 1})
			return err
		},
		"live from nothing": func() error { _, err := w.src.Live(ctx, providers.LiveRequest{Scope: scope, Limit: 1}); return err },
		"live of no limit": func() error {
			_, err := w.src.Live(ctx, providers.LiveRequest{Scope: scope, From: providers.Position{HistoryID: 1}})
			return err
		},
		"live past 500": func() error {
			_, err := w.src.Live(ctx, providers.LiveRequest{Scope: scope, From: providers.Position{HistoryID: 1}, Limit: 501})
			return err
		},
		"live from a link": func() error {
			_, err := w.src.Live(ctx, providers.LiveRequest{Scope: scope, From: providers.Position{HistoryID: 1, Link: "https://graph.microsoft.com/v1.0/me/x"}, Limit: 1})
			return err
		},
		"enumerate of a folder": func() error {
			_, err := w.src.Enumerate(ctx, providers.EnumerateRequest{Scope: folder, Limit: 1})
			return err
		},
		"enumerate from a history id": func() error {
			_, err := w.src.Enumerate(ctx, providers.EnumerateRequest{Scope: scope, From: providers.Position{HistoryID: 1}, Limit: 1})
			return err
		},
		"enumerate below": func() error {
			_, err := w.src.Enumerate(ctx, providers.EnumerateRequest{Scope: scope, Below: 4, Limit: 1})
			return err
		},
		"enumerate of no limit": func() error { _, err := w.src.Enumerate(ctx, providers.EnumerateRequest{Scope: scope}); return err },
		"evidence of imap":      func() error { _, err := w.src.Evidence(ctx, scope, []providers.Occurrence{o, imap}); return err },
		"evidence of a slash":   func() error { _, err := w.src.Evidence(ctx, scope, []providers.Occurrence{slash}); return err },
		"evidence of a folder":  func() error { _, err := w.src.Evidence(ctx, folder, []providers.Occurrence{o}); return err },
		"raw of imap":           func() error { _, err := w.src.Raw(ctx, imap, buffer()); return err },
		"raw of a slash":        func() error { _, err := w.src.Raw(ctx, slash, buffer()); return err },
		"raw without room":      func() error { _, err := w.src.Raw(ctx, o, nil); return err },
	}
	for name, call := range calls {
		if err := call(); !errors.Is(err, providers.ErrInvalid) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if w.s.Requests() != before || w.budget.Count() != 0 {
		t.Fatalf("%d requests and %d charges for refused calls", w.s.Requests()-before, w.budget.Count())
	}
}

func TestOpen(t *testing.T) {
	s := gmailtest.New(t)
	a, err := gmail.New(s.Transport().Bearer)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := gmail.New(nil); err == nil {
		t.Fatal("an adapter with no transport")
	}
	if a.Kind() != contracts.MailboxGmail || a.Capabilities() != (providers.Capabilities{NotFoundIsEvidence: true}) {
		t.Fatal(a.Kind(), a.Capabilities())
	}
	b := &providerstest.Budget{}
	if _, err := a.Open(ctx, providers.Credential{Kind: contracts.MailboxOutlook, AccessToken: providers.NewSecret("x")}, b); !errors.Is(err, providers.ErrInvalid) {
		t.Fatalf("another kind: %v", err)
	}
	if _, err := a.Open(ctx, credential(gmailtest.AccessToken), nil); !errors.Is(err, providers.ErrInvalid) {
		t.Fatalf("no budget: %v", err)
	}
	if _, err := a.Open(ctx, credential(""), b); !errors.Is(err, providers.ErrUnauthorized) {
		t.Fatalf("no token: %v", err)
	}
	ended, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := a.Open(ended, credential(gmailtest.AccessToken), b); !errors.Is(err, context.Canceled) {
		t.Fatalf("an ended context: %v", err)
	}
	if s.Requests() != 0 {
		t.Fatal("open sent a request")
	}
}

// A session ends with its context or Close, a call under way cut.
func TestASessionEndsWithItsContextOrClose(t *testing.T) {
	s := gmailtest.New(t)
	a, _ := gmail.New(s.Transport().Bearer)
	sctx, cancel := context.WithCancel(ctx)
	src, err := a.Open(sctx, credential(gmailtest.AccessToken), &providerstest.Budget{})
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	if _, err := src.Folders(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("after the session's context: %v", err)
	}
	src2, _ := a.Open(ctx, credential(gmailtest.AccessToken), &providerstest.Budget{})
	entered := make(chan struct{})
	s.Configure(func(o *gmailtest.Options) {
		o.Hook = func(r *http.Request) *gmailtest.Answer {
			close(entered)
			<-r.Context().Done()
			return &gmailtest.Answer{Status: 200}
		}
	})
	errc := make(chan error, 1)
	go func() { _, err := src2.Baseline(ctx, scope); errc <- err }()
	<-entered
	_ = src2.Close()
	if err := <-errc; !errors.Is(err, providers.ErrClosed) {
		t.Fatalf("a call cut by close: %v", err)
	}
	for name, call := range map[string]func() error{
		"folders":  func() error { _, err := src2.Folders(ctx); return err },
		"baseline": func() error { _, err := src2.Baseline(ctx, scope); return err },
		"live": func() error {
			_, err := src2.Live(ctx, providers.LiveRequest{Scope: scope, From: providers.Position{HistoryID: 1}, Limit: 1})
			return err
		},
		"enumerate": func() error {
			_, err := src2.Enumerate(ctx, providers.EnumerateRequest{Scope: scope, Limit: 1})
			return err
		},
		"evidence": func() error { _, err := src2.Evidence(ctx, scope, nil); return err },
	} {
		if err := call(); !errors.Is(err, providers.ErrClosed) {
			t.Fatalf("%s after close: %v", name, err)
		}
	}
}

// A transport that refuses as the egress refuses: ErrEgressRefused when
// its error says so, unavailable otherwise; a call's deadline ends it as
// the context's.
func TestTransportFailures(t *testing.T) {
	refusal := fmt.Errorf("egress_refused: %w", providers.ErrEgressRefused)
	for name, c := range map[string]struct {
		err  error
		want error
	}{
		"refused":  {refusal, providers.ErrEgressRefused},
		"other":    {errors.New("connection reset by " + gmailtest.Address), providers.ErrUnavailable},
		"deadline": {context.DeadlineExceeded, providers.ErrTimeout},
	} {
		t.Run(name, func(t *testing.T) {
			src := open(t, failing{c.err}.Bearer)
			_, err := src.Baseline(ctx, scope)
			if !errors.Is(err, c.want) || strings.Contains(err.Error(), "@") {
				t.Fatalf("%v, want %v", err, c.want)
			}
		})
	}
	w := newWorld(t)
	short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	w.s.Configure(func(o *gmailtest.Options) {
		o.Hook = func(r *http.Request) *gmailtest.Answer { <-r.Context().Done(); return &gmailtest.Answer{Status: 200} }
	})
	if _, err := w.src.Baseline(short, scope); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("the caller's deadline: %v", err)
	}
}

type failing struct{ err error }

func (f failing) RoundTrip(*http.Request) (*http.Response, error) { return nil, f.err }
func (f failing) Bearer(string) http.RoundTripper                 { return f }

// A body whose read fails is the transport's failure, not a shape.
func TestABodyThatFailsMidwayIsUnavailable(t *testing.T) {
	src := open(t, brokenBody{}.Bearer)
	if _, err := src.Baseline(ctx, scope); !errors.Is(err, providers.ErrUnavailable) {
		t.Fatalf("%v", err)
	}
}

type brokenBody struct{}

func (brokenBody) Bearer(string) http.RoundTripper { return brokenBody{} }
func (brokenBody) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(io.MultiReader(strings.NewReader(`{"historyId":"1`), errReader{}))}, nil
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("stream reset") }

// A call past its own 30 seconds (shortened here) is a timeout, not the
// caller's end.
func TestACallPastItsTimeoutIsATimeout(t *testing.T) {
	s := gmailtest.New(t)
	a, _ := gmail.New(s.Transport().Bearer)
	gmail.SetTimeout(a, 50*time.Millisecond)
	src, _ := a.Open(ctx, credential(gmailtest.AccessToken), &providerstest.Budget{})
	defer src.Close()
	s.Configure(func(o *gmailtest.Options) {
		o.Hook = func(r *http.Request) *gmailtest.Answer { <-r.Context().Done(); return &gmailtest.Answer{Status: 200} }
	})
	if _, err := src.Baseline(ctx, scope); !errors.Is(err, providers.ErrTimeout) {
		t.Fatalf("%v", err)
	}
}

// An enumeration's window before 1970 asks from 0.
func TestAnEnumerationBeforeTheEpochAsksFromZero(t *testing.T) {
	w := newWorld(t)
	if _, err := w.src.Enumerate(ctx, providers.EnumerateRequest{Scope: scope, After: time.Unix(-86400, 0), Limit: 5}); err != nil {
		t.Fatal(err)
	}
	if q := w.s.Queries()[0]; q.Get("q") != "after:0" {
		t.Fatalf("%v", q)
	}
}

// An answer past a bound, the transport's (a Failure of OutcomeBounds, as
// pull request 9 composes the egress's own) at the call or in its body, or
// this codec's, is each operation's own: a page ErrPageTooLarge, a raw
// message ErrTooLarge, a profile ErrBounds, and a check's metadata no
// evidence, the other checks still read.
func TestAnAnswerPastItsBoundIsEachOperationsOwn(t *testing.T) {
	for _, where := range []string{"call", "body"} {
		t.Run(where, func(t *testing.T) {
			s := gmailtest.New(t)
			o := s.Add(t, providerstest.Message(1), at)
			other := s.Add(t, providerstest.Message(2), at)
			var cut atomic.Value // the path whose answer is past its bound
			cut.Store("")
			bearer := func(token string) http.RoundTripper {
				rt := s.Transport().Bearer(token)
				return roundTripper(func(r *http.Request) (*http.Response, error) {
					over := r.URL.Path == cut.Load().(string) && (r.URL.Query().Get("format") != "metadata" || strings.HasSuffix(r.URL.Path, o.ID))
					if over && where == "call" {
						return nil, &providers.Failure{Outcome: providers.OutcomeBounds}
					}
					resp, err := rt.RoundTrip(r)
					if err == nil && over {
						resp.Body = io.NopCloser(io.MultiReader(io.LimitReader(resp.Body, 8), failingReader{&providers.Failure{Outcome: providers.OutcomeBounds}}))
					}
					return resp, err
				})
			}
			src := open(t, bearer)
			base := "/gmail/v1/users/me"
			cut.Store(base + "/profile")
			if _, err := src.Baseline(ctx, scope); !errors.Is(err, providers.ErrBounds) || errors.Is(err, providers.ErrPageTooLarge) {
				t.Fatalf("a profile: %v", err)
			}
			cut.Store(base + "/history")
			if _, err := src.Live(ctx, providers.LiveRequest{Scope: scope, From: providers.Position{HistoryID: 1}, Limit: 1}); !errors.Is(err, providers.ErrPageTooLarge) {
				t.Fatalf("a history page: %v", err)
			}
			cut.Store(base + "/messages")
			if _, err := src.Enumerate(ctx, providers.EnumerateRequest{Scope: scope, Limit: 1}); !errors.Is(err, providers.ErrPageTooLarge) {
				t.Fatalf("a list page: %v", err)
			}
			cut.Store(base + "/messages/" + o.ID)
			if _, err := src.Raw(ctx, o, buffer()); !errors.Is(err, providers.ErrTooLarge) {
				t.Fatalf("a raw message: %v", err)
			}
			ev, err := src.Evidence(ctx, scope, []providers.Occurrence{o, other})
			if err != nil || ev[0].Fact != providers.FactNone || ev[0].Proof != "" || ev[1].Fact != providers.FactPresent {
				t.Fatalf("a check's metadata: %+v %v", ev, err)
			}
		})
	}
	// This codec's own bound on metadata, the same.
	w := hooked(t, `{"id":"19abc","labelIds":["SPAM"],"payload":"`+strings.Repeat("p", providers.MaxPageBytes)+`"}`)
	ev, err := w.src.Evidence(ctx, scope, []providers.Occurrence{{Kind: contracts.MailboxGmail, ID: "19abc"}})
	if err != nil || ev[0].Fact != providers.FactNone || ev[0].Class != providers.ClassUnknown || ev[0].Labels != nil {
		t.Fatalf("metadata past its bound: %+v %v", ev, err)
	}
}

type failingReader struct{ err error }

func (f failingReader) Read([]byte) (int, error) { return 0, f.err }
