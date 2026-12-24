package graphtest

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
)

// The well-known folders the played mailbox has (well-known-names): the
// root, the included inbox and archive, and every excluded name but
// scheduled, which it lacks (well-known-missing).
var wellKnown = []string{
	"msgfolderroot", "inbox", "archive", "junkemail", "deleteditems", "sentitems", "drafts", "outbox",
	"conversationhistory", "syncissues", "recoverableitemsdeletions",
}

// Display names (localised-display-names: illustrative only; the adapter
// never reads one).
var displayNames = map[string]map[string]string{
	"en": {
		"msgfolderroot": "Top of Information Store", "inbox": "Inbox", "archive": "Archive", "junkemail": "Junk Email",
		"deleteditems": "Deleted Items", "sentitems": "Sent Items", "drafts": "Drafts", "outbox": "Outbox",
		"conversationhistory": "Conversation History", "syncissues": "Sync Issues", "recoverableitemsdeletions": "Deletions",
	},
	"es": {
		"msgfolderroot": "Parte superior del almacén de información", "inbox": "Bandeja de entrada", "archive": "Archivo",
		"junkemail": "Correo no deseado", "deleteditems": "Elementos eliminados", "sentitems": "Elementos enviados",
		"drafts": "Borradores", "outbox": "Bandeja de salida", "conversationhistory": "Historial de conversaciones",
		"syncissues": "Incidencias de sincronización", "recoverableitemsdeletions": "Eliminaciones",
	},
}

// recoverableRoot is the parent of recoverableitemsdeletions: outside the
// root's subtree, never listed (recoverable-items-hidden).
const recoverableRoot = "AQMk-recoverableitemsroot=="

type folder struct {
	id, wellKnown, name, parent string
	hidden, search              bool
}

type message struct {
	n        int
	gen      int // the regular id's generation, changed by every move (regular-ids-change)
	folder   string
	received time.Time
	read     bool
	mime     []byte
	purged   bool
}

func (m *message) immutableID() string { return fmt.Sprintf("AAMkImm%06d=", m.n) }
func (m *message) regularID() string   { return fmt.Sprintf("AAMkReg%06d-%d=", m.n, m.gen) }

type event struct {
	seq    int
	folder string
	msg    int
}

// item is one message a delta page lists.
type item struct {
	msg     int
	removed bool
}

// state is what a delta or skip token stands for.
type state struct {
	folder  string
	seq     int    // a delta token: changes after it
	items   []item // a skip token: the round's or the delta's rest
	endSeq  int
	selects []string
	expired bool
	reset   bool
}

type mailbox struct {
	folders  map[string]*folder
	byWK     map[string]string
	messages map[int]*message
	events   []event
	seq      int
	nextID   int
	deltas   map[string]*state
	skips    map[string]*state
}

func folderID(name string) string { return "AQMk-" + name + "==" }

func newMailbox(locale string) *mailbox {
	b := &mailbox{folders: map[string]*folder{}, byWK: map[string]string{}, messages: map[int]*message{}, deltas: map[string]*state{}, skips: map[string]*state{}}
	names := displayNames[locale]
	if names == nil {
		names = displayNames["en"]
	}
	for _, wk := range wellKnown {
		f := &folder{id: folderID(wk), wellKnown: wk, name: names[wk], parent: folderID("msgfolderroot")}
		switch wk {
		case "msgfolderroot":
			f.parent = ""
		case "recoverableitemsdeletions":
			f.parent, f.hidden = recoverableRoot, true
		}
		b.folders[f.id] = f
		b.byWK[wk] = f.id
	}
	return b
}

func (b *mailbox) record(folder string, msg int) {
	b.seq++
	b.events = append(b.events, event{seq: b.seq, folder: folder, msg: msg})
}

func (b *mailbox) resolve(idOrName string) (*folder, bool) {
	if id, ok := b.byWK[strings.ToLower(idOrName)]; ok {
		return b.folders[id], true
	}
	f, ok := b.folders[idOrName]
	return f, ok
}

func (b *mailbox) mustFolder(tb testing.TB, idOrName string) *folder {
	f, ok := b.resolve(idOrName)
	if !ok {
		tb.Fatalf("graphtest: no folder %q", idOrName)
	}
	return f
}

func (b *mailbox) byImmutable(tb testing.TB, id string) *message {
	n, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(id, "AAMkImm"), "="))
	m := b.messages[n]
	if err != nil || m == nil {
		tb.Fatalf("graphtest: no message %q", id)
	}
	return m
}

// ---- What the person does in Outlook (never HTTP: the adapter only reads) ----

// WellKnownID is the id of a well-known folder by its name.
func (s *Server) WellKnownID(name string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.box.mustFolder(s.tb, name).id
}

// Deliver puts a message into a folder (an id or a well-known name) and
// answers its immutable id.
func (s *Server) Deliver(into string, received time.Time, mime []byte) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	b := s.box
	f := b.mustFolder(s.tb, into)
	b.nextID++
	m := &message{n: b.nextID, folder: f.id, received: received, mime: slices.Clone(mime)}
	b.messages[m.n] = m
	b.record(f.id, m.n)
	return m.immutableID()
}

