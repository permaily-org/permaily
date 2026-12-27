package providersync_test

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/inbox"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/imap/imaptest"
	"github.com/permaily-org/permaily/internal/providers/providerstest"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/services/providersync"
	"github.com/permaily-org/permaily/internal/store"
)

// A legal, old IMAP namespace starts close to its 32-bit ceiling, with
// little mail retained. Its UIDNEXT need not be the number of messages.
// Only provider replies are scripted; no engine/store state is edited.
func TestFourteenthIMAPHighUIDStillAdvances(t *testing.T) {
	w := realWorld(t, contracts.MailboxIMAP)
	w.history = 0
	const first uint32 = 1<<32 - 21
	const messageUID = first + 1
	raw := providerstest.Message(1)
	var mu sync.Mutex
	next, delivered, selected := first, false, false
	var date time.Time
	var ranges []string
	w.real.im.SetScript(func(c imaptest.Command) *imaptest.Reply {
		// Every command is far inside the stated two-second fast row.
		w.clock.Advance(100 * time.Millisecond)
		mu.Lock()
		defer mu.Unlock()
		switch c.Name {
		case "EXAMINE":
			selected = strings.Contains(c.Args, "INBOX")
			if !selected {
				return nil
			}
			n := 0
			if delivered {
				n = 1
			}
			return &imaptest.Reply{Raw: fmt.Sprintf("* %d EXISTS\r\n* FLAGS ()\r\n* OK [UIDVALIDITY 77] valid\r\n* OK [UIDNEXT %d] next\r\n* OK [HIGHESTMODSEQ 1] modseq\r\n{tag} OK [READ-ONLY] examined\r\n", n, next)}
		case "UID SEARCH":
			if selected {
				return &imaptest.Reply{Raw: "* SEARCH\r\n{tag} OK search\r\n"}
			}
		case "UID FETCH":
			if !selected {
				return nil
			}
			set, _, _ := strings.Cut(c.Args, " ")
			ranges = append(ranges, set)
			loText, hiText, isRange := strings.Cut(set, ":")
			lo, _ := strconv.ParseUint(loText, 10, 32)
			hi := lo
			if isRange {
				hi, _ = strconv.ParseUint(hiText, 10, 32)
			}
			if lo > hi {
				lo, hi = hi, lo
			}
			if !delivered || uint64(messageUID) < lo || uint64(messageUID) > hi {
				return &imaptest.Reply{Raw: "{tag} OK fetch\r\n"}
			}
			if strings.Contains(c.Args, "BODY") {
				return &imaptest.Reply{Raw: fmt.Sprintf("* 1 FETCH (UID %d INTERNALDATE %q BODY[] {%d}\r\n%s)\r\n{tag} OK fetch\r\n", messageUID, date.Format("02-Jan-2006 15:04:05 -0700"), len(raw), raw)}
			}
			return &imaptest.Reply{Raw: fmt.Sprintf("* 1 FETCH (UID %d INTERNALDATE %q RFC822.SIZE %d)\r\n{tag} OK fetch\r\n", messageUID, date.Format("02-Jan-2006 15:04:05 -0700"), len(raw))}
		}
		return nil
	})
	a := w.enclave()
	w.fill()
	id := w.connect(a)
	w.settle(a, id, 3)
	w.clock.Advance(21 * 24 * time.Hour)
	mu.Lock()
	next, delivered, date = first+2, true, w.clock.Now()
	mu.Unlock()
	o := providers.Occurrence{Kind: contracts.MailboxIMAP, Folder: "INBOX", UIDValidity: 77, UID: messageUID}
	for i := range 6 {
		out := w.poll(a, id)
		t.Logf("poll %d: %s", i, out)
		w.clock.Advance(5 * time.Minute)
	}
	a = w.enclave()
	w.fill()
	w.settle(a, id, 2)
	mu.Lock()
	if len(ranges) > 0 {
		t.Logf("first fetch range %s; last %s; %d requests", ranges[0], ranges[len(ranges)-1], len(ranges))
	}
	mu.Unlock()
	if !w.stored(a, id, o) {
		var cursor uint32
		for _, f := range readFolds(w, a, id) {
			if f.Name == "INBOX" {
				cursor = f.UIDNext
			}
		}
		t.Fatalf("admitted UID %d not copied after eight polls and restart; cursor %d, provider UIDNEXT %d", messageUID, cursor, next)
	}
}

