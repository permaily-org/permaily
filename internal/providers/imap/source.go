package imap

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
)

// The sizes of what one command asks.
const (
	// searchWindow is the most UIDs an enumeration's UID SEARCH spans, and
	// searchChunk the most a presence search asks: at most IMAPSearchUIDs,
	// and few enough that the answer of a host without ESEARCH, every UID
	// listed in one line, stays within MaxLine and MaxTokens (5,000 UIDs of
	// ten digits: 55,000 bytes, 5,002 tokens).
	searchWindow = 5_000
	searchChunk  = 5_000
	// searchLine bounds a presence search's set as written, so the command
	// stays a line hosts accept (RFC 7162, section 4: 8,192 octets).
	searchLine = 8_000
)

// Errors of one folder's EXAMINE that are answers, not the session's end.
var (
	// errNonexistent: NO [NONEXISTENT].
	errNonexistent = errors.New("imap: the folder does not exist")
	// errNoEvidence: any other NO, or a BAD.
	errNoEvidence = errors.New("imap: the host refused the command")
	// errNoAnswer: a search completed with its tagged OK and no result of
	// its own, which proves nothing.
	errNoAnswer = errors.New("imap: the search completed without its result")
)

// session is one step's providers.Source over one connection.
type session struct {
	a      *Adapter
	host   Host
	w      *wire
	c      *imapclient.Client
	budget providers.Budget
	caps   imap.CapSet

	// opening is the context the session was opened with: its end ends
	// the session (Open).
	opening context.Context
	release func()
	stop    func() bool

	mu     sync.Mutex
	busy   bool
	closed bool
	once   sync.Once
	// parent is the running call's own context, before its bound.
	parent context.Context

	// The session's own memory: its listing, and the folder examined last.
	list     *providers.FolderList
	selected string
	validity uint32
}

var _ providers.Source = (*session)(nil)

// charge spends one command's cost, then lets the writer write one.
func (s *session) charge(ctx context.Context) error {
	if err := s.budget.Charge(ctx, 1); err != nil {
		return err
	}
	s.w.grant()
	return nil
}

// fault is what err ends a call with: the context's end, the session's
// failure (a bound, a timeout, a refused command, the host gone), or the
// host gone.
func (s *session) fault(ctx context.Context, err error) error {
	s.mu.Lock()
	parent := s.parent
	s.mu.Unlock()
	if ctx.Err() != nil {
		if providers.TimedOut(ctx) {
			// The call's own bound, which ended it before its caller's
			// context did.
			return providers.ErrTimeout
		}
		return ctx.Err()
	}
	if d, ok := ctx.Deadline(); ok && !time.Now().Before(d) {
		// The connection's deadline was the call's, and met it first: the
		// call's own bound only when its deadline is earlier than its
		// caller's, decided by the deadlines, not by which timer has run
		// (a connection's deadline is met an instant before either).
		if parent != nil && providers.OwnBound(parent, ctx) {
			return providers.ErrTimeout
		}
		return context.DeadlineExceeded
	}
	if f := s.w.failed(); f != nil {
		if errors.Is(f, ErrRefused) {
			return fmt.Errorf("%w: %w", providers.ErrInvalid, ErrRefused)
		}
		return f
	}
	_ = err // never passed on: a host's text, or what go-imap says of it
	return providers.ErrUnavailable
}

// kill closes the connection without a word.
func (s *session) kill() {
	_ = s.w.fail(providers.ErrClosed) // the connection closed
	s.once.Do(func() {
		if s.release != nil {
			s.release()
		}
	})
	_ = s.c.Close() // waits for go-imap's reader
}

// end is the session's context ending: the connection closed, every later
// call failing with the context's error.
func (s *session) end(err error) {
	_ = s.w.fail(err)
	s.kill()
}

// logout sends LOGOUT, charged, then closes; a refused charge or a failed
// session only closes.
func (s *session) logout(ctx context.Context) {
	defer s.kill()
	if s.w.failed() != nil || ctx.Err() != nil {
		return
	}
	ctx, cancel := providers.CallContext(context.WithoutCancel(ctx), s.a.timeout)
	defer cancel()
	if err := s.charge(ctx); err != nil {
		return
	}
	_ = s.c.Logout().Wait()
	s.w.revoke()
}