// Move moves a message to a folder: its regular id changes, its immutable id
// does not (immutable-ids).
func (s *Server) Move(id, to string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b := s.box
	m := b.byImmutable(s.tb, id)
	f := b.mustFolder(s.tb, to)
	from := m.folder
	m.folder = f.id
	m.gen++
	b.record(from, m.n)
	b.record(f.id, m.n)
}

// Purge deletes a message for good.
func (s *Server) Purge(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.box.byImmutable(s.tb, id)
	m.purged = true
	s.box.record(m.folder, m.n)
}

// MarkRead marks a message read: a change its folder's delta reports.
func (s *Server) MarkRead(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.box.byImmutable(s.tb, id)
	m.read = true
	s.box.record(m.folder, m.n)
}

// IsRead says whether a message is read.
func (s *Server) IsRead(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.box.byImmutable(s.tb, id).read
}

// CreateFolder makes a folder under parent (an id or a well-known name) and
// answers its id; CreateHiddenFolder a hidden one; CreateSearchFolder a
// search folder.
func (s *Server) CreateFolder(parent, name string) string {
	return s.create(parent, name, false, false)
}

// CreateHiddenFolder makes a hidden folder under parent.
func (s *Server) CreateHiddenFolder(parent, name string) string {
	return s.create(parent, name, true, false)
}

// CreateSearchFolder makes a search folder under parent.
func (s *Server) CreateSearchFolder(parent, name string) string {
	return s.create(parent, name, false, true)
}

func (s *Server) create(parent, name string, hidden, search bool) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	b := s.box
	p := b.mustFolder(s.tb, parent)
	b.nextID++
	id := fmt.Sprintf("AQMk-f%05d==", b.nextID)
	b.folders[id] = &folder{id: id, name: name, parent: p.id, hidden: hidden, search: search}
	return id
}

// ErrWellKnown refuses to move or delete a well-known folder
// (well-known-immovable, an assumption until T201).
var ErrWellKnown = errors.New("graphtest: a well-known folder cannot be moved or deleted (assumed)")

// MoveFolder reparents a folder; its id stays (folder-ids-constant).
func (s *Server) MoveFolder(id, to string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	b := s.box
	f := b.mustFolder(s.tb, id)
	if f.wellKnown != "" {
		return ErrWellKnown
	}
	f.parent = b.mustFolder(s.tb, to).id
	return nil
}

// RenameFolder renames a folder; nothing the adapter reads changes.
func (s *Server) RenameFolder(id, name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.box.mustFolder(s.tb, id).name = name
}

// DeleteFolder is the person deleting a folder in Outlook: it moves under
// deleted items, its messages' parent unchanged (folder-delete-destination,
// an assumption until T201).
func (s *Server) DeleteFolder(id string) error { return s.MoveFolder(id, "deleteditems") }

// EmptyDeletedItems purges every message under deleted items and removes its
// subfolders.
func (s *Server) EmptyDeletedItems() {
	s.mu.Lock()
	defer s.mu.Unlock()
	b := s.box
	top := b.byWK["deleteditems"]
	under := map[string]bool{top: true}
	for changed := true; changed; {
		changed = false
		for id, f := range b.folders {
			if !under[id] && under[f.parent] {
				under[id], changed = true, true
			}
		}
	}
	for _, n := range sortedMessages(b.messages) {
		if m := b.messages[n]; !m.purged && under[m.folder] {
			m.purged = true
			b.record(m.folder, m.n)
		}
	}
	for id := range under {
		if id != top {
			delete(b.folders, id)
		}
	}
}

// ExpireDeltaTokens makes every delta and skip token issued so far unknown:
// syncStateNotFound (delta-token-expired).
func (s *Server) ExpireDeltaTokens() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range s.box.deltas {
		t.expired = true
	}
	for _, t := range s.box.skips {
		t.expired = true
	}
}

// ResetSync makes every delta token issued so far answer 410 Gone
// (delta-reset-410).
func (s *Server) ResetSync() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range s.box.deltas {
		t.reset = true
	}
}

// ---- providerstest.Mailbox ----

// Scope is the inbox.
func (s *Server) Scope() providers.Scope {
	return providers.Scope{Kind: contracts.MailboxOutlook, Folder: folderID("inbox")}
}

// Add delivers raw to the inbox.
func (s *Server) Add(_ testing.TB, raw []byte, date time.Time) providers.Occurrence {
	return providers.Occurrence{Kind: contracts.MailboxOutlook, ID: s.Deliver("inbox", date, raw)}
}

// AddExcluded delivers raw to junk.
func (s *Server) AddExcluded(_ testing.TB, raw []byte, date time.Time) providers.Occurrence {
	return providers.Occurrence{Kind: contracts.MailboxOutlook, ID: s.Deliver("junkemail", date, raw)}
}

// Delete purges a message.
func (s *Server) Delete(_ testing.TB, o providers.Occurrence) { s.Purge(o.ID) }

// Exclude moves a message to junk; its immutable id stays.
func (s *Server) Exclude(_ testing.TB, o providers.Occurrence) providers.Occurrence {
	s.Move(o.ID, "junkemail")
	return o
}

// LosePosition expires every token issued so far.
func (s *Server) LosePosition(testing.TB) { s.ExpireDeltaTokens() }

func sortedMessages(m map[int]*message) []int {
	ns := make([]int, 0, len(m))
	for n := range m {
		ns = append(ns, n)
	}
	slices.Sort(ns)
	return ns
}
