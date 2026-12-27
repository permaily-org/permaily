package egress

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"
)

// HeaderMax bounds an answer's headers.
const HeaderMax = 16 << 10

// callerHeaders are the only headers a caller may set: what the providers'
// APIs need (Graph's `Prefer` for immutable ids and page sizes). The
// transport sets `Accept-Encoding: identity` and, through Bearer, the
// credential; `Host`, `Authorization`, `Proxy-*`, `Cookie` and anything
// else a caller sets is refused.
var callerHeaders = map[string]bool{"Accept": true, "Content-Type": true, "Prefer": true}

// Transport is the provider egress's HTTP transport (ADR 0042, "Egress").
// For every request, before it connects and before a credential is
// attached, it checks the scheme (https), the exact host, the port (443,
// implicit), the method and the path template of one of the policy's
// routes, and refuses the request otherwise (ErrRefused, its kind logged
// as `egress_refused`). The checked URL's host is the only origin of the
// request: its `Host` or `:authority`, its SNI and verified name, its
// CONNECT's authority and its connection pool, one pool and one HTTP
// version per destination. No redirect is followed (a 3xx is ErrRedirect),
// no cookie kept, no compression asked; headers HeaderMax at most, a
// success's body its route's bound (refused when announced past it), any
// other answer's body ErrorBody (its status kept whatever its body
// announces), the whole call CallTimeout. The errors it returns
// never hold a byte a peer sent.
type Transport struct {
	policy  *Policy
	cfg     Config
	refused *refusals
	timeout time.Duration
	origins map[string]*http.Transport
}

// Transport returns the HTTP transport of p's HTTPS destinations.
func (p *Policy) Transport(cfg Config) *Transport {
	t := &Transport{policy: p, cfg: cfg, refused: newRefusals(cfg.Log), timeout: CallTimeout, origins: map[string]*http.Transport{}}
	for _, d := range p.Destinations() {
		if d.Protocol == HTTPS {
			t.origins[d.Host] = t.origin(d)
		}
	}
	return t
}

// RoundTrip sends a request that carries no credential: a token's
// exchange, whose secret is in its body, or a key set.
func (t *Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	return t.send(req, "")
}

// Bearer returns a round tripper that sends each request as RoundTrip
// does, with `Authorization: Bearer <token>` attached once the request
// has passed the policy, never before. An empty token is refused.
func (t *Transport) Bearer(token string) http.RoundTripper {
	return bearer{t: t, token: token}
}

type bearer struct {
	t     *Transport
	token string
}

func (b bearer) RoundTrip(req *http.Request) (*http.Response, error) {
	if b.token == "" {
		closeBody(req)
		return nil, b.t.refused.refuse("credential")
	}
	return b.t.send(req, b.token)
}

// CloseIdleConnections closes every destination's idle connections.
func (t *Transport) CloseIdleConnections() {
	for _, o := range t.origins {
		o.CloseIdleConnections()
	}
}

func (t *Transport) send(req *http.Request, token string) (*http.Response, error) {
	out, route, kind := t.check(req)
	if kind != "" {
		closeBody(req)
		return nil, t.refused.refuse(kind)
	}
	if token != "" {
		out.Header.Set("Authorization", "Bearer "+token)
	}
	ctx, cancel := context.WithTimeout(req.Context(), t.timeout)
	out = out.WithContext(ctx)
	resp, err := t.origins[out.URL.Host].RoundTrip(out)
	if err != nil {
		err = sanitize(ctx, err)
		cancel()
		return nil, err
	}
	resp.Request = req
	resp.Header.Del("Set-Cookie")
	// Only a success is bounded by its route, and refused when it announces
	// more: an answer that is not one is its status and headers (a 503's
	// Retry-After, a 404), whatever its body announces, and its body is
	// read only to ErrorBody, for its error code (review of #304, finding
	// 2).
	success := resp.StatusCode >= 200 && resp.StatusCode < 300
	limit := route.MaxBody
	if !success {
		limit = min(limit, ErrorBody)
	}
	switch {
	case resp.StatusCode >= 300 && resp.StatusCode < 400:
		err = ErrRedirect
	case resp.Header.Get("Content-Encoding") != "" && resp.Header.Get("Content-Encoding") != "identity":
		err = ErrEncoding
	case success && resp.ContentLength > limit:
		err = ErrTooLarge
	}
	if err != nil {
		_ = resp.Body.Close()
		cancel()
		return nil, err
	}
	resp.Body = &body{ctx: ctx, rc: resp.Body, left: limit, cancel: cancel}
	return resp, nil
}

