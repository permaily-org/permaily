// Package egress is the provider egress of ADR 0042 ("Egress"): the policy
// compiled into the image that says where the enclave may reach a mail
// provider (Policy), the HTTP transport that checks every request against it
// before connecting and before a credential is attached (Transport), and the
// IMAP dialer that connects only to a listed host on 993 (IMAPDialer). Both
// tunnel through the host's allowlisted CONNECT proxy and do TLS inside the
// enclave, the policy's host as SNI and as the name verified against the
// image's roots, so the untrusted host can deny service or route elsewhere,
// and what it routes to cannot prove the name. It holds no rule about mail
// and imports nothing of the service.
package egress

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

// Protocol is what a destination speaks.
type Protocol string

const (
	// HTTPS is HTTP over TLS on 443, checked request by request.
	HTTPS Protocol = "https"
	// IMAP is IMAP over implicit TLS on 993.
	IMAP Protocol = "imap"
)

// Version is the HTTP version a destination is spoken to in, its ALPN
// identifier; it is compiled per destination from the spike's item 8.
type Version string

const (
	// HTTP2 is HTTP/2, ALPN h2 and nothing else: a peer that negotiates
	// anything else is refused at the handshake.
	HTTP2 Version = "h2"
	// HTTP1 is HTTP/1.1, ALPN http/1.1 offered, one request a connection.
	HTTP1 Version = "http/1.1"
)

// The ports of the two protocols.
const (
	HTTPSPort = 443
	IMAPPort  = 993
)

// The bounds of an answer's body (ADR 0042, "Egress"): a page of a listing
// (Gmail's history and messages, Graph's folders and delta), a Gmail message
// in raw form as base64url inside its JSON, and a Graph message's MIME,
// whose last byte lets its reader tell a message over 25 MiB from one of
// 25 MiB. SmallBody bounds every answer the record gives no bound: a
// token, a key set, a profile, one folder, a message's metadata. ErrorBody
// bounds what is read of an answer that is not a success, whatever its
// route: it is read for its error code alone, so its status and headers
// are the answer whatever its body announces or holds.
const (
	PageBody     = 4 << 20
	GmailRawBody = 34 << 20
	GraphMIME    = 25<<20 + 1
	SmallBody    = 64 << 10
	ErrorBody    = 64 << 10
)

// Route is one method and path template of a destination. A template's
// segment may hold one placeholder, `{id}` or `{tenant}`, with a literal
// before and after it; `{id}` is one percent-encoded path segment, and
// `{tenant}` a tenant's identifier, a lower-case GUID.
type Route struct {
	Method string `json:"method"`
	Path   string `json:"path"`
	// MaxBody bounds the answer's body, in bytes.
	MaxBody int64 `json:"-"`
}

// Destination is one row of the policy.
type Destination struct {
	Host     string   `json:"host"`
	Port     int      `json:"port"`
	Protocol Protocol `json:"protocol"`
	// Version is the HTTP version of an HTTPS destination; empty for IMAP.
	Version Version `json:"version,omitempty"`
	// Routes are an HTTPS destination's methods and paths; none for IMAP.
	Routes []Route `json:"routes,omitempty"`
}

// Policy is the provider egress's table (ADR 0042, "Egress"), fixed when it
// is made. The zero Policy allows nothing.
type Policy struct {
	dests []Destination
}

// google is Google's rows: its tokens, its ID tokens' keys, and the Gmail
// API. Each negotiated h2 in the spike's item 8 (2026-12-24).
func google() []Destination {
	return []Destination{
		{Host: "oauth2.googleapis.com", Port: HTTPSPort, Protocol: HTTPS, Version: HTTP2, Routes: []Route{
			{Method: "POST", Path: "/token", MaxBody: SmallBody},
		}},
		{Host: "www.googleapis.com", Port: HTTPSPort, Protocol: HTTPS, Version: HTTP2, Routes: []Route{
			{Method: "GET", Path: "/oauth2/v3/certs", MaxBody: SmallBody},
		}},
		{Host: "gmail.googleapis.com", Port: HTTPSPort, Protocol: HTTPS, Version: HTTP2, Routes: []Route{
			{Method: "GET", Path: "/gmail/v1/users/me/profile", MaxBody: SmallBody},
			{Method: "GET", Path: "/gmail/v1/users/me/history", MaxBody: PageBody},
			{Method: "GET", Path: "/gmail/v1/users/me/messages", MaxBody: PageBody},
			{Method: "GET", Path: "/gmail/v1/users/me/messages/{id}", MaxBody: GmailRawBody},
		}},
	}
}

