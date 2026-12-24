package egress

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const token = "ya29.test-bearer-token"

// T57: each destination is spoken to in its policy's HTTP version, whatever
// the site offers; a site that cannot speak it gets no byte past the
// handshake.
func TestT57TheTransportSpeaksEachDestinationsVersion(t *testing.T) {
	p := policy(t, true)
	w := newWorld(t, p)
	tr := p.Transport(w.cfg)
	for _, d := range p.Destinations() {
		if d.Protocol != HTTPS {
			continue
		}
		r := d.Routes[len(d.Routes)-1]
		req, _ := http.NewRequestWithContext(context.Background(), r.Method, sample(d, r), nil)
		if _, _, err := roundTrip(tr.Bearer(token), req); err != nil {
			t.Fatalf("%s: %v", d.Host, err)
		}
		got := w.site(d.Host).got()
		want := 2
		if d.Version == HTTP1 {
			want = 1
		}
		if len(got) != 1 || got[0].Proto != want {
			t.Errorf("%s: %+v, want HTTP/%d", d.Host, got, want)
		}
	}

	// A site that offers only the other version: an HTTP/2 destination's
	// is refused at the handshake; an HTTP/1.1 destination never offers h2,
	// so the site speaks HTTP/1.1 or nothing.
	for _, c := range []struct {
		host   string
		protos []string
	}{
		{"gmail.googleapis.com", []string{"http/1.1"}},
		{"graph.microsoft.com", nil},
		{"login.microsoftonline.com", []string{"h2"}},
	} {
		s := w.site(c.host)
		s.lock(func() { s.protos = c.protos })
		before := s.after.Load()
		d := *p.destination(c.host, HTTPS)
		_, _, err := get(t, p.Transport(w.cfg).Bearer(token), sample(d, d.Routes[len(d.Routes)-1]), nil)
		if d.Version == HTTP2 {
			if !errors.Is(err, ErrProtocol) && !errors.Is(err, ErrCall) {
				t.Errorf("%s offering %v: %v", c.host, c.protos, err)
			}
			if n := s.after.Load(); n != before {
				t.Errorf("%s offering %v got %d bytes past the handshake", c.host, c.protos, n-before)
			}
			continue
		}
		if got := s.got(); err != nil || got[len(got)-1].Proto != 1 {
			t.Errorf("%s offering %v: %v %+v", c.host, c.protos, err, got)
		}
	}
}

// T57: a 302 is an error, never followed, through a client too.
func TestT57ARedirectIsAnError(t *testing.T) {
	p := policy(t, false)
	w := newWorld(t, p)
	w.site("gmail.googleapis.com").lock(func() {
		w.site("gmail.googleapis.com").handler = func(rw http.ResponseWriter, _ *http.Request) {
			rw.Header().Set("Location", "https://www.googleapis.com/oauth2/v3/certs")
			rw.WriteHeader(http.StatusFound)
		}
	})
	tr := p.Transport(w.cfg)
	if _, _, err := get(t, tr.Bearer(token), "https://gmail.googleapis.com/gmail/v1/users/me/profile", nil); !errors.Is(err, ErrRedirect) {
		t.Fatalf("a 302: %v", err)
	}
	client := &http.Client{Transport: tr.Bearer(token)}
	if resp, err := client.Get("https://gmail.googleapis.com/gmail/v1/users/me/profile"); err == nil || !errors.Is(err, ErrRedirect) {
		if resp != nil {
			resp.Body.Close()
		}
		t.Fatalf("a 302 through a client: %v", err)
	}
	if got := w.site("www.googleapis.com").got(); len(got) != 0 {
		t.Fatalf("the redirect was followed: %+v", got)
	}
}

