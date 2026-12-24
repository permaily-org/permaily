package egress

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"
)

// T124: through a permissive proxy, each HTTPS destination and each IMAP
// host answered by a site with a valid certificate for another name, by
// one with the right name from roots the image does not hold, and by the
// right one: only the right one gets a byte after the handshake. The ID
// tokens' keys are among the HTTPS routes, so they are fetched through
// this egress too.
func TestT124OnlyTheRightNameGetsAByte(t *testing.T) {
	p := policy(t, true)
	w := newWorld(t, p)
	untrusted := newCA(t)
	for _, d := range p.Destinations() {
		for _, c := range []struct {
			name string
			site *site
			ok   bool
		}{
			{"another name", &site{cert: w.ca.leaf(t, "imap.example.com", "www.example.com"), protos: []string{"h2", "http/1.1"}}, false},
			{"a sibling name", &site{cert: w.ca.leaf(t, "x."+d.Host), protos: []string{"h2", "http/1.1"}}, false},
			{"untrusted roots", &site{cert: untrusted.leaf(t, d.Host), protos: []string{"h2", "http/1.1"}}, false},
			{"the right one", &site{cert: w.ca.leaf(t, d.Host), protos: []string{"h2", "http/1.1"}}, true},
		} {
			// What the site reads past its handshake: decrypted bytes for
			// IMAP, requests for HTTPS. (Its raw count may take the first
			// record with the client's Finished, in one read.)
			var read atomic.Int64
			c.site.lock(func() {
				c.site.raw = func(conn net.Conn) {
					defer conn.Close()
					_ = conn.SetReadDeadline(time.Now().Add(time.Second))
					n, _ := io.Copy(io.Discard, conn)
					read.Add(n)
				}
			})
			if d.Protocol == HTTPS {
				c.site.lock(func() { c.site.raw = nil })
				c.site.serve(t)
			}
			w.play(d.Host, c.site)
			var err error
			if d.Protocol == HTTPS {
				r := d.Routes[len(d.Routes)-1]
				req, _ := http.NewRequestWithContext(context.Background(), r.Method, sample(d, r), nil)
				_, _, err = roundTrip(p.Transport(w.cfg).Bearer(token), req)
			} else {
				var conn net.Conn
				conn, err = p.IMAP(w.cfg).Dial(context.Background(), d.Host)
				if err == nil {
					_, _ = io.WriteString(conn, "a1 CAPABILITY\r\n")
					conn.Close()
				}
			}
			got := func() int64 { return read.Load() + int64(len(c.site.got())) }
			for wait := 0; c.ok && got() == 0 && wait < 200; wait++ {
				time.Sleep(10 * time.Millisecond)
			}
			time.Sleep(20 * time.Millisecond)
			if !c.ok && c.site.after.Load() != 0 {
				t.Errorf("%s, %s: %d bytes past the handshake", d.Host, c.name, c.site.after.Load())
			}
			if c.ok && (err != nil || got() == 0) {
				t.Errorf("%s, %s: %v, %d bytes", d.Host, c.name, err, got())
			}
			if !c.ok && (!errors.Is(err, ErrCertificate) || got() != 0 || c.site.count() != 0) {
				t.Errorf("%s, %s: %v, %d bytes after %d handshakes", d.Host, c.name, err, got(), c.site.count())
			}
		}
	}
}

// The IMAP dialer connects to a listed host on 993 and nothing else: an
// unlisted host, another case, a port or an address is refused before
// anything is dialled.
func TestTheIMAPDialerReachesOnlyTheList(t *testing.T) {
	p := policy(t, false)
	w := newWorld(t, p)
	d := p.IMAP(w.cfg)
	for _, host := range []string{
		"imap.gmail.com", "outlook.office365.com", "IMAP.mail.yahoo.com", "imap.mail.yahoo.com:993", "imap.mail.yahoo.com.",
		"127.0.0.1", "", "gmail.googleapis.com", "www.googleapis.com", "imap.mail.yahoo.com.example.com",
	} {
		if conn, err := d.Dial(context.Background(), host); !isRefused(err) {
			if conn != nil {
				conn.Close()
			}
			t.Errorf("%q: %v", host, err)
		}
	}
	if n, _ := w.proxy.seen(); n != 0 {
		t.Fatalf("the proxy saw %d connections", n)
	}
	var zero *Policy
	if _, err := zero.IMAP(w.cfg).Dial(context.Background(), "imap.aol.com"); !isRefused(err) {
		t.Fatalf("a nil policy: %v", err)
	}
	conn, err := d.Dial(context.Background(), "imap.aol.com")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if cs := conn.ConnectionState(); cs.ServerName != "imap.aol.com" || !cs.HandshakeComplete {
		t.Errorf("the connection's state: %+v", cs)
	}
	if _, connects := w.proxy.seen(); len(connects) != 1 || connects[0] != "imap.aol.com:993" {
		t.Errorf("the CONNECTs: %v", connects)
	}
}
