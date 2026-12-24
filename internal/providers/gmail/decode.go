package gmail

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
)

// The codec's own failures, which the adapter maps to the seam's errors
// (answer): a shape the documentation does not give, a value or a page past
// its bound, a body past the buffer it streams into.
var (
	errShape = errors.New("gmail: an answer of another shape")
	errBound = errors.New("gmail: an answer past its bound")
	errPage  = errors.New("gmail: a page past its bound")
	errFull  = errors.New("gmail: a body past its buffer")
)

// maxDepth bounds the nesting of a value the codec skips.
const maxDepth = 32

// maxKey bounds a member's name; maxNumber a number's text.
const (
	maxKey    = 256
	maxNumber = 32
)

// limited reads at most left bytes of r, and answers errBound (or errPage)
// past them: an answer is refused at its bound, never truncated.
type limited struct {
	r    io.Reader
	left int64
	over error
	err  error // the first read error that is not EOF, as the transport gave it
}

func (l *limited) Read(p []byte) (int, error) {
	if l.left <= 0 {
		// One byte more says whether the answer goes on past its bound.
		var one [1]byte
		n, err := l.r.Read(one[:])
		// A transport that bounds the body as this does (the egress, at the
		// same bound) answers its own error for that byte: past the bound
		// too.
		if n > 0 || err != nil && !errors.Is(err, io.EOF) {
			return 0, l.over
		}
		return 0, err
	}
	if int64(len(p)) > l.left {
		p = p[:l.left]
	}
	n, err := l.r.Read(p)
	l.left -= int64(n)
	if err != nil && !errors.Is(err, io.EOF) {
		l.err = err
	}
	return n, err
}

// scanner reads one JSON value as it streams, keeping only what a decoder
// asks for: what it skips is read and dropped, never held.
type scanner struct {
	r *bufio.Reader
}

func newScanner(r io.Reader, bound int64, over error) (*scanner, *limited) {
	l := &limited{r: r, left: bound, over: over}
	return &scanner{r: bufio.NewReaderSize(l, 16<<10)}, l
}

// readErr is a read's error: EOF inside a value is a truncated answer.
func readErr(err error) error {
	if errors.Is(err, io.EOF) {
		return errShape
	}
	return err
}

// next is the next byte that is not white space.
func (s *scanner) next() (byte, error) {
	for {
		c, err := s.r.ReadByte()
		if err != nil {
			return 0, readErr(err)
		}
		switch c {
		case ' ', '\t', '\r', '\n':
			continue
		}
		return c, nil
	}
}

func (s *scanner) expect(want byte) error {
	c, err := s.next()
	if err != nil {
		return err
	}
	if c != want {
		return errShape
	}
	return nil
}

// end checks that nothing but white space follows the value.
func (s *scanner) end() error {
	if _, err := s.next(); !errors.Is(err, errShape) {
		if err != nil {
			return err
		}
		return errShape
	}
	return nil
}

// stringBody reads a JSON string whose opening quote was read, of at most
// limit bytes once decoded.
func (s *scanner) stringBody(limit int) (string, error) {
	buf := make([]byte, 0, 32)
	buf = append(buf, '"')
	escaped := false
	for {
		c, err := s.r.ReadByte()
		if err != nil {
			return "", readErr(err)
		}
		if c < 0x20 {
			return "", errShape
		}
		buf = append(buf, c)
		// An escape writes at most six bytes for each byte it decodes to.
		if len(buf) > 6*limit+2 {
			return "", errBound
		}
		switch c {
		case '\\':
			escaped = true
			e, err := s.r.ReadByte()
			if err != nil {
				return "", readErr(err)
			}
			buf = append(buf, e)
		case '"':
			if !escaped {
				v := string(buf[1 : len(buf)-1])
				if len(v) > limit {
					return "", errBound
				}
				return v, nil
			}
			var v string
			if json.Unmarshal(buf, &v) != nil {
				return "", errShape
			}
			if len(v) > limit {
				return "", errBound
			}
			return v, nil
		}
	}
}