// live says the session still holds its account: not closed, and its
// opening context alive.
func (s *session) live() bool {
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	return !closed && (s.opening == nil || s.opening.Err() == nil)
}

// call admits one call: the session open and its opening context alive,
// no other call running, the call's context alive. The call, all its
// commands, is bounded by the adapter's timeout (providers.CallTimeout,
// R3): a call of several commands at a slow server's pace ends as a
// timeout, never one that runs past its step's time unbounded (the sixth
// review, U1). The call's context ending inside it closes the session;
// done ends the call.
func (s *session) call(parent context.Context) (context.Context, func(), error) {
	if s.opening != nil && s.opening.Err() != nil {
		// The step ended: the session ends now, whether or not the
		// opening context's own goroutine has ended it yet.
		err := s.opening.Err()
		s.end(err)
		return parent, nil, err
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return parent, nil, providers.ErrClosed
	}
	if s.busy {
		s.mu.Unlock()
		return parent, nil, providers.ErrInvalid
	}
	s.busy = true
	s.mu.Unlock()
	idle := func() {
		s.mu.Lock()
		s.busy = false
		s.mu.Unlock()
	}
	if err := parent.Err(); err != nil {
		idle()
		return parent, nil, err
	}
	if err := s.w.failed(); err != nil {
		idle()
		return parent, nil, s.fault(parent, err)
	}
	ctx, cancel := providers.CallContext(parent, s.a.timeout)
	s.mu.Lock()
	s.parent = parent
	s.mu.Unlock()
	d, _ := ctx.Deadline()
	s.w.setDeadline(d)
	stop := context.AfterFunc(ctx, func() { _ = s.w.fail(ctx.Err()) })
	return ctx, func() {
		stop()
		cancel()
		s.w.revoke()
		s.w.setDeadline(time.Time{})
		s.mu.Lock()
		s.parent = nil
		s.mu.Unlock()
		idle()
	}, nil
}

// Close logs out and closes the connection; again, it does nothing.
func (s *session) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	busy := s.busy
	s.mu.Unlock()
	if s.stop != nil {
		s.stop()
	}
	if busy {
		s.kill()
		return nil
	}
	s.logout(context.Background())
	return nil
}

// checkScope says s names one IMAP folder by a well-formed name.
func checkScope(sc providers.Scope) error {
	if sc.Kind != contracts.MailboxIMAP || !folderOK(sc.Folder) {
		return providers.ErrInvalid
	}
	return nil
}

// ---- Folders ----

// Folders lists the mailbox's folders with LIST (RETURN (SPECIAL-USE) when
// the host offers it with LIST-EXTENDED) and places each by the
// precedence table.
func (s *session) Folders(ctx context.Context) (providers.FolderList, error) {
	ctx, done, err := s.call(ctx)
	if err != nil {
		return providers.FolderList{}, err
	}
	defer done()
	return s.folders(ctx)
}

func (s *session) folders(ctx context.Context) (providers.FolderList, error) {
	if err := s.charge(ctx); err != nil {
		return providers.FolderList{}, err
	}
	special := s.caps.Has(imap.CapSpecialUse)
	var opts *imap.ListOptions
	if special && (s.caps.Has(imap.CapListExtended) || s.caps.Has(imap.CapIMAP4rev2)) {
		opts = &imap.ListOptions{ReturnSpecialUse: true}
	}
	data, err := s.c.List("", "*", opts).Collect()
	if err != nil {
		var ierr *imap.Error
		if errors.As(err, &ierr) && s.w.failed() == nil {
			return providers.FolderList{}, providers.ErrUnavailable
		}
		return providers.FolderList{}, s.fault(ctx, err)
	}
	l := classify(fromList(data), s.host, special)
	if !slices.ContainsFunc(l.Folders, func(f providers.Folder) bool { return f.ID == "INBOX" }) {
		// Every mailbox holds INBOX (RFC 9051, section 5.1), and go-imap's
		// client names it so in any case: a listing without it, a LIST
		// answered by its tagged OK alone among them, is not complete.
		l.Complete = false
	}
	s.list = &l
	return l, nil
}

