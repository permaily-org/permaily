package httpapi_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Every mux of the service's routes is an AppMux, which records its
// patterns: a bare ServeMux would hide its routes from the composed image's
// test of every route over a provider mailbox (ADR 0042, T116).
func TestEveryMuxRecordsItsRoutes(t *testing.T) {
	for _, dir := range []string{".", "../mcpapi", "../router", "../webui"} {
		files, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range files {
			if strings.HasSuffix(f, "_test.go") || filepath.Base(f) == "canonical.go" && dir == "." {
				continue
			}
			src, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(src), "http.NewServeMux(") {
				t.Errorf("%s makes a bare http.ServeMux: make it with NewAppMux or NewHostMux", f)
			}
		}
	}
}
