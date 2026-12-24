package idp

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/permaily-org/permaily/internal/jws"
)

// Reading mail from a provider (ADR 0042, "The trip", step 5, and "Scopes",
// a refresh) checks Google's and Microsoft's ID tokens as signing in does,
// with three differences, which is why it has its own entry point here and
// signing in's is left as it was:
//
//   - the provider account is Google's sub, or Microsoft's tid and oid, both
//     required: there is no fallback from oid to sub, since sub is another
//     for each application and only oid says whose mailbox it is;
//   - iat is bounded below too: not before IssuedAfter (ten minutes before
//     the request was sent), so a token kept from long ago, though unexpired,
//     is refused (G17);
//   - a refresh sends no nonce, and its token is checked without one, but for
//     Microsoft it must name the record's tenant.
//
// Of the claims only those checks need are read, and the display address:
// name, given_name, family_name and the rest of what profile adds are never
// read, kept or shown (T202). The keys are fetched through the HTTP client
// the caller gives, the provider egress in the image.

// Mail's issuers and key sets, by provider.
const (
	googleIssuer = "https://accounts.google.com"
	// microsoftIssuerPrefix and microsoftIssuerSuffix wrap a tenant's tid in
	// the issuer of its ID tokens.
	microsoftIssuerPrefix = "https://login.microsoftonline.com/"
	microsoftIssuerSuffix = "/v2.0"

	// maxDisplay bounds the display address kept from an ID token.
	maxDisplay = 320
)

// Where mail's ID tokens' keys are published: the same sets signing in
// reads.
var (
	GoogleKeys    = real[Google].Keys
	MicrosoftKeys = real[Microsoft].Keys
)

// MailKeys are the keys one provider publishes at Address, read through HTTP
// and kept as signing in keeps its own (keysLife, keysWait). Safe for
// concurrent use; do not copy one after its first use.
type MailKeys struct {
	// HTTP reaches the provider: the provider egress's transport in the
	// image.
	HTTP *http.Client
	// Address is GoogleKeys or MicrosoftKeys.
	Address string
	// Now is the clock (time.Now).
	Now func() time.Time

	set keySet
}

// MailCheck is what a mail ID token is checked against.
type MailCheck struct {
	// Provider is Google or Microsoft.
	Provider Provider
	// ClientID is the mail application's, the image's (choice 1).
	ClientID string
	// Nonce is the trip's, which the token must carry; empty with Refresh.
	Nonce string
	// Refresh: the token answers a refresh, which sends no nonce, and is not
	// checked for one.
	Refresh bool
	// Tenant, when set, is the tid the token must name (a Microsoft refresh:
	// the record's).
	Tenant string
	// IssuedAfter is the earliest iat taken: ten minutes before the request
	// was sent.
	IssuedAfter time.Time
	// Charge, when set, is called before the keys are fetched, and a refusal
	// fetches nothing (ADR 0042, "Quotas and backoff": every outbound call
	// is charged).
	Charge func(context.Context) error
}

// MailIdentity is the provider account an ID token names.
type MailIdentity struct {
	// Subject is Google's sub; empty for Microsoft.
	Subject string
	// Tenant and Object are Microsoft's tid and oid; empty for Google.
	Tenant, Object string
	// Display is the address to show: Google's email, Microsoft's
	// preferred_username or else email. Untrusted, never matched; empty when
	// the token has none that can be shown.
	Display string
}

// ErrMailIdentity refuses an ID token that names no provider account a mail
// grant can be bound to: no sub, or no tid or oid.
var ErrMailIdentity = errors.New("idp: ID token without the account's identity")

