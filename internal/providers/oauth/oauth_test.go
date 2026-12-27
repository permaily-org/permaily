package oauth_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/oauth"
	"github.com/permaily-org/permaily/internal/providers/oauth/oauthtest"
	"github.com/permaily-org/permaily/internal/providers/providerstest"
)

const (
	tid = "72f988bf-86f1-41af-91ab-2d7cd011db47"
	oid = "00000000-0000-0000-66f3-3332eca7ea81"
)

var (
	ada    = oauthtest.Person{Sub: "1001", Email: "ada@gmail.com", Name: "Ada Lovelace"}
	adaMS  = oauthtest.Person{Sub: "pairwise", Tenant: tid, Object: oid, PreferredUsername: "ada@contoso.com", Name: "Ada Lovelace"}
	budget = func() *providerstest.Budget { return &providerstest.Budget{} }
)

// apps is the providers' applications' record as a map.
type apps map[string][2]string

func (a apps) MailApp(_ context.Context, name string) (string, string, bool, error) {
	v, ok := a[name]
	return v[0], v[1], ok, nil
}

// played is a Client against a played Google and Microsoft, both set and
// open.
func played(t *testing.T) (*oauth.Client, *oauthtest.Server) {
	t.Helper()
	p := oauthtest.New()
	cfg := providers.Closed()
	cfg.Open, cfg.OutlookOpen = true, true
	cfg.GoogleClientID, cfg.MicrosoftClientID = p.GoogleClient, p.MicrosoftClient
	return oauth.New(oauth.Config{
		HTTP: p.Transport(), Providers: cfg, RedirectURL: p.Redirect,
		Apps: apps{oauth.AppGoogle: {p.GoogleClient, p.Secret}, oauth.AppMicrosoft: {p.MicrosoftClient, p.Secret}},
	}), p
}

// trip begins a trip and plays the person: the code and what Begin made.
func trip(t *testing.T, c *oauth.Client, p *oauthtest.Server, kind contracts.MailboxKind, who oauthtest.Person, edit func(url.Values)) (string, oauth.Started) {
	t.Helper()
	state := oauth.NewState()
	s, err := c.Begin(kind, state)
	if err != nil {
		t.Fatal(err)
	}
	address := s.URL
	if edit != nil {
		u, _ := url.Parse(s.URL)
		q := u.Query()
		edit(q)
		u.RawQuery = q.Encode()
		address = u.String()
	}
	back, err := p.Authorize(kind, address, who)
	if err != nil {
		t.Fatal(err)
	}
	if back.Get("state") != state {
		t.Fatal("the state did not come back")
	}
	return back.Get("code"), s
}

func TestBeginAsksExactly(t *testing.T) {
	c, p := played(t)
	state := oauth.NewState()
	for _, tc := range []struct {
		kind contracts.MailboxKind
		base string
		want url.Values
	}{
		{contracts.MailboxGmail, oauth.GoogleAuthorize, url.Values{
			"response_type": {"code"}, "client_id": {p.GoogleClient}, "redirect_uri": {p.Redirect},
			"scope": {"openid email https://www.googleapis.com/auth/gmail.readonly"}, "access_type": {"offline"},
			"prompt": {"consent"}, "include_granted_scopes": {"false"}, "state": {state}, "code_challenge_method": {"S256"},
		}},
		// T202: exactly openid email profile offline_access Mail.Read.
		{contracts.MailboxOutlook, oauth.MicrosoftAuthorize, url.Values{
			"response_type": {"code"}, "response_mode": {"query"}, "client_id": {p.MicrosoftClient}, "redirect_uri": {p.Redirect},
			"scope": {"openid email profile offline_access https://graph.microsoft.com/Mail.Read"}, "prompt": {"select_account"},
			"state": {state}, "code_challenge_method": {"S256"},
		}},
	} {
		s, err := c.Begin(tc.kind, state)
		if err != nil {
			t.Fatal(err)
		}
		u, _ := url.Parse(s.URL)
		q := u.Query()
		if u.Scheme+"://"+u.Host+u.Path != tc.base {
			t.Fatalf("%s: %s", tc.kind, s.URL)
		}
		if q.Get("nonce") != s.Nonce || len(s.Nonce) != 43 || len(q.Get("code_challenge")) != 43 || s.Verifier == "" {
			t.Fatalf("%s: nonce or challenge", tc.kind)
		}
		q.Del("nonce")
		q.Del("code_challenge")
		if fmt.Sprint(q) != fmt.Sprint(tc.want) {
			t.Fatalf("%s:\n got %v\nwant %v", tc.kind, q, tc.want)
		}
	}
	if _, err := c.Begin(contracts.MailboxIMAP, state); err == nil {
		t.Fatal("IMAP has no trip")
	}
	if _, err := c.Begin(contracts.MailboxGmail, "short"); err == nil {
		t.Fatal("a state of another shape")
	}
	cfg := providers.Closed()
	none := oauth.New(oauth.Config{HTTP: p.Transport(), Providers: cfg, RedirectURL: p.Redirect})
	if _, err := none.Begin(contracts.MailboxOutlook, state); !errors.Is(err, oauth.ErrNotReady) {
		t.Fatalf("no client identifier: %v", err)
	}
}