// T57: bodies past their route's bound are refused, by their length when
// they announce it and at the first byte past it otherwise; a body of its
// bound exactly is read whole.
func TestT57BodiesPastTheirBoundsAreRefused(t *testing.T) {
	p := policy(t, true)
	w := newWorld(t, p)
	tr := p.Transport(w.cfg)
	size, announce := 0, false
	handler := func(rw http.ResponseWriter, _ *http.Request) {
		if announce {
			rw.Header().Set("Content-Length", strconv.Itoa(size))
		}
		rw.WriteHeader(http.StatusOK)
		chunk := bytes.Repeat([]byte("a"), 32<<10)
		for left := size; left > 0; left -= len(chunk) {
			if left < len(chunk) {
				chunk = chunk[:left]
			}
			if _, err := rw.Write(chunk); err != nil {
				return
			}
		}
	}
	for _, c := range []struct {
		url   string
		bound int
	}{
		{"https://gmail.googleapis.com/gmail/v1/users/me/profile", SmallBody},
		{"https://gmail.googleapis.com/gmail/v1/users/me/history", PageBody},
		{"https://login.microsoftonline.com/common/discovery/v2.0/keys", SmallBody},
		{"https://graph.microsoft.com/v1.0/me/messages/AAMk/$value", GraphMIME},
	} {
		u, _ := url.Parse(c.url)
		w.site(u.Host).lock(func() { w.site(u.Host).handler = handler })
		for _, a := range []bool{true, false} {
			announce = a
			size = c.bound
			b, _, err := get(t, tr.Bearer(token), c.url, nil)
			if err != nil || len(b) != c.bound {
				t.Errorf("%s, %d bytes (announced %v): %d, %v", c.url, c.bound, a, len(b), err)
			}
			size = c.bound + 1
			if a {
				// Announced, it is refused before its body is read.
				req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, c.url, nil)
				if resp, err := tr.Bearer(token).RoundTrip(req); !errors.Is(err, ErrTooLarge) {
					if resp != nil {
						resp.Body.Close()
					}
					t.Errorf("%s, %d bytes announced: %v", c.url, size, err)
				}
			}
			b, _, err = get(t, tr.Bearer(token), c.url, nil)
			if !errors.Is(err, ErrTooLarge) || len(b) > c.bound {
				t.Errorf("%s, %d bytes (announced %v): %d, %v", c.url, size, a, len(b), err)
			}
		}
	}
}

// T57: 30 seconds a call, from the connection to the answer's last byte.
func TestT57EachCallIsBounded(t *testing.T) {
	defer policy(t, false).Transport(Config{}).CloseIdleConnections()
	if CallTimeout != 30*time.Second {
		t.Fatalf("a call is bounded at %v", CallTimeout)
	}
	p := policy(t, true)
	w := newWorld(t, p)
	tr := p.Transport(w.cfg)
	tr.timeout = 300 * time.Millisecond
	release := make(chan struct{})
	defer close(release)
	slowHead := func(http.ResponseWriter, *http.Request) { <-release }
	slowBody := func(rw http.ResponseWriter, _ *http.Request) {
		rw.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(rw, "{")
		rw.(http.Flusher).Flush()
		<-release
	}
	for _, host := range []string{"gmail.googleapis.com", "login.microsoftonline.com"} {
		d := *p.destination(host, HTTPS)
		u := sample(d, d.Routes[len(d.Routes)-1])
		for _, h := range []http.HandlerFunc{slowHead, slowBody} {
			w.site(host).lock(func() { w.site(host).handler = h })
			start := time.Now()
			_, _, err := get(t, tr.Bearer(token), u, nil)
			if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, ErrCall) || time.Since(start) > 3*time.Second {
				t.Errorf("%s: %v after %v", host, err, time.Since(start))
			}
		}
	}
	// A proxy that never answers the CONNECT, and a site that never ends
	// the handshake.
	w.proxy.lock(func() { w.proxy.wait = 2 * time.Second })
	_, _, err := get(t, tr.Bearer(token), "https://www.googleapis.com/oauth2/v3/certs", nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a silent proxy: %v", err)
	}
	w.proxy.lock(func() { w.proxy.wait = 0 })
	w.proxy.lock(func() {
		w.proxy.raw = func(c net.Conn) {
			defer c.Close()
			_, _ = io.Copy(io.Discard, c)
		}
	})
	if _, _, err := get(t, tr, "https://www.googleapis.com/oauth2/v3/certs", nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a site that never ends the handshake: %v", err)
	}
	im := p.IMAP(w.cfg)
	im.timeout = 300 * time.Millisecond
	if _, err := im.Dial(context.Background(), "imap.zoho.com"); !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, ErrCall) {
		t.Errorf("an IMAP site that never ends the handshake: %v", err)
	}
}

// T57: an answer's headers are bounded at 16 KiB, in both versions.
func TestT57HeadersAreBounded(t *testing.T) {
	p := policy(t, true)
	w := newWorld(t, p)
	tr := p.Transport(w.cfg)
	big := func(rw http.ResponseWriter, _ *http.Request) {
		rw.Header().Set("X-Big", strings.Repeat("b", 20<<10))
		rw.WriteHeader(http.StatusOK)
	}
	for _, host := range []string{"gmail.googleapis.com", "login.microsoftonline.com"} {
		w.site(host).lock(func() { w.site(host).handler = big })
		d := *p.destination(host, HTTPS)
		if _, _, err := get(t, tr.Bearer(token), sample(d, d.Routes[len(d.Routes)-1]), nil); err == nil {
			t.Errorf("%s: 20 KiB of headers read", host)
		}
	}
}

