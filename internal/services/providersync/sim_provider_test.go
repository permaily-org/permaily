package providersync_test

import (
	"errors"

	"bytes"
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
)

// The simulation's provider: one mailbox at Gmail, Graph or an IMAP host,
// written from ADR 0042's description of each (not from the engine, and not
// from providerstest.Fake), read through a providers.Adapter whose every
// request is a yield. Besides answering, it keeps what the oracle needs:
// every occurrence it ever held, the status of each after every change, and
// which of them it told the engine about as live changes.

const (
	simIMAPHost = "simhost"
	simIMAPUser = "person@simhost.test"
	simIMAPPass = "sim app password"
	simLarge    = 30 << 20
)

// Graph's folders of a new mailbox.
const (
	gInbox   = "AQMkInbox"
	gArchive = "AQMkArchive"
	gJunk    = "AQMkJunk"
	gDeleted = "AQMkDeleted"
	gSent    = "AQMkSent"
	gDrafts  = "AQMkDrafts"
)

// simStatus is what the provider's own truth says of an occurrence now.
type simStatus int

const (
	// stIncluded: there, in an included place.
	stIncluded simStatus = iota + 1
	// stExcluded: there, in a place that is evidence of leaving (Gmail's
	// excluded labels; a Graph excluded well-known folder itself).
	stExcluded
	// stOther: there, in a place that is no evidence and not read (a Graph
	// folder unknown or under an excluded one; an IMAP folder excluded or
	// not read).
	stOther
	// stGone: not there (deleted for good, expunged, its folder gone).
	stGone
	// stGoneEpoch: an IMAP occurrence whose folder now has a greater
	// UIDVALIDITY: gone, but its copy is removed only when the new epoch's
	// enumeration admits the message by its date (G2).
	stGoneEpoch
)

func (s simStatus) String() string {
	return [...]string{"?", "included", "excluded", "other", "gone", "gone_epoch"}[s]
}

type simMsg struct {
	n      int
	id     string
	raw    []byte
	date   time.Time
	labels []string
	parent string
	// places are the Graph folders it has been in, in turn.
	places  []string
	history uint64
	deleted bool
	// large: its body is past MaxMessageBytes (never held in memory);
	// complex: past the preflight; unreadable: reads left that answer
	// outside their shape (-1: every one).
	large, complex bool
	unreadable     int
}

type simRecord struct {
	id      uint64
	change  providers.Change
	unlabel bool
}

type simGFolder struct {
	parent, wellKnown string
	events            []simGEvent
	minSeq            uint64
	gone              bool
	// included says the folder's place is included now; leftIncluded
	// when it last stopped being (its place kept by an enclave may admit
	// for KeepFor after: the fourth review of #310, R2's rule).
	included     bool
	leftIncluded time.Time
}

type simGEvent struct {
	seq     uint64
	id      string
	removed bool
}

type simIFolder struct {
	validity, next uint32
	roles          []string
	msgs           map[uint32]*simMsg
	gone           bool
}

type simListing struct {
	scope   string
	changes []providers.Change
	head    providers.Position
	unitIDs []string
	live    bool
}

// simOcc is the oracle's record of one occurrence.
type simOcc struct {
	key string
	o   providers.Occurrence
	n   int
	// arrived is when the occurrence came to be; entered the provider's
	// sequence when it last entered an included place.
	arrived time.Time
	entered uint64
	// servedLive: the engine was told of it as a live change after it last
	// entered an included place.
	servedLive bool
	// labelServed: a Gmail label's change of it, not excluded, was served
	// by the history while it was included: the engine admits it by its
	// date, an undated one always (R10.3; R11.4).
	labelServed bool
	// liveElsewhere: an Outlook folder's live delta served it while it was
	// not included (its folder out, its listing in the engine older): the
	// engine's claim from that read is told live (6j).
	liveElsewhere bool
	// everLive: it was told as a live change in an included place at some
	// time: a copy the engine made then stays through moves between
	// included places, which are no evidence ("Deletions").
	everLive bool
	// unanswered: a check of it was answered with no fact since its status
	// last changed (no evidence: the copy stays, "Deletions").
	unanswered bool
	// lost: the provider lost the position of its scope after it entered
	// (a reset): what it said before no longer reaches the engine.
	// listedNotAhead: a listing (not live) served it while its date was
	// not ahead: that listing was bound to admit it.
	listedNotAhead bool
	lost           bool
	// expunged: an IMAP occurrence expunged in its own epoch, before its
	// folder's UIDVALIDITY changed.
	expunged   bool
	date       time.Time
	large      bool
	complex    bool
	unreadable int
	// status is its status now; everIncluded whether it ever was included.
	status       simStatus
	everIncluded bool
	// statusLog is every status it had, with the oracle's sequence.
	statusLog []simStatusAt
}

type simStatusAt struct {
	seq uint64
	st  simStatus
}

type simProvider struct {
	// raws: each occurrence's body reads and how they ended (noteRaw).
	raws map[string][]simRaw
	// asked: the oracle's sequence at each answer about an occurrence
	// (an Evidence, a body's read), what the engine read, not what was
	// true (the seventh review's audit, b); seqNow the oracle's sequence.
	asked map[string][]uint64
	// folderAsked: what IMAP answers reported of a folder itself, each a
	// fact about every occurrence of an older epoch in it (noteFolder).
	folderAsked map[string][]simFolderAnswer
	// walksDone: each walk completed, when it began and ended (6k).
	walksDone []simWalkDone
	// roundsFrom: when each Graph folder's round began from its first page.
	roundsFrom map[string][]time.Time
	seqNow     atomic.Uint64
	kind       contracts.MailboxKind
	sched      *simSched
	// slice bounds an IMAP enumeration's page, the server's own (simSlow).
	slice int
	// commands: an IMAP call charges the budget a command at a time, as
	// the real adapter does (simSlow.Command).
	commands bool

	mu       sync.Mutex
	seq      uint64
	next     int
	msgs     map[string]*simMsg
	history  []simRecord
	minHist  uint64
	gfold    map[string]*simGFolder
	ifold    map[string]*simIFolder
	validity uint32
	lists    map[string]*simListing
	// token is the access token the provider takes now; tokenGen moves it
	// (an expired token).
	tokenGen int
	// authFail: IMAP logins fail (the app password revoked).
	authFail bool
	// unlabelled: the share (of 4) of Gmail history records that name no
	// labels.
	unlabelled int
	occ        map[string]*simOcc
	occOrder   []string
	// metLarge, metComplex and metUnreadable are the occurrences whose
	// bytes the engine asked for and was answered too large, given past
	// the preflight's bounds, or answered outside their shape (the counts
	// the person is shown follow them).
	metLarge, metComplex, metUnreadable map[string]bool
	// readComplex: every occurrence whose body past the preflight's bounds
	// the engine read, wherever from and whatever the provider lost since:
	// the most a claim can count too complex.
	readComplex map[string]bool
	// seamErrors are breaches of the Source's rules by its caller.
	seamErrors []string
	requests   int
	// changed: the provider changed the world during a call (ProvEpoch).
	changed bool
}

func newSimProvider(kind contracts.MailboxKind, sched *simSched) *simProvider {
	p := &simProvider{kind: kind, sched: sched, msgs: map[string]*simMsg{}, gfold: map[string]*simGFolder{}, ifold: map[string]*simIFolder{}, lists: map[string]*simListing{}, occ: map[string]*simOcc{}, metLarge: map[string]bool{}, metComplex: map[string]bool{}, metUnreadable: map[string]bool{}, readComplex: map[string]bool{}, validity: 1_700_000_000, seq: 1000}
	switch kind {
	case contracts.MailboxOutlook:
		p.gfold[gInbox] = &simGFolder{}
		p.gfold[gArchive] = &simGFolder{}
		p.gfold[gJunk] = &simGFolder{wellKnown: "junkemail"}
		p.gfold[gDeleted] = &simGFolder{wellKnown: "deleteditems"}
		p.gfold[gSent] = &simGFolder{wellKnown: "sentitems"}
		p.gfold[gDrafts] = &simGFolder{wellKnown: "drafts"}
	case contracts.MailboxIMAP:
		for _, f := range [][2]string{{"Archive", `\Archive`}, {"Drafts", `\Drafts`}, {"INBOX", ""}, {"Junk", `\Junk`}, {"Sent", `\Sent`}, {"Trash", `\Trash`}} {
			p.addIMAPFolder(f[0], f[1])
		}
	}
	return p
}

