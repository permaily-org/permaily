// Package oauth is Permaily as an OAuth client of Google and Microsoft, for
// reading a person's mail (ADR 0042, "Connecting with Google and
// Microsoft"): the trip's provider address with PKCE (S256), a state and a
// nonce (Begin, Trips); the code's exchange and its checks (Exchange); and
// refresh (Refresh, providers.Tokens). It is the opposite direction to
// internal/oauth, where Permaily is the authorization server.
//
// Every request goes through the provider egress (internal/providers/egress)
// the caller gives as HTTP, which checks it against the image's policy
// before it connects; every answer is read bounded and typed, and nothing a
// provider wrote is repeated in an error or a log line. A refresh token or
// an access token leaves this package only as a providers.Secret.
package oauth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/idp"
	"github.com/permaily-org/permaily/internal/jws"
	"github.com/permaily-org/permaily/internal/providers"
)

// The providers' addresses (ADR 0042, "The trip", and "Egress"). The
// browser goes to the two authorize addresses; the enclave reaches the
// rest, through the egress, whose policy holds exactly these.
//
//nolint:gosec // public addresses: "Token" names an endpoint here, not a secret
const (
	GoogleAuthorize    = "https://accounts.google.com/o/oauth2/v2/auth"
	GoogleToken        = "https://oauth2.googleapis.com/token"
	MicrosoftAuthorize = "https://login.microsoftonline.com/common/oauth2/v2.0/authorize"
	// MicrosoftToken is the first exchange's token endpoint; a refresh goes
	// to the tenant's own (microsoftTenantToken), never common.
	MicrosoftToken = "https://login.microsoftonline.com/common/oauth2/v2.0/token"
)

// microsoftTenantToken is the token endpoint of a tenant, for a refresh.
func microsoftTenantToken(tid string) string {
	return "https://login.microsoftonline.com/" + tid + "/oauth2/v2.0/token"
}

// The mail applications in the providers' applications' record (ADR 0042,
// "The applications"), separate from signing in's.
const (
	AppGoogle    = "google-mail"
	AppMicrosoft = "microsoft-mail"
)

// Bounds of an exchange (ADR 0042, "The trip", step 4).
const (
	// MaxTokenAnswer is the most of a token endpoint's answer read.
	MaxTokenAnswer = 16 << 10
	// maxCode bounds an authorization code; maxToken an access or refresh
	// token, as the grant's codec bounds a refresh token.
	maxCode  = 8 << 10
	maxToken = 4096
	// maxAccessToken bounds an access token: Microsoft's are JWTs of a few
	// kilobytes.
	maxAccessToken = 8 << 10
	// maxExpiresIn bounds an access token's lifetime as answered.
	maxExpiresIn = 2 * 24 * 60 * 60
	// TripLife is how long a trip is kept: ten minutes, the bound on its ID
	// token's iat too (G17).
	TripLife = 10 * time.Minute
	// iatWindow is how long before its request an ID token may have been
	// made.
	iatWindow = 10 * time.Minute
)

// Apps reads the mail applications' secrets from the providers'
// applications' record (ADR 0017, ADR 0042, "The applications"):
// *accounts.Service implements it.
type Apps interface {
	// MailApp is the application set for app (AppGoogle or AppMicrosoft):
	// its client identifier and secret, and whether one is set.
	MailApp(ctx context.Context, app string) (clientID, secret string, set bool, err error)
}

// Config is what a Client is made of.
type Config struct {
	// HTTP is the provider egress's transport (egress.Transport): every
	// request of this package goes through it.
	HTTP http.RoundTripper
	// Providers is the image's providers configuration: its client
	// identifiers are the only ones used (choice 1).
	Providers providers.Config
	// Apps are where the secrets are read, at each use.
	Apps Apps
	// RedirectURL is https://app.<domain>/api/v1/mailboxes/connect/callback.
	RedirectURL string
	// Now is the clock (time.Now).
	Now func() time.Time
	// GoogleKeys and MicrosoftKeys replace where the ID tokens' keys are
	// read (tests); empty for the real ones.
	GoogleKeys, MicrosoftKeys string
}

// Client is the OAuth client. Make it with New; it is safe for concurrent
// use.
type Client struct {
	cfg    Config
	client *http.Client
	keys   map[contracts.MailboxKind]*idp.MailKeys
}