// T57: a CONNECT answer over 4 KiB, or one that is not 200, is refused, and
// nothing goes through the tunnel; one of 4 KiB exactly is read.
func TestT57AConnectReplyOver4KiBIsRefused(t *testing.T) {
	p := policy(t, false)
	w := newWorld(t, p)
	imap := p.IMAP(w.cfg)
	answer := func(n int) string {
		head := "HTTP/1.1 200 Connection established\r\nX-Pad: "
		return head + strings.Repeat("p", n-len(head)-4) + "\r\n\r\n"
	}
	for _, c := range []struct {
		reply string
		ok    bool
	}{
		{answer(ConnectReplyMax), true},
		{answer(ConnectReplyMax + 1), false},
		{answer(64 << 10), false},
		{"HTTP/1.1 403 Forbidden\r\n\r\n", false},
		{"HTTP/1.1 2000 OK\r\n\r\n", false},
		{"SSH-2.0-OpenSSH\r\n\r\n", false},
		{"HTTP/1.1 200 OK\r\n", false},
	} {
		w.proxy.lock(func() { w.proxy.reply = func(string) string { return c.reply } })
		s := w.site("www.googleapis.com")
		before := s.after.Load()
		_, _, err := get(t, p.Transport(w.cfg), "https://www.googleapis.com/oauth2/v3/certs", nil)
		if c.ok != (err == nil) || !c.ok && !errors.Is(err, ErrProxy) {
			t.Errorf("a reply of %d bytes: %v", len(c.reply), err)
		}
		if !c.ok && s.after.Load() != before {
			t.Errorf("a reply of %d bytes: the site got bytes", len(c.reply))
		}
		conn, err := imap.Dial(context.Background(), "imap.fastmail.com")
		if c.ok != (err == nil) || !c.ok && !errors.Is(err, ErrProxy) {
			t.Errorf("IMAP, a reply of %d bytes: %v", len(c.reply), err)
		}
		if conn != nil {
			conn.Close()
		}
	}
	// No proxy at all.
	if _, _, err := get(t, p.Transport(Config{}), "https://www.googleapis.com/oauth2/v3/certs", nil); !errors.Is(err, ErrProxy) {
		t.Errorf("no proxy: %v", err)
	}
	failing := Config{Dial: func(context.Context) (net.Conn, error) { return nil, errors.New("no vsock") }}
	if _, _, err := get(t, p.Transport(failing), "https://www.googleapis.com/oauth2/v3/certs", nil); !errors.Is(err, ErrCall) {
		t.Errorf("a proxy that cannot be reached: %v", err)
	}
	if _, err := p.IMAP(failing).Dial(context.Background(), "imap.aol.com"); !errors.Is(err, ErrCall) {
		t.Errorf("IMAP, a proxy that cannot be reached: %v", err)
	}
}