// str reads a string value; null reads as absent (ok false).
func (s *scanner) str(limit int) (v string, ok bool, err error) {
	c, err := s.next()
	if err != nil {
		return "", false, err
	}
	switch c {
	case '"':
		v, err = s.stringBody(limit)
		return v, err == nil, err
	case 'n':
		return "", false, s.literal("null"[1:])
	}
	return "", false, errShape
}

// null reads a null if one is next, and leaves anything else unread.
func (s *scanner) null() (bool, error) {
	c, err := s.next()
	if err != nil {
		return false, err
	}
	if c == 'n' {
		return true, s.literal("null"[1:])
	}
	return false, s.r.UnreadByte()
}

func (s *scanner) literal(rest string) error {
	for i := 0; i < len(rest); i++ {
		c, err := s.r.ReadByte()
		if err != nil {
			return readErr(err)
		}
		if c != rest[i] {
			return errShape
		}
	}
	return nil
}

// object reads an object, calling member for each name with the scanner
// at its value, which member must read; null reads as no member at all.
func (s *scanner) object(member func(name string) error) error {
	c, err := s.next()
	if err != nil {
		return err
	}
	if c == 'n' {
		return s.literal("null"[1:])
	}
	if c != '{' {
		return errShape
	}
	for first := true; ; first = false {
		c, err := s.next()
		if err != nil {
			return err
		}
		if c == '}' && first {
			return nil
		}
		if !first {
			switch c {
			case '}':
				return nil
			case ',':
				if c, err = s.next(); err != nil {
					return err
				}
			default:
				return errShape
			}
		}
		if c != '"' {
			return errShape
		}
		name, err := s.stringBody(maxKey)
		if err != nil {
			return err
		}
		if err := s.expect(':'); err != nil {
			return err
		}
		if err := member(name); err != nil {
			return err
		}
	}
}

// array reads an array, calling item for each element with the scanner at
// it; null reads as an empty array.
func (s *scanner) array(item func() error) error {
	c, err := s.next()
	if err != nil {
		return err
	}
	if c == 'n' {
		return s.literal("null"[1:])
	}
	if c != '[' {
		return errShape
	}
	for first := true; ; first = false {
		c, err := s.next()
		if err != nil {
			return err
		}
		if c == ']' && first {
			return nil
		}
		if !first {
			switch c {
			case ']':
				return nil
			case ',':
			default:
				return errShape
			}
		} else if err := s.r.UnreadByte(); err != nil {
			return err
		}
		if err := item(); err != nil {
			return err
		}
	}
}

// skip reads one value and drops it.
func (s *scanner) skip() error { return s.skipAt(0) }

func (s *scanner) skipAt(depth int) error {
	if depth > maxDepth {
		return errBound
	}
	c, err := s.next()
	if err != nil {
		return err
	}
	switch {
	case c == '{' || c == '[':
		if err := s.r.UnreadByte(); err != nil {
			return err
		}
		if c == '{' {
			return s.object(func(string) error { return s.skipAt(depth + 1) })
		}
		return s.array(func() error { return s.skipAt(depth + 1) })
	case c == '"':
		return s.skipString()
	case c == 't':
		return s.literal("true"[1:])
	case c == 'f':
		return s.literal("false"[1:])
	case c == 'n':
		return s.literal("null"[1:])
	case c == '-' || c >= '0' && c <= '9':
		_, err := s.numberFrom(c)
		return err
	}
	return errShape
}

// special are the bytes a string's skip looks at: its end, an escape, and
// the control characters JSON refuses in a string.
var special = func() string {
	b := []byte{'"', '\\'}
	for c := byte(0); c < 0x20; c++ {
		b = append(b, c)
	}
	return string(b)
}()