func (p *simProvider) accessToken() string { return "sim-access-" + strconv.Itoa(p.tokenGen) }

// ---- the provider's state, changed as its owner changes it ----

// simBody is message n's bytes: complex ones carry 2,100 header lines,
// past the preflight's MaxHeaderLines.
func simBody(n int, date time.Time, complexBody bool) []byte {
	var b bytes.Buffer
	fmt.Fprintf(&b, "From: sender%d@example.org\r\nTo: person@example.org\r\nSubject: sim %d\r\nMessage-ID: <sim%d@example.org>\r\n", n, n, n)
	if !date.IsZero() {
		fmt.Fprintf(&b, "Date: %s\r\n", date.Format(time.RFC1123Z))
	}
	if complexBody {
		for i := range 2100 {
			fmt.Fprintf(&b, "X-Sim-%d: %d\r\n", i, i)
		}
	}
	fmt.Fprintf(&b, "\r\nsim body %d\r\n", n)
	return b.Bytes()
}

// simNewMsg is a message's state at its arrival.
type simNewMsg struct {
	n          int
	date       time.Time
	large      bool
	complex    bool
	unreadable int
}

func (p *simProvider) newMsg(m simNewMsg) *simMsg {
	return &simMsg{n: m.n, date: m.date, raw: simBody(m.n, m.date, m.complex), large: m.large, complex: m.complex, unreadable: m.unreadable}
}

// gmailAdd adds a Gmail message with labels: a messageAdded record.
func (p *simProvider) gmailAdd(nm simNewMsg, labels []string, unlabelled bool) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.next++
	id := fmt.Sprintf("18c%013x", p.next)
	p.seq++
	m := p.newMsg(nm)
	m.id, m.labels, m.history = id, slices.Clone(labels), p.seq
	p.msgs[id] = m
	o := providers.Occurrence{Kind: contracts.MailboxGmail, ID: id}
	p.history = append(p.history, simRecord{id: p.seq, change: p.gmailChange(o, providers.ChangeAdded, labels), unlabel: unlabelled})
	p.track(o, m)
	return id
}

func (p *simProvider) gmailChange(o providers.Occurrence, k providers.ChangeKind, labels []string) providers.Change {
	return providers.Change{Occurrence: o, Kind: k, Labels: slices.Clone(labels), Size: providers.UnknownSize, Class: providers.GmailClass(labels)}
}

// gmailRelabel sets a message's labels: a label record.
func (p *simProvider) gmailRelabel(id string, labels []string, unlabelled bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	m := p.msgs[id]
	if m == nil || m.deleted {
		return
	}
	p.seq++
	m.labels, m.history = slices.Clone(labels), p.seq
	o := providers.Occurrence{Kind: contracts.MailboxGmail, ID: id}
	p.history = append(p.history, simRecord{id: p.seq, change: p.gmailChange(o, providers.ChangeChanged, labels), unlabel: unlabelled})
}

// graphAdd adds a message to a Graph folder.
func (p *simProvider) graphAdd(nm simNewMsg, folder string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.next++
	id := fmt.Sprintf("AAMkImmutable%06d", p.next)
	m := p.newMsg(nm)
	m.id, m.parent, m.places = id, folder, []string{folder}
	p.msgs[id] = m
	p.graphEvent(folder, id, false)
	p.track(providers.Occurrence{Kind: contracts.MailboxOutlook, ID: id}, m)
	return id
}

func (p *simProvider) graphEvent(folder, id string, removed bool) {
	p.seq++
	if gf := p.gfold[folder]; gf != nil {
		gf.events = append(gf.events, simGEvent{seq: p.seq, id: id, removed: removed})
	}
}

// graphMove moves a message to a folder: @removed in the old, an item in
// the new, the same immutable id.
func (p *simProvider) graphMove(id, folder string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	m := p.msgs[id]
	if m == nil || m.deleted || p.gfold[folder] == nil || p.gfold[folder].gone || m.parent == folder {
		return
	}
	p.graphEvent(m.parent, id, true)
	m.parent = folder
	m.places = append(m.places, folder)
	p.graphEvent(folder, id, false)
	// What a folder's delta told before the move binds nothing now: the
	// new folder tells it again, live from its delta or listed by its
	// first round, whose date decides.
	if oc := p.occ[id]; oc != nil {
		oc.servedLive = false
	}
}

// accepted says e is a fact the engine takes as evidence: not found; a
// Gmail message's excluded labels; a Graph message's parent an excluded
// well-known folder itself (I2); never a FactNone or a present answer
// that proves nothing. The caller holds p.mu.
func (p *simProvider) accepted(e providers.Evidence) bool {
	switch {
	case e.Fact == providers.FactNotFound:
		return true
	case e.Fact != providers.FactPresent:
		return false
	case p.kind == contracts.MailboxGmail:
		return e.Class == providers.ClassExcluded
	case p.kind == contracts.MailboxOutlook:
		f := p.gfold[e.Parent]
		return f != nil && f.wellKnown != ""
	}
	return false
}

// noteAsked records an accepted answer about the occurrence of key k; the
// caller holds p.mu.
func (p *simProvider) noteAsked(k string) {
	if p.asked == nil {
		p.asked = map[string][]uint64{}
	}
	p.asked[k] = append(p.asked[k], p.seqNow.Load())
}

// simFolderAnswer is what one IMAP answer reported of its folder: the
// UIDVALIDITY it carried, or that the folder does not exist.
type simFolderAnswer struct {
	seq      uint64
	validity uint32
	gone     bool
}

// noteFolder records what an IMAP answer reported of its folder itself: a
// UIDVALIDITY (validity), or NONEXISTENT (gone). Only an answer that told
// one of them is recorded; a FactNone, a reset or a failed call told
// neither (X6, the ninth review). The caller holds p.mu.
func (p *simProvider) noteFolder(folder string, validity uint32, gone bool) {
	if p.kind != contracts.MailboxIMAP {
		return
	}
	if p.folderAsked == nil {
		p.folderAsked = map[string][]simFolderAnswer{}
	}
	p.folderAsked[folder] = append(p.folderAsked[folder], simFolderAnswer{seq: p.seqNow.Load(), validity: validity, gone: gone})
}

// askedSince says the engine read an accepted answer about the occurrence
// of key k at or after the oracle's sequence seq: about it, or, for IMAP,
// about its folder, when that answer reported the folder nonexistent or a
// UIDVALIDITY greater than the occurrence's own epoch. A folder answered
// at the occurrence's epoch, or answered with no fact, is no evidence for
// it (X6).
func (p *simProvider) askedSince(k string, seq uint64) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, s := range p.asked[k] {
		if s >= seq {
			return true
		}
	}
	if oc := p.occ[k]; oc != nil && p.kind == contracts.MailboxIMAP {
		for _, a := range p.folderAsked[oc.o.Folder] {
			if a.seq >= seq && (a.gone || a.validity > oc.o.UIDValidity) {
				return true
			}
		}
	}
	return false
}

// unplaced says the occurrence of key k is where no listing places it (a
// Graph folder past the depth bound or gone from the tree, an IMAP folder
// with no class), not in a known excluded subtree.
func (p *simProvider) unplaced(k string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	oc := p.occ[k]
	if oc == nil {
		return false
	}
	switch p.kind {
	case contracts.MailboxOutlook:
		m := p.msgs[oc.o.ID]
		return m != nil && p.graphClass(m.parent) == providers.ClassUnknown && !p.graphPastDepth(m.parent)
	case contracts.MailboxIMAP:
		return p.imapClass(oc.o.Folder) == providers.ClassUnknown
	}
	return false
}

