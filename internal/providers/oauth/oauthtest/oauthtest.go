// Package oauthtest plays Google's and Microsoft's sides of connecting a
// mailbox (ADR 0042, "Connecting with Google and Microsoft"), for tests
// only: the person at the authorize screen, the token endpoints (the code's
// exchange and refresh), and the ID tokens' keys, at their real hosts and
// paths, as their documentation describes them and as the spike's graphsim
// (spikes/providers) scripts Microsoft:
//
//   - Microsoft gives an ID token only to a leg that asks openid, and oid
//     (and preferred_username) only when profile was consented; a nonce only
//     on the first leg; a refresh token only with offline_access; a refresh
//     rotates the token and leaves the old one valid; a refresh at another
//     tenant's path is refused; its scope is rendered lower case and
//     percent-encoded unless MicrosoftScope says otherwise.
//   - Google gives a refresh token to access_type=offline, an ID token to
//     openid, and its scope with userinfo.email for email; its refresh
//     names no scope of its own and rotates nothing.
//
// A code works once, only with its verifier, redirect address and the
// application's secret. Every request is recorded (Seen). Nothing here is
// in the image (depguard).
package oauthtest

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
)

// The hosts it answers for, as the egress's policy names them.
//
//nolint:gosec // host names: "Token" names an endpoint here, not a secret
const (
	GoogleTokenHost = "oauth2.googleapis.com"
	GoogleKeysHost  = "www.googleapis.com"
	MicrosoftHost   = "login.microsoftonline.com"
)

// The paths of the keys.
const (
	GoogleKeysPath    = "/oauth2/v3/certs"
	MicrosoftKeysPath = "/common/discovery/v2.0/keys"
)

// The legs of a token request, as Edit and EditClaims name them.
const (
	LegCode    = "code"
	LegRefresh = "refresh"
)

// PersonalTenant is the tenant of every personal Microsoft account.
const PersonalTenant = "9188040d-6c67-4c5b-b112-36a304b66dad"

// Person is a provider account.
type Person struct {
	// Sub is Google's sub; Microsoft's pairwise sub (never the account).
	Sub string
	// Tenant and Object are Microsoft's tid and oid.
	Tenant, Object string
	// Email and PreferredUsername are the display addresses.
	Email, PreferredUsername string
	// Name is what profile adds (name, given_name, family_name): never to be
	// kept by the client.
	Name string
	// Decline makes the person say no at the provider's screen;
	// AdminApprovalNeeded makes Microsoft answer that a work tenant's
	// administrator must approve (as graphsim assumes it arrives).
	Decline, AdminApprovalNeeded bool
}

// Answer replaces a token endpoint's answer.
type Answer struct {
	Status int
	Body   string
	Header http.Header
}

// Request is one request a played endpoint received.
type Request struct {
	Host, Path string
	Form       url.Values
}

// Server is Google and Microsoft. Make one with New.
type Server struct {
	// GoogleClient and MicrosoftClient are the mail applications' client
	// identifiers, and Secret both their secret.
	GoogleClient, MicrosoftClient, Secret string
	// Redirect is the only redirect address taken.
	Redirect string
	// Now dates the tokens (time.Now).
	Now func() time.Time

	// MicrosoftScope, when set, renders a Microsoft token answer's scope
	// from the leg's resource scopes; omit says the answer has none.
	MicrosoftScope func(leg string, resource []string) (scope string, omit bool)
	// GoogleScope does the same for Google.
	GoogleScope func(leg string, granted []string) (scope string, omit bool)
	// Edit changes a token answer's members; EditClaims an ID token's
	// claims before they are signed.
	Edit       func(kind contracts.MailboxKind, leg string, members map[string]any)
	EditClaims func(kind contracts.MailboxKind, leg string, claims map[string]any)
	// Fault, when it answers, replaces the token endpoint's answer.
	Fault func(kind contracts.MailboxKind, leg string) *Answer
	// Stall, when set, is called as a token request arrives, before it is
	// read: a test's barrier.
	Stall func(kind contracts.MailboxKind, leg string)

	mu      sync.Mutex
	key     *rsa.PrivateKey
	codes   map[string]*grant
	refresh map[string]*grant
	revoked map[string]bool // by person's identity
	seen    []Request
	seq     int
}

// grant is what a person consented to.
type grant struct {
	kind               contracts.MailboxKind
	who                Person
	scopes             []string
	nonce, challenge   string
	redirect, clientID string
	redeemed, offline  bool
	identity           string
}

var signer = sync.OnceValue(func() *rsa.PrivateKey {
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	return k
})

