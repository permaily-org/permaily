package gmail

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"errors"
	"io"
	"slices"
	"strconv"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/jsonscan"
)

// The codec's own failures, which the adapter maps to the seam's errors
// (answer): a shape the documentation does not give, a value or a page past
// its bound, a body past the buffer it streams into.
var (
	errShape = jsonscan.ErrShape
	errBound = jsonscan.ErrBound
	errPage  = errors.New("gmail: a page past its bound")
	errFull  = errors.New("gmail: a body past its buffer")
)

// scanner is the providers' streaming JSON scanner (jsonscan) under one
// Gmail answer.
type scanner struct {
	*jsonscan.Scanner
	bound int64
}

// newScanner reads at most bound bytes of r, answering over past them; the
// egress's own bound at the same byte (errOverBound, as callBody gives it)
// is past it too, and any other failure there is the read's (review of
// #304: a reset at the bound is not an answer too large).
func newScanner(r io.Reader, bound int64, over error) *scanner {
	return &scanner{Scanner: jsonscan.New(r, bound, over, func(err error) bool { return errors.Is(err, errOverBound) }), bound: bound}
}

// readErr is a read's error: EOF inside a value is a truncated answer.
func readErr(err error) error {
	if errors.Is(err, io.EOF) {
		return errShape
	}
	return err
}

// read is how many bytes of the answer were read.
func (s *scanner) read() int64 { return s.Read(s.bound) }