// New makes a Client.
func New(cfg Config) *Client {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	// A provider that sends the request elsewhere is not followed (the
	// egress refuses a redirect too), and no cookie is kept.
	client := &http.Client{
		Transport:     cfg.HTTP,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	google, microsoft := idp.GoogleKeys, idp.MicrosoftKeys
	if cfg.GoogleKeys != "" {
		google = cfg.GoogleKeys
	}
	if cfg.MicrosoftKeys != "" {
		microsoft = cfg.MicrosoftKeys
	}
	return &Client{cfg: cfg, client: client, keys: map[contracts.MailboxKind]*idp.MailKeys{
		contracts.MailboxGmail:   {HTTP: client, Address: google, Now: cfg.Now},
		contracts.MailboxOutlook: {HTTP: client, Address: microsoft, Now: cfg.Now},
	}}
}

// ErrNotReady says a kind's application is not ready: its secret is not
// set, or is set for another client identifier than the image's.
var ErrNotReady = errors.New("oauth: the provider's mail application is not set for this image")

// app is the client identifier and secret of kind's mail application: the
// image's identifier, and the secret set for that identifier.
func (c *Client) app(ctx context.Context, kind contracts.MailboxKind) (string, string, error) {
	name, want := AppGoogle, c.cfg.Providers.GoogleClientID
	if kind == contracts.MailboxOutlook {
		name, want = AppMicrosoft, c.cfg.Providers.MicrosoftClientID
	}
	if kind != contracts.MailboxGmail && kind != contracts.MailboxOutlook || want == "" || c.cfg.Apps == nil {
		return "", "", ErrNotReady
	}
	id, secret, set, err := c.cfg.Apps.MailApp(ctx, name)
	if err != nil {
		return "", "", err
	}
	if !set || id != want || secret == "" {
		return "", "", ErrNotReady
	}
	return id, secret, nil
}

// Ready says whether kind's mail application is set for the image's client
// identifier (ADR 0042, "Joint readiness"): Google's for Gmail, Microsoft's
// for Outlook. An error reading the record is not ready.
func (c *Client) Ready(ctx context.Context, kind contracts.MailboxKind) bool {
	_, _, err := c.app(ctx, kind)
	return err == nil
}

// Started is what Begin made: the provider's address, and what the trip
// keeps sealed to check the answer.
type Started struct {
	URL      string
	Verifier string
	Nonce    string
}

// Begin is the provider's address for a trip with state, exactly as ADR
// 0042's "The trip", step 2, writes it: the image's client identifier, the
// compiled scope, PKCE (S256) and a nonce.
func (c *Client) Begin(kind contracts.MailboxKind, state string) (Started, error) {
	if !ValidState(state) || c.cfg.RedirectURL == "" {
		return Started{}, errors.New("oauth: a trip needs a state and a redirect address")
	}
	s := Started{Verifier: random(), Nonce: random()}
	q := url.Values{
		"response_type":         {"code"},
		"redirect_uri":          {c.cfg.RedirectURL},
		"state":                 {state},
		"nonce":                 {s.Nonce},
		"code_challenge":        {challenge(s.Verifier)},
		"code_challenge_method": {"S256"},
	}
	var base string
	switch kind {
	case contracts.MailboxGmail:
		base = GoogleAuthorize
		q.Set("client_id", c.cfg.Providers.GoogleClientID)
		q.Set("scope", GoogleScopes)
		q.Set("access_type", "offline")
		q.Set("prompt", "consent")
		q.Set("include_granted_scopes", "false")
	case contracts.MailboxOutlook:
		base = MicrosoftAuthorize
		q.Set("client_id", c.cfg.Providers.MicrosoftClientID)
		q.Set("scope", MicrosoftScopes)
		q.Set("response_mode", "query")
		q.Set("prompt", "select_account")
	default:
		return Started{}, errors.New("oauth: only Gmail and Outlook are connected by a trip")
	}
	if q.Get("client_id") == "" {
		return Started{}, ErrNotReady
	}
	s.URL = base + "?" + q.Encode()
	return s, nil
}

// Granted is a checked exchange: who the provider account is, and its
// grant.
type Granted struct {
	Subject providers.Subject
	// Display is the provider's display address: untrusted, optional,
	// shown to the person only.
	Display      string
	RefreshToken providers.Secret
	AccessToken  providers.Secret
	ExpiresAt    time.Time
	// Scopes are the granted scopes, canonical and inside the allowlist.
	Scopes []string
}

// Exchange redeems a trip's code (ADR 0042, "The trip", steps 4 and 5): at
// the token endpoint with the secret and the verifier, through the egress,
// reading at most MaxTokenAnswer; then the ID token (signature, issuer,
// audience, nonce, iat within ten minutes and not in the future), a refresh
// token, the stable identity and the granted scopes. It answers
// contracts.ErrScopeNotGranted for scopes outside the allowlist and
// contracts.ErrConnectFailed for every other refusal, wrapped with a fixed
// word that holds nothing of the answer; nothing of a refused answer is
// returned.
func (c *Client) Exchange(ctx context.Context, kind contracts.MailboxKind, code string, s Started, b providers.Budget) (*Granted, error) {
	if code == "" || len(code) > maxCode || s.Verifier == "" || s.Nonce == "" {
		return nil, failed("the answer or the trip is incomplete")
	}
	id, secret, err := c.app(ctx, kind)
	if err != nil {
		return nil, failed("the application is not ready")
	}
	endpoint := GoogleToken
	if kind == contracts.MailboxOutlook {
		endpoint = MicrosoftToken
	}
	sent := c.cfg.Now()
	answer, err := c.token(ctx, endpoint, url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {c.cfg.RedirectURL},
		"client_id":     {id},
		"client_secret": {secret},
		"code_verifier": {s.Verifier},
	}, b)
	if err != nil {
		return nil, failed("the token endpoint did not answer a grant")
	}
	if answer.id == "" {
		return nil, failed("no ID token")
	}
	if answer.refresh == "" {
		return nil, failed("no refresh token")
	}
	who, err := c.keys[kind].Verify(ctx, idp.MailCheck{
		Provider: provider(kind), ClientID: id, Nonce: s.Nonce, IssuedAfter: sent.Add(-iatWindow), Charge: charge(b),
	}, answer.id)
	if err != nil {
		return nil, failed("the ID token was refused")
	}
	scopes, err := granted(kind, answer.scope, answer.hasScope, false, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", contracts.ErrScopeNotGranted, err)
	}
	subject := providers.Subject{Kind: kind, ID: who.Subject, Tenant: who.Tenant, Object: who.Object}
	if subject.Check() != nil {
		return nil, failed("the identity cannot be kept")
	}
	return &Granted{
		Subject: subject, Display: who.Display, RefreshToken: providers.NewSecret(answer.refresh),
		AccessToken: providers.NewSecret(answer.access), ExpiresAt: sent.Add(answer.expires), Scopes: scopes,
	}, nil
}