func TestExchange(t *testing.T) {
	c, p := played(t)
	code, s := trip(t, c, p, contracts.MailboxGmail, ada, nil)
	g, err := c.Exchange(context.Background(), contracts.MailboxGmail, code, s, budget())
	if err != nil {
		t.Fatal(err)
	}
	if g.Subject.Canonical() != "gmail:1001" || g.Display != "ada@gmail.com" || g.RefreshToken.IsZero() || g.AccessToken.IsZero() ||
		!slices.Equal(g.Scopes, []string{"email", oauth.GmailReadonly, "openid"}) || g.ExpiresAt.IsZero() {
		t.Fatalf("%+v %v", g, g.Scopes)
	}
	// The secret and the verifier went to the token endpoint, and nothing
	// else of the trip.
	seen := p.Seen()
	form := seen[0].Form
	if seen[0].Host != oauthtest.GoogleTokenHost || form.Get("client_secret") != p.Secret || form.Get("code_verifier") != s.Verifier ||
		form.Get("redirect_uri") != p.Redirect || form.Has("nonce") || form.Has("scope") {
		t.Fatalf("%+v", seen[0])
	}
	// A code works once (T72): the provider has redeemed it.
	if _, err := c.Exchange(context.Background(), contracts.MailboxGmail, code, s, budget()); !errors.Is(err, contracts.ErrConnectFailed) {
		t.Fatal(err)
	}

	code, s = trip(t, c, p, contracts.MailboxOutlook, adaMS, nil)
	g, err = c.Exchange(context.Background(), contracts.MailboxOutlook, code, s, budget())
	if err != nil {
		t.Fatal(err)
	}
	if g.Subject.Canonical() != "outlook:"+tid+":"+oid || g.Display != "ada@contoso.com" || !slices.Equal(g.Scopes, []string{"mail.read"}) {
		t.Fatalf("%+v", g)
	}
	// The names profile adds are never in what is returned (T202).
	if out := fmt.Sprintf("%+v %#v", *g, *g); strings.Contains(out, "Ada") || strings.Contains(out, "Lovelace") {
		t.Fatalf("a name: %s", out)
	}
}