// skipString reads the rest of a string whose opening quote was read and
// drops it, the bytes between the special ones passed over a buffer at a
// time.
func (s *scanner) skipString() error {
	for {
		if s.r.Buffered() == 0 {
			if _, err := s.r.Peek(1); err != nil {
				return readErr(err)
			}
		}
		chunk, _ := s.r.Peek(s.r.Buffered())
		k := bytes.IndexAny(chunk, special)
		if k < 0 {
			_, _ = s.r.Discard(len(chunk))
			continue
		}
		_, _ = s.r.Discard(k)
		c, _ := s.r.ReadByte()
		switch {
		case c < 0x20:
			return errShape
		case c == '\\':
			if err := s.skipEscape(); err != nil {
				return err
			}
		default:
			return nil
		}
	}
}

// skipEscape reads the rest of an escape whose backslash was read, as JSON
// writes one: one of "\\/bfnrt, or u and four hexadecimal digits.
func (s *scanner) skipEscape() error {
	e, err := s.r.ReadByte()
	if err != nil {
		return readErr(err)
	}
	if strings.IndexByte(`"\\/bfnrt`, e) >= 0 {
		return nil
	}
	if e != 'u' {
		return errShape
	}
	for range 4 {
		h, err := s.r.ReadByte()
		if err != nil {
			return readErr(err)
		}
		if !strings.ContainsRune("0123456789abcdefABCDEF", rune(h)) {
			return errShape
		}
	}
	return nil
}

// numberFrom reads the rest of a number whose first byte was c.
func (s *scanner) numberFrom(c byte) (string, error) {
	buf := []byte{c}
	for {
		c, err := s.r.ReadByte()
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return "", err
		}
		if c >= '0' && c <= '9' || c == '.' || c == 'e' || c == 'E' || c == '+' || c == '-' {
			buf = append(buf, c)
			if len(buf) > maxNumber {
				return "", errBound
			}
			continue
		}
		if err := s.r.UnreadByte(); err != nil {
			return "", err
		}
		break
	}
	if !json.Valid(buf) {
		return "", errShape
	}
	return string(buf), nil
}

// decimal reads a string holding an unsigned decimal, as Google writes its
// uint64 and int64 fields (historyId, id, internalDate: "string (uint64
// format)"); ok false when null.
func (s *scanner) decimal() (uint64, bool, error) {
	v, ok, err := s.str(20)
	if err != nil || !ok {
		return 0, false, err
	}
	if v == "" || v[0] == '+' || len(v) > 1 && v[0] == '0' {
		return 0, false, errShape
	}
	n, err := strconv.ParseUint(v, 10, 64)
	if err != nil {
		return 0, false, errShape
	}
	return n, true, nil
}

// once refuses a member an object names twice, so no answer can say one
// thing to one reader and another to the next.
type once map[string]bool

func (o once) see(name string) error {
	if o[name] {
		return errShape
	}
	o[name] = true
	return nil
}

// ---- Decoded bounds ----

// cost is what a decoded page holds, charged against MaxPageBytes as it is
// decoded (ADR 0042, "Memory": a page's 4 MiB decoded, every list and string
// bounded by the codec): each change and unit at its size in memory, each
// string at its length, each distinct label once.
type cost struct {
	left   int
	labels map[string]string
}

const (
	changeBytes = 192
	unitBytes   = 64
	labelBytes  = 16
)

func newCost() *cost { return &cost{left: providers.MaxPageBytes, labels: map[string]string{}} }

func (c *cost) charge(n int) error {
	c.left -= n
	if c.left < 0 {
		return errPage
	}
	return nil
}

// label interns a label id, so a page that names INBOX a million times holds
// it once.
func (c *cost) label(v string) (string, error) {
	if l, ok := c.labels[v]; ok {
		return l, c.charge(labelBytes)
	}
	c.labels[v] = v
	return v, c.charge(labelBytes + len(v))
}

// ---- Values ----