// classOf is where the session's listing puts folder, listing first when
// the session has not.
func (s *session) classOf(ctx context.Context, folder string) (providers.Class, error) {
	if s.list == nil {
		if _, err := s.folders(ctx); err != nil {
			return providers.ClassUnknown, err
		}
	}
	return s.list.ClassOf(folder), nil
}

// ---- EXAMINE ----

// examine selects folder read-only, with (CONDSTORE) when the host offers
// it: its UIDVALIDITY and UIDNEXT, both required, and HIGHESTMODSEQ.
// NO [NONEXISTENT] is errNonexistent; any other NO, or a BAD,
// errNoEvidence.
func (s *session) examine(ctx context.Context, folder string) (*imap.SelectData, error) {
	s.selected, s.validity = "", 0
	if err := s.charge(ctx); err != nil {
		return nil, err
	}
	cond := s.caps.Has(imap.CapCondStore)
	data, err := s.c.Select(folder, &imap.SelectOptions{ReadOnly: true, CondStore: cond}).Wait()
	if err != nil {
		var ierr *imap.Error
		if errors.As(err, &ierr) && s.w.failed() == nil {
			if ierr.Type == imap.StatusResponseTypeNo && ierr.Code == imap.ResponseCodeNonExistent {
				return nil, errNonexistent
			}
			return nil, errNoEvidence
		}
		return nil, s.fault(ctx, err)
	}
	if data.UIDValidity == 0 || data.UIDNext == 0 {
		return nil, providers.ErrInvalid
	}
	if !cond {
		data.HighestModSeq = 0
	}
	s.selected, s.validity = folder, data.UIDValidity
	return data, nil
}

// examineFor is examine for a call that reads the folder: its answers as
// errors of this package.
func (s *session) examineFor(ctx context.Context, folder string) (*imap.SelectData, error) {
	data, err := s.examine(ctx, folder)
	switch {
	case errors.Is(err, errNonexistent):
		return nil, providers.ErrNotFound
	case errors.Is(err, errNoEvidence):
		return nil, providers.ErrUnavailable
	}
	return data, err
}

func head(data *imap.SelectData) providers.Position {
	return providers.Position{UIDValidity: data.UIDValidity, UIDNext: uint32(data.UIDNext), ModSeq: data.HighestModSeq}
}

// Baseline is EXAMINE's UIDVALIDITY, UIDNEXT and HIGHESTMODSEQ.
func (s *session) Baseline(ctx context.Context, sc providers.Scope) (providers.Position, error) {
	if err := checkScope(sc); err != nil {
		return providers.Position{}, err
	}
	ctx, done, err := s.call(ctx)
	if err != nil {
		return providers.Position{}, err
	}
	defer done()
	data, err := s.examineFor(ctx, sc.Folder)
	if err != nil {
		return providers.Position{}, err
	}
	return head(data), nil
}

// ---- Live and Enumerate ----

func checkPage(sc providers.Scope, from providers.Position, limit int) error {
	if err := checkScope(sc); err != nil {
		return err
	}
	if limit < 1 || limit > providers.IMAPSlice || from.Check(contracts.MailboxIMAP) != nil {
		return providers.ErrInvalid
	}
	return nil
}