// microsoft is Microsoft's rows, compiled only while Outlook is open
// (decision 18): its tokens and keys, `{tenant}` only the record's `tid`
// (G17), and Microsoft Graph, `{id}` of `mailFolders/{id}` possibly a
// well-known name, and the delta's second form the one Graph's own
// continuations use (G6). Their versions are the spike's item 8 run without
// credentials (2026-12-24: login.microsoftonline.com negotiated no ALPN,
// graph.microsoft.com h2); Outlook's real checks set them before its
// release (T201).
func microsoft() []Destination {
	return []Destination{
		{Host: "login.microsoftonline.com", Port: HTTPSPort, Protocol: HTTPS, Version: HTTP1, Routes: []Route{
			{Method: "POST", Path: "/common/oauth2/v2.0/token", MaxBody: SmallBody},
			{Method: "POST", Path: "/{tenant}/oauth2/v2.0/token", MaxBody: SmallBody},
			{Method: "GET", Path: "/common/discovery/v2.0/keys", MaxBody: SmallBody},
		}},
		{Host: "graph.microsoft.com", Port: HTTPSPort, Protocol: HTTPS, Version: HTTP2, Routes: []Route{
			{Method: "GET", Path: "/v1.0/me/mailFolders", MaxBody: PageBody},
			{Method: "GET", Path: "/v1.0/me/mailFolders/{id}", MaxBody: SmallBody},
			{Method: "GET", Path: "/v1.0/me/mailFolders/{id}/childFolders", MaxBody: PageBody},
			{Method: "GET", Path: "/v1.0/me/mailFolders/{id}/messages/delta", MaxBody: PageBody},
			{Method: "GET", Path: "/v1.0/me/mailFolders('{id}')/messages/delta", MaxBody: PageBody},
			{Method: "GET", Path: "/v1.0/me/messages/{id}", MaxBody: SmallBody},
			{Method: "GET", Path: "/v1.0/me/messages/{id}/$value", MaxBody: GraphMIME},
		}},
	}
}

// ErrPolicy is a policy that cannot be made: an IMAP host that is not a
// lower-case DNS name, listed twice, or the host of another row.
var ErrPolicy = errors.New("egress: invalid policy")

// New makes the policy of an image: Google's rows, each of imapHosts on
// 993 (the closed list, internal/providers/imap's, which this package does
// not import), and Microsoft's rows only when outlookOpen (the compiled
// `providers.outlook_open`, decision 18). It refuses an IMAP host that is not
// a lower-case DNS name of two labels or more, or that is listed twice.
func New(imapHosts []string, outlookOpen bool) (*Policy, error) {
	dests := google()
	if outlookOpen {
		dests = append(dests, microsoft()...)
	}
	for _, h := range imapHosts {
		if !hostName(h) {
			return nil, fmt.Errorf("%w: an IMAP host is not a DNS name", ErrPolicy)
		}
		if slices.ContainsFunc(dests, func(d Destination) bool { return d.Host == h }) {
			return nil, fmt.Errorf("%w: an IMAP host is listed twice", ErrPolicy)
		}
		dests = append(dests, Destination{Host: h, Port: IMAPPort, Protocol: IMAP})
	}
	slices.SortFunc(dests, func(a, b Destination) int { return strings.Compare(a.Host, b.Host) })
	return &Policy{dests: dests}, nil
}

// Destinations is the table, sorted by host, as /status publishes it; the
// caller may change what it gets.
func (p *Policy) Destinations() []Destination {
	if p == nil {
		return nil
	}
	out := make([]Destination, len(p.dests))
	for i, d := range p.dests {
		d.Routes = slices.Clone(d.Routes)
		out[i] = d
	}
	return out
}