// messageID says whether v is a Gmail message id as this adapter accepts
// one: 1 to MaxIDBytes of the base64url alphabet, which the egress passes
// as one path segment unescaped. Google documents only "the immutable ID of
// the message"; the ids it is seen to give are hexadecimal (to confirm,
// spike item 3).
func messageID(v string) bool {
	if v == "" || len(v) > providers.MaxIDBytes {
		return false
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '-' && c != '_' {
			return false
		}
	}
	return true
}

// labelID says whether v is a label id within its bound: printable ASCII,
// no space, 1 to MaxLabelBytes ("SPAM", "CATEGORY_SOCIAL", "Label_12").
func labelID(v string) bool {
	if v == "" || len(v) > providers.MaxLabelBytes {
		return false
	}
	for i := 0; i < len(v); i++ {
		if v[i] < 0x21 || v[i] > 0x7e {
			return false
		}
	}
	return true
}

// pageToken says whether v is a page token within its bound.
func pageToken(v string) bool { return labelID(v) && len(v) <= providers.MaxTokenBytes || v == "" }

// labelList reads a labelIds array: at most MaxLabels ids, each a labelID;
// present false when the member was null.
func (s *scanner) labelList(c *cost) (labels []string, present bool, err error) {
	if null, err := s.null(); err != nil || null {
		return nil, false, err
	}
	present = true
	labels = []string{}
	err = s.array(func() error {
		if len(labels) == providers.MaxLabels {
			return errBound
		}
		v, ok, err := s.str(providers.MaxLabelBytes)
		if err != nil {
			return err
		}
		if !ok || !labelID(v) {
			return errShape
		}
		if c != nil {
			if v, err = c.label(v); err != nil {
				return err
			}
		}
		labels = append(labels, v)
		return nil
	})
	return labels, present, err
}

// classOf is the class of a message whose labelIds were or were not given:
// the precedence table over them, or ClassUnknown when the answer did not
// say (absentLabelsAreNone).
func classOf(labels []string, given bool) providers.Class {
	if !given && !absentLabelsAreNone {
		return providers.ClassUnknown
	}
	return providers.GmailClass(labels)
}

// excludesAlone says whether label excludes a message whatever else it
// carries (SPAM, TRASH, DRAFT, CHAT): SENT, which excludes only without
// INBOX, does not.
func excludesAlone(label string) bool {
	return providers.GmailClass([]string{label, "INBOX"}) == providers.ClassExcluded
}

// ---- history.list ----

// historyPage is history.list's answer as the adapter keeps it.
type historyPage struct {
	units     []providers.Unit
	next      string
	historyID uint64
}

// entry is one message a history record names, as decoded.
type entry struct {
	id     string
	labels []string
	given  bool
	// added are a labelsAdded entry's labelIds: the labels added.
	added []string
}

// decodeHistory reads history.list's answer (users.history.list, "Response
// body", as documented): history[], nextPageToken, historyId. A record's
// changes are listed in a fixed order, messagesAdded, labelsAdded,
// labelsRemoved, messagesDeleted, then any message of its messages[] none
// of those names, each in the order the record gives, so the same record
// read twice is the same unit. Records must be in increasing id after from
// ("History results are returned in chronological order (increasing
// historyId)", as documented): one that is not refuses the page.
func decodeHistory(r io.Reader, from uint64, limit int) (historyPage, error) {
	s, l := newScanner(r, providers.MaxPageBytes, errPage)
	c := newCost()
	var p historyPage
	seen, gotID := once{}, false
	last := from
	err := s.object(func(name string) error {
		switch name {
		case "history":
			if err := seen.see(name); err != nil {
				return err
			}
			return s.array(func() error {
				if len(p.units) == limit {
					return errShape
				}
				u, id, err := decodeRecord(s, c)
				if err != nil {
					return err
				}
				if id <= last {
					return errShape
				}
				last = id
				p.units = append(p.units, u)
				return nil
			})
		case "nextPageToken":
			if err := seen.see(name); err != nil {
				return err
			}
			v, _, err := s.str(providers.MaxTokenBytes)
			if errors.Is(err, errBound) {
				return errBound
			}
			if err != nil || !pageToken(v) {
				return errShape
			}
			p.next = v
			return nil
		case "historyId":
			if err := seen.see(name); err != nil {
				return err
			}
			id, ok, err := s.decimal()
			if err != nil {
				return err
			}
			p.historyID, gotID = id, ok && id != 0
			return nil
		}
		return s.skip()
	})
	if err == nil {
		err = s.end()
	}
	if err != nil {
		return historyPage{}, readFailure(err, l)
	}
	if !gotID {
		return historyPage{}, errShape
	}
	return p, nil
}