// Live is EXAMINE, then UID FETCH of the next slice from From.UIDNext to
// the folder's UIDNEXT, sizes and dates only: nothing fetched for an empty
// interval (T96), a UIDVALIDITY other than From's a reset.
func (s *session) Live(ctx context.Context, r providers.LiveRequest) (providers.Page, error) {
	if err := checkPage(r.Scope, r.From, r.Limit); err != nil {
		return providers.Page{}, err
	}
	ctx, done, err := s.call(ctx)
	if err != nil {
		return providers.Page{}, err
	}
	defer done()
	data, err := s.examineFor(ctx, r.Scope.Folder)
	if err != nil {
		return providers.Page{}, err
	}
	if data.UIDValidity != r.From.UIDValidity {
		return providers.Page{}, providers.ErrReset
	}
	first := max(r.From.UIDNext, 1)
	end := max(uint32(data.UIDNext), first) // a UIDNEXT that went back reads nothing
	h := head(data)
	h.UIDNext = end
	if first >= end {
		return providers.Page{Done: true, Head: h, Next: providers.Position{UIDValidity: h.UIDValidity, UIDNext: first}}, nil
	}
	last := end - 1
	// Compared before it is added: near the top of the UIDs' 32 bits the
	// sum wrapped to a low UID, a range read backwards for ever and the new
	// mail never (the fourteenth review, R14.1).
	if slice := uint32(r.Limit); last-first >= slice { //nolint:gosec // G115: Limit is 1 to IMAPSlice
		last = first + slice - 1
	}
	var set imap.UIDSet
	set.AddRange(imap.UID(first), imap.UID(last))
	changes, err := s.sizes(ctx, r.Scope.Folder, data.UIDValidity, set)
	if err != nil {
		return providers.Page{}, err
	}
	return page(h, first, last, end, changes), nil
}

// page is one slice's page: its unit "<uidvalidity>:<first>:<last>", the
// position after it, done once it reaches end.
func page(h providers.Position, first, last, end uint32, changes []providers.Change) providers.Page {
	u := providers.Unit{ID: strconv.FormatUint(uint64(h.UIDValidity), 10) + ":" + strconv.FormatUint(uint64(first), 10) + ":" + strconv.FormatUint(uint64(last), 10), Changes: changes}
	p := providers.Page{Units: []providers.Unit{u}, Next: providers.Position{UIDValidity: h.UIDValidity, UIDNext: last + 1, ModSeq: h.ModSeq}}
	if last+1 >= end {
		p.Done, p.Head = true, h
	}
	return p
}

// sizes is UID FETCH of set's sizes and dates, sorted by UID: what the
// preflight gathered of each UID answered (reading), whatever flag updates
// came before or between its fields. A UID of the set no response named is
// not in the folder; one named without both its date and its size is
// metadata asked and not got, and the page stops (ErrUnavailable).
func (s *session) sizes(ctx context.Context, folder string, validity uint32, set imap.UIDSet) ([]providers.Change, error) {
	if err := s.charge(ctx); err != nil {
		return nil, err
	}
	// go-imap's client hands the command the first response of each UID
	// of its set and drops a later one, so what it collected is not what
	// the host said: the preflight's reading is.
	if _, err := s.c.Fetch(set, &imap.FetchOptions{UID: true, InternalDate: true, RFC822Size: true}).Collect(); err != nil {
		if errors.Is(s.w.failed(), providers.ErrBounds) {
			return nil, providers.ErrPageTooLarge
		}
		var ierr *imap.Error
		if errors.As(err, &ierr) && s.w.failed() == nil {
			return nil, providers.ErrUnavailable
		}
		return nil, s.fault(ctx, err)
	}
	rd := s.w.last("UID FETCH")
	if rd == nil {
		return nil, providers.ErrInvalid
	}
	out := make([]providers.Change, 0, len(rd.uids))
	for uid, g := range rd.uids {
		if !set.Contains(imap.UID(uid)) {
			return nil, providers.ErrInvalid // the preflight gathers only the set's
		}
		if !g.hasDate || !g.hasSize {
			return nil, providers.ErrUnavailable
		}
		date, err := time.Parse(dateTimeLayout, g.date)
		if err != nil || g.size < 0 {
			return nil, providers.ErrInvalid
		}
		out = append(out, providers.Change{
			Occurrence: providers.Occurrence{Kind: contracts.MailboxIMAP, Folder: folder, UIDValidity: validity, UID: uid},
			Kind:       providers.ChangeAdded, Date: date.UTC(), Size: g.size,
		})
	}
	if len(out) > 0 {
		class, err := s.classOf(ctx, folder)
		if err != nil {
			return nil, err
		}
		for i := range out {
			out[i].Class = class
		}
	}
	slices.SortFunc(out, func(a, b providers.Change) int { return cmp.Compare(a.Occurrence.UID, b.Occurrence.UID) })
	return out, nil
}