// TestExchangeChecks is T8, T115's identity and T202's trip without profile.
func TestExchangeChecks(t *testing.T) {
	old := time.Now().Add(-11 * time.Minute).Unix()
	cases := []struct {
		name   string
		kind   contracts.MailboxKind
		claims func(map[string]any)
		answer func(map[string]any)
		edit   func(url.Values)
	}{
		{name: "another audience", kind: contracts.MailboxGmail, claims: func(c map[string]any) { c["aud"], c["azp"] = "other", "other" }},
		{name: "another nonce", kind: contracts.MailboxGmail, claims: func(c map[string]any) { c["nonce"] = "other" }},
		{name: "another issuer", kind: contracts.MailboxGmail, claims: func(c map[string]any) { c["iss"] = "https://evil.example" }},
		{name: "an iat older than ten minutes, unexpired", kind: contracts.MailboxGmail, claims: func(c map[string]any) { c["iat"] = old }},
		{name: "an iat in the future beyond the skew", kind: contracts.MailboxOutlook, claims: func(c map[string]any) {
			c["iat"] = time.Now().Add(5 * time.Minute).Unix()
		}},
		{name: "no refresh token", kind: contracts.MailboxGmail, answer: func(m map[string]any) { delete(m, "refresh_token") }},
		{name: "no ID token", kind: contracts.MailboxGmail, answer: func(m map[string]any) { delete(m, "id_token") }},
		{name: "oid missing", kind: contracts.MailboxOutlook, claims: func(c map[string]any) { delete(c, "oid") }},
		{name: "tid missing", kind: contracts.MailboxOutlook, claims: func(c map[string]any) { delete(c, "tid") }},
		{name: "a trip asking without profile has no oid", kind: contracts.MailboxOutlook, edit: func(q url.Values) {
			q.Set("scope", "openid email offline_access https://graph.microsoft.com/Mail.Read")
		}},
		{name: "a bad signature", kind: contracts.MailboxGmail, answer: func(m map[string]any) {
			tok := m["id_token"].(string)
			m["id_token"] = tok[:len(tok)-6] + "AAAAAA"
		}},
		{name: "a token type not Bearer", kind: contracts.MailboxGmail, answer: func(m map[string]any) { m["token_type"] = "mac" }},
		{name: "no expiry", kind: contracts.MailboxGmail, answer: func(m map[string]any) { delete(m, "expires_in") }},
		{name: "a scope that is not a string", kind: contracts.MailboxGmail, answer: func(m map[string]any) { m["scope"] = 1 }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, p := played(t)
			who := ada
			if tc.kind == contracts.MailboxOutlook {
				who = adaMS
			}
			p.EditClaims = func(_ contracts.MailboxKind, _ string, claims map[string]any) {
				if tc.claims != nil {
					tc.claims(claims)
				}
			}
			p.Edit = func(_ contracts.MailboxKind, _ string, m map[string]any) {
				if tc.answer != nil {
					tc.answer(m)
				}
			}
			code, s := trip(t, c, p, tc.kind, who, tc.edit)
			g, err := c.Exchange(context.Background(), tc.kind, code, s, budget())
			if !errors.Is(err, contracts.ErrConnectFailed) || g != nil {
				t.Fatalf("taken: %+v, %v", g, err)
			}
			// No word of the provider in the refusal.
			if strings.Contains(err.Error(), "AADSTS") || strings.Contains(err.Error(), "ada") {
				t.Fatal(err)
			}
		})
	}
}

// TestExchangeScopes is T9, T115 and T203 at the first exchange.
func TestExchangeScopes(t *testing.T) {
	for _, tc := range []struct {
		kind  contracts.MailboxKind
		scope string
		omit  bool
		want  []string
	}{
		{kind: contracts.MailboxGmail, scope: "openid https://www.googleapis.com/auth/userinfo.email https://www.googleapis.com/auth/gmail.readonly", want: []string{"email", oauth.GmailReadonly, "openid"}},
		{kind: contracts.MailboxGmail, scope: "email " + oauth.GmailReadonly, want: []string{"email", oauth.GmailReadonly}},
		{kind: contracts.MailboxGmail, omit: true, want: []string{"email", oauth.GmailReadonly, "openid"}},
		{kind: contracts.MailboxGmail, scope: "openid email"},
		{kind: contracts.MailboxGmail, scope: ""},
		{kind: contracts.MailboxGmail, scope: "openid " + oauth.GmailReadonly + " https://www.googleapis.com/auth/gmail.modify"},
		{kind: contracts.MailboxOutlook, scope: "Mail.Read", want: []string{"mail.read"}},
		{kind: contracts.MailboxOutlook, scope: "https%3A%2F%2Fgraph.microsoft.com%2Fmail.read offline_access", want: []string{"mail.read"}},
		{kind: contracts.MailboxOutlook, scope: "Mail.Read User.Read", want: []string{"mail.read", "user.read"}},
		{kind: contracts.MailboxOutlook, omit: true, want: []string{"mail.read"}},
		{kind: contracts.MailboxOutlook, scope: "Mail.ReadWrite"},
		{kind: contracts.MailboxOutlook, scope: "Mail.Read Mail.Send"},
		{kind: contracts.MailboxOutlook, scope: ""},
		{kind: contracts.MailboxOutlook, scope: "offline_access openid"},
	} {
		t.Run(string(tc.kind)+" "+tc.scope, func(t *testing.T) {
			c, p := played(t)
			p.GoogleScope = func(string, []string) (string, bool) { return tc.scope, tc.omit }
			p.MicrosoftScope = func(string, []string) (string, bool) { return tc.scope, tc.omit }
			who := ada
			if tc.kind == contracts.MailboxOutlook {
				who = adaMS
			}
			code, s := trip(t, c, p, tc.kind, who, nil)
			g, err := c.Exchange(context.Background(), tc.kind, code, s, budget())
			if tc.want == nil {
				if !errors.Is(err, contracts.ErrScopeNotGranted) || g != nil {
					t.Fatalf("taken: %+v %v", g, err)
				}
				return
			}
			if err != nil || !slices.Equal(g.Scopes, tc.want) {
				t.Fatalf("%v %v", g, err)
			}
		})
	}
}

