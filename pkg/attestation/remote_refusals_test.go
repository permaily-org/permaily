package attestation_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/httpapi"
	"github.com/permaily-org/permaily/internal/nsm/fakensm"
	"github.com/permaily-org/permaily/pkg/attestation"
)

// VerifyRemote refuses every answer that does not prove a fresh document
// bound to the connection's TLS key.
func TestVerifyRemoteRefusals(t *testing.T) {
	att, err := fakensm.New()
	if err != nil {
		t.Fatal(err)
	}
	opts := attestation.Options{Root: att.CA.Root, ExpectedPCRs: att.PCRs}
	ctx := context.Background()

	// serve starts a TLS server whose /attestation answers with h, and the
	// genuine handler bound to its certificate as real.
	serve := func(t *testing.T, h func(real http.Handler, w http.ResponseWriter, r *http.Request)) *httptest.Server {
		t.Helper()
		srv := httptest.NewUnstartedServer(nil)
		srv.StartTLS()
		leaf := srv.Certificate()
		real := httpapi.Attestation(att, func() []byte { return attestation.SPKIHash(leaf) })
		srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { h(real, w, r) })
		t.Cleanup(srv.Close)
		return srv
	}
	answer := func(body string) func(http.Handler, http.ResponseWriter, *http.Request) {
		return func(_ http.Handler, w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, body) }
	}

	t.Run("the genuine handler is accepted and its commit returned", func(t *testing.T) {
		srv := serve(t, func(real http.Handler, w http.ResponseWriter, r *http.Request) {
			rec := httptest.NewRecorder()
			real.ServeHTTP(rec, r)
			var body httpapi.AttestationResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			body.Commit = "0123abcd"
			_ = json.NewEncoder(w).Encode(body)
		})
		res, err := attestation.VerifyRemote(ctx, clientTrusting(srv.Certificate()), srv.URL+"/", opts)
		if err != nil {
			t.Fatal(err)
		}
		if res.URL != srv.URL+"/" || res.Commit != "0123abcd" || !res.Certificate.Equal(srv.Certificate()) {
			t.Fatalf("%+v", res)
		}
	})

	t.Run("a replayed document (another nonce)", func(t *testing.T) {
		var first []byte
		srv := serve(t, func(real http.Handler, w http.ResponseWriter, r *http.Request) {
			if first == nil {
				rec := httptest.NewRecorder()
				r2 := r.Clone(r.Context())
				r2.URL.RawQuery = "nonce=" + strings.Repeat("ab", 32)
				real.ServeHTTP(rec, r2)
				first = rec.Body.Bytes()
			}
			_, _ = w.Write(first)
		})
		_, err := attestation.VerifyRemote(ctx, clientTrusting(srv.Certificate()), srv.URL, opts)
		if !errors.Is(err, attestation.ErrNonce) {
			t.Fatalf("err = %v, want ErrNonce", err)
		}
	})

	t.Run("plain HTTP", func(t *testing.T) {
		plain := httptest.NewServer(httpapi.Attestation(att, func() []byte { return make([]byte, 32) }))
		defer plain.Close()
		_, err := attestation.VerifyRemote(ctx, plain.Client(), plain.URL, opts)
		if !errors.Is(err, attestation.ErrNotTLS) {
			t.Fatalf("err = %v, want ErrNotTLS", err)
		}
	})

	t.Run("an error status", func(t *testing.T) {
		srv := serve(t, func(_ http.Handler, w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "TLS key not ready", http.StatusServiceUnavailable)
		})
		_, err := attestation.VerifyRemote(ctx, clientTrusting(srv.Certificate()), srv.URL, opts)
		if err == nil || errors.Is(err, attestation.ErrMalformed) || !strings.Contains(err.Error(), "HTTP 503: TLS key not ready") {
			t.Fatalf("err = %v, want HTTP 503", err)
		}
	})

	for _, tc := range []struct{ name, body, text string }{
		{"not JSON", "<html>", "response"},
		{"another user data scheme", `{"document":"","user_data_scheme":"sha384-spki-v2"}`, "user_data_scheme"},
		{"no user data scheme", `{"document":""}`, "user_data_scheme"},
		{"document not base64", `{"document":"%%%","user_data_scheme":"` + attestation.UserDataScheme + `"}`, "document encoding"},
		{"empty document", `{"document":"","user_data_scheme":"` + attestation.UserDataScheme + `"}`, "COSE_Sign1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := serve(t, answer(tc.body))
			_, err := attestation.VerifyRemote(ctx, clientTrusting(srv.Certificate()), srv.URL, opts)
			if !errors.Is(err, attestation.ErrMalformed) || !strings.Contains(err.Error(), tc.text) {
				t.Fatalf("err = %v, want ErrMalformed with %q", err, tc.text)
			}
		})
	}

	t.Run("nothing listening", func(t *testing.T) {
		ln, _ := net.Listen("tcp", "127.0.0.1:0")
		addr := ln.Addr().String()
		_ = ln.Close()
		_, err := attestation.VerifyRemote(ctx, http.DefaultClient, "https://"+addr, opts)
		if err == nil || !strings.Contains(err.Error(), "fetch attestation") {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("a URL that is not one", func(t *testing.T) {
		if _, err := attestation.VerifyRemote(ctx, http.DefaultClient, "https://bad host", opts); err == nil {
			t.Fatal("accepted")
		}
	})
}

// A body cut short is refused, never returned in part.
func TestFetchAttestedRefusesATruncatedBody(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "100")
		_, _ = io.WriteString(w, `{"commit":"abc"`)
	}))
	defer srv.Close()
	body, err := attestation.FetchAttested(context.Background(), clientTrusting(srv.Certificate()), srv.URL, attestation.SPKIHash(srv.Certificate()))
	if err == nil || body != nil {
		t.Fatalf("FetchAttested = %q, %v", body, err)
	}
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("err = %v, want unexpected EOF", err)
	}
	var s attestation.Status
	if json.Unmarshal(body, &s) == nil {
		t.Fatal("a partial body decoded")
	}
}

// An MX that greets and then refuses EHLO and HELO is not checked further.
func TestVerifySMTPRefusesAnMXThatRefusesEHLO(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		_, _ = io.WriteString(c, "220 inbox.test ESMTP\r\n")
		r := bufio.NewReader(c)
		for range 2 {
			if _, err := r.ReadString('\n'); err != nil {
				return
			}
			_, _ = io.WriteString(c, "502 5.5.2 no\r\n")
		}
		_, _ = r.ReadString('\n')
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err = attestation.VerifySMTP(ctx, nil, ln.Addr().String(), "inbox.test", nil, make([]byte, 32))
	if err == nil || errors.Is(err, attestation.ErrNoSTARTTLS) || !strings.Contains(err.Error(), "SMTP EHLO") {
		t.Fatalf("err = %v, want the EHLO refusal", err)
	}
}
