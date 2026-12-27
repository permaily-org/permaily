// Package graph is Microsoft Graph's adapter (ADR 0042, pull request 5): it
// reads one Outlook mailbox through Graph's mail API and turns its answers
// into the typed facts of internal/providers. It translates and decides
// nothing: it never says whether a message is stored, kept or deleted.
//
// It reaches Graph only through the round tripper its Bearer gives for a
// step's access token, which in the enclave is the provider egress's
// (egress.Transport.Bearer, pull request 2, composed by pull request 9): the
// egress attaches the token once a request has passed its policy, and the
// adapter sets no credential, encoding or other header but Accept and
// Prefer. In tests it is graphtest's played server, directly or behind the
// real egress. It
// builds every request from a typed operation (a folder id, a message id, a
// continuation it parsed and bound), never from a URL it was handed, and it
// checks each of Graph's continuations before it returns one to be stored or
// follows one (ADR 0042, "Continuations", G6).
//
// Outlook is off (decision 18): nothing composes this adapter in the running
// enclave until Outlook's release, and the egress holds no Microsoft
// destination until then.
//
// Nothing here logs: no identifier, folder, address, response body or token
// reaches an error or a log line. Errors are the fixed values of
// internal/providers.
package graph

import (
	"context"
	"net/http"
	"sync"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
)

// The two evidences that rest on what Microsoft does not document (ADR 0042,
// "Deletions", choice 48, T207), compiled. Pull request 11 sets each from
// T201's real checks before Outlook opens; until then they are true, as the
// record assumes, and nothing reads Graph.
//
// The adapter reports what Graph answers either way (a 404's code, a
// message's parent); Capabilities carries these to the engine, which applies
// the record's fail-safe when one is false: with NotFoundIsEvidence false a
// 404 of any code deletes nothing and a folder that discovery no longer
// lists starts no reconciliation; with WellKnownIsEvidence false a message
// found in an excluded well-known folder keeps its copy, watched by its
// away# entry, until a 404 proves it gone.
const (
	// NotFoundIsEvidence: a message deleted for good answers 404 with the
	// code ErrorItemNotFound, and that code answers for nothing that still
	// exists (not documented, T201).
	NotFoundIsEvidence = true
	// WellKnownIsEvidence: the excluded well-known folders cannot be moved,
	// renamed or deleted, so a message whose own parent is one of them is
	// gone from the included folders (not documented, T201).
	WellKnownIsEvidence = true
)

// Host is the one origin the adapter reaches.
const Host = "graph.microsoft.com"

// callTimeout bounds each request, its answer included: providers'
// CallTimeout, on the step's clock (R3); the egress bounds it too.
const callTimeout = providers.CallTimeout

// Bearer gives the round tripper that sends a step's requests with token
// attached: egress.Transport.Bearer in the enclave.
type Bearer func(token string) http.RoundTripper

// Adapter reaches Microsoft Graph. It is safe for concurrent use and holds
// nothing of any mailbox.
type Adapter struct {
	bearer Bearer
	caps   providers.Capabilities
}

// New is Graph's adapter over bearer: the provider egress's in the enclave,
// a played server's in tests. It never follows a redirect, keeps no cookie
// and sends nothing until a Source asks.
//
// The transport's own errors are read as the providers' failures they hold:
// the composition (pull request 9) gives the egress's refusal as
// providers.ErrEgressRefused and its answer past a route's bound as a
// Failure of OutcomeBounds, which each operation reads as its own bound.
func New(bearer Bearer) *Adapter {
	return &Adapter{bearer: bearer, caps: providers.Capabilities{NotFoundIsEvidence: NotFoundIsEvidence, WellKnownIsEvidence: WellKnownIsEvidence}}
}

// Kind is outlook.
func (*Adapter) Kind() contracts.MailboxKind { return contracts.MailboxOutlook }

// Capabilities are the compiled constants above; Graph has no CONDSTORE.
func (a *Adapter) Capabilities() providers.Capabilities { return a.caps }

// Open starts a step's session. Graph sends nothing here: a wrong token is
// answered by the first request's 401.
func (a *Adapter) Open(ctx context.Context, c providers.Credential, b providers.Budget) (providers.Source, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if a.bearer == nil || b == nil || c.Kind != contracts.MailboxOutlook || !bearer(c.AccessToken.Reveal()) {
		return nil, providers.ErrInvalid
	}
	rt := a.bearer(c.AccessToken.Reveal())
	if rt == nil {
		return nil, providers.ErrInvalid
	}
	life, end := context.WithCancel(ctx)
	return &source{rt: rt, budget: b, life: life, end: end}, nil
}

// maxBearerBytes bounds the access token, which goes in a header of at most
// 16 KiB.
const maxBearerBytes = 8 << 10

// bearer is an access token's shape: printable ASCII without a space.
func bearer(v string) bool {
	if v == "" || len(v) > maxBearerBytes {
		return false
	}
	for i := 0; i < len(v); i++ {
		if v[i] < 0x21 || v[i] > 0x7e {
			return false
		}
	}
	return true
}

// source is one step's reading of one mailbox.
type source struct {
	// rt sends with the step's token attached.
	rt     http.RoundTripper
	budget providers.Budget
	// life is Open's context, cut by Close (end): its end closes the
	// session and cuts the request under way.
	life context.Context
	end  context.CancelFunc

	mu     sync.Mutex
	busy   bool
	closed bool
}

// ended says whether the session closed: Close, or Open's context's end.
// A call reads it before each charge and send and before it answers
// (review of #304, finding 5).
func (s *source) ended() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed || s.life.Err() != nil
}

// settle is what a call answers once its work is done: err, or ErrClosed
// when the session closed under it, so nothing read is answered after
// Close.
func (s *source) settle(err error) error {
	if s.ended() {
		return providers.ErrClosed
	}
	return err
}

// enter admits one call: the session open, no other call running.
func (s *source) enter() (func(), error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.life.Err() != nil {
		return nil, providers.ErrClosed
	}
	if s.busy {
		return nil, providers.ErrInvalid
	}
	s.busy = true
	return func() {
		s.mu.Lock()
		s.busy = false
		s.mu.Unlock()
	}, nil
}

// Close ends the session, cutting the request under way; Graph holds no
// session, so it sends nothing. Again, it does nothing.
func (s *source) Close() error {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	s.end()
	return nil
}

// checkScope says whether sc is one Graph folder by a well-formed id.
func checkScope(sc providers.Scope) error {
	if sc.Kind != contracts.MailboxOutlook || !segment(sc.Folder, providers.MaxFolderBytes) {
		return providers.ErrInvalid
	}
	return nil
}

// Baseline sends nothing: a folder's live position is the deltaLink its
// first round ends with, so it starts from the zero Position. It fails, as
// every method does, once its context has ended.
func (s *source) Baseline(ctx context.Context, sc providers.Scope) (providers.Position, error) {
	done, err := s.enter()
	if err != nil {
		return providers.Position{}, err
	}
	defer done()
	if err := ctx.Err(); err != nil {
		return providers.Position{}, err
	}
	return providers.Position{}, s.settle(checkScope(sc))
}

var _ providers.Adapter = (*Adapter)(nil)