// decodeRecord reads one History record.
func decodeRecord(s *scanner, c *cost) (providers.Unit, uint64, error) {
	var (
		id                          uint64
		gotID                       bool
		added, labelled, unlabelled []entry
		deleted, listed             []entry
		seen                        = once{}
		listOf                      = map[string]*[]entry{"messagesAdded": &added, "labelsAdded": &labelled, "labelsRemoved": &unlabelled, "messagesDeleted": &deleted}
		changes                     int
	)
	err := s.object(func(name string) error {
		if name == "id" {
			if err := seen.see(name); err != nil {
				return err
			}
			v, ok, err := s.decimal()
			id, gotID = v, ok && v != 0
			return err
		}
		if name == "messages" {
			if err := seen.see(name); err != nil {
				return err
			}
			return s.array(func() error {
				e, err := decodeMessageRef(s, c)
				if err != nil {
					return err
				}
				listed = append(listed, e)
				return c.charge(unitBytes + len(e.id))
			})
		}
		list, ok := listOf[name]
		if !ok {
			return s.skip()
		}
		if err := seen.see(name); err != nil {
			return err
		}
		return s.array(func() error {
			changes++
			if changes > providers.MaxUnitChanges {
				return errPage
			}
			e, err := decodeChangeEntry(s, c)
			if err != nil {
				return err
			}
			*list = append(*list, e)
			return nil
		})
	})
	if err != nil {
		return providers.Unit{}, 0, err
	}
	if !gotID {
		return providers.Unit{}, 0, errShape
	}
	u := providers.Unit{ID: strconv.FormatUint(id, 10)}
	if err := c.charge(unitBytes + len(u.ID)); err != nil {
		return providers.Unit{}, 0, err
	}
	named := map[string]bool{}
	add := func(es []entry, kind providers.ChangeKind) {
		for _, e := range es {
			named[e.id] = true
			u.Changes = append(u.Changes, change(e, kind))
		}
	}
	add(added, providers.ChangeAdded)
	add(labelled, providers.ChangeChanged)
	add(unlabelled, providers.ChangeChanged)
	add(deleted, providers.ChangeRemoved)
	// A message messages[] alone names changed in a way this record's typed
	// lists do not say: the engine reads it (ClassUnknown), never skips it.
	for _, e := range listed {
		if named[e.id] {
			continue
		}
		named[e.id] = true
		changes++
		if changes > providers.MaxUnitChanges {
			return providers.Unit{}, 0, errPage
		}
		if err := c.charge(changeBytes); err != nil {
			return providers.Unit{}, 0, err
		}
		u.Changes = append(u.Changes, change(entry{id: e.id, labels: e.labels, given: e.given}, providers.ChangeChanged))
	}
	return u, id, nil
}

// change is the seam's change of one entry. Its labels are the message's
// labelIds when the entry gives them ("typically only id and threadId", as
// documented, so usually none): the class is the table's over them; without
// them, ClassExcluded when the entry added a label that excludes alone (it
// was excluded at that record, which only makes it a candidate), and
// ClassUnknown otherwise, which the engine resolves by reading the message.
func change(e entry, kind providers.ChangeKind) providers.Change {
	ch := providers.Change{
		Occurrence: providers.Occurrence{Kind: contracts.MailboxGmail, ID: e.id},
		Kind:       kind,
		Size:       providers.UnknownSize,
		Class:      classOf(e.labels, e.given),
	}
	if e.given {
		ch.Labels = e.labels
	}
	if !e.given {
		for _, l := range e.added {
			if excludesAlone(l) {
				ch.Class = providers.ClassExcluded
			}
		}
	}
	return ch
}