func TestExchangeRefusesBeforeSending(t *testing.T) {
	c, p := played(t)
	b := budget()
	s := oauth.Started{Verifier: "v", Nonce: "n"}
	for _, code := range []string{"", strings.Repeat("c", 8<<10+1)} {
		if _, err := c.Exchange(context.Background(), contracts.MailboxGmail, code, s, b); !errors.Is(err, contracts.ErrConnectFailed) {
			t.Fatal(err)
		}
	}
	if _, err := c.Exchange(context.Background(), contracts.MailboxGmail, "code", oauth.Started{}, b); !errors.Is(err, contracts.ErrConnectFailed) {
		t.Fatal(err)
	}
	// A secret set for another client identifier than the image's is not
	// ready: nothing is sent with it.
	cfg := providers.Closed()
	cfg.Open, cfg.GoogleClientID = true, p.GoogleClient
	other := oauth.New(oauth.Config{HTTP: p.Transport(), Providers: cfg, RedirectURL: p.Redirect, Apps: apps{oauth.AppGoogle: {"another", p.Secret}}})
	if other.Ready(context.Background(), contracts.MailboxGmail) || other.Ready(context.Background(), contracts.MailboxOutlook) {
		t.Fatal("ready for another identifier")
	}
	if _, err := other.Exchange(context.Background(), contracts.MailboxGmail, "code", s, b); !errors.Is(err, contracts.ErrConnectFailed) {
		t.Fatal(err)
	}
	if len(p.Seen()) != 0 || b.Count() != 0 {
		t.Fatalf("sent: %v, charged %d", p.Seen(), b.Count())
	}
	if !c.Ready(context.Background(), contracts.MailboxGmail) || !c.Ready(context.Background(), contracts.MailboxOutlook) {
		t.Fatal("not ready")
	}
	// A refused budget sends nothing.
	b.Refuse(providers.ErrThrottled)
	code, st := trip(t, c, p, contracts.MailboxGmail, ada, nil)
	if _, err := c.Exchange(context.Background(), contracts.MailboxGmail, code, st, b); !errors.Is(err, contracts.ErrConnectFailed) {
		t.Fatal(err)
	}
	if len(p.Seen()) != 0 {
		t.Fatal("sent past a refused budget")
	}
}