// failed is contracts.ErrConnectFailed with a fixed word of why.
func failed(why string) error { return fmt.Errorf("%w: %s", contracts.ErrConnectFailed, why) }

// granted canonicalises an answer's scope for kind, an omitted one meaning
// what that request asked (RFC 6749, section 5.1; ADR 0042, "Scopes"): at
// the first exchange the trip's set; at a Microsoft refresh, which names its
// scope, that set; at a Google refresh, which names none, the grant's
// stored set. Each is compared with the allowlist all the same.
func granted(kind contracts.MailboxKind, scope string, has, refresh bool, stored []string) ([]string, error) {
	switch {
	case has && kind == contracts.MailboxOutlook:
		return MicrosoftGranted(scope)
	case has:
		return GoogleGranted(scope)
	case kind == contracts.MailboxOutlook && refresh:
		return MicrosoftGranted(MicrosoftRefreshScopes)
	case kind == contracts.MailboxOutlook:
		return MicrosoftGranted(MicrosoftScopes)
	case refresh:
		return GoogleGranted(strings.Join(stored, " "))
	}
	return GoogleGranted(GoogleScopes)
}

func provider(kind contracts.MailboxKind) idp.Provider {
	if kind == contracts.MailboxOutlook {
		return idp.Microsoft
	}
	return idp.Google
}

func charge(b providers.Budget) func(context.Context) error {
	return func(ctx context.Context) error { return b.Charge(ctx, 1) }
}