// decodeChangeEntry reads a MessageAdded, MessageDeleted, LabelAdded or
// LabelRemoved: its message and, for the last two, its labelIds.
func decodeChangeEntry(s *scanner, c *cost) (entry, error) {
	var e entry
	gotMessage := false
	seen := once{}
	err := s.object(func(name string) error {
		switch name {
		case "message":
			if err := seen.see(name); err != nil {
				return err
			}
			m, err := decodeMessageRef(s, c)
			e.id, e.labels, e.given = m.id, m.labels, m.given
			gotMessage = true
			return err
		case "labelIds":
			if err := seen.see(name); err != nil {
				return err
			}
			labels, _, err := s.labelList(c)
			e.added = labels
			return err
		}
		return s.skip()
	})
	if err != nil {
		return entry{}, err
	}
	if !gotMessage || e.id == "" {
		return entry{}, errShape
	}
	return e, c.charge(changeBytes + len(e.id) + labelBytes*len(e.labels))
}

// decodeMessageRef reads a Message as a listing gives it: its id, and its
// labelIds when given; anything else is dropped.
func decodeMessageRef(s *scanner, c *cost) (entry, error) {
	var e entry
	seen := once{}
	err := s.object(func(name string) error {
		switch name {
		case "id":
			if err := seen.see(name); err != nil {
				return err
			}
			v, ok, err := s.str(providers.MaxIDBytes)
			if errors.Is(err, errBound) {
				return errShape
			}
			if err != nil {
				return err
			}
			if !ok || !messageID(v) {
				return errShape
			}
			e.id = v
			return nil
		case "labelIds":
			if err := seen.see(name); err != nil {
				return err
			}
			labels, given, err := s.labelList(c)
			e.labels, e.given = labels, given
			return err
		}
		return s.skip()
	})
	if err == nil && e.id == "" {
		err = errShape
	}
	return e, err
}

// ---- messages.list ----

// listPage is messages.list's answer: ids, and the next page's token.
type listPage struct {
	ids  []string
	next string
}

// decodeList reads messages.list's answer (users.messages.list, "Response
// body", as documented: messages[] of id and threadId, nextPageToken,
// resultSizeEstimate). At most limit messages (maxResults, as documented).
func decodeList(r io.Reader, limit int) (listPage, error) {
	s, l := newScanner(r, providers.MaxPageBytes, errPage)
	c := newCost()
	var p listPage
	seen := once{}
	err := s.object(func(name string) error {
		switch name {
		case "messages":
			if err := seen.see(name); err != nil {
				return err
			}
			return s.array(func() error {
				if len(p.ids) == limit {
					return errShape
				}
				e, err := decodeMessageRef(s, c)
				if err != nil {
					return err
				}
				p.ids = append(p.ids, e.id)
				return c.charge(changeBytes + len(e.id))
			})
		case "nextPageToken":
			if err := seen.see(name); err != nil {
				return err
			}
			v, _, err := s.str(providers.MaxTokenBytes)
			if errors.Is(err, errBound) {
				return errBound
			}
			if err != nil || !pageToken(v) {
				return errShape
			}
			p.next = v
			return nil
		}
		return s.skip()
	})
	if err == nil {
		err = s.end()
	}
	if err != nil {
		return listPage{}, readFailure(err, l)
	}
	return p, nil
}

// ---- getProfile ----