// decimal reads a string holding an unsigned decimal, as Google writes its
// uint64 and int64 fields (historyId, id, internalDate: "string (uint64
// format)"); ok false when null.
func (s *scanner) decimal() (uint64, bool, error) {
	v, ok, err := s.Str(20)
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

// pageToken says whether v is a page token within its own bound: printable
// ASCII without a space, at most MaxTokenBytes (1,024), as the seam's
// Position takes it; never a label's 256 bytes (review of #304, finding
// 6). Empty is no token.
func pageToken(v string) bool {
	if len(v) > providers.MaxTokenBytes {
		return false
	}
	for i := 0; i < len(v); i++ {
		if v[i] < 0x21 || v[i] > 0x7e {
			return false
		}
	}
	return true
}

// labelList reads a labelIds array: at most MaxLabels ids, each a labelID;
// present false when the member was null.
func (s *scanner) labelList(c *cost) (labels []string, present bool, err error) {
	if null, err := s.Null(); err != nil || null {
		return nil, false, err
	}
	present = true
	labels = []string{}
	err = s.Array(func() error {
		if len(labels) == providers.MaxLabels {
			return errBound
		}
		v, ok, err := s.Str(providers.MaxLabelBytes)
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
	// changed are a labelsAdded or labelsRemoved entry's labelIds: the
	// labels it added or removed, never the message's.
	changed []string
}

// The members each decoder acts on; any other member is skipped. A member
// named twice, or in another case, refuses the answer (jsonscan.Members).
var (
	historyNames = []string{"history", "nextPageToken", "historyId"}
	recordNames  = []string{"id", "messages", "messagesAdded", "labelsAdded", "labelsRemoved", "messagesDeleted"}
	changeNames  = []string{"message", "labelIds"}
	refNames     = []string{"id", "labelIds"}
	listNames    = []string{"messages", "nextPageToken"}
	profileNames = []string{"historyId"}
	metaNames    = []string{"id", "labelIds", "historyId", "internalDate"}
	rawNames     = []string{"id", "labelIds", "historyId", "internalDate", "raw"}
)

// decodeHistory reads history.list's answer (users.history.list, "Response
// body", as documented): history[], nextPageToken, historyId. A record's
// changes are listed in a fixed order, messagesAdded, labelsAdded,
// labelsRemoved, messagesDeleted, then any message of its messages[] none
// of those names, each in the order the record gives, so the same record
// read twice is the same unit. Records must be in increasing id after from
// ("History results are returned in chronological order (increasing
// historyId)", as documented): one that is not refuses the page.
func decodeHistory(r io.Reader, from uint64, limit int) (historyPage, error) {
	s := newScanner(r, providers.MaxPageBytes, errPage)
	c := newCost()
	var p historyPage
	gotID := false
	last := from
	seen := jsonscan.Names(historyNames...)
	err := s.Object(seen, func(known string) error {
		switch known {
		case "history":
			return s.Array(func() error {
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
			v, err := s.token()
			p.next = v
			return err
		case "historyId":
			id, ok, err := s.decimal()
			if err != nil {
				return err
			}
			p.historyID, gotID = id, ok && id != 0
			return nil
		}
		return s.Skip()
	})
	if err == nil {
		err = s.End()
	}
	if err != nil {
		return historyPage{}, readFailure(err, s)
	}
	if !gotID {
		return historyPage{}, errShape
	}
	return p, nil
}

// token reads a nextPageToken: absent when null; ErrBound past
// MaxTokenBytes; empty, or a shape the seam's Position would not take,
// refused: Google leaves the member out on the last page, so an empty one
// is never read as the end of the listing.
func (s *scanner) token() (string, error) {
	v, ok, err := s.Str(providers.MaxTokenBytes)
	if errors.Is(err, errBound) {
		return "", errBound
	}
	if err != nil || ok && (v == "" || !pageToken(v)) {
		return "", errShape
	}
	return v, nil
}

// decodeRecord reads one History record.
func decodeRecord(s *scanner, c *cost) (providers.Unit, uint64, error) {
	var (
		id                          uint64
		gotID                       bool
		added, labelled, unlabelled []entry
		deleted, listed             []entry
		seen                        = jsonscan.Names(recordNames...)
		listOf                      = map[string]*[]entry{"messagesAdded": &added, "labelsAdded": &labelled, "labelsRemoved": &unlabelled, "messagesDeleted": &deleted}
		changes                     int
	)
	err := s.Object(seen, func(known string) error {
		switch known {
		case "":
			return s.Skip()
		case "id":
			v, ok, err := s.decimal()
			id, gotID = v, ok && v != 0
			return err
		case "messages":
			return s.Array(func() error {
				e, err := decodeMessageRef(s, c)
				if err != nil {
					return err
				}
				listed = append(listed, e)
				return c.charge(unitBytes + len(e.id))
			})
		}
		list := listOf[known]
		return s.Array(func() error {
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
	classes := recordClasses(labelled, unlabelled, added, deleted)
	named := map[string]bool{}
	add := func(es []entry, kind providers.ChangeKind, labelsAdded bool) {
		for _, e := range es {
			named[e.id] = true
			u.Changes = append(u.Changes, change(e, kind, classIn(classes[e.id], e, labelsAdded)))
		}
	}
	add(added, providers.ChangeAdded, false)
	add(labelled, providers.ChangeChanged, true)
	add(unlabelled, providers.ChangeChanged, false)
	add(deleted, providers.ChangeRemoved, false)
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
		u.Changes = append(u.Changes, change(entry{id: e.id, labels: e.labels, given: e.given}, providers.ChangeChanged, classOf(e.labels, e.given)))
	}
	return u, id, nil
}

// recordClasses decides the class of each typed entry of one record by
// what the record says of its message as a whole, whatever order its
// entries come in, since Google does not order them (review of #304,
// finding 1); the result is keyed by message, and each list's entries take
// it through change. When an entry gives the message's labelIds, the
// precedence table over them, ClassUnknown when two entries give labels of
// different classes. Otherwise only a label added can say excluded: a
// labelsAdded entry is ClassExcluded when the record added a label that
// excludes alone (SPAM, TRASH, DRAFT, CHAT) that none of its labelsRemoved
// entries removed (one added and removed in the same record may have been
// either), which only makes the message a candidate; any other entry is
// ClassUnknown, which the engine resolves by reading the message. A
// removal names the labels removed, never the message's: alone, it is
// unknown. A record that both says the message has an excluding label (its
// labelIds, or a label added) and removes an excluding label from it, in
// any order and whatever Google's labelIds are a snapshot of, leaves every
// entry of that message unknown: the engine reads it, at the cost of one
// read, rather than skip mail that some order leaves included (the owner's
// decision after the second review; C15).
type recordClass struct {
	given, conflict, excluded bool
	saysExcluded              bool
	class                     providers.Class
}

func recordClasses(labelled, unlabelled, added, deleted []entry) map[string]*recordClass {
	out := map[string]*recordClass{}
	excluding, removed := map[string]map[string]bool{}, map[string]map[string]bool{}
	saw := func(e entry) {
		rc := out[e.id]
		if rc == nil {
			rc = &recordClass{}
			out[e.id] = rc
		}
		if e.given {
			class := classOf(e.labels, true)
			if rc.given && rc.class != class {
				rc.conflict = true
			}
			rc.given, rc.class = true, class
			rc.saysExcluded = rc.saysExcluded || class == providers.ClassExcluded
		}
	}
	mark := func(m map[string]map[string]bool, id, label string) {
		if m[id] == nil {
			m[id] = map[string]bool{}
		}
		m[id][label] = true
	}
	for _, es := range [][]entry{added, deleted, labelled, unlabelled} {
		for _, e := range es {
			saw(e)
		}
	}
	for _, e := range labelled {
		for _, l := range e.changed {
			if excludesAlone(l) {
				mark(excluding, e.id, l)
			}
		}
	}
	for _, e := range unlabelled {
		for _, l := range e.changed {
			mark(removed, e.id, l)
		}
	}
	for id, ls := range excluding {
		out[id].saysExcluded = true
		for l := range ls {
			if !removed[id][l] {
				out[id].excluded = true
			}
		}
	}
	for id, ls := range removed {
		for l := range ls {
			if out[id].saysExcluded && providers.GmailClass([]string{l}) == providers.ClassExcluded {
				out[id].conflict = true
			}
		}
	}
	return out
}

// classIn is the class an entry of a list takes from its record: the given
// labels' when any entry gave them (and they agree); ClassExcluded for a
// labelsAdded entry that added a label excluding alone when the record
// leaves the message excluded; ClassUnknown otherwise.
func classIn(rc *recordClass, e entry, labelsAdded bool) providers.Class {
	switch {
	case rc.conflict:
		return providers.ClassUnknown
	case rc.given:
		if e.given {
			return rc.class
		}
		return providers.ClassUnknown
	case labelsAdded && rc.excluded && slices.ContainsFunc(e.changed, excludesAlone):
		return providers.ClassExcluded
	}
	return classOf(nil, false)
}

// change is the seam's change of one entry, of the class its record gives
// it (classIn). Its labels are the message's labelIds when
// the entry gives them ("typically only id and threadId", as documented,
// so usually none).
func change(e entry, kind providers.ChangeKind, class providers.Class) providers.Change {
	ch := providers.Change{
		Occurrence: providers.Occurrence{Kind: contracts.MailboxGmail, ID: e.id},
		Kind:       kind,
		Size:       providers.UnknownSize,
		Class:      class,
	}
	if e.given {
		ch.Labels = e.labels
	}
	return ch
}

// decodeChangeEntry reads a MessageAdded, MessageDeleted, LabelAdded or
// LabelRemoved: its message and, for the last two, its labelIds.
func decodeChangeEntry(s *scanner, c *cost) (entry, error) {
	var e entry
	gotMessage := false
	seen := jsonscan.Names(changeNames...)
	err := s.Object(seen, func(known string) error {
		switch known {
		case "message":
			m, err := decodeMessageRef(s, c)
			e.id, e.labels, e.given = m.id, m.labels, m.given
			gotMessage = true
			return err
		case "labelIds":
			labels, _, err := s.labelList(c)
			e.changed = labels
			return err
		}
		return s.Skip()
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
	seen := jsonscan.Names(refNames...)
	err := s.Object(seen, func(known string) error {
		switch known {
		case "id":
			v, ok, err := s.Str(providers.MaxIDBytes)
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
			labels, given, err := s.labelList(c)
			e.labels, e.given = labels, given
			return err
		}
		return s.Skip()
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
	s := newScanner(r, providers.MaxPageBytes, errPage)
	c := newCost()
	var p listPage
	seen := jsonscan.Names(listNames...)
	err := s.Object(seen, func(known string) error {
		switch known {
		case "messages":
			return s.Array(func() error {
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
			v, err := s.token()
			p.next = v
			return err
		}
		return s.Skip()
	})
	if err == nil {
		err = s.End()
	}
	if err != nil {
		return listPage{}, readFailure(err, s)
	}
	return p, nil
}

// ---- getProfile ----

// decodeProfile reads getProfile's historyId (users.getProfile, as
// documented: "The ID of the mailbox's current history record"). The
// address it also answers is read and dropped, never kept.
func decodeProfile(r io.Reader) (uint64, error) {
	s := newScanner(r, smallBody, errBound)
	var id uint64
	got := false
	seen := jsonscan.Names(profileNames...)
	err := s.Object(seen, func(known string) error {
		if known == "" {
			return s.Skip()
		}
		v, ok, err := s.decimal()
		id, got = v, ok && v != 0
		return err
	})
	if err == nil {
		err = s.End()
	}
	if err != nil {
		return 0, readFailure(err, s)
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
	limit, over, names := int64(providers.MaxPageBytes), errOverBound, metaNames
	if buf != nil {
		limit, over, names = rawBody, errFull, rawNames
	}
	s := newScanner(r, limit, over)
	var (
		m             message
		gotID, gotRaw bool
		seen          = jsonscan.Names(names...)
		encoded       int64
	)
	err := s.Object(seen, func(known string) error {
		switch known {
		case "id":
			v, ok, err := s.Str(providers.MaxIDBytes)
			if err != nil {
				return err
			}
			if !ok || v != id {
				return errShape
			}
			gotID = true
			return nil
		case "labelIds":
			labels, given, err := s.labelList(nil)
			m.labels, m.given = labels, given
			return err
		case "historyId":
			v, ok, err := s.decimal()
			if ok && v != 0 {
				m.historyID = v
			}
			return err
		case "internalDate":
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
			n, read, err := s.raw(buf)
			m.body, gotRaw, encoded = buf[:n:n], true, read
			return err
		}
		return s.Skip()
	})
	if err == nil {
		err = s.End()
	}
	if err == nil && buf != nil && s.read()-encoded > otherBytes {
		err = errBound
	}
	if err != nil {
		if buf != nil {
			clear(buf)
		}
		return message{}, readFailure(err, s)
	}
	// An empty raw is no message: it would be stored as one, and never
	// asked again.
	if !gotID || buf != nil && (!gotRaw || len(m.body) == 0) {
		if buf != nil {
			clear(buf)
		}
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
	c, err := s.Next()
	if err != nil {
		return 0, 0, err
	}
	if c != '"' {
		return 0, 0, errShape
	}
	src := &base64url{r: s.Buffer()}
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
func readFailure(err error, s *scanner) error {
	// A read that failed under the value reads as a truncated value: the
	// transport's failure is what happened.
	if s.ReadErr() != nil && !errors.Is(err, errBound) && !errors.Is(err, errPage) && !errors.Is(err, errFull) && !errors.Is(err, errOverBound) {
		return s.ReadErr()
	}
	return err
}