// New makes a Server with fixed applications.
func New() *Server {
	return &Server{
		GoogleClient: "mail-client.apps.googleusercontent.com", MicrosoftClient: "11111111-2222-4333-8444-555555555555",
		Secret: "the-mail-secret", Redirect: "https://app.permaily.test/api/v1/mailboxes/connect/callback",
		key: signer(), codes: map[string]*grant{}, refresh: map[string]*grant{}, revoked: map[string]bool{},
	}
}

func (s *Server) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// Authorize plays the person at the authorize screen with the address a
// trip began: it checks the address as the provider would and answers what
// the provider sends the browser back with, the state included. An address
// it refuses is an error.
func (s *Server) Authorize(kind contracts.MailboxKind, address string, who Person) (url.Values, error) {
	u, err := url.Parse(address)
	if err != nil {
		return nil, err
	}
	q := u.Query()
	want := map[string]string{"response_type": "code", "code_challenge_method": "S256", "redirect_uri": s.Redirect}
	base, client := "https://accounts.google.com/o/oauth2/v2/auth", s.GoogleClient
	if kind == contracts.MailboxOutlook {
		base, client = "https://login.microsoftonline.com/common/oauth2/v2.0/authorize", s.MicrosoftClient
		want["response_mode"] = "query"
	}
	want["client_id"] = client
	if u.Scheme+"://"+u.Host+u.Path != base {
		return nil, fmt.Errorf("oauthtest: not the authorize address")
	}
	for k, v := range want {
		if q.Get(k) != v {
			return nil, fmt.Errorf("oauthtest: %s is not %q", k, v)
		}
	}
	for _, k := range []string{"state", "nonce", "code_challenge", "scope"} {
		if len(q[k]) != 1 || q.Get(k) == "" {
			return nil, fmt.Errorf("oauthtest: %s missing", k)
		}
	}
	back := url.Values{"state": {q.Get("state")}}
	switch {
	case who.Decline && kind == contracts.MailboxOutlook:
		back.Set("error", "access_denied")
		back.Set("error_description", "AADSTS65004: User declined to consent to access the app.")
		return back, nil
	case who.Decline:
		back.Set("error", "access_denied")
		return back, nil
	case who.AdminApprovalNeeded && kind == contracts.MailboxOutlook && who.Tenant != PersonalTenant:
		back.Set("error", "access_denied")
		back.Set("error_description", "AADSTS90094: Administrator consent is required.")
		return back, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	code := s.next("code")
	s.codes[code] = &grant{
		kind: kind, who: who, scopes: strings.Fields(q.Get("scope")), nonce: q.Get("nonce"), challenge: q.Get("code_challenge"),
		redirect: q.Get("redirect_uri"), clientID: client, offline: kind == contracts.MailboxOutlook || q.Get("access_type") == "offline",
		identity: identity(kind, who),
	}
	back.Set("code", code)
	if kind == contracts.MailboxGmail {
		// What Google adds to the redirect, which the callback ignores.
		back.Set("scope", q.Get("scope"))
		back.Set("authuser", "0")
		back.Set("prompt", "consent")
	}
	return back, nil
}

func identity(kind contracts.MailboxKind, who Person) string {
	if kind == contracts.MailboxOutlook {
		return who.Tenant + "." + who.Object
	}
	return who.Sub
}

// Revoke ends every refresh token of a person (Microsoft's revocation, a
// Google password change).
func (s *Server) Revoke(kind contracts.MailboxKind, who Person) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.revoked[identity(kind, who)] = true
}

// Seen is every request received, oldest first.
func (s *Server) Seen() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.seen)
}

// Count is how many requests reached host and path.
func (s *Server) Count(host, path string) int {
	n := 0
	for _, r := range s.Seen() {
		if r.Host == host && r.Path == path {
			n++
		}
	}
	return n
}

// RefreshToken makes a refresh token of a grant as a connection would have
// left it: for kind, the person, and the scopes consented.
func (s *Server) RefreshToken(kind contracts.MailboxKind, who Person, scopes string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	client := s.GoogleClient
	if kind == contracts.MailboxOutlook {
		client = s.MicrosoftClient
	}
	rt := s.next("refresh")
	s.refresh[rt] = &grant{kind: kind, who: who, scopes: strings.Fields(scopes), clientID: client, offline: true, identity: identity(kind, who)}
	return rt
}

func (s *Server) next(what string) string {
	s.seq++
	return fmt.Sprintf("played-%s-%d-%s", what, s.seq, random())
}