// HostPorts is every destination as `host:port`, sorted: what the host's
// allowlist must hold for the providers (T45).
func (p *Policy) HostPorts() []string {
	var out []string
	for _, d := range p.Destinations() {
		out = append(out, fmt.Sprintf("%s:%d", d.Host, d.Port))
	}
	slices.Sort(out)
	return out
}

// destination is the row of host for protocol, or nil.
func (p *Policy) destination(host string, proto Protocol) *Destination {
	if p == nil {
		return nil
	}
	for i := range p.dests {
		if p.dests[i].Host == host && p.dests[i].Protocol == proto {
			return &p.dests[i]
		}
	}
	return nil
}

// hostName is a lower-case DNS name of two labels or more, each of letters,
// digits and inner hyphens, the last not all digits: never an IP literal, a
// port, a trailing dot or an upper-case letter.
func hostName(h string) bool {
	if len(h) > 253 {
		return false
	}
	labels := strings.Split(h, ".")
	if len(labels) < 2 {
		return false
	}
	for _, l := range labels {
		if l == "" || len(l) > 63 || l[0] == '-' || l[len(l)-1] == '-' {
			return false
		}
		for i := 0; i < len(l); i++ {
			c := l[i]
			if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
				return false
			}
		}
	}
	last := labels[len(labels)-1]
	return strings.ContainsFunc(last, func(r rune) bool { return r < '0' || r > '9' })
}

// match is the route of d that method and escapedPath fit, or nil.
func (d *Destination) match(method, escapedPath string) *Route {
	for i := range d.Routes {
		r := &d.Routes[i]
		if r.Method == method && pathFits(r.Path, escapedPath) {
			return r
		}
	}
	return nil
}

// pathFits says whether an escaped path fits a template: the same number of
// segments, each literal equal, each placeholder's value valid on its own.
func pathFits(template, escaped string) bool {
	if !strings.HasPrefix(escaped, "/") {
		return false
	}
	want := strings.Split(template, "/")
	got := strings.Split(escaped, "/")
	if len(want) != len(got) {
		return false
	}
	for i := range want {
		open := strings.IndexByte(want[i], '{')
		if open < 0 {
			if want[i] != got[i] {
				return false
			}
			continue
		}
		end := strings.IndexByte(want[i], '}')
		prefix, name, suffix := want[i][:open], want[i][open+1:end], want[i][end+1:]
		if len(got[i]) < len(prefix)+len(suffix) || !strings.HasPrefix(got[i], prefix) || !strings.HasSuffix(got[i], suffix) {
			return false
		}
		value := got[i][len(prefix) : len(got[i])-len(suffix)]
		if name == "tenant" && !tenant(value) || name == "id" && !idValue(value) {
			return false
		}
	}
	return true
}

// idValue is one escaped path segment's value: letters, digits, `-`, `_`,
// `~`, `=`, `.`, and percent-escapes of anything but a slash, a dot or a
// backslash; never empty, `.` or `..`.
func idValue(v string) bool {
	if v == "" || v == "." || v == ".." {
		return false
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', strings.IndexByte("-_~=.", c) >= 0:
		case c == '%':
			if i+2 >= len(v) || !hex(v[i+1]) || !hex(v[i+2]) {
				return false
			}
			switch strings.ToUpper(v[i+1 : i+3]) {
			case "2F", "2E", "5C":
				return false
			}
			i += 2
		default:
			return false
		}
	}
	return true
}

func hex(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

// tenant is a lower-case GUID, the form of a Microsoft tenant's `tid`.
func tenant(v string) bool {
	if len(v) != 36 {
		return false
	}
	for i := 0; i < len(v); i++ {
		switch i {
		case 8, 13, 18, 23:
			if v[i] != '-' {
				return false
			}
		default:
			if (v[i] < '0' || v[i] > '9') && (v[i] < 'a' || v[i] > 'f') {
				return false
			}
		}
	}
	return true
}