func TestFourteenthRetiredFoldersReleasePageLimits(t *testing.T) {
	w := newWorld(t, contracts.MailboxIMAP)
	w.history = 0
	a := w.enclave()
	w.fill()
	id := w.connect(a)
	w.settle(a, id, 3)
	// A one-off oversized answer recovers immediately; the retained
	// page-size hint survives even when that folder no longer exists.
	failed := map[string]bool{}
	w.fake.Before = func(c providerstest.Call) error {
		if c.Method == "live" && strings.HasPrefix(c.Scope.Folder, "temp-") && !failed[c.Scope.Folder] {
			failed[c.Scope.Folder] = true
			return providers.ErrPageTooLarge
		}
		return nil
	}
	for week := range 20 {
		var folders []string
		for i := range 12 {
			folders = append(folders, w.fake.AddFolder(fmt.Sprintf("temp-%02d-%02d", week, i), ""))
		}
		w.settle(a, id, 5)
		for _, f := range folders {
			w.fake.DeleteFolder(f)
		}
		w.clock.Advance(2 * time.Hour)
		w.settle(a, id, 5)
		// Keep this mailbox actively polled each day, so idle-mailbox
		// forgetting cannot mask missing per-folder retirement.
		for range 7 {
			w.clock.Advance(23 * time.Hour)
			w.settle(a, id, 1)
			a.Prune()
		}
	}
	state, mem := readSync(w, a, id), a.FourteenthMemory()
	t.Logf("after 20 weeks and 240 retired folders: folders=%d memory=%v", len(state.Folders), mem)
	if mem["limits"] >= providers.MaxFolders {
		t.Fatalf("page-limit memory retains %d deleted folders, though only %d current folders remain", mem["limits"], len(state.Folders))
	}
}

func TestFourteenthEndedMailboxesReleaseDomainMemo(t *testing.T) {
	w := newWorld(t, contracts.MailboxIMAP)
	w.history = 0
	a := w.enclave()
	w.fill()
	for week := range 8 {
		id := w.connect(a)
		w.settle(a, id, 2)
		must(t, a.mb.Disconnect(bg, caller(), id))
		w.clock.Advance(8 * 24 * time.Hour)
		must(t, a.mb.Sweep(bg))
		a.Repair(bg)
		a.Prune()
		t.Logf("cycle %d: %v", week, a.FourteenthMemory())
	}
	mem := a.FourteenthMemory()
	if mem["domains"] != 0 {
		t.Fatalf("%d ended mailboxes retain their failure-domain memo after repair and idle pruning (accounts=%d seen=%d)", mem["domains"], mem["accounts"], mem["seen"])
	}
}