// check is the request to send for req, built from its checked parts
// alone, and its route; or the kind of its refusal.
func (t *Transport) check(req *http.Request) (*http.Request, *Route, string) {
	if req == nil || req.URL == nil {
		return nil, nil, "request"
	}
	u := req.URL
	switch {
	case u.Scheme != "https":
		return nil, nil, "scheme"
	case u.User != nil:
		return nil, nil, "userinfo"
	case u.Opaque != "" || u.Fragment != "" || u.RawFragment != "" || u.ForceQuery || !queryText(u.RawQuery):
		return nil, nil, "url"
	case u.Port() != "" || u.Host != u.Hostname():
		return nil, nil, "port"
	}
	dest := t.policy.destination(u.Host, HTTPS)
	if dest == nil {
		return nil, nil, "host"
	}
	if req.Host != "" && req.Host != u.Host {
		return nil, nil, "authority"
	}
	escaped := u.EscapedPath()
	route := dest.match(req.Method, escaped)
	if route == nil {
		for _, r := range dest.Routes {
			if pathFits(r.Path, escaped) {
				return nil, nil, "method"
			}
		}
		return nil, nil, "path"
	}
	header := http.Header{}
	for k, v := range req.Header {
		if !callerHeaders[http.CanonicalHeaderKey(k)] {
			return nil, nil, "header"
		}
		header[http.CanonicalHeaderKey(k)] = append([]string(nil), v...)
	}
	if len(req.Trailer) > 0 || len(req.TransferEncoding) > 0 || req.Close {
		return nil, nil, "header"
	}
	if route.Method == http.MethodGet && (req.ContentLength != 0 || req.Body != nil && req.Body != http.NoBody) {
		return nil, nil, "body"
	}
	header.Set("Accept-Encoding", "identity")
	path, err := url.PathUnescape(escaped)
	if err != nil {
		return nil, nil, "path"
	}
	checked := &url.URL{Scheme: "https", Host: dest.Host, Path: path, RawPath: escaped, RawQuery: u.RawQuery}
	if checked.EscapedPath() != escaped {
		return nil, nil, "path"
	}
	out := &http.Request{
		Method:        route.Method,
		URL:           checked,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        header,
		Host:          dest.Host,
		Body:          req.Body,
		GetBody:       req.GetBody,
		ContentLength: req.ContentLength,
	}
	return out, route, ""
}

// queryText is a raw query of printable ASCII but `#`, or none.
func queryText(q string) bool {
	for i := 0; i < len(q); i++ {
		if q[i] <= ' ' || q[i] >= 0x7f || q[i] == '#' {
			return false
		}
	}
	return true
}

func closeBody(req *http.Request) {
	if req != nil && req.Body != nil {
		_ = req.Body.Close()
	}
}

// origin is the transport of one destination: its pool, its HTTP version,
// and a dial that tunnels to that destination and nothing else.
func (t *Transport) origin(d Destination) *http.Transport {
	host, version := d.Host, d.Version
	authority := net.JoinHostPort(host, strconv.Itoa(d.Port))
	protocols := new(http.Protocols)
	alpn := []string{"h2"}
	if version == HTTP1 {
		protocols.SetHTTP1(true)
		alpn = []string{"http/1.1"}
	} else {
		protocols.SetHTTP2(true)
	}
	return &http.Transport{
		Protocols:         protocols,
		ForceAttemptHTTP2: version == HTTP2,
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			return nil, t.refused.refuse("scheme")
		},
		DialTLSContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if network != "tcp" || addr != authority {
				return nil, t.refused.refuse("origin")
			}
			ctx, cancel := context.WithTimeout(ctx, t.timeout)
			defer cancel()
			tc, err := tunnel(ctx, t.cfg.Dial, t.cfg.Roots, host, d.Port, alpn, func(cs tls.ConnectionState) error {
				got := cs.NegotiatedProtocol
				if version == HTTP2 && got != "h2" || version == HTTP1 && got != "" && got != "http/1.1" {
					return ErrProtocol
				}
				return nil
			})
			if err != nil {
				return nil, err
			}
			if version == HTTP1 {
				return newGated(tc), nil
			}
			return tc, nil
		},
		// HTTP/1.1 keeps no idle connection: Go's HTTP/1.1 transport logs
		// what a peer sends on an idle one through the process's logger
		// (ADR 0030, finding 12), so a connection carries one request and
		// its reads wait for that request (gated).
		DisableKeepAlives:      version == HTTP1,
		DisableCompression:     true,
		MaxResponseHeaderBytes: HeaderMax,
		MaxIdleConnsPerHost:    2,
		IdleConnTimeout:        90 * time.Second,
	}
}

// gated is an HTTP/1.1 connection whose reads wait for its first write, so
// Go's transport never reads a byte a peer sends before the request is
// under way, which it would log as unsolicited.
type gated struct {
	net.Conn
	writeOnce, closeOnce sync.Once
	written, closed      chan struct{}
}

func newGated(c net.Conn) *gated {
	return &gated{Conn: c, written: make(chan struct{}), closed: make(chan struct{})}
}

func (g *gated) Write(p []byte) (int, error) {
	g.writeOnce.Do(func() { close(g.written) })
	return g.Conn.Write(p)
}

// Read waits for the first write. A close ends the wait with net.ErrClosed
// and never lets the read through: the connection under it may still hold
// what a peer sent.
func (g *gated) Read(p []byte) (int, error) {
	select {
	case <-g.written:
		return g.Conn.Read(p)
	case <-g.closed:
		return 0, net.ErrClosed
	}
}

func (g *gated) Close() error {
	g.closeOnce.Do(func() { close(g.closed) })
	return g.Conn.Close()
}

// body is an answer's body bounded to its route's bound, its call's
// deadline released when it is closed.
type body struct {
	ctx    context.Context
	rc     io.ReadCloser
	left   int64
	cancel context.CancelFunc
	err    error
}

func (b *body) Read(p []byte) (int, error) {
	if b.err != nil {
		return 0, b.err
	}
	if int64(len(p)) > b.left+1 {
		p = p[:b.left+1]
	}
	n, err := b.rc.Read(p)
	if int64(n) > b.left {
		n, b.left, b.err = int(b.left), 0, ErrTooLarge
		b.cancel()
		return n, ErrTooLarge
	}
	b.left -= int64(n)
	if err != nil && !errors.Is(err, io.EOF) {
		b.err = sanitize(b.ctx, err)
		return n, b.err
	}
	return n, err
}

func (b *body) Close() error {
	err := b.rc.Close()
	b.cancel()
	return sanitize(b.ctx, err)
}
