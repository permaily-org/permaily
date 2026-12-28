package inbox_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/inbox"
	"github.com/permaily-org/permaily/internal/store"
)

// itemStore is the store with every item read counted, held for wait (a
// round trip to the table), and failed or answered by onItem.
type itemStore struct {
	inbox.ReadStore
	wait   time.Duration
	onItem func(id string) error

	mu        sync.Mutex
	read      []string
	now, most int
}

func (s *itemStore) Item(ctx context.Context, mailboxID, id string) (*store.Message, error) {
	s.mu.Lock()
	s.read = append(s.read, id)
	s.now++
	s.most = max(s.most, s.now)
	s.mu.Unlock()
	defer func() { s.mu.Lock(); s.now--; s.mu.Unlock() }()
	if s.wait > 0 {
		time.Sleep(s.wait)
	}
	if s.onItem != nil {
		if err := s.onItem(id); err != nil {
			return nil, err
		}
	}
	return s.ReadStore.Item(ctx, mailboxID, id)
}

// seedMatches stores n messages that match "needle", a minute apart, and
// returns their identifiers, the newest first.
func seedMatches(w *world, n int) []string {
	w.t.Helper()
	ids := make([]string, 0, n)
	for i := range n {
		ids = append(ids, w.seed(now.Add(-time.Duration(1000-i)*time.Minute), 30, "needle", "text", ""))
	}
	slices.Reverse(ids)
	return ids
}

// The items of a page's matches are read inbox.SearchItemsAtOnce at a time,
// never more: a page of 50 waits for 7 round trips to the table, not 50.
func TestSearchReadsTheItemsOfAPageAtOnce(t *testing.T) {
	w := newWorld(t)
	want := seedMatches(w, 60)
	st := &itemStore{ReadStore: w.st, wait: 20 * time.Millisecond}
	start := time.Now()
	page, err := inbox.NewReader(st).Search(context.Background(), w.b, "needle", "", 50)
	took := time.Since(start)
	if err != nil || len(page.Messages) != 50 || page.Next != want[49] {
		t.Fatalf("%+v %v", page, err)
	}
	for i, m := range page.Messages {
		if m.ID != want[i] {
			t.Fatalf("message %d is %s, want %s", i, m.ID, want[i])
		}
	}
	if st.most != inbox.SearchItemsAtOnce {
		t.Fatalf("%d items read at once, want %d", st.most, inbox.SearchItemsAtOnce)
	}
	// One at a time they are a second of waiting; the margin is for a slow
	// machine, and the count above is the exact check.
	if took >= 50*st.wait/2 {
		t.Fatalf("a page took %v", took)
	}
	// No item is read that the page does not show.
	slices.Sort(st.read)
	shown := slices.Clone(want[:50])
	slices.Sort(shown)
	if !slices.Equal(st.read, shown) {
		t.Fatalf("%d items read for a page of 50", len(st.read))
	}
}

// Matches whose items are gone are left out, the page is filled with the
// ones after them, each item is read once, and pages skip nothing.
func TestSearchFillsAPageAcrossItemsThatAreGone(t *testing.T) {
	w := newWorld(t)
	all := seedMatches(w, 90)
	gone := map[string]bool{}
	var want []string
	for i, mid := range all {
		if i%3 == 0 || i > 20 && i < 35 {
			gone[mid] = true
		} else {
			want = append(want, mid)
		}
	}
	for _, pageItems := range []int{0, 7, 33} {
		for _, limit := range []int{1, 7, 10, 50, 100} {
			w.mem.PageItems = pageItems
			st := &itemStore{ReadStore: w.st, onItem: func(id string) error {
				if gone[id] {
					return store.ErrNotFound
				}
				return nil
			}}
			got, _ := searchAll(t, inbox.NewReader(st), w.b, "needle", limit)
			if !slices.Equal(got, want) {
				t.Fatalf("page items %d, limit %d: %d found, want %d", pageItems, limit, len(got), len(want))
			}
			slices.Sort(st.read)
			if n := len(st.read); len(slices.Compact(st.read)) != n {
				t.Fatalf("page items %d, limit %d: an item was read twice", pageItems, limit)
			}
		}
	}
}

// An item that cannot be read fails the search with the store's own error,
// and what was not asked for yet is not read.
func TestSearchStopsAtAnItemThatCannotBeRead(t *testing.T) {
	w := newWorld(t)
	ids := seedMatches(w, 60)
	boom := errors.New("boom")
	st := &itemStore{ReadStore: w.st, wait: time.Millisecond, onItem: func(id string) error {
		if id == ids[3] {
			return boom
		}
		return nil
	}}
	if page, err := inbox.NewReader(st).Search(context.Background(), w.b, "needle", "", 50); !errors.Is(err, boom) || page != nil {
		t.Fatalf("%+v %v", page, err)
	}
	if len(st.read) > 3*inbox.SearchItemsAtOnce {
		t.Fatalf("%d items read after one failed", len(st.read))
	}
}

// A match whose item does not open under the box's key is not one of its
// messages: it is left out, and the ones around it are shown.
func TestSearchLeavesOutAnItemThatDoesNotOpen(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	ids := seedMatches(w, 3)
	m, err := w.st.Item(ctx, w.b.MailboxID, ids[1])
	if err != nil {
		t.Fatal(err)
	}
	m.Meta = []byte("sealed under another key")
	if err := w.mem.PutItem(ctx, m); err != nil {
		t.Fatal(err)
	}
	if got, _ := searchAll(t, w.r, w.b, "needle", 50); !slices.Equal(got, []string{ids[0], ids[2]}) {
		t.Fatalf("found %v of %v", got, ids)
	}
}

// BenchmarkSearchPage is a page of 50 matches out of 100 messages with 4 KiB
// of text, over a store whose item reads take 4 ms, about a round trip from
// the enclave to DynamoDB in its region.
func BenchmarkSearchPage(b *testing.B) {
	w := newWorld(b)
	text := strings.Repeat("words of a letter ", 228)
	for i := range 100 {
		subject := "hay"
		if i%2 == 0 {
			subject = "needle"
		}
		w.seed(now.Add(-time.Duration(1000-i)*time.Minute), 30, subject, text, "")
	}
	r := inbox.NewReader(&itemStore{ReadStore: w.st, wait: 4 * time.Millisecond})
	for b.Loop() {
		page, err := r.Search(context.Background(), w.b, "needle", "", 50)
		if err != nil || len(page.Messages) != 50 {
			b.Fatal(err)
		}
	}
}