// decodeProfile reads getProfile's historyId (users.getProfile, as
// documented: "The ID of the mailbox's current history record"). The
// address it also answers is read and dropped, never kept.
func decodeProfile(r io.Reader) (uint64, error) {
	s, l := newScanner(r, smallBody, errBound)
	var id uint64
	got := false
	seen := once{}
	err := s.object(func(name string) error {
		if name != "historyId" {
			return s.skip()
		}
		if err := seen.see(name); err != nil {
			return err
		}
		v, ok, err := s.decimal()
		id, got = v, ok && v != 0
		return err
	})
	if err == nil {
		err = s.end()
	}
	if err != nil {
		return 0, readFailure(err, l)
	}
	if !got {
		return 0, errShape
	}
	return id, nil
}

// ---- messages.get ----

// message is messages.get's answer as the adapter keeps it.
type message struct {
	labels    []string
	given     bool
	historyID uint64
	date      time.Time
	body      []byte
}

// decodeMessage reads messages.get's answer for id (the Message resource,
// as documented): its id, which must be id; labelIds; historyId;
// internalDate ("string (int64 format)", epoch milliseconds), zero when
// absent (T94: unknown, not zero); and, when buf is given, raw, base64url,
// decoded as it streams into buf, which it never grows. Every other member
// (snippet, payload, sizeEstimate, threadId) is read and dropped, never
// kept; with buf, they total at most otherBytes (ADR 0042, "Memory"). Past
// its bound, metadata is errOverBound and a raw answer errFull.
func decodeMessage(r io.Reader, id string, buf []byte) (message, error) {
	// Metadata past its bound is no evidence (errOverBound); a raw answer
	// past its bound is a message too large.
	limit, over := int64(providers.MaxPageBytes), errOverBound
	if buf != nil {
		limit, over = rawBody, errFull
	}
	s, l := newScanner(r, limit, over)
	var (
		m             message
		gotID, gotRaw bool
		seen          = once{}
		encoded       int64
	)
	err := s.object(func(name string) error {
		switch name {
		case "id":
			if err := seen.see(name); err != nil {
				return err
			}
			v, ok, err := s.str(providers.MaxIDBytes)
			if err != nil {
				return err
			}
			if !ok || v != id {
				return errShape
			}
			gotID = true
			return nil
		case "labelIds":
			if err := seen.see(name); err != nil {
				return err
			}
			labels, given, err := s.labelList(nil)
			m.labels, m.given = labels, given
			return err
		case "historyId":
			if err := seen.see(name); err != nil {
				return err
			}
			v, ok, err := s.decimal()
			if ok && v != 0 {
				m.historyID = v
			}
			return err
		case "internalDate":
			if err := seen.see(name); err != nil {
				return err
			}
			v, ok, err := s.decimal()
			if err != nil {
				return err
			}
			if ok {
				if v > maxInternalDate {
					return errShape
				}
				m.date = time.UnixMilli(int64(v)).UTC() //nolint:gosec // G115: v is at most maxInternalDate
			}
			return nil
		case "raw":
			if buf == nil {
				return s.skip()
			}
			if err := seen.see(name); err != nil {
				return err
			}
			n, read, err := s.raw(buf)
			m.body, gotRaw, encoded = buf[:n:n], true, read
			return err
		}
		return s.skip()
	})
	if err == nil {
		err = s.end()
	}
	if err == nil && buf != nil && rawBody-l.left-encoded > otherBytes {
		err = errBound
	}
	if err != nil {
		if buf != nil {
			clear(buf)
		}
		return message{}, readFailure(err, l)
	}
	if !gotID || buf != nil && !gotRaw {
		return message{}, errShape
	}
	return m, nil
}

// maxInternalDate is the latest internalDate taken: the year 9999.
const maxInternalDate = 253402300799999

