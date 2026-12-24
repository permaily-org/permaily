package egress

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"testing"
)

// Review of #304, finding 2: an answer that is not a success keeps its
// status and its Retry-After whatever its body announces or holds: its
// body is read only to ErrorBody, and only a success announced or read past
// its route's bound is ErrTooLarge. A success cut short is the call's
// failure, never too large.
func TestAFailureKeepsItsStatusWhateverItsBody(t *testing.T) {
	p := policy(t, true)
	w := newWorld(t, p)
	tr := p.Transport(w.cfg)
	var (
		status   int
		announce int // the Content-Length sent; 0 sends none
		size     int // the bytes actually written
	)
	handler := func(rw http.ResponseWriter, _ *http.Request) {
		rw.Header().Set("Retry-After", "120")
		if announce > 0 {
			rw.Header().Set("Content-Length", strconv.Itoa(announce))
		}
		rw.WriteHeader(status)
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
	for _, d := range p.Destinations() {
		if d.Protocol != HTTPS {
			continue
		}
		w.site(d.Host).lock(func() { w.site(d.Host).handler = handler })
		for _, r := range d.Routes {
			u := sample(d, r)
			send := func() (*http.Response, error) {
				var body io.Reader
				if r.Method == http.MethodPost {
					body = bytes.NewReader([]byte("a=b"))
				}
				req, _ := http.NewRequestWithContext(context.Background(), r.Method, u, body)
				if body != nil {
					req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				}
				return tr.RoundTrip(req)
			}
			for _, c := range []struct {
				name                   string
				status, announce, size int
			}{
				{"503 announced past every bound", http.StatusServiceUnavailable, 40000000, 1 << 10},
				{"429 announced past every bound", http.StatusTooManyRequests, 40000000, 1 << 10},
				{"404 announced past every bound", http.StatusNotFound, 40000000, 1 << 10},
				{"503 unannounced past the error bound", http.StatusServiceUnavailable, 0, ErrorBody + 64<<10},
				{"503 announced past the route's bound", http.StatusServiceUnavailable, int(r.MaxBody) + 1, 1 << 10},
			} {
				status, announce, size = c.status, c.announce, c.size
				resp, err := send()
				if err != nil {
					t.Errorf("%s %s, %s: %v", r.Method, u, c.name, err)
					continue
				}
				got, rerr := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				if resp.StatusCode != c.status || resp.Header.Get("Retry-After") != "120" {
					t.Errorf("%s %s, %s: status %d, Retry-After %q", r.Method, u, c.name, resp.StatusCode, resp.Header.Get("Retry-After"))
				}
				if len(got) > ErrorBody {
					t.Errorf("%s %s, %s: %d bytes of an error body read", r.Method, u, c.name, len(got))
				}
				if c.size > ErrorBody && !errors.Is(rerr, ErrTooLarge) {
					t.Errorf("%s %s, %s: an error body past its bound read as %v", r.Method, u, c.name, rerr)
				}
			}
			// A success announced past its route's bound is too large.
			status, announce, size = http.StatusOK, int(r.MaxBody)+1, 1<<10
			if resp, err := send(); !errors.Is(err, ErrTooLarge) {
				if resp != nil {
					_ = resp.Body.Close()
				}
				t.Errorf("%s %s: a success announced past its bound: %v", r.Method, u, err)
			}
			// A success cut short is the call's failure, not too large.
			status, announce, size = http.StatusOK, 2<<10, 1<<10
			resp, err := send()
			if err != nil {
				t.Errorf("%s %s: a success cut short: %v", r.Method, u, err)
				continue
			}
			_, rerr := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if rerr == nil || errors.Is(rerr, ErrTooLarge) {
				t.Errorf("%s %s: a success cut short read as %v", r.Method, u, rerr)
			}
		}
	}
}
