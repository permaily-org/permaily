// Package webui embeds the built SPA (web/dist). The build copies web/dist
// into internal/webui/dist before compiling, so the frontend is part of the
// enclave image and therefore covered by PCR0.
package webui

import (
	"bytes"
	"compress/gzip"
	"embed"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
)

//go:embed all:dist
var dist embed.FS

// Handler serves the SPA. Unknown paths without a file extension fall back to
// index.html so client-side routing works. It is made once: every caller
// shares its compressed copies.
func Handler() http.Handler { return embedded() }

var embedded = sync.OnceValue(func() http.Handler {
	sub, err := fs.Sub(dist, "dist")
	if err != nil {
		panic(err)
	}
	return handler(sub)
})

// gzipMin is the size below which a file is not worth compressing.
const gzipMin = 1 << 10

// compressed are the gzip copies of the files of sub that are text, by
// name, made once when the binary starts and kept in memory: the build's
// files are the same for everyone and hold nothing of a person or of a
// request, so their compressed size says nothing. What the API and a
// message's frame answer is never compressed (docs/web.md).
func compressed(sub fs.FS) map[string][]byte {
	out := map[string][]byte{}
	_ = fs.WalkDir(sub, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !isText(p) {
			return nil // a file that cannot be read is served, or not, as it is
		}
		raw, err := fs.ReadFile(sub, p)
		if err != nil || len(raw) < gzipMin {
			return nil
		}
		var buf bytes.Buffer
		zw, _ := gzip.NewWriterLevel(&buf, gzip.BestCompression) // a level it knows
		_, _ = zw.Write(raw)                                     // a bytes.Buffer takes every write
		_ = zw.Close()
		if buf.Len() < len(raw) {
			out[p] = bytes.Clone(buf.Bytes())
		}
		return nil
	})
	return out
}

// isText says whether a file of the build is text; the fonts and the images
// are compressed already.
func isText(p string) bool {
	switch path.Ext(p) {
	case ".js", ".css", ".svg", ".html", ".json":
		return true
	}
	return false
}

// takesGzip reports whether a request accepts a gzip answer: gzip is named
// in Accept-Encoding, and not refused with a weight of zero.
func takesGzip(r *http.Request) bool {
	for _, v := range r.Header.Values("Accept-Encoding") {
		for part := range strings.SplitSeq(v, ",") {
			coding, params, _ := strings.Cut(part, ";")
			if !strings.EqualFold(strings.TrimSpace(coding), "gzip") {
				continue
			}
			q, weighted := strings.CutPrefix(strings.ToLower(strings.TrimSpace(params)), "q=")
			if !weighted {
				return true
			}
			weight, err := strconv.ParseFloat(strings.TrimSpace(q), 64)
			return err == nil && weight > 0
		}
	}
	return false
}

func handler(sub fs.FS) http.Handler {
	files := http.FileServerFS(sub)
	zipped := compressed(sub)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := strings.TrimPrefix(path.Clean(r.URL.Path), "/")
		if p == "" {
			p = "index.html"
		}
		if _, err := fs.Stat(sub, p); err != nil {
			if path.Ext(p) != "" && !strings.HasPrefix(p, "inbox/") {
				http.NotFound(w, r)
				return
			}
			p = "index.html"
		}
		if p == "index.html" {
			w.Header().Set("Cache-Control", "no-cache")
			if _, err := fs.Stat(sub, p); err != nil {
				http.Error(w, "web UI not built into this binary", http.StatusNotFound)
				return
			}
			http.ServeFileFS(w, r, sub, p) //nolint:gosec // p is path.Clean-ed and served from an embedded fs.FS, which rejects ".."
			return
		}
		if strings.HasPrefix(p, "assets/") {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		}
		if z, ok := zipped[p]; ok {
			w.Header().Add("Vary", "Accept-Encoding")
			// A range is of the file as it is, never of its compressed copy.
			if (r.Method == http.MethodGet || r.Method == http.MethodHead) && r.Header.Get("Range") == "" && takesGzip(r) {
				w.Header().Set("Content-Type", mime.TypeByExtension(path.Ext(p)))
				w.Header().Set("Content-Encoding", "gzip")
				w.Header().Set("Content-Length", strconv.Itoa(len(z)))
				if r.Method == http.MethodGet {
					_, _ = w.Write(z)
				}
				return
			}
		}
		files.ServeHTTP(w, r)
	})
}
