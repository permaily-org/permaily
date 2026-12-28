package webui

import (
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
)

func ask(h http.Handler, method, target string, header ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "http://app"+target, nil)
	for i := 0; i < len(header); i += 2 {
		r.Header.Add(header[i], header[i+1])
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec
}

// A text file of the build is sent compressed to a browser that takes gzip,
// with the same bytes, type and caching once decoded, and as it is to
// everyone else; caches keep the two apart.
func TestTextAssetsAreCompressed(t *testing.T) {
	js := []byte(strings.Repeat("export const answer = 42;\n", 2000))
	font := make([]byte, 4096)
	_, _ = rand.Read(font)
	h := handler(fstest.MapFS{
		"index.html":        {Data: []byte("<html>app</html>")},
		"assets/app-1.js":   {Data: js},
		"assets/a.css":      {Data: []byte(strings.Repeat("a{color:red}", 500))},
		"assets/small.js":   {Data: []byte("js")},
		"assets/font.woff2": {Data: font},
	})
	const immutable = "public, max-age=31536000, immutable"

	plain := ask(h, "GET", "/assets/app-1.js")
	if !bytes.Equal(plain.Body.Bytes(), js) || plain.Header().Get("Content-Encoding") != "" {
		t.Fatal("a browser that does not take gzip did not get the file as it is")
	}
	rec := ask(h, "GET", "/assets/app-1.js", "Accept-Encoding", "gzip, deflate, br, zstd")
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("%d, encoding %q", rec.Code, rec.Header().Get("Content-Encoding"))
	}
	if n := rec.Body.Len(); n*4 > len(js) || rec.Header().Get("Content-Length") != strconv.Itoa(n) {
		t.Fatalf("%d bytes sent of %d, Content-Length %s", n, len(js), rec.Header().Get("Content-Length"))
	}
	zr, err := gzip.NewReader(rec.Body)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := io.ReadAll(zr); err != nil || !bytes.Equal(got, js) {
		t.Fatalf("decodes to other bytes: %v", err)
	}
	for _, k := range []string{"Content-Type", "Cache-Control", "Vary"} {
		if a, b := plain.Header().Get(k), rec.Header().Get(k); a != b || a == "" {
			t.Errorf("%s is %q plain and %q compressed", k, a, b)
		}
	}
	if rec.Header().Get("Cache-Control") != immutable || rec.Header().Get("Vary") != "Accept-Encoding" {
		t.Errorf("cache %q, vary %q", rec.Header().Get("Cache-Control"), rec.Header().Get("Vary"))
	}

	head := ask(h, "HEAD", "/assets/app-1.js", "Accept-Encoding", "gzip")
	if head.Body.Len() != 0 || head.Header().Get("Content-Encoding") != "gzip" || head.Header().Get("Content-Length") != rec.Header().Get("Content-Length") {
		t.Errorf("HEAD: %d bytes, %v", head.Body.Len(), head.Header())
	}
	part := ask(h, "GET", "/assets/app-1.js", "Accept-Encoding", "gzip", "Range", "bytes=0-5")
	if part.Code != http.StatusPartialContent || part.Body.String() != "export" || part.Header().Get("Content-Encoding") != "" {
		t.Errorf("a range: %d %q %q", part.Code, part.Body.String(), part.Header().Get("Content-Encoding"))
	}
	if css := ask(h, "GET", "/assets/a.css", "Accept-Encoding", "gzip"); css.Header().Get("Content-Encoding") != "gzip" || !strings.HasPrefix(css.Header().Get("Content-Type"), "text/css") {
		t.Errorf("css: %v", css.Header())
	}
	for _, p := range []string{"/", "/rules/sign-in", "/assets/small.js", "/assets/font.woff2", "/missing.js"} {
		if got := ask(h, "GET", p, "Accept-Encoding", "gzip"); got.Header().Get("Content-Encoding") != "" {
			t.Errorf("%s is compressed", p)
		}
	}
}

func TestTakesGzip(t *testing.T) {
	for accept, want := range map[string]bool{
		"": false, "br": false, "gzip": true, "br, GZIP": true, "gzip;q=0": false, "gzip; q=0.0": false,
		"gzip;q=0.5, br": true, "x-gzip2": false, "identity, gzip ; q=1": true, "gzip;q=x": false, "*": false,
	} {
		r := httptest.NewRequest("GET", "/", nil)
		if accept != "" {
			r.Header.Set("Accept-Encoding", accept)
		}
		if got := takesGzip(r); got != want {
			t.Errorf("%q: %v", accept, got)
		}
	}
}

// TestMeasureFirstVisit says what the built web app (PERMAILY_WEB_DIST, web/dist
// after "bun run build") sends of its scripts and styles to a browser, and
// fails when compressing them saves less than two thirds.
func TestMeasureFirstVisit(t *testing.T) {
	dir := os.Getenv("PERMAILY_WEB_DIST")
	if dir == "" {
		t.Skip("PERMAILY_WEB_DIST not set")
	}
	h := handler(os.DirFS(dir))
	entries, err := os.ReadDir(dir + "/assets")
	if err != nil {
		t.Fatal(err)
	}
	before, after := 0, 0
	for _, e := range entries {
		if !isText(e.Name()) {
			continue
		}
		p := "/assets/" + e.Name()
		before += ask(h, "GET", p).Body.Len()
		after += ask(h, "GET", p, "Accept-Encoding", "gzip").Body.Len()
	}
	t.Logf("scripts and styles: %d bytes before, %d after, %.1f times fewer", before, after, float64(before)/float64(after))
	if after == 0 || after*3 > before {
		t.Fatal("the web app is not compressed")
	}
}

func BenchmarkCompressBuild(b *testing.B) {
	dir := os.Getenv("PERMAILY_WEB_DIST")
	if dir == "" {
		b.Skip("PERMAILY_WEB_DIST not set")
	}
	for b.Loop() {
		compressed(os.DirFS(dir))
	}
}