func TestRefreshGoogle(t *testing.T) {
	c, p := played(t)
	stored := []string{"email", oauth.GmailReadonly, "openid"}
	rt := p.RefreshToken(contracts.MailboxGmail, ada, oauth.GoogleScopes)
	r := providers.Refresh{Kind: contracts.MailboxGmail, RefreshToken: providers.NewSecret(rt), Scopes: stored}
	got, err := c.Refresh(context.Background(), r, budget())
	if err != nil || got.AccessToken.IsZero() || !got.RefreshToken.IsZero() || !slices.Equal(got.Scopes, stored) {
		t.Fatalf("%+v %v", got, err)
	}
	if f := p.Seen()[0].Form; f.Has("scope") || f.Get("refresh_token") != rt || f.Get("grant_type") != "refresh_token" {
		t.Fatalf("%v", f)
	}
	// An omitted scope is the stored set, which must hold all the same
	// (T115); an empty one refused.
	p.GoogleScope = func(string, []string) (string, bool) { return "", true }
	if got, err := c.Refresh(context.Background(), r, budget()); err != nil || !slices.Equal(got.Scopes, stored) {
		t.Fatal(got, err)
	}
	narrow := r
	narrow.Scopes = []string{"openid"}
	if _, err := c.Refresh(context.Background(), narrow, budget()); !errors.Is(err, providers.ErrScopeRefused) {
		t.Fatal(err)
	}
	p.GoogleScope = func(string, []string) (string, bool) { return "", false }
	if _, err := c.Refresh(context.Background(), r, budget()); !errors.Is(err, providers.ErrScopeRefused) {
		t.Fatal(err)
	}
	p.GoogleScope = func(string, []string) (string, bool) {
		return "openid " + oauth.GmailReadonly + " https://mail.google.com/", false
	}
	if _, err := c.Refresh(context.Background(), r, budget()); !errors.Is(err, providers.ErrScopeRefused) {
		t.Fatal(err)
	}
	p.GoogleScope = nil
	// A rotated token is returned.
	p.Edit = func(_ contracts.MailboxKind, _ string, m map[string]any) { m["refresh_token"] = "rotated-token" }
	if got, err := c.Refresh(context.Background(), r, budget()); err != nil || got.RefreshToken.Reveal() != "rotated-token" {
		t.Fatal(got, err)
	}
	p.Edit = nil
	// invalid_grant breaks the grant (T115).
	p.Revoke(contracts.MailboxGmail, ada)
	if _, err := c.Refresh(context.Background(), r, budget()); !errors.Is(err, providers.ErrInvalidGrant) {
		t.Fatal(err)
	}
}