// graphPastDepth says folder id's chain reaches the root, past
// MaxFolderDepth: a place the engine refuses, known (D44), not unplaced.
// The caller holds p.mu.
func (p *simProvider) graphPastDepth(id string) bool {
	for depth := 0; depth < 4*providers.MaxFolderDepth; depth++ {
		f, ok := p.gfold[id]
		if !ok || f.gone {
			return false
		}
		if f.parent == "" {
			return depth >= providers.MaxFolderDepth
		}
		id = f.parent
	}
	return false
}

// graphMessagesIn counts the messages in folder id now.
func (p *simProvider) graphMessagesIn(id string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, m := range p.msgs {
		if !m.deleted && m.parent == id {
			n++
		}
	}
	return n
}

// graphParentOf is the folder a Graph message of the occurrence key is in
// now; empty for any other.
func (p *simProvider) graphParentOf(k string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if oc := p.occ[k]; oc != nil {
		if m := p.msgs[oc.o.ID]; m != nil {
			return m.parent
		}
	}
	return ""
}

// graphTouch marks a message read: a delta change in its folder.
func (p *simProvider) graphTouch(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if m := p.msgs[id]; m != nil && !m.deleted {
		p.graphEvent(m.parent, id, false)
	}
}

// graphFolderAdd makes a folder under parent.
func (p *simProvider) graphFolderAdd(parent string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.next++
	id := fmt.Sprintf("AQMkFolder%04d", p.next)
	p.gfold[id] = &simGFolder{parent: parent}
	return id
}

// graphFolderMove reparents a folder the person made (a well-known one
// cannot move); moving it under a folder of its own subtree is refused.
func (p *simProvider) graphFolderMove(id, parent string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	f := p.gfold[id]
	if f == nil || f.gone || f.wellKnown != "" || id == gInbox || id == gArchive || p.gfold[parent] == nil || p.gfold[parent].gone {
		return
	}
	for a, d := parent, 0; a != "" && d < 20; d++ {
		if a == id {
			return
		}
		a = p.gfold[a].parent
	}
	f.parent = parent
}

// graphFolderPurge deletes a folder the person made for good, with its
// subfolders and their messages (404 from then on).
func (p *simProvider) graphFolderPurge(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	f := p.gfold[id]
	if f == nil || f.gone || f.wellKnown != "" || id == gInbox || id == gArchive {
		return
	}
	var purge func(string)
	purge = func(fid string) {
		p.gfold[fid].gone = true
		for _, mid := range sortedMapKeys(p.msgs) {
			if m := p.msgs[mid]; m.parent == fid && !m.deleted {
				m.deleted = true
				p.graphEvent(fid, mid, true)
			}
		}
		for _, c := range sortedMapKeys(p.gfold) {
			if p.gfold[c].parent == fid && !p.gfold[c].gone {
				purge(c)
			}
		}
	}
	purge(id)
}

// graphGone says a Graph folder is gone (purged) or was never made.
func (p *simProvider) graphGone(id string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	f := p.gfold[id]
	return f == nil || f.gone
}

// noteRaw records a body's read and how it ended, for the oracle: an import
// cut by its step's time reads no body after its claim, or one its
// deadline ended.
func (p *simProvider) noteRaw(o providers.Occurrence, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.raws == nil {
		p.raws = map[string][]simRaw{}
	}
	k := simOccKey(o)
	p.raws[k] = append(p.raws[k], simRaw{at: time.Now(), err: err})
}

// rawsSince are an occurrence's body reads at or after t.
func (p *simProvider) rawsSince(o providers.Occurrence, t time.Time) []simRaw {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []simRaw
	for _, r := range p.raws[simOccKey(o)] {
		if !r.at.Before(t) {
			out = append(out, r)
		}
	}
	return out
}

type simRaw struct {
	at  time.Time
	err error
}

// graphFolderGone says a Graph folder no longer exists.
func (p *simProvider) graphFolderGone(id string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	f, ok := p.gfold[id]
	return !ok || f.gone
}

// graphExpire makes a folder's delta tokens unknown (syncStateNotFound).
func (p *simProvider) graphExpire(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.seq++
	if f := p.gfold[id]; f != nil {
		f.minSeq = p.seq
	}
	for _, oc := range p.occ {
		if m := p.msgs[oc.o.ID]; m != nil && m.parent == id {
			oc.servedLive, oc.liveElsewhere, oc.lost = false, false, true
		}
	}
}

func (p *simProvider) addIMAPFolder(name, role string) {
	p.validity++
	var roles []string
	if role != "" {
		roles = []string{role}
	}
	p.ifold[name] = &simIFolder{validity: p.validity, next: 1, roles: roles, msgs: map[uint32]*simMsg{}}
}

// imapFolderAdd makes a folder (a name already there, gone, is made again
// under a greater UIDVALIDITY).
func (p *simProvider) imapFolderAdd(name, role string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if f := p.ifold[name]; f != nil && !f.gone {
		return
	}
	p.addIMAPFolder(name, role)
}

// imapAppend appends a message to a folder: a new UID.
func (p *simProvider) imapAppend(folder string, m *simMsg) (providers.Occurrence, bool) {
	f := p.ifold[folder]
	if f == nil || f.gone {
		return providers.Occurrence{}, false
	}
	uid := f.next
	f.next++
	p.seq++
	f.msgs[uid] = m
	o := providers.Occurrence{Kind: contracts.MailboxIMAP, Folder: folder, UIDValidity: f.validity, UID: uid}
	p.track(o, m)
	return o, true
}

func (p *simProvider) imapAdd(nm simNewMsg, folder string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.imapAppend(folder, p.newMsg(nm))
}

// imapMove moves the message with UID uid of folder to another: an expunge
// and a new UID there.
func (p *simProvider) imapMove(folder string, uid uint32, to string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	f, t := p.ifold[folder], p.ifold[to]
	if f == nil || f.gone || t == nil || t.gone || f.msgs[uid] == nil || folder == to {
		return
	}
	m := f.msgs[uid]
	delete(f.msgs, uid)
	p.seq++
	c := *m
	p.imapAppend(to, &c)
}

// imapExpunge deletes a message for good.
func (p *simProvider) imapExpunge(folder string, uid uint32) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if f := p.ifold[folder]; f != nil {
		delete(f.msgs, uid)
		p.seq++
	}
}

// imapRevalidate gives a folder a greater UIDVALIDITY, its messages
// renumbered (new occurrences).
func (p *simProvider) imapRevalidate(name string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	f := p.ifold[name]
	if f == nil || f.gone {
		return
	}
	old := f.msgs
	for _, oc := range p.occ {
		if oc.o.Kind == contracts.MailboxIMAP && oc.o.Folder == name && oc.o.UIDValidity == f.validity && old[oc.o.UID] == nil {
			// Expunged in its own epoch before the new one: gone, which
			// its epoch's search proves, not an old epoch's copy (G2).
			oc.expunged = true
		}
	}
	p.validity++
	f.validity, f.next, f.msgs = p.validity, 1, map[uint32]*simMsg{}
	for _, uid := range sortedUIDKeys(old) {
		p.imapAppend(name, old[uid])
	}
}

// imapRename renames a folder (choice 20: a deleted one and a new one): the
// old name answers NONEXISTENT, the new holds its messages under a new
// UIDVALIDITY.
func (p *simProvider) imapRename(name, to string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	f := p.ifold[name]
	if f == nil || f.gone || name == "INBOX" {
		return
	}
	if g := p.ifold[to]; g != nil && !g.gone {
		return
	}
	f.gone = true
	p.addIMAPFolder(to, strings.Join(f.roles, ""))
	for _, uid := range sortedUIDKeys(f.msgs) {
		c := *f.msgs[uid]
		p.imapAppend(to, &c)
	}
	p.seq++
}