// Refresh implements providers.Tokens (ADR 0042, "Scopes", "Tokens"):
// Google at its token endpoint; Microsoft at the tenant's own, asking
// MicrosoftRefreshScopes, its answer used only when its ID token passes the
// trip's checks but the nonce and names r.Tenant and r.Object.
func (c *Client) Refresh(ctx context.Context, r providers.Refresh, b providers.Budget) (providers.Refreshed, error) {
	if r.RefreshToken.IsZero() || r.Kind == contracts.MailboxOutlook && (r.Tenant == "" || r.Object == "") {
		return providers.Refreshed{}, providers.ErrInvalidGrant
	}
	id, secret, err := c.app(ctx, r.Kind)
	if err != nil {
		return providers.Refreshed{}, &providers.Failure{Outcome: providers.OutcomeOff}
	}
	form := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {r.RefreshToken.Reveal()},
		"client_id":     {id},
		"client_secret": {secret},
	}
	endpoint := GoogleToken
	if r.Kind == contracts.MailboxOutlook {
		// The tenant's own endpoint, with the record's tid: never common, so
		// the token it returns addresses the tenant the person consented in.
		if !tenantID(r.Tenant) {
			return providers.Refreshed{}, providers.ErrInvalidGrant
		}
		endpoint = microsoftTenantToken(r.Tenant)
		form.Set("scope", MicrosoftRefreshScopes)
	}
	sent := c.cfg.Now()
	answer, err := c.token(ctx, endpoint, form, b)
	if err != nil {
		return providers.Refreshed{}, err
	}
	if r.Kind == contracts.MailboxOutlook {
		if answer.id == "" {
			return providers.Refreshed{}, providers.ErrIdentity
		}
		who, err := c.keys[r.Kind].Verify(ctx, idp.MailCheck{
			Provider: idp.Microsoft, ClientID: id, Refresh: true, IssuedAfter: sent.Add(-iatWindow), Charge: charge(b),
		}, answer.id)
		switch {
		case errors.Is(err, idp.ErrInvalid):
			// No ID token that passes: nothing of the answer is used, and the
			// stored refresh token stays (ADR 0042, "Scopes").
			return providers.Refreshed{}, providers.ErrIdentity
		case errors.Is(err, idp.ErrUnreachable):
			return providers.Refreshed{}, providers.ErrUnavailable
		case err != nil:
			return providers.Refreshed{}, err // the budget's, or the context's
		}
		if who.Tenant != r.Tenant || who.Object != r.Object {
			return providers.Refreshed{}, providers.ErrIdentityMismatch
		}
	}
	scopes, err := granted(r.Kind, answer.scope, answer.hasScope, true, r.Scopes)
	if err != nil {
		return providers.Refreshed{}, providers.ErrScopeRefused
	}
	return providers.Refreshed{
		AccessToken: providers.NewSecret(answer.access), ExpiresAt: sent.Add(answer.expires),
		RefreshToken: providers.NewSecret(answer.refresh), Scopes: scopes,
	}, nil
}

// tokenAnswer is a token endpoint's success, read strictly.
type tokenAnswer struct {
	access, refresh, id, scope string
	hasScope                   bool
	expires                    time.Duration
}

// token posts form to a token endpoint and reads its answer: a
// providers.Failure for a refusal (invalid_grant), a throttling or an
// unavailable provider, never a word of its own.
func (c *Client) token(ctx context.Context, endpoint string, form url.Values, b providers.Budget) (*tokenAnswer, error) {
	if err := b.Charge(ctx, 1); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, providers.ErrUnavailable
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := c.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, providers.ErrUnavailable
	}
	defer resp.Body.Close()
	// The status is the answer first, whatever the body holds or announces:
	// a throttling or an unavailable provider is never a bound (review of
	// #304, finding 2's sibling). Only a refusal's code and a success are
	// read, within MaxTokenAnswer.
	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		return nil, providers.Throttled(retryAfter(resp.Header.Get("Retry-After")))
	case resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnauthorized:
		// RFC 6749, section 5.2: only the code is read, never the words; a
		// body cut or past its bound says no code.
		body, err := io.ReadAll(io.LimitReader(resp.Body, MaxTokenAnswer+1))
		if err == nil && len(body) <= MaxTokenAnswer {
			if members, ok := jws.Object(body); ok && string(members["error"]) == `"invalid_grant"` {
				return nil, providers.ErrInvalidGrant
			}
		}
		return nil, providers.ErrUnavailable
	case resp.StatusCode != http.StatusOK:
		return nil, providers.ErrUnavailable
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, MaxTokenAnswer+1))
	switch {
	case err != nil:
		return nil, providers.ErrUnavailable
	case len(body) > MaxTokenAnswer:
		return nil, providers.ErrBounds
	}
	answer, ok := parseToken(body)
	if !ok {
		return nil, providers.ErrBounds
	}
	return answer, nil
}