func TestFourteenthWeeklyMailboxLivesRetireClaims(t *testing.T) {
	t.Parallel()
	for _, kind := range []contracts.MailboxKind{contracts.MailboxGmail, contracts.MailboxOutlook, contracts.MailboxIMAP} {
		t.Run(string(kind), func(t *testing.T) {
			w := newWorld(t, kind)
			w.history = 0
			a := w.enclave()
			w.fill()
			id := w.connect(a)
			days := 7
			_, err := a.mb.Update(bg, caller(), id, contracts.MailboxUpdate{RetentionDays: &days})
			must(t, err)
			w.settle(a, id, 3)
			for week := range 12 {
				var occs []providers.Occurrence
				for i := range 96 {
					occs = append(occs, w.fake.Add(t, providerstest.Message(week*96+i), w.clock.Now()))
				}
				w.settle(a, id, 10)
				for _, o := range occs {
					if !w.stored(a, id, o) {
						t.Fatalf("week %d: admitted message missing: %+v", week, o)
					}
				}
				if week%3 == 1 {
					w.fake.LosePosition(t)
					w.settle(a, id, 12)
				}
				for _, o := range occs {
					w.fake.Delete(t, o)
				}
				w.settle(a, id, 8)
				w.clock.Advance(9 * 24 * time.Hour)
				// Each week replaces the enclave as in the brief. The backing
				// service observes real entry TTLs on the played clock.
				a = w.enclave()
				w.fill()
				w.settle(a, id, 12)
				if n := len(claims(w, a, id)); n != 0 {
					t.Fatalf("week %d: %d claims outlived their TTL", week, n)
				}
				if n := len(w.messages(id)); n != 0 {
					t.Fatalf("week %d: %d copies outlived retention", week, n)
				}
				s := readSync(w, a, id)
				if s.Phase != providersync.PhaseSyncing || s.Reconcile != nil || s.Resync != nil || s.Import.Stored != 0 {
					t.Fatalf("week %d not settled: %+v", week, s)
				}
			}
		})
	}
}

func TestFourteenthWideGraphRecoversLostSyncAtSupportedStorage(t *testing.T) {
	w := newWorld(t, contracts.MailboxOutlook)
	w.history = 0
	for range 190 {
		w.fake.AddFolder("", "")
	}
	a := w.enclave()
	w.fill()
	id := w.connect(a)
	w.settle(a, id, 16)
	old := w.fake.Add(t, providerstest.Message(1), w.clock.Now())
	w.settle(a, id, 4)
	if !w.stored(a, id, old) {
		t.Fatal("setup: old copy missing")
	}
	if n := len(readFolds(w, a, id)); n != 192 || readSync(w, a, id).PartialFolders {
		t.Fatalf("setup: cursors=%d, partial=%v", n, readSync(w, a, id).PartialFolders)
	}
	w.clock.Advance(21 * 24 * time.Hour)
	// One checkpoint is lost, then the storage is completely healthy,
	// sustained 500 ms per request: the explicitly supported fast-provider
	// row. This is a fault injection, not a manufactured cursor/phase.
	must(t, w.st.Memory.DeleteEntry(bg, inbox.Partition(id), mailboxes.KeySync))
	previous := w.st.Interrupt
	w.st.Interrupt = func(ctx context.Context, step store.Step, partition, key string) error {
		w.clock.Advance(500 * time.Millisecond)
		return previous(ctx, step, partition, key)
	}
	w.fake.Before = func(providerstest.Call) error { w.clock.Advance(200 * time.Millisecond); return nil }
	o := w.fake.Add(t, providerstest.Message(2), w.clock.Now())
	// The plain fake lists its folders whole, so an import is claimed
	// before its place is read (X9 is the real adapter's), and one cut by a
	// step is taken over once more: forty polls here, eleven at most
	// through the real adapter (TestAWideMailboxAtTheSlowRow).
	for i := range 40 {
		if i%7 == 4 {
			a = w.enclave()
			w.fill()
		}
		out := w.poll(a, id)
		s := readSync(w, a, id)
		t.Logf("poll %d outcome=%s rebuild=%v folders=%d", i, out, s.Rebuild, len(s.Folders))
		if w.stored(a, id, o) {
			break
		}
		w.clock.Advance(5 * time.Minute)
	}
	if !w.stored(a, id, old) {
		t.Fatal("existing copy was lost")
	}
	if !w.stored(a, id, o) {
		t.Fatalf("healthy 500 ms storage never rebuilds %d cursors; new admitted mail remains missing; state=%+v", len(readFolds(w, a, id)), readSync(w, a, id))
	}
}