// Transport answers every request at the played hosts, in memory, and
// fails any other: give it as the client's transport where the egress is
// not under test.
func (s *Server) Transport() http.RoundTripper {
	return roundTripper(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Host {
		case GoogleTokenHost, GoogleKeysHost, MicrosoftHost:
		default:
			return nil, fmt.Errorf("oauthtest: no played host %s", r.URL.Host)
		}
		if r.URL.Scheme != "https" {
			return nil, fmt.Errorf("oauthtest: not https")
		}
		r.Host = r.URL.Host
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		resp := w.Result()
		resp.Request = r
		return resp, nil
	})
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// ServeHTTP answers by the request's host and path, as each provider does.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	host := r.Host
	switch {
	case host == GoogleKeysHost && r.Method == http.MethodGet && r.URL.Path == GoogleKeysPath:
		s.record(r, nil)
		s.keys(w, contracts.MailboxGmail)
	case host == MicrosoftHost && r.Method == http.MethodGet && r.URL.Path == MicrosoftKeysPath:
		s.record(r, nil)
		s.keys(w, contracts.MailboxOutlook)
	case host == GoogleTokenHost && r.Method == http.MethodPost && r.URL.Path == "/token":
		s.token(w, r, contracts.MailboxGmail, "")
	case host == MicrosoftHost && r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/oauth2/v2.0/token"):
		tenant := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/"), "/oauth2/v2.0/token")
		s.token(w, r, contracts.MailboxOutlook, tenant)
	default:
		http.NotFound(w, r)
	}
}

func (s *Server) record(r *http.Request, form url.Values) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seen = append(s.seen, Request{Host: r.Host, Path: r.URL.Path, Form: form})
}

func has(scopes []string, want string) bool {
	return slices.ContainsFunc(scopes, func(s string) bool { return strings.EqualFold(s, want) })
}

