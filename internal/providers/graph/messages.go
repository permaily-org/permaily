package graph

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
)

// deltaPage is a delta answer, read for what the adapter uses: a page has a
// nextLink or a deltaLink, never both (graphtest's delta-links).
type deltaPage struct {
	Next  *string     `json:"@odata.nextLink"`
	Delta *string     `json:"@odata.deltaLink"`
	Value []deltaItem `json:"value"`
}

type deltaItem struct {
	ID       string          `json:"id"`
	Received string          `json:"receivedDateTime"`
	Parent   string          `json:"parentFolderId"`
	Removed  json.RawMessage `json:"@removed"`
}

// Live reads one page of a folder's delta from r.From (ADR 0042, "Per
// provider"): from the zero Position a new unfiltered round, its items
// ChangeAdded; from a continuation the page it names, every item but a
// removal ChangeChanged, since Graph does not say whether an item was added
// or changed and a continuation does not say whether it is a round's. One
// Unit a page, named by the continuation it was read from. Limit is not
// read: a page is GraphPageSize.
func (s *source) Live(ctx context.Context, r providers.LiveRequest) (providers.Page, error) {
	return s.delta(ctx, r.Scope, r.From, true)
}

// Enumerate reads one page of a folder's round: from the zero Position a new
// unfiltered round (no $filter, so no 5,000-message cap), from a
// continuation the round's next page; every item a ChangeAdded but a
// removal. After and Limit are not read: the engine's admission rule filters
// by date.
func (s *source) Enumerate(ctx context.Context, r providers.EnumerateRequest) (providers.Page, error) {
	return s.delta(ctx, r.Scope, r.From, false)
}

func (s *source) delta(ctx context.Context, sc providers.Scope, from providers.Position, live bool) (providers.Page, error) {
	done, err := s.enter()
	if err != nil {
		return providers.Page{}, err
	}
	defer done()
	if err := checkScope(sc); err != nil {
		return providers.Page{}, err
	}
	if from.Check(contracts.MailboxOutlook) != nil {
		return providers.Page{}, providers.ErrInvalid
	}
	req := request{rawPath: deltaPath(sc.Folder, formPlain), rawQuery: "$select=" + deltaSelect, prefer: []string{preferPageSize, preferImmutable}, json: true}
	if from.Link != "" {
		if _, req, err = bindDelta(from.Link, sc.Folder); err != nil {
			return providers.Page{}, err
		}
	}
	resp, cancel, a, err := s.send(ctx, req)
	if err != nil {
		return providers.Page{}, err
	}
	if a != nil {
		return providers.Page{}, deltaFailure(a)
	}
	body, err := s.readJSON(ctx, resp, cancel, providers.MaxPageBytes)
	if err != nil {
		return providers.Page{}, err
	}
	return decodeDelta(body, sc.Folder, from.Link, live)
}

// deltaFailure maps a delta's answer: the position lost (410 Gone, with or
// without resyncRequired; syncStateNotFound under any status) is a reset of
// the folder; the folder itself gone (404 ErrorItemNotFound) ErrNotFound;
// anything else as failure says.
func deltaFailure(a *answer) error {
	switch {
	case a.status == http.StatusGone, a.code == codeSyncStateMissing, a.code == codeResyncRequired:
		return providers.ErrReset
	case a.status == http.StatusNotFound && a.code == codeItemNotFound:
		return providers.ErrNotFound
	}
	return failure(a)
}

// decodeDelta reads one delta page into one Unit, each value in its bounds:
// at most GraphPageSize items, each id a bounded token, each parent a
// bounded folder id, the continuation bound to folder before it is
// returned.
func decodeDelta(body []byte, folder, from string, live bool) (providers.Page, error) {
	var page deltaPage
	if json.Unmarshal(body, &page) != nil || page.Value == nil || (page.Next == nil) == (page.Delta == nil) {
		return providers.Page{}, providers.ErrInvalid
	}
	if len(page.Value) > providers.GraphPageSize {
		return providers.Page{}, providers.ErrBounds
	}
	u := providers.Unit{ID: from, Changes: make([]providers.Change, 0, len(page.Value))}
	for _, it := range page.Value {
		if !segment(it.ID, providers.MaxIDBytes) || (it.Parent != "" && !segment(it.Parent, providers.MaxFolderBytes)) {
			return providers.Page{}, providers.ErrBounds
		}
		c := providers.Change{Occurrence: providers.Occurrence{Kind: contracts.MailboxOutlook, ID: it.ID}, Size: providers.UnknownSize}
		switch {
		case len(it.Removed) > 0 && string(it.Removed) != "null":
			c.Kind = providers.ChangeRemoved
		case live && from != "":
			c.Kind, c.Parent, c.Date = providers.ChangeChanged, it.Parent, received(it.Received)
		default:
			c.Kind, c.Parent, c.Date = providers.ChangeAdded, it.Parent, received(it.Received)
		}
		u.Changes = append(u.Changes, c)
	}
	p := providers.Page{Units: []providers.Unit{u}}
	if page.Next != nil {
		next, _, err := bindDelta(*page.Next, folder)
		if err != nil {
			return providers.Page{}, err
		}
		p.Next = providers.Position{Link: next}
		return p, nil
	}
	head, _, err := bindDelta(*page.Delta, folder)
	if err != nil {
		return providers.Page{}, err
	}
	p.Done, p.Head = true, providers.Position{Link: head}
	return p, nil
}

// received is Graph's receivedDateTime as read, its offset kept, or zero
// when it is missing or not a time (unknown, never admitted from a
// listing).
func received(v string) time.Time {
	t, err := time.Parse(time.RFC3339, v)
	if err != nil {
		return time.Time{}
	}
	return t
}