// imapDelete deletes a folder (its messages with it).
func (p *simProvider) imapDelete(name string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if f := p.ifold[name]; f != nil && name != "INBOX" {
		f.gone = true
		p.seq++
	}
}

// imapRole sets a folder's role ("" for none): a reclassification.
func (p *simProvider) imapRole(name, role string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if f := p.ifold[name]; f != nil && !f.gone && name != "INBOX" {
		f.roles = nil
		if role != "" {
			f.roles = []string{role}
		}
		p.seq++
	}
}

// gmailDelete deletes a message for good: messageDeleted.
func (p *simProvider) gmailDelete(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	m := p.msgs[id]
	if m == nil || m.deleted {
		return
	}
	p.seq++
	m.deleted, m.history = true, p.seq
	o := providers.Occurrence{Kind: contracts.MailboxGmail, ID: id}
	p.history = append(p.history, simRecord{id: p.seq, change: p.gmailChange(o, providers.ChangeRemoved, nil)})
}

// graphDelete deletes a message for good.
func (p *simProvider) graphDelete(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	m := p.msgs[id]
	if m == nil || m.deleted {
		return
	}
	m.deleted = true
	p.graphEvent(m.parent, id, true)
}

// losePosition: Gmail's history before now lost (404 on it).
func (p *simProvider) gmailLose() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.seq++
	p.minHist = p.seq
	for _, oc := range p.occ {
		oc.servedLive, oc.labelServed, oc.liveElsewhere, oc.lost = false, false, false, true
	}
}

// ---- the statuses ----

// track records a new occurrence; the caller holds p.mu.
func (p *simProvider) track(o providers.Occurrence, m *simMsg) {
	k := simOccKey(o)
	if _, ok := p.occ[k]; ok {
		return
	}
	p.occ[k] = &simOcc{key: k, o: o, n: m.n, arrived: time.Now(), date: m.date, large: m.large, complex: m.complex, unreadable: m.unreadable}
	p.occOrder = append(p.occOrder, k)
}

func simOccKey(o providers.Occurrence) string {
	if o.Kind == contracts.MailboxIMAP {
		return fmt.Sprintf("%s/%d/%d", o.Folder, o.UIDValidity, o.UID)
	}
	return o.ID
}

// statusOf is an occurrence's status now; the caller holds p.mu.
func (p *simProvider) statusOf(o providers.Occurrence) simStatus {
	switch p.kind {
	case contracts.MailboxGmail:
		m := p.msgs[o.ID]
		if m == nil || m.deleted {
			return stGone
		}
		if providers.GmailClass(m.labels) == providers.ClassExcluded {
			return stExcluded
		}
		return stIncluded
	case contracts.MailboxOutlook:
		m := p.msgs[o.ID]
		if m == nil || m.deleted || p.gfold[m.parent] == nil || p.gfold[m.parent].gone {
			return stGone
		}
		f := p.gfold[m.parent]
		if f.wellKnown != "" {
			return stExcluded
		}
		if p.graphClass(m.parent) == providers.ClassIncluded {
			return stIncluded
		}
		return stOther
	}
	f := p.ifold[o.Folder]
	if oc := p.occ[simOccKey(o)]; oc != nil && oc.expunged {
		return stGone
	}
	if f != nil && !f.gone && f.validity > o.UIDValidity {
		return stGoneEpoch
	}
	if f == nil || f.gone || f.validity != o.UIDValidity || f.msgs[o.UID] == nil {
		return stGone
	}
	if p.imapClass(o.Folder) == providers.ClassIncluded {
		return stIncluded
	}
	return stOther
}

// refresh recomputes every occurrence's status, logging changes at seq;
// called by the controller after each change of the world.
func (p *simProvider) refresh(seq uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for id, f := range p.gfold {
		in := p.graphClass(id) == providers.ClassIncluded
		if f.included && !in {
			f.leftIncluded = time.Now()
		}
		f.included = in
	}
	for _, k := range p.occOrder {
		oc := p.occ[k]
		st := p.statusOf(oc.o)
		if st == oc.status {
			continue
		}
		if st == stIncluded {
			oc.everIncluded = true
			oc.entered = p.seq
			oc.servedLive = false
		}
		oc.status = st
		oc.unanswered = false
		oc.statusLog = append(oc.statusLog, simStatusAt{seq: seq, st: st})
	}
}

// graphClass walks a folder's ancestry: excluded under an excluded
// well-known folder, unknown when a parent is missing, included at the root.
func (p *simProvider) graphClass(id string) providers.Class {
	// A top folder's parent is "" here, the root: MaxFolderDepth links
	// are as many folders, the engine's bound.
	for range providers.MaxFolderDepth {
		f, ok := p.gfold[id]
		if !ok || f.gone {
			return providers.ClassUnknown
		}
		if f.wellKnown != "" {
			return providers.ClassExcluded
		}
		if f.parent == "" {
			return providers.ClassIncluded
		}
		id = f.parent
	}
	return providers.ClassUnknown
}

// imapClass is RFC 6154's precedence over the folder and its ancestors.
func (p *simProvider) imapClass(name string) providers.Class {
	parts := strings.Split(name, "/")
	for i := range parts {
		anc := strings.Join(parts[:i+1], "/")
		f := p.ifold[anc]
		if f == nil {
			continue
		}
		for _, r := range f.roles {
			if slices.Contains(providers.IMAPExcludedRoles, r) {
				return providers.ClassExcluded
			}
		}
	}
	if f := p.ifold[name]; f != nil {
		for _, r := range f.roles {
			if slices.Contains(providers.IMAPNotReadRoles, r) {
				return providers.ClassNotRead
			}
		}
	}
	return providers.ClassIncluded
}

func sortedMapKeys[V any](m map[string]V) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	slices.Sort(ks)
	return ks
}