// raw decodes the raw member's base64url into buf as it streams, answering
// the bytes decoded and the encoded bytes read; errFull once the body would
// pass len(buf) or MaxMessageBytes.
func (s *scanner) raw(buf []byte) (int, int64, error) {
	c, err := s.next()
	if err != nil {
		return 0, 0, err
	}
	if c != '"' {
		return 0, 0, errShape
	}
	src := &base64url{r: s.r}
	dec := base64.NewDecoder(base64.RawURLEncoding, src)
	room := min(len(buf), providers.MaxMessageBytes)
	n := 0
	for n < room {
		k, err := dec.Read(buf[n:room])
		n += k
		if errors.Is(err, io.EOF) {
			return n, src.read, nil
		}
		if err != nil {
			return 0, 0, rawErr(err)
		}
	}
	// The buffer is full: one byte more says the body is larger.
	var one [1]byte
	for {
		k, err := dec.Read(one[:])
		if k > 0 {
			return 0, 0, errFull
		}
		if errors.Is(err, io.EOF) {
			return n, src.read, nil
		}
		if err != nil {
			return 0, 0, rawErr(err)
		}
	}
}

// rawErr is a raw member's decoding error: a byte outside base64url is a
// shape the documentation does not give.
func rawErr(err error) error {
	var corrupt base64.CorruptInputError
	if errors.As(err, &corrupt) || errors.Is(err, io.ErrUnexpectedEOF) {
		return errShape
	}
	return err
}

// base64url yields a JSON string's base64url characters up to its closing
// quote: padding dropped (Google documents "base64url" and not whether it
// is padded, spike item 3), an escape taken only when it writes a base64url
// character or '=', and nothing after padding but more padding.
type base64url struct {
	r      *bufio.Reader
	done   bool
	padded bool
	read   int64
}

func (b *base64url) Read(p []byte) (int, error) {
	if b.done {
		return 0, io.EOF
	}
	n := 0
	for n < len(p) {
		// The run of base64url characters already buffered is copied at
		// once; anything else (a quote, an escape, padding, a byte out of
		// the alphabet) is read below, one byte at a time.
		if k := b.run(p[n:]); k > 0 {
			n += k
			continue
		}
		c, err := b.r.ReadByte()
		if err != nil {
			return n, readErr(err)
		}
		b.read++
		switch c {
		case '\\':
			if c, err = b.escape(); err != nil {
				return n, err
			}
		case '"':
			b.done = true
			if n == 0 {
				return 0, io.EOF
			}
			return n, nil
		}
		switch {
		case c == '=':
			b.padded = true
			continue
		case b.padded, !b64(c):
			return n, errShape
		}
		p[n] = c
		n++
	}
	return n, nil
}

// run copies into p what is buffered up to the first byte that needs a
// look of its own (a quote, an escape, padding, a CR or LF, which the
// decoder would skip), and answers how many. Any other byte outside
// base64url is passed on, and the decoder refuses it.
func (b *base64url) run(p []byte) int {
	if b.padded {
		return 0
	}
	chunk, _ := b.r.Peek(min(b.r.Buffered(), len(p)))
	k := bytes.IndexAny(chunk, "\"\\=\r\n")
	if k < 0 {
		k = len(chunk)
	}
	copy(p, chunk[:k])
	_, _ = b.r.Discard(k)
	b.read += int64(k)
	return k
}

// escape reads a JSON escape inside raw: only \uXXXX of a base64url
// character or '='.
func (b *base64url) escape() (byte, error) {
	var e [5]byte
	if _, err := io.ReadFull(b.r, e[:]); err != nil {
		return 0, readErr(err)
	}
	b.read += 5
	if e[0] != 'u' {
		return 0, errShape
	}
	v, err := strconv.ParseUint(string(e[1:]), 16, 16)
	if err != nil || v > 0x7f || !b64(byte(v)) && v != '=' {
		return 0, errShape
	}
	return byte(v), nil
}

func b64(c byte) bool {
	return c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_'
}

// readFailure is what a decoder's error says once the read under it is
// known: a transport's failure as it was, the codec's otherwise.
func readFailure(err error, l *limited) error {
	// A read that failed under the value reads as a truncated value: the
	// transport's failure is what happened.
	if l.err != nil && !errors.Is(err, errBound) && !errors.Is(err, errPage) && !errors.Is(err, errFull) && !errors.Is(err, errOverBound) {
		return l.err
	}
	return err
}