// checkMessages says whether every occurrence is a Graph message whose id
// may be one path segment.
func checkMessages(os []providers.Occurrence) error {
	for _, o := range os {
		if o.Kind != contracts.MailboxOutlook || o.Check() != nil || !segment(o.ID, providers.MaxIDBytes) {
			return providers.ErrInvalid
		}
	}
	return nil
}

// Evidence reads, now and one request each, every occurrence's parent:
// GET /me/messages/{id}?$select=parentFolderId with IdType="ImmutableId"
// (ADR 0042, "Deletions"). A 200 that names the same id and a well-formed
// parent is FactPresent with that parent; a 404 whose code is
// ErrorItemNotFound is FactNotFound (whether it proves a deletion is
// Capabilities' NotFoundIsEvidence); any other 404, a 400 and a 403 are no
// evidence. A refused grant, throttling, a server failure or the context's
// end fails the call, and nothing of it is returned.
func (s *source) Evidence(ctx context.Context, sc providers.Scope, occurrences []providers.Occurrence) ([]providers.Evidence, error) {
	done, err := s.enter()
	if err != nil {
		return nil, err
	}
	defer done()
	if err := checkScope(sc); err != nil {
		return nil, err
	}
	if err := checkMessages(occurrences); err != nil {
		return nil, err
	}
	out := make([]providers.Evidence, 0, len(occurrences))
	for _, o := range occurrences {
		e, err := s.evidence(ctx, o)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, nil
}

func (s *source) evidence(ctx context.Context, o providers.Occurrence) (providers.Evidence, error) {
	e := providers.Evidence{Occurrence: o}
	resp, cancel, a, err := s.send(ctx, request{
		rawPath: "/v1.0/me/messages/" + url.PathEscape(o.ID), rawQuery: "$select=parentFolderId",
		prefer: []string{preferImmutable}, json: true,
	})
	if errors.Is(err, providers.ErrPageTooLarge) {
		return e, nil
	}
	if err != nil {
		return e, err
	}
	if a != nil {
		switch {
		case a.status == http.StatusNotFound && a.code == codeItemNotFound:
			e.Fact, e.Proof = providers.FactNotFound, providers.ProofNotFound
			return e, nil
		case a.status == http.StatusNotFound, a.status == http.StatusBadRequest, a.status == http.StatusForbidden:
			return e, nil
		}
		return e, failure(a)
	}
	body, err := s.readJSON(ctx, resp, cancel, errorBodyBytes)
	if errors.Is(err, providers.ErrPageTooLarge) {
		return e, nil
	}
	if err != nil {
		return e, err
	}
	var m struct {
		ID     string `json:"id"`
		Parent string `json:"parentFolderId"`
	}
	if json.Unmarshal(body, &m) != nil || m.ID != o.ID || !segment(m.Parent, providers.MaxFolderBytes) {
		return e, nil
	}
	e.Fact, e.Parent = providers.FactPresent, m.Parent
	return e, nil
}

// Raw reads one message's MIME into buf without growing it:
// GET /me/messages/{id}/$value with IdType="ImmutableId". ErrTooLarge once
// the body, announced or read, would pass MaxMessageBytes or len(buf), what
// was read cleared; ErrNotFound on a 404 ErrorItemNotFound. Graph's answer
// gives no labels, class or date: the engine reads the parent around it.
func (s *source) Raw(ctx context.Context, o providers.Occurrence, buf []byte) (providers.Fetched, error) {
	done, err := s.enter()
	if err != nil {
		return providers.Fetched{}, err
	}
	defer done()
	if err := checkMessages([]providers.Occurrence{o}); err != nil || len(buf) == 0 {
		return providers.Fetched{}, providers.ErrInvalid
	}
	resp, cancel, a, err := s.send(ctx, request{rawPath: "/v1.0/me/messages/" + url.PathEscape(o.ID) + "/$value", prefer: []string{preferImmutable}})
	if errors.Is(err, providers.ErrPageTooLarge) {
		// The transport refused a body announced past its bound.
		return providers.Fetched{}, providers.ErrTooLarge
	}
	if err != nil {
		return providers.Fetched{}, err
	}
	if a != nil {
		if a.status == http.StatusNotFound && a.code == codeItemNotFound {
			return providers.Fetched{}, providers.ErrNotFound
		}
		return providers.Fetched{}, failure(a)
	}
	defer cancel()
	defer resp.Body.Close()
	limit := min(len(buf), providers.MaxMessageBytes)
	if resp.ContentLength > int64(limit) {
		return providers.Fetched{}, providers.ErrTooLarge
	}
	n, ended, err := fill(resp.Body, buf[:limit])
	if err == nil && !ended {
		// buf is full: one byte more says the message is over its bound.
		var one [1]byte
		var m int
		m, ended, err = fill(resp.Body, one[:])
		if m > 0 {
			clear(buf[:n])
			return providers.Fetched{}, providers.ErrTooLarge
		}
	}
	if err != nil || !ended {
		clear(buf[:n])
		if err = s.readErr(ctx, err); errors.Is(err, providers.ErrPageTooLarge) {
			return providers.Fetched{}, providers.ErrTooLarge
		}
		return providers.Fetched{}, err
	}
	return providers.Fetched{Body: buf[:n:n], Class: providers.ClassUnknown}, nil
}

// fill reads r into b until b is full or r ends: how much it read, whether r
// ended cleanly (io.EOF, and only io.EOF: a body cut short is
// io.ErrUnexpectedEOF), and any other error.
func fill(r io.Reader, b []byte) (int, bool, error) {
	n := 0
	for n < len(b) {
		m, err := r.Read(b[n:])
		n += m
		if errors.Is(err, io.EOF) {
			return n, true, nil
		}
		if err != nil {
			return n, false, err
		}
	}
	return n, false, nil
}