func TestRefreshFailures(t *testing.T) {
	c, p := played(t)
	rt := p.RefreshToken(contracts.MailboxGmail, ada, oauth.GoogleScopes)
	r := providers.Refresh{Kind: contracts.MailboxGmail, RefreshToken: providers.NewSecret(rt), Scopes: []string{oauth.GmailReadonly}}
	for _, tc := range []struct {
		a    *oauthtest.Answer
		want error
	}{
		{&oauthtest.Answer{Status: 429, Header: http.Header{"Retry-After": {"30"}}}, providers.Throttled(30 * time.Second)},
		{&oauthtest.Answer{Status: 503}, providers.ErrUnavailable},
		{&oauthtest.Answer{Status: 400, Body: `{"error":"invalid_client","error_description":"words"}`}, providers.ErrUnavailable},
		{&oauthtest.Answer{Status: 401, Body: `{"error":"invalid_grant"}`}, providers.ErrInvalidGrant},
		{&oauthtest.Answer{Status: 302}, providers.ErrUnavailable},
		// Review of #304, finding 2's sibling: an answer that is not a
		// success is its status, whatever its body holds past the bound.
		{&oauthtest.Answer{Status: 429, Header: http.Header{"Retry-After": {"30"}}, Body: strings.Repeat(" ", oauth.MaxTokenAnswer+1)}, providers.Throttled(30 * time.Second)},
		{&oauthtest.Answer{Status: 503, Body: strings.Repeat(" ", oauth.MaxTokenAnswer+1)}, providers.ErrUnavailable},
		{&oauthtest.Answer{Status: 401, Body: `{"error":"invalid_grant"}` + strings.Repeat(" ", oauth.MaxTokenAnswer)}, providers.ErrUnavailable},
		{&oauthtest.Answer{Status: 400, Body: `{"error":"invalid_grant","error":"invalid_client"}`}, providers.ErrUnavailable},
		{&oauthtest.Answer{Status: 400, Body: `{"error":"invalid_grant","ERROR":"invalid_client"}`}, providers.ErrUnavailable},
		{&oauthtest.Answer{Status: 200, Body: strings.Repeat(" ", oauth.MaxTokenAnswer+1)}, providers.ErrBounds},
		{&oauthtest.Answer{Status: 200, Body: `{"access_token":"a","access_token":"b","token_type":"Bearer","expires_in":1}`}, providers.ErrBounds},
		{&oauthtest.Answer{Status: 200, Body: `{"access_token":"a b","token_type":"Bearer","expires_in":1}`}, providers.ErrBounds},
		{&oauthtest.Answer{Status: 200, Body: `{"access_token":"a","token_type":"Bearer","expires_in":999999999}`}, providers.ErrBounds},
	} {
		p.Fault = func(contracts.MailboxKind, string) *oauthtest.Answer { return tc.a }
		_, err := c.Refresh(context.Background(), r, budget())
		if !errors.Is(err, tc.want) {
			t.Fatalf("%d: %v, want %v", tc.a.Status, err, tc.want)
		}
		var f *providers.Failure
		if errors.As(err, &f) && f.Outcome == providers.OutcomeThrottled && f.RetryAfter != 30*time.Second {
			t.Fatalf("retry after %v", f.RetryAfter)
		}
	}
	// No refresh token, an Outlook refresh without its identity, an
	// application not set.
	if _, err := c.Refresh(context.Background(), providers.Refresh{Kind: contracts.MailboxGmail}, budget()); !errors.Is(err, providers.ErrInvalidGrant) {
		t.Fatal(err)
	}
	if _, err := c.Refresh(context.Background(), providers.Refresh{Kind: contracts.MailboxOutlook, RefreshToken: providers.NewSecret("x"), Tenant: tid}, budget()); !errors.Is(err, providers.ErrInvalidGrant) {
		t.Fatal(err)
	}
	if _, err := c.Refresh(context.Background(), providers.Refresh{Kind: contracts.MailboxOutlook, RefreshToken: providers.NewSecret("x"), Tenant: "common", Object: oid}, budget()); !errors.Is(err, providers.ErrInvalidGrant) {
		t.Fatal(err)
	}
	off := oauth.New(oauth.Config{HTTP: p.Transport(), Providers: providers.Closed(), RedirectURL: p.Redirect})
	if _, err := off.Refresh(context.Background(), r, budget()); providers.OutcomeOf(err) != providers.OutcomeOff {
		t.Fatal(err)
	}
	// A transport that fails.
	p.Fault = nil
	broken := oauth.New(oauth.Config{HTTP: failing{}, Providers: func() providers.Config {
		cfg := providers.Closed()
		cfg.Open, cfg.GoogleClientID = true, p.GoogleClient
		return cfg
	}(), RedirectURL: p.Redirect, Apps: apps{oauth.AppGoogle: {p.GoogleClient, p.Secret}}})
	if _, err := broken.Refresh(context.Background(), r, budget()); !errors.Is(err, providers.ErrUnavailable) {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.Refresh(ctx, r, budget()); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

type failing struct{}

func (failing) RoundTrip(*http.Request) (*http.Response, error) { return nil, errors.New("down") }

// TestRefreshMicrosoft is T204, T150's identity, and T203 at a refresh.
func TestRefreshMicrosoft(t *testing.T) {
	stored := []string{"mail.read"}
	setup := func(t *testing.T) (*oauth.Client, *oauthtest.Server, providers.Refresh, string) {
		c, p := played(t)
		rt := p.RefreshToken(contracts.MailboxOutlook, adaMS, oauth.MicrosoftScopes)
		return c, p, providers.Refresh{Kind: contracts.MailboxOutlook, RefreshToken: providers.NewSecret(rt), Scopes: stored, Tenant: tid, Object: oid}, rt
	}
	t.Run("asks exactly, at the tenant, and takes a valid ID token without a nonce", func(t *testing.T) {
		c, p, r, rt := setup(t)
		got, err := c.Refresh(context.Background(), r, budget())
		if err != nil || got.AccessToken.IsZero() || got.RefreshToken.IsZero() || got.RefreshToken.Reveal() == rt || !slices.Equal(got.Scopes, stored) {
			t.Fatalf("%+v %v", got, err)
		}
		seen := p.Seen()
		if seen[0].Path != "/"+tid+"/oauth2/v2.0/token" || seen[0].Form.Get("scope") != "openid profile offline_access https://graph.microsoft.com/Mail.Read" {
			t.Fatalf("%+v", seen[0])
		}
		for _, s := range seen {
			if strings.HasPrefix(s.Path, "/common/oauth2") {
				t.Fatal("a refresh at common")
			}
		}
	})
	for _, tc := range []struct {
		name   string
		claims func(map[string]any)
		answer func(map[string]any)
		want   error
	}{
		{name: "no ID token", answer: func(m map[string]any) { delete(m, "id_token") }, want: providers.ErrIdentity},
		{name: "a bad signature", answer: func(m map[string]any) {
			tok := m["id_token"].(string)
			m["id_token"] = tok[:len(tok)-6] + "AAAAAA"
		}, want: providers.ErrIdentity},
		{name: "another issuer", claims: func(c map[string]any) { c["iss"] = "https://login.microsoftonline.com/common/v2.0" }, want: providers.ErrIdentity},
		{name: "another audience", claims: func(c map[string]any) { c["aud"] = "other" }, want: providers.ErrIdentity},
		{name: "an iat in the future", claims: func(c map[string]any) { c["iat"] = time.Now().Add(3 * time.Minute).Unix() }, want: providers.ErrIdentity},
		{name: "an iat older than ten minutes", claims: func(c map[string]any) { c["iat"] = time.Now().Add(-11 * time.Minute).Unix() }, want: providers.ErrIdentity},
		{name: "no oid", claims: func(c map[string]any) { delete(c, "oid") }, want: providers.ErrIdentity},
		{name: "another oid", claims: func(c map[string]any) { c["oid"] = "11111111-0000-0000-0000-000000000000" }, want: providers.ErrIdentityMismatch},
		{name: "another tid", claims: func(c map[string]any) {
			other := "11111111-2222-4333-8444-555555555555"
			c["tid"], c["iss"] = other, "https://login.microsoftonline.com/"+other+"/v2.0"
		}, want: providers.ErrIdentityMismatch},
		{name: "scopes broadened", answer: func(m map[string]any) { m["scope"] = "Mail.Read Mail.Send" }, want: providers.ErrScopeRefused},
		{name: "scopes narrowed", answer: func(m map[string]any) { m["scope"] = "User.Read" }, want: providers.ErrScopeRefused},
		{name: "an empty scope", answer: func(m map[string]any) { m["scope"] = "" }, want: providers.ErrScopeRefused},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, p, r, _ := setup(t)
			p.EditClaims = func(_ contracts.MailboxKind, _ string, claims map[string]any) {
				if tc.claims != nil {
					tc.claims(claims)
				}
			}
			p.Edit = func(_ contracts.MailboxKind, _ string, m map[string]any) {
				if tc.answer != nil {
					tc.answer(m)
				}
			}
			got, err := c.Refresh(context.Background(), r, budget())
			if !errors.Is(err, tc.want) {
				t.Fatalf("%v, want %v", err, tc.want)
			}
			// Nothing of the answer is used: no token, rotated or not.
			if !got.AccessToken.IsZero() || !got.RefreshToken.IsZero() {
				t.Fatal("a refused answer was used")
			}
		})
	}
	t.Run("an omitted scope is the refresh's own set", func(t *testing.T) {
		c, p, r, _ := setup(t)
		p.MicrosoftScope = func(string, []string) (string, bool) { return "", true }
		if got, err := c.Refresh(context.Background(), r, budget()); err != nil || !slices.Equal(got.Scopes, stored) {
			t.Fatal(got, err)
		}
	})
	t.Run("Microsoft's renderings at a refresh (T203)", func(t *testing.T) {
		c, p, r, _ := setup(t)
		for _, v := range []string{"https%3a%2f%2fgraph.microsoft.com%2fmail.read", "MAIL.READ %20openid", "mail.read mail.read"} {
			p.MicrosoftScope = func(string, []string) (string, bool) { return v, false }
			if got, err := c.Refresh(context.Background(), r, budget()); err != nil || !slices.Equal(got.Scopes, stored) {
				t.Fatal(v, got, err)
			}
		}
		p.MicrosoftScope = func(string, []string) (string, bool) { return "mail.read+offline_access", false }
		if _, err := c.Refresh(context.Background(), r, budget()); !errors.Is(err, providers.ErrScopeRefused) {
			t.Fatal(err)
		}
	})
	t.Run("keys that cannot be read are no identity refusal", func(t *testing.T) {
		_, p, r, _ := setup(t)
		cfg := providers.Closed()
		cfg.Open, cfg.OutlookOpen, cfg.GoogleClientID, cfg.MicrosoftClientID = true, true, p.GoogleClient, p.MicrosoftClient
		c := oauth.New(oauth.Config{
			HTTP: p.Transport(), Providers: cfg, RedirectURL: p.Redirect, MicrosoftKeys: "https://login.microsoftonline.com/nowhere",
			Apps: apps{oauth.AppMicrosoft: {p.MicrosoftClient, p.Secret}},
		})
		if _, err := c.Refresh(context.Background(), r, budget()); !errors.Is(err, providers.ErrUnavailable) {
			t.Fatal(err)
		}
	})
}

