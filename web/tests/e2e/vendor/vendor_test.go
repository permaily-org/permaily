// Package vendor plays the vendors whose documents a dev enclave fetches,
// for the web app's real-browser tests against a dev enclave
// (web/tests/e2e/enclave.sh): tests only, never in the image. It serves
// vendors' client documents over TLS with HTTP/2 only, under a certificate
// of an authority of its own, made at start and written to a file the
// enclave is given with -dev-vendors-ca; the enclave dials it for every name
// (-dev-vendors), so no real vendor is reached. As the played vendor of
// cmd/permaily-enclave's tests of the whole service (V57).
package vendor

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// clients are the documents served, by host and path: Claude Code's, on
// the verified list, as the consent screen's tests name it, and one vendor
// that is not, both returning to the person's own computer.
var clients = []struct{ id, name string }{
	{"https://claude.ai/oauth/claude-code-client-metadata", "Claude Code"},
	{"https://apps.vendor-e2e.org/permaily/client.json", "E2E Mail App"},
}

func document(id, name string) string {
	b, _ := json.Marshal(map[string]any{
		"client_id": id, "client_name": name,
		"redirect_uris":  []string{"http://127.0.0.1/callback", "http://localhost/callback"},
		"grant_types":    []string{"authorization_code", "refresh_token"},
		"response_types": []string{"code"}, "token_endpoint_auth_method": "none",
	})
	return string(b)
}

// handler answers each client's document at its client_id, and nothing
// else.
func handler() http.Handler {
	docs := map[string]string{}
	for _, c := range clients {
		u, _ := http.NewRequest(http.MethodGet, c.id, nil)
		docs[u.URL.Host+u.URL.Path] = document(c.id, c.name)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		doc, ok := docs[r.Host+r.URL.Path]
		if !ok || r.Method != http.MethodGet {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "public, max-age=300")
		_, _ = io.WriteString(w, doc)
	})
}

// authority makes the played vendors' authority and a certificate it
// signed for every host of clients; it answers the certificate and the
// authority's PEM.
func authority() (tls.Certificate, []byte, error) {
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	caTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "played vendors (web e2e)"}, IsCA: true, BasicConstraintsValid: true,
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour), KeyUsage: x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	ca, _ := x509.ParseCertificate(caDER)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	var names []string
	for _, c := range clients {
		u, _ := http.NewRequest(http.MethodGet, c.id, nil)
		names = append(names, u.URL.Hostname())
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: names[0]}, DNSNames: names,
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, ca, &key.PublicKey, caKey)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	return tls.Certificate{Certificate: [][]byte{leafDER}, PrivateKey: key}, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), nil
}

// TestServe serves the played vendors on PERMAILY_E2E_VENDORS_ADDR until it
// is stopped, having written their authority to PERMAILY_E2E_VENDORS_CA
// (web/tests/e2e/enclave.sh). Skipped otherwise.
func TestServe(t *testing.T) {
	addr, caFile := os.Getenv("PERMAILY_E2E_VENDORS_ADDR"), os.Getenv("PERMAILY_E2E_VENDORS_CA")
	if addr == "" || caFile == "" {
		t.Skip("PERMAILY_E2E_VENDORS_ADDR and PERMAILY_E2E_VENDORS_CA are not set: the played vendors are not asked for")
	}
	cert, caPEM, err := authority()
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	// The authority is written whole, then named: whoever waits for the
	// file never reads half of it.
	tmp := filepath.Join(filepath.Dir(caFile), ".ca.pem")
	if err := os.WriteFile(tmp, caPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, caFile); err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{
		Handler:           handler(),
		ReadHeaderTimeout: 10 * time.Second,
		TLSConfig:         &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12, NextProtos: []string{"h2"}},
	}
	t.Logf("e2e: the played vendors on %s", addr)
	if err := srv.ServeTLS(ln, "", ""); err != nil {
		t.Fatal(err)
	}
}

// TestTheVendorsServeTheirDocuments checks the documents without an
// enclave: each at its client_id, over HTTP/2, under the authority alone.
func TestTheVendorsServeTheirDocuments(t *testing.T) {
	cert, caPEM, err := authority()
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(handler())
	srv.EnableHTTP2 = true
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
	srv.StartTLS()
	defer srv.Close()
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(caPEM)
	tr := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}, ForceAttemptHTTP2: true}
	tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", srv.Listener.Addr().String())
	}
	client := &http.Client{Transport: tr}
	for _, c := range clients {
		res, err := client.Get(c.id)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(res.Body)
		_ = res.Body.Close()
		var doc struct {
			ClientID string `json:"client_id"`
		}
		if res.StatusCode != 200 || res.Proto != "HTTP/2.0" || json.Unmarshal(body, &doc) != nil || doc.ClientID != c.id {
			t.Fatalf("%s: %d %s %s", c.id, res.StatusCode, res.Proto, body)
		}
	}
	res, err := client.Get("https://claude.ai/other")
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusNotFound {
		t.Fatalf("a path no document is at: %d", res.StatusCode)
	}
}