// parseToken reads a token endpoint's success (RFC 6749, section 5.1):
// one JSON object, no member twice; access_token, token_type Bearer and
// expires_in required; refresh_token, scope and id_token each a string when
// present. Members it does not read are left.
func parseToken(body []byte) (*tokenAnswer, bool) {
	members, ok := jws.Object(body)
	if !ok {
		return nil, false
	}
	str := func(name string, limit int, required bool) (string, bool) {
		raw, has := members[name]
		if !has {
			return "", !required
		}
		var s string
		if len(raw) == 0 || raw[0] != '"' || json.Unmarshal(raw, &s) != nil || !visible(s, limit) {
			return "", false
		}
		return s, true
	}
	a := &tokenAnswer{}
	var typ string
	okAll := true
	for _, f := range []struct {
		dst      *string
		name     string
		limit    int
		required bool
	}{
		{&a.access, "access_token", maxAccessToken, true},
		{&typ, "token_type", 32, true},
		{&a.refresh, "refresh_token", maxToken, false},
		{&a.id, "id_token", MaxTokenAnswer, false},
	} {
		v, ok := str(f.name, f.limit, f.required)
		*f.dst, okAll = v, okAll && ok
	}
	if !okAll || !strings.EqualFold(typ, "Bearer") {
		return nil, false
	}
	if raw, has := members["scope"]; has {
		if len(raw) == 0 || raw[0] != '"' || json.Unmarshal(raw, &a.scope) != nil {
			return nil, false
		}
		a.hasScope = true
	}
	n, err := strconv.ParseInt(string(members["expires_in"]), 10, 64)
	if err != nil || n < 1 || n > maxExpiresIn {
		return nil, false
	}
	a.expires = time.Duration(n) * time.Second
	return a, true
}

// visible is printable ASCII without a space, 1 to limit bytes.
func visible(s string, limit int) bool {
	if s == "" || len(s) > limit {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 0x21 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

// retryAfter is a Retry-After of whole seconds; zero for none or another
// form.
func retryAfter(v string) time.Duration {
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 0 || n > 1<<31 {
		return 0
	}
	return time.Duration(n) * time.Second
}

// tenantID is a lower-case GUID, the form of a tid.
func tenantID(v string) bool {
	if len(v) != 36 {
		return false
	}
	for i := 0; i < len(v); i++ {
		switch c := v[i]; i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
				return false
			}
		}
	}
	return true
}

// random is 32 random bytes in base64url without padding: 43 characters.
func random() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b) // crypto/rand does not fail
	return base64.RawURLEncoding.EncodeToString(b)
}

// challenge is PKCE's S256 of a verifier (RFC 7636).
func challenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// NewState draws a trip's state: 32 random bytes, 43 base64url characters.
func NewState() string { return random() }

// ValidState says whether s is a state's shape: 43 base64url characters
// (ADR 0042, "The trip", step 3).
func ValidState(s string) bool {
	if len(s) != 43 {
		return false
	}
	_, err := base64.RawURLEncoding.Strict().DecodeString(s)
	return err == nil
}

// RedirectError is the fixed reason a provider's error at the redirect ends
// a trip with (ADR 0042, "The trip", step 7, and "admin_approval_needed is
// best effort"). For Microsoft, admin_approval_needed only when the
// description begins exactly with AADSTS65001: or AADSTS90094:, whatever
// error says; anything else is provider_failed. For Google, access_denied
// is cancelled and anything else provider_failed. The description is
// matched and dropped: never kept, logged or shown.
func RedirectError(kind contracts.MailboxKind, code, description string) *contracts.Error {
	if kind == contracts.MailboxOutlook {
		if strings.HasPrefix(description, "AADSTS65001:") || strings.HasPrefix(description, "AADSTS90094:") {
			return contracts.ErrAdminApprovalNeeded
		}
		return contracts.ErrConnectFailed
	}
	if code == "access_denied" {
		return contracts.ErrConnectCancelled
	}
	return contracts.ErrConnectFailed
}

var _ providers.Tokens = (*Client)(nil)