// dateTimeLayout is IMAP's date-time, as go-imap's client reads it.
const dateTimeLayout = "_2-Jan-2006 15:04:05 -0700"

// Enumerate reads what a folder holds below r.Below (zero: every UID):
// UID SEARCH UID over a window of at most searchWindow UIDs from
// From.UIDNext, then UID FETCH of the first Limit UIDs it found, sizes and
// dates. Add-only.
func (s *session) Enumerate(ctx context.Context, r providers.EnumerateRequest) (providers.Page, error) {
	if err := checkPage(r.Scope, r.From, r.Limit); err != nil {
		return providers.Page{}, err
	}
	ctx, done, err := s.call(ctx)
	if err != nil {
		return providers.Page{}, err
	}
	defer done()
	data, err := s.examineFor(ctx, r.Scope.Folder)
	if err != nil {
		return providers.Page{}, err
	}
	if data.UIDValidity != r.From.UIDValidity {
		return providers.Page{}, providers.ErrReset
	}
	h := head(data)
	first := max(r.From.UIDNext, 1)
	end := uint32(data.UIDNext)
	if r.Below != 0 && r.Below < end {
		end = r.Below
	}
	if first >= end {
		return providers.Page{Done: true, Head: h, Next: providers.Position{UIDValidity: h.UIDValidity, UIDNext: first}}, nil
	}
	window := end - 1
	if uint64(first)+searchWindow-1 < uint64(window) {
		window = first + searchWindow - 1
	}
	var span imap.UIDSet
	span.AddRange(imap.UID(first), imap.UID(window))
	found, err := s.search(ctx, span)
	if err != nil {
		if errors.Is(err, errNoEvidence) || errors.Is(err, errNoAnswer) {
			return providers.Page{}, providers.ErrUnavailable
		}
		return providers.Page{}, err
	}
	last := window
	if len(found) > r.Limit {
		found = found[:r.Limit]
		last = uint32(found[len(found)-1])
	}
	var changes []providers.Change
	if len(found) > 0 {
		var set imap.UIDSet
		set.AddNum(found...)
		if changes, err = s.sizes(ctx, r.Scope.Folder, data.UIDValidity, set); err != nil {
			return providers.Page{}, err
		}
	}
	return page(h, first, last, end, changes), nil
}

// search is UID SEARCH UID <set>: the UIDs it answered, each inside set,
// sorted. A NO or a BAD is errNoEvidence; a tagged OK without the
// command's own result (a SEARCH, or an ESEARCH with its tag and UID, read
// by the preflight in its window) errNoAnswer. The answer is compared with
// set, never expanded: a host's set may span every UID.
func (s *session) search(ctx context.Context, set imap.UIDSet) ([]imap.UID, error) {
	if err := s.charge(ctx); err != nil {
		return nil, err
	}
	res, err := s.c.UIDSearch(&imap.SearchCriteria{UID: []imap.UIDSet{set}}, nil).Wait()
	if err != nil {
		var ierr *imap.Error
		if errors.As(err, &ierr) && s.w.failed() == nil {
			return nil, errNoEvidence
		}
		return nil, s.fault(ctx, err)
	}
	if rd := s.w.last("UID SEARCH"); rd == nil || rd.results != 1 {
		return nil, errNoAnswer
	}
	var answer imap.UIDSet
	switch all := res.All.(type) {
	case nil:
		// An ESEARCH with UID and no ALL: nothing matched (RFC 9051,
		// section 6.4.4), unless it counts what it does not list.
		if res.Count != 0 || res.Min != 0 || res.Max != 0 {
			return nil, providers.ErrInvalid
		}
	case imap.UIDSet:
		answer = all
	default:
		return nil, providers.ErrInvalid
	}
	uids, ok := found(answer, set)
	switch {
	case !ok, res.Count != 0 && int(res.Count) != len(uids):
		return nil, providers.ErrInvalid
	case res.Min != 0 && (len(uids) == 0 || uint32(uids[0]) != res.Min),
		res.Max != 0 && (len(uids) == 0 || uint32(uids[len(uids)-1]) != res.Max):
		// A MIN or a MAX the list contradicts: one of them is wrong.
		return nil, providers.ErrInvalid
	}
	return uids, nil
}