// TestRedirectError is T10's reading of the redirect.
func TestRedirectError(t *testing.T) {
	for _, tc := range []struct {
		kind              contracts.MailboxKind
		code, description string
		want              *contracts.Error
	}{
		{contracts.MailboxOutlook, "access_denied", "AADSTS65001: The user or administrator has not consented", contracts.ErrAdminApprovalNeeded},
		{contracts.MailboxOutlook, "consent_required", "AADSTS90094: Admin consent is required.", contracts.ErrAdminApprovalNeeded},
		{contracts.MailboxOutlook, "", "AADSTS90094:", contracts.ErrAdminApprovalNeeded},
		{contracts.MailboxOutlook, "access_denied", "AADSTS65004: User declined to consent", contracts.ErrConnectFailed},
		{contracts.MailboxOutlook, "access_denied", "The request failed: AADSTS65001: later in the text", contracts.ErrConnectFailed},
		{contracts.MailboxOutlook, "access_denied", "aadsts65001: lower case", contracts.ErrConnectFailed},
		{contracts.MailboxOutlook, "access_denied", " AADSTS65001: spaced", contracts.ErrConnectFailed},
		{contracts.MailboxOutlook, "access_denied", "AADSTS65001 without its colon", contracts.ErrConnectFailed},
		{contracts.MailboxOutlook, "access_denied", "", contracts.ErrConnectFailed},
		{contracts.MailboxGmail, "access_denied", "", contracts.ErrConnectCancelled},
		{contracts.MailboxGmail, "access_denied", "AADSTS65001: not Google's", contracts.ErrConnectCancelled},
		{contracts.MailboxGmail, "server_error", "", contracts.ErrConnectFailed},
	} {
		if got := oauth.RedirectError(tc.kind, tc.code, tc.description); got != tc.want {
			t.Errorf("%s %q %q: %v", tc.kind, tc.code, tc.description, got)
		}
	}
}

