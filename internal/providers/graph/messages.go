package graph

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/jsonscan"
)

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
	body, done, err := s.body(resp, cancel, providers.MaxPageBytes)
	if err != nil {
		return providers.Page{}, err
	}
	defer done()
	d, err := decodeDelta(body, from.Link, live)
	if err != nil {
		return providers.Page{}, s.deltaErr(ctx, err)
	}
	p, err := deltaPage(d, sc.Folder, from.Link)
	return p, s.settle(err)
}

// deltaErr is a delta page's decoding error at the seam: ErrPageTooLarge
// past its bound, ErrBounds for a list or a value past its own,
// ErrContinuationRefused for a continuation past MaxLinkBytes, ErrInvalid
// for another shape, and a read's failure as the read failed.
func (s *source) deltaErr(ctx context.Context, err error) error {
	switch {
	case errors.Is(err, errPage):
		return providers.ErrPageTooLarge
	case errors.Is(err, errItems), errors.Is(err, jsonscan.ErrBound):
		return providers.ErrBounds
	case errors.Is(err, errLink):
		return providers.ErrContinuationRefused
	case errors.Is(err, jsonscan.ErrShape):
		return providers.ErrInvalid
	}
	return s.readErr(ctx, err)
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

// deltaPage is one delta page as one Unit: a value, and a nextLink or a
// deltaLink, never both (graphtest's delta-links), bound to folder before
// it is returned.
func deltaPage(d deltaAnswer, folder, from string) (providers.Page, error) {
	if !d.gotValue || d.gotNext == d.gotDelta {
		return providers.Page{}, providers.ErrInvalid
	}
	p := providers.Page{Units: []providers.Unit{{ID: from, Changes: d.changes}}}
	if d.gotNext {
		next, _, err := bindDelta(d.next, folder)
		if err != nil {
			return providers.Page{}, err
		}
		p.Next = providers.Position{Link: next}
		return p, nil
	}
	head, _, err := bindDelta(d.delta, folder)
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
	// Nothing read is answered once the session closed under the call
	// (review of #304, finding 5).
	if err := s.settle(nil); err != nil {
		return nil, err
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
	body, done, err := s.body(resp, cancel, errorBodyBytes)
	if err != nil {
		// Announced past its bound: no evidence either way.
		return e, nil
	}
	defer done()
	id, parent, err := decodeOne(body, errorBodyBytes)
	switch {
	case errors.Is(err, errSmall), errors.Is(err, jsonscan.ErrBound), errors.Is(err, jsonscan.ErrShape):
		// Past its bound, or of another shape (a member twice, in any
		// case): no evidence either way.
		return e, nil
	case err != nil:
		return e, s.readErr(ctx, err)
	case id != o.ID || !segment(parent, providers.MaxFolderBytes):
		return e, nil
	}
	e.Fact, e.Parent = providers.FactPresent, parent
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
	if err := s.settle(nil); err != nil {
		clear(buf[:n])
		return providers.Fetched{}, err
	}
	if n == 0 {
		// A 200 with no byte is no message: it would be stored as one, and
		// never asked again.
		return providers.Fetched{}, providers.ErrInvalid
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