// Verify checks token for c and returns the account it names. Every refusal
// is ErrInvalid (ErrMailIdentity too), or ErrUnreachable when the keys could
// not be read, in words that hold nothing of the token.
func (k *MailKeys) Verify(ctx context.Context, c MailCheck, token string) (*MailIdentity, error) {
	if c.Provider != Google && c.Provider != Microsoft {
		return nil, errors.New("idp: mail is read only from Google and Microsoft")
	}
	if k.HTTP == nil || k.Address == "" || c.ClientID == "" || c.IssuedAfter.IsZero() || c.Refresh != (c.Nonce == "") {
		return nil, errors.New("idp: a mail check needs keys, a client, a bound on iat, and a nonce exactly when it is not a refresh")
	}
	now := time.Now()
	if k.Now != nil {
		now = k.Now()
	}
	if len(token) > maxIDToken {
		return nil, refuse("ID token too long")
	}
	t, err := idToken.Parse(token)
	if err != nil {
		return nil, refuse(said(err))
	}
	key, err := k.set.get(ctx, now, t.KeyID, func(ctx context.Context) (map[string]*signingKey, error) {
		if c.Charge != nil {
			if err := c.Charge(ctx); err != nil {
				return nil, err
			}
		}
		return (&Client{HTTP: k.HTTP}).fetchKeys(ctx, k.Address)
	})
	if err != nil {
		return nil, err
	}
	if key.public.Public == nil {
		return nil, refuse("ID token signed with a key that is not for RS256 signatures")
	}
	if err := jws.Verify(t, []jws.Key{key.public}); err != nil {
		return nil, refuse(said(err))
	}
	return mailClaims(c, key.issuer, t.Claims, now)
}

// mailClaims checks what a signed mail ID token says.
func mailClaims(c MailCheck, keyIssuer string, payload []byte, now time.Time) (*MailIdentity, error) {
	members, ok := object(payload)
	if !ok {
		return nil, refuse("ID token claims are not one JSON object")
	}
	id := &MailIdentity{}
	want := googleIssuer
	if c.Provider == Microsoft {
		if id.Tenant, ok = text(members["tid"]); !ok || !guid(id.Tenant) {
			return nil, refuse("ID token without a tenant")
		}
		if c.Tenant != "" && id.Tenant != c.Tenant {
			return nil, refuse("ID token of another tenant")
		}
		want = microsoftIssuerPrefix + id.Tenant + microsoftIssuerSuffix
	}
	iss, ok := text(members["iss"])
	if !ok || iss != want && (c.Provider != Google || "https://"+iss != want) {
		return nil, refuse("ID token of another issuer")
	}
	if keyIssuer != "" && iss != strings.ReplaceAll(keyIssuer, tenantPlace, id.Tenant) {
		return nil, refuse("ID token signed with a key of another issuer")
	}
	if aud, ok := text(members["aud"]); !ok || aud != c.ClientID {
		return nil, refuse("ID token for another application")
	}
	if value, has := members["azp"]; has {
		if azp, ok := text(value); !ok || azp != c.ClientID {
			return nil, refuse("ID token given to another application")
		}
	}
	if exp, ok := whole(members["exp"]); !ok || !now.Before(time.Unix(exp, 0)) {
		return nil, refuse("ID token expired")
	}
	iat, ok := whole(members["iat"])
	if !ok || time.Unix(iat, 0).After(now.Add(clockSkew)) {
		return nil, refuse("ID token made in the future")
	}
	if time.Unix(iat, 0).Before(c.IssuedAfter) {
		return nil, refuse("ID token made too long ago")
	}
	if value, has := members["nbf"]; has {
		if nbf, ok := whole(value); !ok || time.Unix(nbf, 0).After(now.Add(clockSkew)) {
			return nil, refuse("ID token not valid yet")
		}
	}
	if !c.Refresh {
		got, ok := text(members["nonce"])
		if !ok || subtle.ConstantTimeCompare([]byte(got), []byte(c.Nonce)) != 1 {
			return nil, refuse("ID token of another trip")
		}
	}
	switch c.Provider {
	case Microsoft:
		// No fallback to sub: only oid says whose mailbox it is (ADR 0042,
		// "The trip", step 5).
		if id.Object, ok = text(members["oid"]); !ok || !guid(id.Object) {
			return nil, fmt.Errorf("%w: %w", ErrInvalid, ErrMailIdentity)
		}
		id.Display = display(members["preferred_username"])
		if id.Display == "" {
			id.Display = display(members["email"])
		}
	default:
		if id.Subject, ok = text(members["sub"]); !ok || !visible(id.Subject, maxSubject) || strings.Contains(id.Subject, ":") {
			return nil, fmt.Errorf("%w: %w", ErrInvalid, ErrMailIdentity)
		}
		id.Display = display(members["email"])
	}
	return id, nil
}

// display is a claim to show as the account's address: one line of at most
// maxDisplay bytes that can be shown; anything else, or none, is "".
func display(value []byte) string {
	s, ok := optional(value)
	if !ok || len(s) > maxDisplay || !utf8.ValidString(s) || strings.ContainsFunc(s, func(r rune) bool { return !unicode.IsPrint(r) }) {
		return ""
	}
	return strings.TrimSpace(s)
}