func sortedUIDKeys(m map[uint32]*simMsg) []uint32 {
	ks := make([]uint32, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	slices.Sort(ks)
	return ks
}

// ---- the adapter ----

// simProviderFaults decides a provider call's fate; set by the run.
type simAdapter struct{ p *simProvider }

func (a simAdapter) Kind() contracts.MailboxKind { return a.p.kind }

func (a simAdapter) Capabilities() providers.Capabilities {
	return providers.Capabilities{NotFoundIsEvidence: true, WellKnownIsEvidence: a.p.kind == contracts.MailboxOutlook, CondStore: a.p.kind == contracts.MailboxIMAP}
}

func (a simAdapter) Open(ctx context.Context, c providers.Credential, b providers.Budget) (providers.Source, error) {
	p := a.p
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s := &simSource{p: p, budget: b, ctx: ctx, token: c.AccessToken.Reveal()}
	if p.kind == contracts.MailboxIMAP {
		charge := 1
		if p.commands {
			charge = imapCommands("open")
		}
		if err := b.Charge(ctx, charge); err != nil {
			return nil, err
		}
		f, err := p.sched.yield(ctx, "provider", "open", false)
		if err != nil {
			return nil, err
		}
		if f.err != nil {
			return nil, f.err
		}
		p.mu.Lock()
		fail := p.authFail || c.IMAP.AppPassword.Reveal() != simIMAPPass || c.IMAP.Host != simIMAPHost
		p.mu.Unlock()
		if fail {
			return nil, providers.ErrAuthenticationFailed
		}
	}
	s.stop = context.AfterFunc(ctx, func() { _ = s.Close() })
	if p.kind == contracts.MailboxOutlook {
		// Graph's adapter discovers by a walk over steps and reads a
		// folder's parent on its own (providers.FolderWalker): the path
		// the engine takes in the enclave (the fourth review of #310).
		return &simGraphSource{s}, nil
	}
	return s, nil
}

// gRoot is the mailbox's root folder (msgfolderroot), the parent of the
// person's top folders and the well-known ones.
const gRoot = "AQMkRoot"

// simGraphSource is Graph's source: the walk of its folders, a listing
// request a step (breadth first, then the well-known lookups), its listing
// a snapshot as the walk read it, and a folder's parent read now.
type simGraphSource struct{ *simSource }

// simWalk is a walk's own state: the folders still to list, what it found.
// simWalkDone is a completed walk of Graph's folders.
type simWalkDone struct{ began, done time.Time }

type simWalk struct {
	queue []string
	found map[string]providers.Folder
	// began is when the walk read its first page (the root's children).
	began time.Time
}

func (s *simGraphSource) Walk(ctx context.Context, w *providers.FolderWalk, max int) error {
	st, _ := w.State.(*simWalk)
	if st == nil {
		st = &simWalk{queue: []string{gRoot}, found: map[string]providers.Folder{}, began: time.Now()}
		w.State = st
	}
	for sent := 0; sent < max && !w.Done; sent++ {
		desc, cost := "walk lookups", len(providers.GraphExcludedWellKnown)
		if len(st.queue) > 0 {
			desc, cost = "walk "+st.queue[0], 1
		}
		done, err := s.begin(ctx, cost, desc)
		if err != nil {
			return err
		}
		p := s.p
		p.mu.Lock()
		if len(st.queue) > 0 {
			under := st.queue[0]
			st.queue = st.queue[1:]
			for _, id := range sortedMapKeys(p.gfold) {
				f := p.gfold[id]
				parent := f.parent
				if parent == "" {
					parent = gRoot
				}
				if f.gone || parent != under {
					continue
				}
				st.found[id] = providers.Folder{ID: id, Parent: parent, Top: parent == gRoot}
				st.queue = append(st.queue, id)
			}
		} else {
			// The well-known lookups, the walk's last requests: their ids
			// never change.
			for id, f := range st.found {
				if g := p.gfold[id]; g != nil && g.wellKnown != "" {
					f.WellKnown = g.wellKnown
					st.found[id] = f
				}
			}
			w.Done, w.Complete = true, true
			p.walksDone = append(p.walksDone, simWalkDone{began: st.began, done: time.Now()})
		}
		w.Requests++
		w.Folders = len(st.found)
		p.mu.Unlock()
		done()
	}
	return nil
}

func (s *simGraphSource) Listing(_ context.Context, w *providers.FolderWalk) (providers.FolderList, error) {
	st, _ := w.State.(*simWalk)
	if st == nil || !w.Done {
		return providers.FolderList{}, providers.ErrInvalid
	}
	l := providers.FolderList{Complete: w.Complete}
	for _, id := range sortedMapKeys(st.found) {
		f := st.found[id]
		f.Class = simWalkClass(st.found, id)
		l.Folders = append(l.Folders, f)
	}
	return l, nil
}

// simWalkClass places a folder as the walk read the tree: excluded below
// a well-known folder, included below the root, unknown otherwise.
func simWalkClass(found map[string]providers.Folder, id string) providers.Class {
	for range providers.MaxFolderDepth {
		f, ok := found[id]
		if !ok {
			return providers.ClassUnknown
		}
		if f.WellKnown != "" {
			return providers.ClassExcluded
		}
		if f.Parent == gRoot {
			return providers.ClassIncluded
		}
		id = f.Parent
	}
	return providers.ClassUnknown
}

func (s *simGraphSource) Parent(ctx context.Context, id string) (string, error) {
	done, err := s.begin(ctx, 1, "parent "+id)
	if err != nil {
		return "", err
	}
	defer done()
	p := s.p
	p.mu.Lock()
	defer p.mu.Unlock()
	f, ok := p.gfold[id]
	if !ok || f.gone {
		return "", providers.ErrNotFound
	}
	if f.parent == "" {
		return gRoot, nil
	}
	return f.parent, nil
}

type simSource struct {
	p      *simProvider
	budget providers.Budget
	ctx    context.Context
	token  string
	stop   func() bool

	mu     sync.Mutex
	busy   bool
	closed bool
}

func (s *simSource) Close() error {
	if s.stop != nil {
		s.stop()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	return nil
}

// begin admits one request: the session open, nothing else running, the
// cost charged, then the controller's decision; it answers the request's
// end.
func (s *simSource) begin(ctx context.Context, cost int, desc string) (func(), error) {
	done, _, err := s.beginFate(ctx, cost, desc)
	return done, err
}

func (s *simSource) beginFate(ctx context.Context, cost int, desc string) (func(), simFate, error) {
	if s.p.commands {
		cost = imapCommands(desc)
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, simFate{}, providers.ErrClosed
	}
	if s.busy {
		s.mu.Unlock()
		s.p.mu.Lock()
		s.p.seamErrors = append(s.p.seamErrors, "two calls at once on one Source: "+desc)
		s.p.mu.Unlock()
		return nil, simFate{}, providers.ErrInvalid
	}
	s.busy = true
	s.mu.Unlock()
	done := func() {
		s.mu.Lock()
		s.busy = false
		s.mu.Unlock()
	}
	if err := ctx.Err(); err != nil {
		done()
		return nil, simFate{}, err
	}
	if cost > 0 {
		if err := s.budget.Charge(ctx, cost); err != nil {
			done()
			return nil, simFate{}, err
		}
	}
	f, err := s.p.sched.yield(ctx, "provider", desc, false)
	if err == nil {
		err = f.err
	}
	if err == nil {
		s.mu.Lock()
		if s.closed {
			err = providers.ErrClosed
		}
		s.mu.Unlock()
	}
	if err == nil && s.p.kind != contracts.MailboxIMAP {
		s.p.mu.Lock()
		if s.token != s.p.accessToken() {
			err = providers.ErrUnauthorized
		}
		s.p.mu.Unlock()
	}
	if err != nil {
		done()
		return nil, simFate{}, err
	}
	s.p.mu.Lock()
	s.p.requests++
	s.p.mu.Unlock()
	return done, f, nil
}

func (s *simSource) Folders(ctx context.Context) (providers.FolderList, error) {
	cost := 1
	switch s.p.kind {
	case contracts.MailboxGmail:
		cost = 0
	case contracts.MailboxOutlook:
		cost = 1 + len(providers.GraphExcludedWellKnown)
	}
	done, err := s.begin(ctx, cost, "folders")
	if err != nil {
		return providers.FolderList{}, err
	}
	defer done()
	p := s.p
	p.mu.Lock()
	defer p.mu.Unlock()
	l := providers.FolderList{Complete: true}
	switch p.kind {
	case contracts.MailboxOutlook:
		for _, id := range sortedMapKeys(p.gfold) {
			f := p.gfold[id]
			if f.gone {
				continue
			}
			l.Folders = append(l.Folders, providers.Folder{ID: id, Parent: f.parent, WellKnown: f.wellKnown, Class: p.graphClass(id), Top: f.parent == ""})
		}
	case contracts.MailboxIMAP:
		for _, name := range sortedMapKeys(p.ifold) {
			f := p.ifold[name]
			if f.gone {
				continue
			}
			l.Folders = append(l.Folders, providers.Folder{ID: name, Delimiter: "/", Roles: slices.Clone(f.roles), Class: p.imapClass(name)})
		}
	}
	return l, nil
}

func (s *simSource) Baseline(ctx context.Context, sc providers.Scope) (providers.Position, error) {
	cost := map[contracts.MailboxKind]int{contracts.MailboxGmail: 1, contracts.MailboxOutlook: 0, contracts.MailboxIMAP: 1}[s.p.kind]
	done, err := s.begin(ctx, cost, "baseline "+sc.Folder)
	if err != nil {
		return providers.Position{}, err
	}
	defer done()
	p := s.p
	p.mu.Lock()
	defer p.mu.Unlock()
	switch p.kind {
	case contracts.MailboxGmail:
		return providers.Position{HistoryID: p.seq}, nil
	case contracts.MailboxIMAP:
		f, ok := p.ifold[sc.Folder]
		if !ok || f.gone {
			p.noteFolder(sc.Folder, 0, true)
			return providers.Position{}, providers.ErrNotFound
		}
		p.noteFolder(sc.Folder, f.validity, false)
		return providers.Position{UIDValidity: f.validity, UIDNext: f.next, ModSeq: p.seq}, nil
	}
	return providers.Position{}, nil
}

func (s *simSource) Live(ctx context.Context, r providers.LiveRequest) (providers.Page, error) {
	cost := 1
	if s.p.kind == contracts.MailboxGmail {
		cost = 2
	}
	done, err := s.begin(ctx, cost, fmt.Sprintf("live %s from %d:%d", r.Scope.Folder, r.From.UIDValidity, r.From.UIDNext))
	if err != nil {
		return providers.Page{}, err
	}
	defer done()
	p := s.p
	p.mu.Lock()
	defer p.mu.Unlock()
	switch p.kind {
	case contracts.MailboxGmail:
		return p.gmailHistory(r)
	case contracts.MailboxOutlook:
		return p.graphDelta(r.Scope.Folder, r.From, true)
	}
	return p.imapSlice(r.Scope.Folder, r.From, 0, r.Limit, true)
}

func (p *simProvider) gmailHistory(r providers.LiveRequest) (providers.Page, error) {
	if r.Limit < 1 || r.Limit > providers.GmailHistoryMax {
		p.seamErrors = append(p.seamErrors, fmt.Sprintf("a history page of %d", r.Limit))
		return providers.Page{}, providers.ErrInvalid
	}
	if r.From.HistoryID < p.minHist {
		return providers.Page{}, providers.ErrReset
	}
	key, offset := "", 0
	if r.From.PageToken != "" {
		var ok bool
		if key, offset, ok = p.token(r.From.PageToken, "gmail"); !ok {
			return providers.Page{}, providers.ErrInvalid
		}
	} else {
		l := &simListing{scope: "gmail", head: providers.Position{HistoryID: p.seq}, live: true}
		for _, rec := range p.history {
			if rec.id > r.From.HistoryID {
				ch := rec.change
				if rec.unlabel {
					ch.Labels, ch.Class = nil, providers.ClassUnknown
				}
				l.changes = append(l.changes, ch)
				l.unitIDs = append(l.unitIDs, strconv.FormatUint(rec.id, 10))
			}
		}
		p.next++
		key = "h" + strconv.Itoa(p.next)
		p.lists[key] = l
	}
	l := p.lists[key]
	end := min(offset+r.Limit, len(l.changes))
	pg := providers.Page{}
	for i := offset; i < end; i++ {
		ch := l.changes[i]
		ch.Labels = slices.Clone(ch.Labels)
		pg.Units = append(pg.Units, providers.Unit{ID: l.unitIDs[i], Changes: []providers.Change{ch}})
		// messageAdded is new mail; a label's change is no arrival (the
		// eighth round's 49293 ruling: Gmail's changes are judged by date).
		// An added record whose own labels are excluded tells nothing the
		// engine admits (gmailUnit skips it), even when the message is
		// included by now: a later change brings it, judged by its date
		// (the tenth review, R10.3; 6f, Gmail 63455: added in Trash, labelled at once, dated ahead).
		p.served(ch.Occurrence, ch.Kind == providers.ChangeAdded && ch.Class != providers.ClassExcluded)
		if oc := p.occ[simOccKey(ch.Occurrence)]; oc != nil && ch.Kind == providers.ChangeChanged && ch.Class != providers.ClassExcluded && oc.status == stIncluded {
			oc.labelServed = true
		}
	}
	if end == len(l.changes) {
		pg.Done, pg.Head = true, l.head
	} else {
		pg.Next = providers.Position{HistoryID: r.From.HistoryID, PageToken: key + "~" + strconv.Itoa(end)}
	}
	return pg, nil
}

// classNow is an IMAP folder's class now (excluded or not read when it is
// gone).
func (p *simProvider) classNow(folder string) providers.Class {
	p.mu.Lock()
	defer p.mu.Unlock()
	if f := p.ifold[folder]; f == nil || f.gone {
		return providers.ClassNotRead
	}
	return p.imapClass(folder)
}

// countKey is what one count of a message not copied is about: the
// occurrence, which its claim names (ADR 0042, after the third review of
// #310: the claims are the counts' truth). An IMAP message renumbered by a
// new UIDVALIDITY is a new occurrence with a claim of its own, as a copy
// made again after a reset is: nothing names it across the epochs.
func (p *simProvider) countKey(o providers.Occurrence, _ *simMsg) string {
	return simOccKey(o)
}

// served notes that o was told to the engine; live as a live change.
func (p *simProvider) served(o providers.Occurrence, live bool) {
	if !live {
		if oc := p.occ[simOccKey(o)]; oc != nil && !oc.date.After(time.Now().Add(mailboxes.ClockSkew)) {
			oc.listedNotAhead = true
		}
		return
	}
	if oc := p.occ[simOccKey(o)]; oc != nil && oc.status == stIncluded {
		oc.servedLive, oc.everLive = true, true
	} else if oc != nil && p.kind == contracts.MailboxOutlook && oc.status != stGone {
		oc.liveElsewhere = true
	}
}

func (p *simProvider) token(tok, scope string) (string, int, bool) {
	key, off, ok := strings.Cut(tok, "~")
	n, err := strconv.Atoi(off)
	l, found := p.lists[key]
	if !ok || err != nil || !found || l.scope != scope || n < 0 || n > len(l.changes) {
		return "", 0, false
	}
	return key, n, true
}

const simGraphBase = "https://graph.microsoft.com/v1.0/me/mailFolders('"

func simGraphLink(folder, param, tok string) string {
	return simGraphBase + folder + "')/messages/delta?$" + param + "=" + tok
}

func (p *simProvider) graphDelta(folder string, from providers.Position, live bool) (providers.Page, error) {
	f, ok := p.gfold[folder]
	if !ok || f.gone {
		return providers.Page{}, providers.ErrNotFound
	}
	key, offset := "", 0
	deltaPrefix := simGraphBase + folder + "')/messages/delta?$deltatoken="
	skipPrefix := simGraphBase + folder + "')/messages/delta?$skiptoken="
	switch {
	case from.Link == "":
		if !live {
			// A round begun from its first page (6g: a settled mailbox's
			// rounds read again, each owing a reconciliation).
			if p.roundsFrom == nil {
				p.roundsFrom = map[string][]time.Time{}
			}
			p.roundsFrom[folder] = append(p.roundsFrom[folder], time.Now())
		}
		l := &simListing{scope: folder, head: providers.Position{Link: simGraphLink(folder, "deltatoken", strconv.FormatUint(p.seq, 10))}}
		for _, id := range sortedMapKeys(p.msgs) {
			if m := p.msgs[id]; m.parent == folder && !m.deleted {
				l.changes = append(l.changes, p.graphItem(id, m, providers.ChangeAdded))
			}
		}
		p.next++
		key = "r" + strconv.Itoa(p.next)
		p.lists[key] = l
	case strings.HasPrefix(from.Link, deltaPrefix):
		since, err := strconv.ParseUint(strings.TrimPrefix(from.Link, deltaPrefix), 10, 64)
		if err != nil || since > p.seq {
			return providers.Page{}, providers.ErrContinuationRefused
		}
		if since < f.minSeq {
			return providers.Page{}, providers.ErrReset
		}
		l := &simListing{scope: folder, head: providers.Position{Link: simGraphLink(folder, "deltatoken", strconv.FormatUint(p.seq, 10))}, live: true}
		latest := map[string]simGEvent{}
		var order []string
		for _, e := range f.events {
			if e.seq > since {
				if _, ok := latest[e.id]; !ok {
					order = append(order, e.id)
				}
				latest[e.id] = e
			}
		}
		for _, id := range order {
			e, m := latest[id], p.msgs[id]
			if e.removed || m.parent != folder || m.deleted {
				l.changes = append(l.changes, providers.Change{Occurrence: providers.Occurrence{Kind: contracts.MailboxOutlook, ID: id}, Kind: providers.ChangeRemoved, Size: providers.UnknownSize})
				continue
			}
			kind := providers.ChangeChanged
			if !live {
				kind = providers.ChangeAdded
			}
			l.changes = append(l.changes, p.graphItem(id, m, kind))
		}
		p.next++
		key = "d" + strconv.Itoa(p.next)
		p.lists[key] = l
	case strings.HasPrefix(from.Link, skipPrefix):
		var ok bool
		if key, offset, ok = p.token(strings.TrimPrefix(from.Link, skipPrefix), folder); !ok {
			return providers.Page{}, providers.ErrContinuationRefused
		}
	default:
		return providers.Page{}, providers.ErrContinuationRefused
	}
	l := p.lists[key]
	end := min(offset+providers.GraphPageSize, len(l.changes))
	pg := providers.Page{Units: []providers.Unit{{ID: from.Link, Changes: slices.Clone(l.changes[offset:end])}}}
	for _, ch := range l.changes[offset:end] {
		if ch.Kind != providers.ChangeRemoved {
			p.served(ch.Occurrence, l.live)
		}
	}
	if end == len(l.changes) {
		pg.Done, pg.Head = true, l.head
	} else {
		pg.Next = providers.Position{Link: simGraphLink(folder, "skiptoken", key+"~"+strconv.Itoa(end))}
	}
	return pg, nil
}

func (p *simProvider) graphItem(id string, m *simMsg, kind providers.ChangeKind) providers.Change {
	return providers.Change{Occurrence: providers.Occurrence{Kind: contracts.MailboxOutlook, ID: id}, Kind: kind, Parent: m.parent, Date: m.date, Size: providers.UnknownSize}
}

func (p *simProvider) imapSlice(name string, from providers.Position, below uint32, limit int, live bool) (providers.Page, error) {
	if limit < 1 || limit > providers.IMAPSlice {
		p.seamErrors = append(p.seamErrors, fmt.Sprintf("an IMAP slice of %d", limit))
		return providers.Page{}, providers.ErrInvalid
	}
	f, ok := p.ifold[name]
	if !ok || f.gone {
		p.noteFolder(name, 0, true)
		return providers.Page{}, providers.ErrNotFound
	}
	if from.UIDValidity != f.validity {
		// A reset names no UIDVALIDITY: the engine reads the new one
		// with a baseline.
		return providers.Page{}, providers.ErrReset
	}
	p.noteFolder(name, f.validity, false)
	first := max(from.UIDNext, 1)
	end := f.next
	if !live && below != 0 {
		end = min(end, below)
	}
	head := providers.Position{UIDValidity: f.validity, UIDNext: f.next, ModSeq: p.seq}
	if first >= end {
		return providers.Page{Done: true, Head: head, Next: providers.Position{UIDValidity: f.validity, UIDNext: first}}, nil
	}
	if !live && p.slice > 0 {
		limit = min(limit, p.slice)
	}
	last := min(first+uint32(limit)-1, end-1) //nolint:gosec // G115: limit is 1 to IMAPSlice
	u := providers.Unit{ID: fmt.Sprintf("%d:%d:%d", f.validity, first, last)}
	for uid := first; uid <= last; uid++ {
		m, ok := f.msgs[uid]
		if !ok {
			continue
		}
		size := int64(len(m.raw))
		if m.large {
			size = simLarge
		}
		o := providers.Occurrence{Kind: contracts.MailboxIMAP, Folder: name, UIDValidity: f.validity, UID: uid}
		if m.large {
			// Met: the engine enumerates only a folder its step's listing
			// includes, and refuses this UID by its listed size with no body
			// read, whatever the folder's class a second later (6h, IMAP
			// 79272: \Junk a second before the slice).
			p.metLarge[p.countKey(o, m)] = true
		}
		u.Changes = append(u.Changes, providers.Change{Occurrence: o, Kind: providers.ChangeAdded, Date: m.date, Size: size, Class: p.imapClass(name)})
		p.served(o, live)
	}
	pg := providers.Page{Units: []providers.Unit{u}, Next: providers.Position{UIDValidity: f.validity, UIDNext: last + 1}}
	if last+1 >= end {
		pg.Done, pg.Head = true, head
	}
	return pg, nil
}

func (s *simSource) Enumerate(ctx context.Context, r providers.EnumerateRequest) (providers.Page, error) {
	cost := 1
	if s.p.kind == contracts.MailboxGmail {
		cost = 5
	}
	done, err := s.begin(ctx, cost, fmt.Sprintf("enumerate %s from %d:%d below %d", r.Scope.Folder, r.From.UIDValidity, r.From.UIDNext, r.Below))
	if err != nil {
		return providers.Page{}, err
	}
	defer done()
	p := s.p
	p.mu.Lock()
	defer p.mu.Unlock()
	switch p.kind {
	case contracts.MailboxOutlook:
		return p.graphDelta(r.Scope.Folder, r.From, false)
	case contracts.MailboxIMAP:
		return p.imapSlice(r.Scope.Folder, r.From, r.Below, r.Limit, false)
	}
	if r.Limit < 1 || r.Limit > providers.GmailHistoryMax {
		p.seamErrors = append(p.seamErrors, fmt.Sprintf("a list page of %d", r.Limit))
		return providers.Page{}, providers.ErrInvalid
	}
	key, offset := "", 0
	if r.From.PageToken != "" {
		var ok bool
		if key, offset, ok = p.token(r.From.PageToken, "gmail-list"); !ok {
			return providers.Page{}, providers.ErrInvalid
		}
	} else {
		l := &simListing{scope: "gmail-list"}
		ids := sortedMapKeys(p.msgs)
		slices.Reverse(ids)
		for _, id := range ids {
			m := p.msgs[id]
			if m.deleted || slices.Contains(m.labels, "SPAM") || slices.Contains(m.labels, "TRASH") || m.date.IsZero() || m.date.Before(r.After) {
				continue
			}
			l.changes = append(l.changes, providers.Change{Occurrence: providers.Occurrence{Kind: contracts.MailboxGmail, ID: id}, Kind: providers.ChangeAdded, Size: providers.UnknownSize})
		}
		p.next++
		key = "l" + strconv.Itoa(p.next)
		p.lists[key] = l
	}
	l := p.lists[key]
	end := min(offset+r.Limit, len(l.changes))
	pg := providers.Page{Units: []providers.Unit{{ID: r.From.PageToken, Changes: slices.Clone(l.changes[offset:end])}}}
	if end == len(l.changes) {
		pg.Done = true
	} else {
		pg.Next = providers.Position{PageToken: key + "~" + strconv.Itoa(end)}
	}
	return pg, nil
}

func (s *simSource) Evidence(ctx context.Context, sc providers.Scope, os []providers.Occurrence) ([]providers.Evidence, error) {
	for _, o := range os {
		if o.Check() != nil || o.Kind != s.p.kind || (o.Kind == contracts.MailboxIMAP && o.Folder != sc.Folder) {
			s.p.mu.Lock()
			s.p.seamErrors = append(s.p.seamErrors, "evidence of an occurrence outside its scope")
			s.p.mu.Unlock()
			return nil, providers.ErrInvalid
		}
	}
	cost := len(os)
	switch s.p.kind {
	case contracts.MailboxGmail:
		cost = 20 * len(os)
	case contracts.MailboxIMAP:
		cost = 1 + (len(os)+providers.IMAPSearchUIDs-1)/providers.IMAPSearchUIDs
	}
	done, fate, err := s.beginFate(ctx, cost, "evidence "+sc.Folder)
	if err != nil {
		return nil, err
	}
	defer done()
	p := s.p
	if fate.epoch && p.kind == contracts.MailboxIMAP {
		p.imapRevalidate(sc.Folder)
		p.mu.Lock()
		p.changed = true
		p.mu.Unlock()
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]providers.Evidence, 0, len(os))
	for _, o := range os {
		e := providers.Evidence{Occurrence: o}
		switch p.kind {
		case contracts.MailboxGmail:
			if m, ok := p.msgs[o.ID]; !ok || m.deleted {
				e.Fact, e.Proof = providers.FactNotFound, providers.ProofNotFound
			} else {
				e.Fact, e.Labels, e.Class = providers.FactPresent, slices.Clone(m.labels), providers.GmailClass(m.labels)
			}
		case contracts.MailboxOutlook:
			m, ok := p.msgs[o.ID]
			if !ok || m.deleted || p.gfold[m.parent] == nil || p.gfold[m.parent].gone {
				e.Fact, e.Proof = providers.FactNotFound, providers.ProofNotFound
			} else {
				e.Fact, e.Parent = providers.FactPresent, m.parent
			}
		case contracts.MailboxIMAP:
			f, ok := p.ifold[o.Folder]
			switch {
			case !ok || f.gone:
				e.Fact, e.Proof = providers.FactNotFound, providers.ProofNonexistent
			case f.validity > o.UIDValidity:
				e.Fact, e.Proof, e.UIDValidity = providers.FactNotFound, providers.ProofGreaterValidity, f.validity
			case f.validity < o.UIDValidity:
				e.Proof = providers.ReasonValidityDecreased
			case f.msgs[o.UID] == nil:
				e.Fact, e.Proof = providers.FactNotFound, providers.ProofAbsent
			default:
				e.Fact, e.Class = providers.FactPresent, p.imapClass(o.Folder)
			}
		}
		if oc := p.occ[simOccKey(o)]; oc != nil {
			// A later answer with a fact ends the excuse an unanswered
			// check gave (the fourth review of #310).
			oc.unanswered = fate.none || e.Fact == providers.FactNone
		}
		if fate.none {
			e = providers.Evidence{Occurrence: o}
		}
		if p.kind == contracts.MailboxIMAP && e.Fact == providers.FactNotFound {
			// What this answer reported of the folder itself (X6): its
			// absence, or its greater UIDVALIDITY; never a FactNone.
			switch e.Proof {
			case providers.ProofNonexistent:
				p.noteFolder(o.Folder, 0, true)
			case providers.ProofGreaterValidity:
				p.noteFolder(o.Folder, e.UIDValidity, false)
			}
		}
		if p.accepted(e) {
			// What the engine was told, an accepted fact, not what is
			// true (the eighth review, W4).
			p.noteAsked(simOccKey(o))
		}
		out = append(out, e)
	}
	return out, nil
}

func (s *simSource) Raw(ctx context.Context, o providers.Occurrence, buf []byte) (got0 providers.Fetched, err0 error) {
	defer func() { s.p.noteRaw(o, err0) }()
	if o.Check() != nil || o.Kind != s.p.kind || len(buf) == 0 {
		s.p.mu.Lock()
		s.p.seamErrors = append(s.p.seamErrors, "a Raw outside the seam")
		s.p.mu.Unlock()
		return providers.Fetched{}, providers.ErrInvalid
	}
	cost := 1
	if s.p.kind == contracts.MailboxGmail {
		cost = 60
	}
	done, err := s.begin(ctx, cost, "raw")
	if err != nil {
		return providers.Fetched{}, err
	}
	defer done()
	p := s.p
	p.mu.Lock()
	defer p.mu.Unlock()
	defer func() {
		// A body's not-found is Gmail's and Graph's own evidence (D28),
		// Gmail's excluded labels too; anything else tells nothing (W4).
		if p.kind != contracts.MailboxIMAP && (errors.Is(err0, providers.ErrNotFound) || err0 == nil && p.kind == contracts.MailboxGmail && got0.Class == providers.ClassExcluded) {
			p.noteAsked(simOccKey(o))
		}
	}()
	var m *simMsg
	got := providers.Fetched{}
	switch p.kind {
	case contracts.MailboxIMAP:
		if f := p.ifold[o.Folder]; f != nil && !f.gone && f.validity == o.UIDValidity {
			m = f.msgs[o.UID]
		}
		if m != nil {
			got.Class, got.Date = p.imapClass(o.Folder), m.date
		}
	default:
		if mm, ok := p.msgs[o.ID]; ok && !mm.deleted && (p.kind != contracts.MailboxOutlook || (p.gfold[mm.parent] != nil && !p.gfold[mm.parent].gone)) {
			m = mm
		}
		if m != nil && p.kind == contracts.MailboxGmail {
			got.Labels, got.Class, got.Date, got.HistoryID = slices.Clone(m.labels), providers.GmailClass(m.labels), m.date, m.history
		}
	}
	if m == nil {
		return providers.Fetched{}, providers.ErrNotFound
	}
	k := p.countKey(o, m)
	if m.unreadable != 0 {
		if m.unreadable > 0 {
			m.unreadable--
		}
		p.metUnreadable[k] = true
		return providers.Fetched{}, providers.ErrInvalid
	}
	if m.large || len(m.raw) > len(buf) || len(m.raw) > providers.MaxMessageBytes {
		p.metLarge[k] = true
		return providers.Fetched{}, providers.ErrTooLarge
	}
	if m.complex {
		// The most a claim may count: every complex body served, wherever
		// the engine read it from (an admission on a kept place, R2's
		// rule, reads one outside an included place).
		p.readComplex[k] = true
	}
	if oc := p.occ[simOccKey(o)]; m.complex && oc != nil && oc.status == stIncluded {
		if oc.servedLive || !oc.lost {
			// Its preflight refuses it where its place is included (a body
			// in spam is dropped before the preflight).
			p.metComplex[k] = true
		}
	}
	n := copy(buf, m.raw)
	got.Body = buf[:n:n]
	return got, nil
}

// ---- tokens ----

// simTokens refreshes Gmail's and Outlook's access tokens: the provider's
// current one, or invalid_grant while the grant is revoked.
type simTokens struct {
	p     *simProvider
	mu    sync.Mutex
	gone  bool
	calls int
}

func (k *simTokens) Refresh(ctx context.Context, _ providers.Refresh, b providers.Budget) (providers.Refreshed, error) {
	if err := b.Charge(ctx, 1); err != nil {
		return providers.Refreshed{}, err
	}
	f, err := k.p.sched.yield(ctx, "token", "refresh", false)
	if err != nil {
		return providers.Refreshed{}, err
	}
	if f.err != nil {
		return providers.Refreshed{}, f.err
	}
	k.mu.Lock()
	gone := k.gone
	k.calls++
	k.mu.Unlock()
	if gone {
		return providers.Refreshed{}, providers.ErrInvalidGrant
	}
	k.p.mu.Lock()
	tok := k.p.accessToken()
	k.p.mu.Unlock()
	return providers.Refreshed{AccessToken: providers.NewSecret(tok), ExpiresAt: time.Now().Add(time.Hour)}, nil
}

// takeChanged says, once, that the provider changed the world itself.
func (p *simProvider) takeChanged() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	c := p.changed
	p.changed = false
	return c
}

// successor is the occurrence an old IMAP epoch's message has now in the
// same folder (a greater UIDVALIDITY, still included), or nil.
func (p *simProvider) successor(oc *simOcc) *simOcc {
	p.mu.Lock()
	defer p.mu.Unlock()
	if oc.o.Kind != contracts.MailboxIMAP {
		return nil
	}
	for _, k := range p.occOrder {
		x := p.occ[k]
		if x != oc && x.n == oc.n && x.o.Folder == oc.o.Folder && x.o.UIDValidity > oc.o.UIDValidity && x.status == stIncluded {
			return x
		}
	}
	return nil
}