// T57: nothing is sent before the TLS handshake ends: nothing after the
// CONNECT until the proxy answers it, and to a site that never finishes
// its handshake, nothing but the handshake's own records.
func TestT57NothingIsSentBeforeTheHandshakeEnds(t *testing.T) {
	p := policy(t, true)
	w := newWorld(t, p)
	w.proxy.lock(func() { w.proxy.wait = 200 * time.Millisecond })
	tr := p.Transport(w.cfg)
	if _, _, err := get(t, tr.Bearer(token), "https://gmail.googleapis.com/gmail/v1/users/me/profile", nil); err != nil {
		t.Fatal(err)
	}
	if conn, err := p.IMAP(w.cfg).Dial(context.Background(), "imap.zoho.eu"); err != nil {
		t.Fatal(err)
	} else {
		conn.Close()
	}
	var early bool
	w.proxy.lock(func() { early = w.proxy.early })
	if early {
		t.Fatal("bytes were sent before the proxy answered the CONNECT")
	}

	// A site that reads and never answers: what it got is records of the
	// handshake (22) and nothing else, never application data (23).
	var mu sync.Mutex
	var got []byte
	reader := newProxy(t, func(string) *site { return nil })
	reader.lock(func() {
		reader.raw = func(c net.Conn) {
			defer c.Close()
			b := make([]byte, 4096)
			for {
				n, err := c.Read(b)
				mu.Lock()
				got = append(got, b[:n]...)
				mu.Unlock()
				if err != nil {
					return
				}
			}
		}
	})
	cfg := Config{Dial: reader.dial, Roots: w.ca.pool}
	tr2 := p.Transport(cfg)
	tr2.timeout = 300 * time.Millisecond
	for _, u := range []string{"https://gmail.googleapis.com/gmail/v1/users/me/profile", "https://login.microsoftonline.com/common/discovery/v2.0/keys"} {
		if _, _, err := get(t, tr2.Bearer(token), u, nil); err == nil {
			t.Fatal("a site that never answered answered")
		}
	}
	im := p.IMAP(cfg)
	im.timeout = 300 * time.Millisecond
	if _, err := im.Dial(context.Background(), "imap.gmx.net"); err == nil {
		t.Fatal("an IMAP site that never answered answered")
	}
	time.Sleep(100 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if len(got) == 0 {
		t.Fatal("the sites got nothing")
	}
	for rest := got; len(rest) > 0; {
		if len(rest) < 5 {
			t.Fatalf("a truncated record: %x", rest)
		}
		if rest[0] != 22 && rest[0] != 21 {
			t.Fatalf("a record of type %d before the handshake ended", rest[0])
		}
		n := int(rest[3])<<8 | int(rest[4])
		if len(rest) < 5+n {
			break
		}
		rest = rest[5+n:]
	}
	if bytes.Contains(got, []byte(token)) || bytes.Contains(got, []byte("gmail/v1")) {
		t.Fatal("the request left before the handshake ended")
	}
}

// T75: through a permissive proxy, a request off host, port, path or method,
// and a Graph continuation pointing elsewhere, are refused before
// connecting and before a header is attached: the proxy sees nothing.
func TestT75RequestsOffThePolicyAreRefusedBeforeConnecting(t *testing.T) {
	p := policy(t, true)
	w := newWorld(t, p)
	tr := p.Transport(w.cfg)
	for _, c := range []struct{ method, url, kind string }{
		{"GET", "https://example.com/gmail/v1/users/me/profile", "host"},
		{"GET", "https://accounts.google.com/o/oauth2/v2/auth", "host"},
		{"GET", "https://gmail.googleapis.com.example.com/gmail/v1/users/me/profile", "host"},
		{"GET", "https://GMAIL.googleapis.com/gmail/v1/users/me/profile", "host"},
		{"GET", "https://imap.mail.yahoo.com/", "host"},
		{"GET", "https://127.0.0.1/gmail/v1/users/me/profile", "host"},
		{"GET", "https://gmail.googleapis.com:8443/gmail/v1/users/me/profile", "port"},
		{"GET", "https://gmail.googleapis.com:443/gmail/v1/users/me/profile", "port"},
		{"GET", "http://gmail.googleapis.com/gmail/v1/users/me/profile", "scheme"},
		{"GET", "https://gmail.googleapis.com/gmail/v1/users/other@example.com/profile", "path"},
		{"GET", "https://gmail.googleapis.com/gmail/v1/users/me/messages/a/attachments/b", "path"},
		{"GET", "https://gmail.googleapis.com/gmail/v1/users/me/labels", "path"},
		{"GET", "https://gmail.googleapis.com/gmail/v1/users/me/profile/", "path"},
		{"GET", "https://gmail.googleapis.com/", "path"},
		{"GET", "https://graph.microsoft.com/v1.0/users/someone/messages/AAMk", "path"},
		{"GET", "https://graph.microsoft.com/beta/me/messages/AAMk", "path"},
		{"POST", "https://gmail.googleapis.com/gmail/v1/users/me/profile", "method"},
		{"DELETE", "https://gmail.googleapis.com/gmail/v1/users/me/messages/a", "method"},
		{"POST", "https://gmail.googleapis.com/gmail/v1/users/me/messages/a", "method"},
		{"GET", "https://oauth2.googleapis.com/token", "method"},
		{"PATCH", "https://graph.microsoft.com/v1.0/me/messages/AAMk", "method"},
		{"get", "https://gmail.googleapis.com/gmail/v1/users/me/profile", "method"},
		{"GET", "https://gmail.googleapis.com/gmail/v1/users/me/profile#x", "url"},
		{"GET", "https://gmail.googleapis.com/gmail/v1/users/me/profile?", "url"},
		// A Graph continuation pointing elsewhere, followed as it is.
		{"GET", "https://graph.microsoft.com/v1.0/users/x/mailFolders/AAMk/messages/delta?$skiptoken=a", "path"},
		{"GET", "https://example.com/v1.0/me/mailFolders/AAMk/messages/delta?$skiptoken=a", "host"},
	} {
		req, err := http.NewRequestWithContext(context.Background(), c.method, c.url, nil)
		if err != nil {
			t.Fatal(err)
		}
		_, _, err = roundTrip(tr.Bearer(token), req)
		if !isRefused(err) || !strings.Contains(err.Error(), "egress: "+c.kind) {
			t.Errorf("%s %s: %v, want %s", c.method, c.url, err, c.kind)
		}
		_, _, err = roundTrip(tr, req)
		if !isRefused(err) {
			t.Errorf("%s %s without a credential: %v", c.method, c.url, err)
		}
	}
	if _, err := p.Continuation("https://example.com/v1.0/me/mailFolders('AAMk')/messages/delta?$skiptoken=a", Cursor{Listing: MessagesDelta, Folder: "AAMk"}); !errors.Is(err, ErrContinuation) {
		t.Errorf("a continuation elsewhere: %v", err)
	}
	if n, connects := w.proxy.seen(); n != 0 {
		t.Fatalf("the proxy saw %d connections: %v", n, connects)
	}
	for _, s := range w.sites {
		if len(s.got()) != 0 {
			t.Fatal("a site got a request")
		}
	}
	logs := w.logString()
	if strings.Count(logs, "msg=egress_refused") != 2*26 {
		t.Errorf("the refusals logged:\n%s", logs)
	}
	for _, never := range []string{"example.com", "gmail", "googleapis", token, "users", "/"} {
		if strings.Contains(logs, never) {
			t.Errorf("the log holds %q:\n%s", never, logs)
		}
	}
}

// T75, the other side: a request the policy allows reaches its site with
// the credential attached after the check, `Accept-Encoding: identity`,
// the caller's allowed headers and its body.
func TestT75AnAllowedRequestReachesItsSite(t *testing.T) {
	p := policy(t, true)
	w := newWorld(t, p)
	tr := p.Transport(w.cfg)
	_, resp, err := get(t, tr.Bearer(token), "https://graph.microsoft.com/v1.0/me/mailFolders('AAMk')/messages/delta?$select=id,receivedDateTime", http.Header{
		"Prefer": {`IdType="ImmutableId"`, "odata.maxpagesize=100"}, "accept": {"application/json"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Request.Header.Get("Authorization") != "" || resp.Request.URL.Host != "graph.microsoft.com" {
		t.Error("the answer's request is not the caller's")
	}
	got := w.site("graph.microsoft.com").got()
	if len(got) != 1 {
		t.Fatalf("%+v", got)
	}
	g := got[0]
	if g.URI != "/v1.0/me/mailFolders('AAMk')/messages/delta?$select=id,receivedDateTime" || g.Header.Get("Authorization") != "Bearer "+token ||
		g.Header.Get("Accept-Encoding") != "identity" || len(g.Header.Values("Prefer")) != 2 || g.Header.Get("Accept") != "application/json" {
		t.Errorf("the site got %+v", g)
	}

	form := url.Values{"grant_type": {"refresh_token"}, "client_secret": {"s"}}.Encode()
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, "https://login.microsoftonline.com/9188040d-6c67-4c5b-b112-36a304b66dad/oauth2/v2.0/token", strings.NewReader(form))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	var body []byte
	w.site("login.microsoftonline.com").lock(func() {
		w.site("login.microsoftonline.com").handler = func(rw http.ResponseWriter, r *http.Request) {
			body, _ = io.ReadAll(r.Body)
			rw.Header().Set("Set-Cookie", "esctx=1")
			_, _ = io.WriteString(rw, `{"access_token":"x"}`)
		}
	})
	b, resp, err := roundTrip(tr, req)
	if err != nil || string(b) != `{"access_token":"x"}` || string(body) != form || resp.Header.Get("Set-Cookie") != "" {
		t.Errorf("the token's exchange: %q %q %v", b, body, err)
	}
	if h := w.site("login.microsoftonline.com").got()[0].Header; h.Get("Authorization") != "" || h.Get("Content-Type") != "application/x-www-form-urlencoded" {
		t.Errorf("the token's exchange carried %v", h)
	}
}

// A request that carries what only the transport may set, a body where none
// is sent, or an empty credential is refused before connecting.
func TestTheCallerSetsNoCredentialOrHeaderOfItsOwn(t *testing.T) {
	p := policy(t, true)
	w := newWorld(t, p)
	tr := p.Transport(w.cfg)
	const profile = "https://gmail.googleapis.com/gmail/v1/users/me/profile"
	for _, c := range []struct {
		name string
		edit func(*http.Request)
	}{
		{"Authorization", func(r *http.Request) { r.Header.Set("Authorization", "Bearer x") }},
		{"authorization", func(r *http.Request) { r.Header["authorization"] = []string{"Bearer x"} }},
		{"Proxy-Authorization", func(r *http.Request) { r.Header.Set("Proxy-Authorization", "Basic x") }},
		{"Cookie", func(r *http.Request) { r.Header.Set("Cookie", "a=b") }},
		{"Host header", func(r *http.Request) { r.Header.Set("Host", "example.com") }},
		{"Accept-Encoding", func(r *http.Request) { r.Header.Set("Accept-Encoding", "gzip") }},
		{"Connection", func(r *http.Request) { r.Header.Set("Connection", "close") }},
		{"X-Other", func(r *http.Request) { r.Header.Set("X-Forwarded-For", "1.2.3.4") }},
		{"Host", func(r *http.Request) { r.Host = "example.com" }},
		{"Host with port", func(r *http.Request) { r.Host = "gmail.googleapis.com:443" }},
		{"userinfo", func(r *http.Request) { r.URL.User = url.UserPassword("a", "b") }},
		{"trailer", func(r *http.Request) { r.Trailer = http.Header{"X": nil} }},
		{"transfer encoding", func(r *http.Request) { r.TransferEncoding = []string{"chunked"} }},
		{"close", func(r *http.Request) { r.Close = true }},
		{"body on GET", func(r *http.Request) { r.Body = io.NopCloser(strings.NewReader("x")) }},
		{"length on GET", func(r *http.Request) { r.ContentLength = 1 }},
		{"opaque", func(r *http.Request) { r.URL.Opaque = "//gmail.googleapis.com/gmail/v1/users/me/profile" }},
		{"query with a space", func(r *http.Request) { r.URL.RawQuery = "a=b c" }},
		{"query with a line", func(r *http.Request) { r.URL.RawQuery = "a=b\r\nX: y" }},
		{"no URL", func(r *http.Request) { r.URL = nil }},
	} {
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, profile, nil)
		c.edit(req)
		if _, _, err := roundTrip(tr.Bearer(token), req); !isRefused(err) {
			t.Errorf("%s: %v", c.name, err)
		}
	}
	if _, err := tr.RoundTrip(nil); !isRefused(err) {
		t.Errorf("no request: %v", err)
	}
	if _, _, err := get(t, tr.Bearer(""), profile, nil); !isRefused(err) {
		t.Errorf("an empty credential: %v", err)
	}
	if n, _ := w.proxy.seen(); n != 0 {
		t.Fatalf("the proxy saw %d connections", n)
	}
	// The same request, untouched, is sent.
	if _, _, err := get(t, tr.Bearer(token), profile, nil); err != nil {
		t.Fatal(err)
	}
}

// An answer in an encoding that was not asked is refused.
func TestAnEncodedAnswerIsRefused(t *testing.T) {
	p := policy(t, false)
	w := newWorld(t, p)
	w.site("gmail.googleapis.com").lock(func() {
		w.site("gmail.googleapis.com").handler = func(rw http.ResponseWriter, _ *http.Request) {
			rw.Header().Set("Content-Encoding", "gzip")
			_, _ = io.WriteString(rw, "x")
		}
	})
	if _, _, err := get(t, p.Transport(w.cfg).Bearer(token), "https://gmail.googleapis.com/gmail/v1/users/me/profile", nil); !errors.Is(err, ErrEncoding) {
		t.Fatalf("a gzip answer: %v", err)
	}
}

// T151: for each HTTPS destination, in HTTP/1.1 and in HTTP/2, the request's
// `Host` or `:authority`, its SNI, its CONNECT's authority and its pool are
// the checked origin; a connection is never reused for another origin; the
// Microsoft paths on one host share one origin and nothing else.
func TestT151OneOriginPerRequest(t *testing.T) {
	for _, v := range []Version{HTTP1, HTTP2} {
		p := policy(t, true)
		for i := range p.dests {
			if p.dests[i].Protocol == HTTPS {
				p.dests[i].Version = v
			}
		}
		w := newWorld(t, p)
		tr := p.Transport(w.cfg)
		var want []string
		for _, d := range p.Destinations() {
			if d.Protocol != HTTPS {
				continue
			}
			for _, r := range d.Routes {
				req, _ := http.NewRequestWithContext(context.Background(), r.Method, sample(d, r), nil)
				if _, _, err := roundTrip(tr.Bearer(token), req); err != nil {
					t.Fatalf("%s %s: %v", v, sample(d, r), err)
				}
				if v == HTTP1 || len(want) == 0 || want[len(want)-1] != d.Host+":443" {
					want = append(want, d.Host+":443")
				}
			}
			s := w.site(d.Host)
			for _, g := range s.got() {
				if g.Host != d.Host || g.Proto != map[Version]int{HTTP1: 1, HTTP2: 2}[v] {
					t.Errorf("%s: %s got Host %q over HTTP/%d", v, d.Host, g.Host, g.Proto)
				}
			}
			for _, sni := range s.sni {
				if sni != d.Host {
					t.Errorf("%s: %s got SNI %q", v, d.Host, sni)
				}
			}
		}
		if _, connects := w.proxy.seen(); strings.Join(connects, " ") != strings.Join(want, " ") {
			t.Errorf("%s: the CONNECTs were\n%v\nwant\n%v", v, connects, want)
		}
		// A pool given another origin's request dials nothing.
		before, _ := w.proxy.seen()
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://www.googleapis.com/oauth2/v3/certs", nil)
		if _, err := tr.origins["gmail.googleapis.com"].RoundTrip(req); !isRefused(err) {
			t.Errorf("%s: gmail's pool sent www's request: %v", v, err)
		}
		plain, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://gmail.googleapis.com/gmail/v1/users/me/profile", nil)
		if _, err := tr.origins["gmail.googleapis.com"].RoundTrip(plain); !isRefused(err) {
			t.Errorf("%s: a pool sent a request in clear: %v", v, err)
		}
		if after, _ := w.proxy.seen(); after != before {
			t.Errorf("%s: the proxy saw %d connections more", v, after-before)
		}
	}
}

// T151, the paths: `%2F` and `%2E` in a path are refused before connecting,
// and the Microsoft token's two forms share their host's one origin.
func TestT151EncodedSlashesAndDotsAreRefused(t *testing.T) {
	p := policy(t, true)
	w := newWorld(t, p)
	tr := p.Transport(w.cfg)
	for _, u := range []string{
		"https://gmail.googleapis.com/gmail/v1/users/me/messages/a%2Fb",
		"https://gmail.googleapis.com/gmail/v1/users/me/messages/%2E%2E",
		"https://gmail.googleapis.com/gmail/v1/users/me/messages/%2e",
		"https://gmail.googleapis.com/gmail/v1/users/me%2Fmessages",
		"https://gmail.googleapis.com/gmail/v1/users/me/messages/..",
		"https://graph.microsoft.com/v1.0/me/messages/AAMk%2F..%2F..%2Fusers%2Fx/$value",
		"https://graph.microsoft.com/v1.0/me/mailFolders/%2E%2E/childFolders",
	} {
		if _, _, err := get(t, tr.Bearer(token), u, nil); !isRefused(err) {
			t.Errorf("%s: %v", u, err)
		}
	}
	if n, _ := w.proxy.seen(); n != 0 {
		t.Fatalf("the proxy saw %d connections", n)
	}
	for _, u := range []string{
		"https://login.microsoftonline.com/common/oauth2/v2.0/token",
		"https://login.microsoftonline.com/9188040d-6c67-4c5b-b112-36a304b66dad/oauth2/v2.0/token",
	} {
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, u, strings.NewReader("a=b"))
		if _, _, err := roundTrip(tr, req); err != nil {
			t.Fatal(err)
		}
	}
	if _, connects := w.proxy.seen(); strings.Join(connects, " ") != "login.microsoftonline.com:443 login.microsoftonline.com:443" {
		t.Errorf("the token's two forms reached %v", connects)
	}
}

// T199: with Outlook off the policy has no Microsoft row, and the transport,
// the continuations and the IMAP dialer refuse Microsoft's hosts before
// anything is connected (`egress_refused`).
func TestT199OutlookOffReachesNoMicrosoftHost(t *testing.T) {
	p := policy(t, false)
	for _, d := range p.Destinations() {
		if d.Host == "login.microsoftonline.com" || d.Host == "graph.microsoft.com" || strings.Contains(d.Host, "microsoft") {
			t.Fatalf("a Microsoft row while Outlook is off: %+v", d)
		}
	}
	w := newWorld(t, policy(t, true))
	tr := p.Transport(w.cfg)
	for _, d := range wantMicrosoft() {
		for _, r := range d.Routes {
			req, _ := http.NewRequestWithContext(context.Background(), r.Method, sample(d, r), nil)
			if _, _, err := roundTrip(tr.Bearer(token), req); !isRefused(err) || !strings.Contains(err.Error(), "egress: host") {
				t.Errorf("%s %s: %v", r.Method, sample(d, r), err)
			}
		}
		if _, err := p.IMAP(w.cfg).Dial(context.Background(), d.Host); !isRefused(err) {
			t.Errorf("IMAP to %s: %v", d.Host, err)
		}
	}
	if _, err := p.Continuation("https://graph.microsoft.com/v1.0/me/mailFolders('AAMk')/messages/delta?$deltatoken=a", Cursor{Listing: MessagesDelta, Folder: "AAMk"}); !errors.Is(err, ErrContinuation) {
		t.Errorf("a continuation while Outlook is off: %v", err)
	}
	if n, connects := w.proxy.seen(); n != 0 {
		t.Fatalf("the proxy saw %v", connects)
	}
	if !strings.Contains(w.logString(), "msg=egress_refused") {
		t.Fatalf("no refusal logged:\n%s", w.logString())
	}
}

// Go's HTTP/1.1 transport logs through the process's logger what a peer
// sends on a connection with no request waiting (ADR 0030, finding 12):
// an HTTP/1.1 destination's peer that sends before the request, and after
// its answer, gets nothing of it into the log.
func TestHTTP1LogsNothingAPeerSends(t *testing.T) {
	var logged bytes.Buffer
	log.SetOutput(&lockedWriter{w: &logged})
	defer log.SetOutput(nil)
	defer log.SetOutput(io.Discard)

	p := policy(t, true)
	w := newWorld(t, p)
	const secret = "unsolicited-peer-bytes"
	s := w.site("login.microsoftonline.com")
	s.lock(func() {
		s.raw = func(c net.Conn) {
			defer c.Close()
			_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\n{}"+secret+"\r\n\r\n")
			_ = c.SetReadDeadline(time.Now().Add(time.Second))
			_, _ = c.Read(make([]byte, 4096))
			time.Sleep(50 * time.Millisecond)
			_, _ = io.WriteString(c, secret)
			time.Sleep(200 * time.Millisecond)
		}
	})
	tr := p.Transport(w.cfg)
	for range 3 {
		_, _, _ = get(t, tr, "https://login.microsoftonline.com/common/discovery/v2.0/keys", nil)
		time.Sleep(300 * time.Millisecond)
	}
	// A malformed answer is an error that quotes none of it.
	s.lock(func() {
		s.raw = func(c net.Conn) {
			defer c.Close()
			_, _ = c.Read(make([]byte, 4096))
			_, _ = io.WriteString(c, "HTTP/1.1 2x0 "+secret+"\r\n\r\n")
		}
	})
	_, _, err := get(t, tr, "https://login.microsoftonline.com/common/discovery/v2.0/keys", nil)
	if !errors.Is(err, ErrCall) || strings.Contains(err.Error(), secret) {
		t.Errorf("a malformed answer: %v", err)
	}
	if strings.Contains(logged.String(), secret) {
		t.Fatalf("the process's log holds a peer's bytes:\n%s", logged.String())
	}
}

// An HTTP/1.1 connection reads nothing before its request is written, so a
// peer's bytes sent first are never read with no request waiting, and its
// reads end when it is closed.
func TestAnHTTP1ConnectionReadsOnlyOnceItsRequestIsWritten(t *testing.T) {
	for _, closeFirst := range []bool{false, true} {
		ours, peer := net.Pipe()
		g := newGated(ours)
		go func() { _, _ = io.WriteString(peer, "HTTP/1.1 200 OK\r\n") }()
		read := make(chan error, 1)
		go func() {
			_, err := g.Read(make([]byte, 64))
			read <- err
		}()
		select {
		case err := <-read:
			t.Fatalf("read before the request was written: %v", err)
		case <-time.After(100 * time.Millisecond):
		}
		if closeFirst {
			_ = g.Close()
			if err := <-read; err == nil {
				t.Fatal("a read after the close succeeded")
			}
			peer.Close()
			continue
		}
		go func() { _, _ = io.Copy(io.Discard, peer) }()
		if _, err := io.WriteString(g, "GET / HTTP/1.1\r\n\r\n"); err != nil {
			t.Fatal(err)
		}
		if err := <-read; err != nil {
			t.Fatalf("the read once the request was written: %v", err)
		}
		g.Close()
		peer.Close()
	}
}

// slowClose is a connection with a peer's bytes to read whose Close waits
// until the test lets it end.
type slowClose struct {
	net.Conn
	closing, end chan struct{}
}

func (c slowClose) Read(p []byte) (int, error) { return copy(p, "HTTP/1.1 200 OK"), nil }

func (c slowClose) Close() error {
	close(c.closing)
	<-c.end
	return nil
}

// A read that waits for the request ends with the close itself, not with
// what a peer sent first, even while the connection under it still closes.
func TestAReadThatNeverHadARequestEndsWithTheClose(t *testing.T) {
	c := slowClose{closing: make(chan struct{}), end: make(chan struct{})}
	g := newGated(c)
	read := make(chan error, 1)
	go func() {
		n, err := g.Read(make([]byte, 64))
		if n != 0 {
			err = nil
		}
		read <- err
	}()
	closed := make(chan struct{})
	go func() { _ = g.Close(); close(closed) }()
	<-c.closing
	if err := <-read; !errors.Is(err, net.ErrClosed) {
		t.Errorf("a read while the connection closes, no request written: %v", err)
	}
	close(c.end)
	<-closed
}

// Each HTTP/1.1 destination's connection is gated; an HTTP/2 one is the TLS
// connection itself, which Go's HTTP/2 transport needs.
func TestEachHTTP1ConnectionIsGated(t *testing.T) {
	p := policy(t, true)
	w := newWorld(t, p)
	tr := p.Transport(w.cfg)
	for host, gatedWant := range map[string]bool{"login.microsoftonline.com": true, "graph.microsoft.com": false} {
		c, err := tr.origins[host].DialTLSContext(context.Background(), "tcp", host+":443")
		if err != nil {
			t.Fatal(err)
		}
		if _, gatedGot := c.(*gated); gatedGot != gatedWant {
			t.Errorf("%s: gated %v, want %v", host, gatedGot, gatedWant)
		}
		c.Close()
	}
}