// found is what of asked the answer holds, sorted, when every UID of the
// answer is in asked: each of its ranges is compared with asked's, by
// their ends alone, so an answer's size costs nothing (a range to
// 4294967295 included, which go-imap's own expansion never ends), and
// only asked, a few thousand UIDs at most, is walked. A '*' (0) is never
// in it; asked is sorted, its ranges apart, as go-imap's UIDSet keeps them.
func found(answer, asked imap.UIDSet) ([]imap.UID, bool) {
	for _, r := range answer {
		if r.Start == 0 || r.Stop == 0 || r.Start > r.Stop {
			return nil, false
		}
		i := sort.Search(len(asked), func(i int) bool { return asked[i].Stop >= r.Start })
		if i == len(asked) || asked[i].Start > r.Start || asked[i].Stop < r.Stop {
			return nil, false
		}
	}
	var out []imap.UID
	for _, a := range asked {
		if a.Start == 0 || a.Stop == 0 || a.Start > a.Stop {
			return nil, false
		}
		for u := a.Start; ; u++ {
			if answer.Contains(u) {
				out = append(out, u)
			}
			if u == a.Stop {
				break // never u++ past it: a.Stop may be 4294967295
			}
		}
	}
	return out, true
}

// ---- Evidence ----

// Evidence examines the occurrences' exact folder and asks UID SEARCH UID
// of theirs, in commands of at most searchChunk UIDs: NO [NONEXISTENT] and
// a greater UIDVALIDITY prove every one gone; a smaller one proves nothing
// (uidvalidity_decreased); under an equal one, a UID a search's own result
// did not return is gone, one it returned present. A NO or a BAD, of
// EXAMINE or of a search, or a search completed without its own result,
// proves nothing of what it asked.
func (s *session) Evidence(ctx context.Context, sc providers.Scope, occs []providers.Occurrence) ([]providers.Evidence, error) {
	if err := checkScope(sc); err != nil {
		return nil, err
	}
	for _, o := range occs {
		if o.Check() != nil || o.Kind != contracts.MailboxIMAP || o.Folder != sc.Folder {
			return nil, providers.ErrInvalid
		}
	}
	out := make([]providers.Evidence, len(occs))
	for i, o := range occs {
		out[i] = providers.Evidence{Occurrence: o}
	}
	if len(occs) == 0 {
		return out, nil
	}
	ctx, done, err := s.call(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	data, err := s.examine(ctx, sc.Folder)
	if errors.Is(err, errNonexistent) {
		err = s.unlisted(ctx, sc.Folder)
	}
	switch {
	case errors.Is(err, errNonexistent):
		for i := range out {
			out[i].Fact, out[i].Proof = providers.FactNotFound, providers.ProofNonexistent
		}
		return out, nil
	case errors.Is(err, errNoEvidence):
		return out, nil
	case err != nil:
		return nil, err
	}
	var ask []imap.UID
	for i, o := range occs {
		out[i].UIDValidity = data.UIDValidity
		switch {
		case o.UIDValidity < data.UIDValidity:
			out[i].Fact, out[i].Proof = providers.FactNotFound, providers.ProofGreaterValidity
		case o.UIDValidity > data.UIDValidity:
			out[i].Proof = providers.ReasonValidityDecreased
		default:
			ask = append(ask, imap.UID(o.UID))
		}
	}
	slices.Sort(ask)
	ask = slices.Compact(ask)
	facts := map[imap.UID]providers.Fact{}
	for _, chunk := range chunks(ask) {
		var set imap.UIDSet
		set.AddNum(chunk...)
		found, err := s.search(ctx, set)
		if errors.Is(err, errNoEvidence) || errors.Is(err, errNoAnswer) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, u := range found {
			facts[u] = providers.FactPresent
		}
		var absent []imap.UID
		for _, u := range chunk {
			if facts[u] != providers.FactPresent {
				absent = append(absent, u)
			}
		}
		gone, err := s.confirm(ctx, absent)
		if err != nil {
			return nil, err
		}
		for _, u := range gone {
			facts[u] = providers.FactNotFound
		}
	}
	var class providers.Class
	if len(facts) > 0 {
		if class, err = s.classOf(ctx, sc.Folder); err != nil {
			return nil, err
		}
	}
	for i, o := range occs {
		if o.UIDValidity != data.UIDValidity {
			continue
		}
		switch facts[imap.UID(o.UID)] {
		case providers.FactPresent:
			out[i].Fact, out[i].Class = providers.FactPresent, class
		case providers.FactNotFound:
			out[i].Fact, out[i].Proof = providers.FactNotFound, providers.ProofAbsent
		}
	}
	return out, nil
}

// unlisted asks again, in another form, whether folder is gone after its
// EXAMINE answered NO [NONEXISTENT], which proves every UID of the folder
// gone: a LIST of this step, complete, that does not name it agrees
// (errNonexistent); one that names it, is incomplete or is refused is no
// evidence (errNoEvidence), so one response code alone never deletes a
// folder's copies (the second review of the adapters).
func (s *session) unlisted(ctx context.Context, folder string) error {
	l, err := s.folders(ctx)
	switch {
	case errors.Is(err, providers.ErrUnavailable) && s.w.failed() == nil:
		return errNoEvidence
	case err != nil:
		return err
	case !l.Complete || slices.ContainsFunc(l.Folders, func(f providers.Folder) bool { return f.ID == folder }):
		return errNoEvidence
	}
	return errNonexistent
}

// confirm asks again, in another form, for the UIDs a presence search did
// not return: UID FETCH <absent> (UID), its responses gathered by the
// preflight (reading), never by go-imap's search decoding. It answers the
// UIDs no response of that command names: a UID either answer names, a
// fetch refused, or a FETCH in its window that names no UID, is no
// evidence, so a mistake in reading one answer is never a deletion unless
// the other agrees (the second review of the adapters). Nothing is sent
// when nothing is absent.
func (s *session) confirm(ctx context.Context, absent []imap.UID) ([]imap.UID, error) {
	if len(absent) == 0 {
		return nil, nil
	}
	if err := s.charge(ctx); err != nil {
		return nil, err
	}
	var set imap.UIDSet
	set.AddNum(absent...)
	if _, err := s.c.Fetch(set, &imap.FetchOptions{UID: true}).Collect(); err != nil {
		var ierr *imap.Error
		if errors.As(err, &ierr) && s.w.failed() == nil {
			return nil, nil
		}
		return nil, s.fault(ctx, err)
	}
	rd := s.w.last("UID FETCH")
	if rd == nil || rd.anon > 0 {
		return nil, nil
	}
	var gone []imap.UID
	for _, u := range absent {
		if rd.uids[uint32(u)] == nil {
			gone = append(gone, u)
		}
	}
	return gone, nil
}

// chunks cuts sorted UIDs into presence searches: at most searchChunk UIDs
// and searchLine bytes of set each.
func chunks(uids []imap.UID) [][]imap.UID {
	var out [][]imap.UID
	start, width := 0, 0
	for i, u := range uids {
		w := len(strconv.FormatUint(uint64(u), 10)) + 1
		if i > start && (i-start == searchChunk || width+w > searchLine) {
			out = append(out, uids[start:i])
			start, width = i, 0
		}
		width += w
	}
	if start < len(uids) {
		out = append(out, uids[start:])
	}
	return out
}

// ---- Raw ----

// Raw is UID FETCH of BODY.PEEK[] (with its UID and INTERNALDATE) into buf,
// after EXAMINE unless the session examined the occurrence's folder under
// its UIDVALIDITY last: the literal's announced length checked before it is
// read (ErrTooLarge past len(buf) or MaxMessageBytes, nothing read), a UID
// absent from the answer ErrNotFound, an answer for another UID refused.
func (s *session) Raw(ctx context.Context, o providers.Occurrence, buf []byte) (providers.Fetched, error) {
	if o.Check() != nil || o.Kind != contracts.MailboxIMAP || len(buf) == 0 {
		return providers.Fetched{}, providers.ErrInvalid
	}
	ctx, done, err := s.call(ctx)
	if err != nil {
		return providers.Fetched{}, err
	}
	defer done()
	if s.selected != o.Folder || s.validity != o.UIDValidity {
		data, err := s.examineFor(ctx, o.Folder)
		if err != nil {
			return providers.Fetched{}, err
		}
		switch {
		case data.UIDValidity > o.UIDValidity:
			return providers.Fetched{}, providers.ErrNotFound
		case data.UIDValidity < o.UIDValidity:
			return providers.Fetched{}, providers.ErrUnavailable
		}
	}
	if err := s.charge(ctx); err != nil {
		return providers.Fetched{}, err
	}
	got, err := s.body(o, buf)
	if err != nil {
		return providers.Fetched{}, s.rawFault(ctx, err)
	}
	if got.Class, err = s.classOf(ctx, o.Folder); err != nil {
		return providers.Fetched{}, err
	}
	return got, nil
}

// body reads one BODY.PEEK[] answer.
func (s *session) body(o providers.Occurrence, buf []byte) (providers.Fetched, error) {
	cmd := s.c.Fetch(imap.UIDSetNum(imap.UID(o.UID)), &imap.FetchOptions{
		UID: true, InternalDate: true, BodySection: []*imap.FetchItemBodySection{{Peek: true}},
	})
	var (
		got      providers.Fetched
		found    bool
		tooLarge bool
		bad      bool
	)
	for m := cmd.Next(); m != nil; m = cmd.Next() {
		var uid imap.UID
		var date time.Time
		var body []byte
		hasBody := false
		for item := m.Next(); item != nil; item = m.Next() {
			switch it := item.(type) {
			case imapclient.FetchItemDataUID:
				uid = it.UID
			case imapclient.FetchItemDataInternalDate:
				date = it.Time
			case imapclient.FetchItemDataBodySection:
				if hasBody || it.Literal == nil {
					bad = true
					continue
				}
				hasBody = true
				size := it.Literal.Size()
				if size > int64(len(buf)) || size > providers.MaxMessageBytes {
					tooLarge = true
					continue
				}
				n, err := io.ReadFull(it.Literal, buf[:size])
				if err != nil {
					// A body cut: go-imap's decoder goes on as soon as its
					// literal fails, so nothing of the command is touched
					// again; the session ends.
					return providers.Fetched{}, s.w.fail(providers.ErrUnavailable)
				}
				body = buf[:n:n]
			}
		}
		switch {
		case uid != imap.UID(o.UID) || !hasBody || found:
			bad = true
		default:
			found = true
			got.Body = body
			if !date.IsZero() {
				got.Date = date.UTC()
			}
		}
	}
	if err := cmd.Close(); err != nil {
		return providers.Fetched{}, err
	}
	switch {
	case bad:
		return providers.Fetched{}, providers.ErrInvalid
	case !found:
		return providers.Fetched{}, providers.ErrNotFound
	case tooLarge:
		return providers.Fetched{}, providers.ErrTooLarge
	}
	return got, nil
}

// rawFault is a body's failure: its own answers kept, a NO or a BAD a host
// that did not answer, anything else the session's.
func (s *session) rawFault(ctx context.Context, err error) error {
	switch {
	case errors.Is(err, providers.ErrInvalid), errors.Is(err, providers.ErrNotFound), errors.Is(err, providers.ErrTooLarge):
		return err
	}
	var ierr *imap.Error
	if errors.As(err, &ierr) && s.w.failed() == nil {
		return providers.ErrUnavailable
	}
	return s.fault(ctx, err)
}