func (s *Server) token(w http.ResponseWriter, r *http.Request, kind contracts.MailboxKind, tenant string) {
	_ = r.ParseForm()
	leg := LegCode
	if r.PostForm.Get("grant_type") == "refresh_token" {
		leg = LegRefresh
	}
	s.record(r, r.PostForm)
	if s.Stall != nil {
		s.Stall(kind, leg)
	}
	if s.Fault != nil {
		if a := s.Fault(kind, leg); a != nil {
			for k, v := range a.Header {
				w.Header()[k] = v
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(a.Status)
			_, _ = w.Write([]byte(a.Body))
			return
		}
	}
	client := s.GoogleClient
	if kind == contracts.MailboxOutlook {
		client = s.MicrosoftClient
	}
	if r.PostForm.Get("client_id") != client || r.PostForm.Get("client_secret") != s.Secret {
		tokenError(w, http.StatusUnauthorized, "invalid_client")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var g *grant
	var legScopes []string
	switch leg {
	case LegCode:
		g = s.codes[r.PostForm.Get("code")]
		switch {
		case g == nil || g.kind != kind || g.redeemed:
			tokenError(w, http.StatusBadRequest, "invalid_grant")
			return
		case r.PostForm.Get("redirect_uri") != g.redirect || pkce(r.PostForm.Get("code_verifier")) != g.challenge:
			tokenError(w, http.StatusBadRequest, "invalid_grant")
			return
		case kind == contracts.MailboxOutlook && tenant != "common" && tenant != g.who.Tenant:
			tokenError(w, http.StatusBadRequest, "invalid_grant")
			return
		}
		g.redeemed = true
		legScopes = g.scopes
	default:
		g = s.refresh[r.PostForm.Get("refresh_token")]
		switch {
		case g == nil || g.kind != kind || s.revoked[g.identity]:
			tokenError(w, http.StatusBadRequest, "invalid_grant")
			return
		case kind == contracts.MailboxOutlook && tenant != "common" && tenant != g.who.Tenant:
			tokenError(w, http.StatusBadRequest, "invalid_grant")
			return
		}
		legScopes = strings.Fields(r.PostForm.Get("scope"))
		if len(legScopes) == 0 {
			legScopes = g.scopes
		}
	}
	members := map[string]any{"access_token": s.next("access"), "token_type": "Bearer", "expires_in": 3599}
	if kind == contracts.MailboxOutlook {
		var resource []string
		for _, sc := range legScopes {
			if !slices.Contains([]string{"openid", "email", "profile", "offline_access"}, strings.ToLower(sc)) {
				resource = append(resource, strings.ToLower(strings.TrimPrefix(sc, "https://graph.microsoft.com/")))
			}
		}
		scope, omit := docExample(resource), false
		if s.MicrosoftScope != nil {
			scope, omit = s.MicrosoftScope(leg, resource)
		}
		if !omit {
			members["scope"] = scope
		}
		if has(g.scopes, "offline_access") {
			members["refresh_token"] = s.issueRefresh(g)
		}
		if has(legScopes, "openid") {
			nonce := ""
			if leg == LegCode {
				nonce = g.nonce
			}
			members["id_token"] = s.idToken(kind, leg, g, append(slices.Clone(g.scopes), legScopes...), nonce)
		}
	} else {
		var granted []string
		for _, sc := range g.scopes {
			if sc == "email" {
				sc = "https://www.googleapis.com/auth/userinfo.email"
			}
			granted = append(granted, sc)
		}
		scope, omit := strings.Join(granted, " "), false
		if s.GoogleScope != nil {
			scope, omit = s.GoogleScope(leg, granted)
		}
		if !omit {
			members["scope"] = scope
		}
		if leg == LegCode && g.offline {
			members["refresh_token"] = s.issueRefresh(g)
		}
		if has(g.scopes, "openid") {
			nonce := ""
			if leg == LegCode {
				nonce = g.nonce
			}
			members["id_token"] = s.idToken(kind, leg, g, g.scopes, nonce)
		}
	}
	if s.Edit != nil {
		s.Edit(kind, leg, members)
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(members)
}

// docExample is Microsoft's documented rendering of a resource scope:
// lower case and percent-encoded, with its resource.
func docExample(resource []string) string {
	out := make([]string, len(resource))
	for i, r := range resource {
		out[i] = url.QueryEscape("https://graph.microsoft.com/" + r)
	}
	return strings.Join(out, " ")
}

func (s *Server) issueRefresh(g *grant) string {
	rt := s.next("refresh")
	c := *g
	c.redeemed = false
	s.refresh[rt] = &c
	return rt
}

func (s *Server) idToken(kind contracts.MailboxKind, leg string, g *grant, consented []string, nonce string) string {
	now := s.now()
	claims := map[string]any{"aud": g.clientID, "iat": now.Unix(), "exp": now.Add(time.Hour).Unix()}
	if nonce != "" {
		claims["nonce"] = nonce
	}
	if kind == contracts.MailboxOutlook {
		claims["iss"] = "https://login.microsoftonline.com/" + g.who.Tenant + "/v2.0"
		claims["tid"], claims["sub"], claims["nbf"], claims["ver"] = g.who.Tenant, g.who.Sub, now.Unix(), "2.0"
		if has(consented, "profile") {
			claims["oid"] = g.who.Object
			if g.who.PreferredUsername != "" {
				claims["preferred_username"] = g.who.PreferredUsername
			}
			if g.who.Name != "" {
				claims["name"], claims["given_name"], claims["family_name"] = g.who.Name, g.who.Name, g.who.Name
			}
		}
	} else {
		claims["iss"], claims["sub"], claims["azp"] = "https://accounts.google.com", g.who.Sub, g.clientID
		if g.who.Name != "" {
			claims["name"] = g.who.Name
		}
	}
	if has(consented, "email") && g.who.Email != "" {
		claims["email"] = g.who.Email
	}
	if s.EditClaims != nil {
		s.EditClaims(kind, leg, claims)
	}
	return s.Sign(claims)
}

// Sign signs claims as the providers' ID tokens are signed.
func (s *Server) Sign(claims map[string]any) string {
	hb, _ := json.Marshal(map[string]string{"typ": "JWT", "alg": "RS256", "kid": "oauthtest-1"})
	cb, _ := json.Marshal(claims)
	signing := b64(hb) + "." + b64(cb)
	sum := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, s.key, crypto.SHA256, sum[:])
	if err != nil {
		panic(err)
	}
	return signing + "." + b64(sig)
}

func (s *Server) keys(w http.ResponseWriter, kind contracts.MailboxKind) {
	pub := s.key.PublicKey
	key := map[string]string{"kty": "RSA", "use": "sig", "kid": "oauthtest-1", "n": b64(pub.N.Bytes()), "e": b64(big.NewInt(int64(pub.E)).Bytes())}
	if kind == contracts.MailboxOutlook {
		key["issuer"] = "https://login.microsoftonline.com/{tenantid}/v2.0"
	} else {
		key["alg"] = "RS256"
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{key}})
}

// tokenError is RFC 6749's error answer, with words a client must never
// repeat.
func tokenError(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": code, "error_description": "AADSTS70000: words of the provider that must never be repeated",
	})
}

func pkce(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return b64(sum[:])
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func random() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return b64(b)
}
