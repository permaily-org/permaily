package enclave

import (
	"context"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// awsLike is an HTTPS server that speaks only HTTP/1.1, as DynamoDB, S3 and
// KMS do, behind a CONNECT proxy: each call is held for hold, and each new
// tunnel for dial (what the parent's dial and its round trips take). It
// returns the egress client to it and how many tunnels were opened.
func awsLike(t testing.TB, hold, dial time.Duration) (*http.Client, func() int) {
	t.Helper()
	upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(hold)
		_, _ = io.WriteString(w, "{}")
	}))
	upstream.EnableHTTP2 = false
	upstream.StartTLS()
	t.Cleanup(upstream.Close)
	tunnel := &connectTunnel{addr: upstream.Listener.Addr().String()}
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(dial)
		tunnel.ServeHTTP(w, r)
	}))
	t.Cleanup(proxy.Close)

	old := dialHost
	dialHost = func(ctx context.Context, _ uint32) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", proxy.Listener.Addr().String())
	}
	t.Cleanup(func() { dialHost = old })
	c := EgressClient(8000)
	tr := c.Transport.(*http.Transport)
	pool := x509.NewCertPool()
	pool.AddCert(upstream.Certificate())
	tr.TLSClientConfig.RootCAs = pool
	t.Cleanup(tr.CloseIdleConnections)
	return c, func() int { return len(tunnel.asked()) }
}

// burst makes n calls at once and waits for them all.
func burst(t testing.TB, c *http.Client, n int) {
	var wg sync.WaitGroup
	for range n {
		wg.Go(func() {
			resp, err := c.Get("https://example.com/")
			if err != nil {
				t.Error(err)
				return
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		})
	}
	wg.Wait()
}

// The connections of a burst of calls to one AWS service are kept for the
// next: only the first burst dials and shakes hands. Go keeps two for a
// host unless told otherwise, and every other call of a burst then opens a
// connection of its own.
func TestEgressClientKeepsTheConnectionsOfABurst(t *testing.T) {
	c, opened := awsLike(t, 20*time.Millisecond, 0)
	burst(t, c, 16)
	first := opened()
	if first > 16 {
		t.Fatalf("%d connections opened by a burst of 16", first)
	}
	for range 5 {
		time.Sleep(20 * time.Millisecond) // every connection is idle again
		burst(t, c, 16)
	}
	// A slow machine may still be putting a few back; two kept is 70 opened.
	if got := opened(); got > first+8 {
		t.Fatalf("%d connections opened by the first burst, %d after five more", first, got)
	}
}

// BenchmarkEgressBurst is eight calls of 4 ms at once to one AWS service,
// over connections whose tunnel takes 2 ms to open besides its handshake.
func BenchmarkEgressBurst(b *testing.B) {
	c, opened := awsLike(b, 4*time.Millisecond, 2*time.Millisecond)
	burst(b, c, 8)
	warm := opened()
	for b.Loop() {
		burst(b, c, 8)
	}
	b.ReportMetric(float64(opened()-warm)/float64(b.N), "dials/op")
}