func TestRefreshShapes(t *testing.T) {
	c, p := played(t)
	rt := p.RefreshToken(contracts.MailboxGmail, ada, oauth.GoogleScopes)
	r := providers.Refresh{Kind: contracts.MailboxGmail, RefreshToken: providers.NewSecret(rt), Scopes: []string{oauth.GmailReadonly}}
	// A Retry-After that is not whole seconds is none.
	p.Fault = func(contracts.MailboxKind, string) *oauthtest.Answer {
		return &oauthtest.Answer{Status: 429, Header: http.Header{"Retry-After": {"Wed, 21 Oct 2026 07:28:00 GMT"}}}
	}
	var f *providers.Failure
	if _, err := c.Refresh(context.Background(), r, budget()); !errors.As(err, &f) || f.Outcome != providers.OutcomeThrottled || f.RetryAfter != 0 {
		t.Fatal(err)
	}
	p.Fault = nil
	// A tenant that is no lower-case GUID is never asked.
	for _, tenant := range []string{strings.ToUpper(tid), tid[:8] + "x" + tid[9:], "zzzzzzzz-86f1-41af-91ab-2d7cd011db47"} {
		if _, err := c.Refresh(context.Background(), providers.Refresh{Kind: contracts.MailboxOutlook, RefreshToken: providers.NewSecret("x"), Tenant: tenant, Object: oid}, budget()); !errors.Is(err, providers.ErrInvalidGrant) {
			t.Fatal(tenant, err)
		}
	}
	// An access token too long, or a refresh token that is not one.
	for _, edit := range []func(map[string]any){
		func(m map[string]any) { m["access_token"] = strings.Repeat("a", 8<<10+1) },
		func(m map[string]any) { m["refresh_token"] = 7 },
	} {
		p.Edit = func(_ contracts.MailboxKind, _ string, m map[string]any) { edit(m) }
		if _, err := c.Refresh(context.Background(), r, budget()); !errors.Is(err, providers.ErrBounds) {
			t.Fatal(err)
		}
	}
	if len(p.Seen()) == 0 {
		t.Fatal("nothing asked")
	}
}
