package oauth

import (
	"errors"
	"slices"
	"strings"
)

// The scopes Permaily asks for, compiled in (ADR 0042, "The trip", step 2,
// and "Scopes"): the operator cannot add one.
const (
	// GoogleScopes is the trip's scope at Google.
	GoogleScopes = "openid email " + GmailReadonly
	// MicrosoftScopes is the trip's scope at Microsoft: profile, so that the
	// ID token carries oid (the spike's finding 1).
	MicrosoftScopes = "openid email profile offline_access https://graph.microsoft.com/Mail.Read"
	// MicrosoftRefreshScopes is a refresh's scope at Microsoft: openid and
	// profile, so that every answer carries an ID token naming tid and oid
	// (the spike's finding 4).
	MicrosoftRefreshScopes = "openid profile offline_access https://graph.microsoft.com/Mail.Read"

	// GmailReadonly is the one scope a Gmail grant must hold.
	GmailReadonly = "https://www.googleapis.com/auth/gmail.readonly"
	// MailRead is the one scope an Outlook grant must hold, canonical.
	MailRead = "mail.read"

	googleUserinfoEmail = "https://www.googleapis.com/auth/userinfo.email"
	graphPrefix         = "https://graph.microsoft.com/"
)

// ErrScope refuses granted scopes outside the allowlist, or a scope value
// that cannot be read: nothing of the answer is used or stored.
var ErrScope = errors.New("oauth: the granted scopes are not the ones allowed")

// microsoftDropped are the OpenID scopes Microsoft may echo, dropped from
// the comparison.
var microsoftDropped = []string{"openid", "email", "profile", "offline_access"}

// GoogleGranted canonicalises Google's granted scope and compares it with
// the allowlist (ADR 0042, "Scopes"): email and userinfo.email are one;
// gmail.readonly must hold; openid and email may; anything else, and an
// empty value, refuse. The result is the grant's scopes, sorted.
func GoogleGranted(scope string) ([]string, error) {
	tokens, ok := split(scope)
	if !ok {
		return nil, ErrScope
	}
	var out []string
	for _, t := range tokens {
		if t == googleUserinfoEmail {
			t = "email"
		}
		if t != "openid" && t != "email" && t != GmailReadonly {
			return nil, ErrScope
		}
		out = append(out, t)
	}
	return allowed(out, GmailReadonly)
}

// MicrosoftGranted canonicalises Microsoft's granted scope exactly as ADR
// 0042's "Microsoft's scope, exactly" says, then compares it with the
// allowlist: mail.read must hold, user.read may, the four OpenID scopes are
// dropped, anything else refuses. The result is the grant's scopes, sorted.
//
//  1. every byte is printable ASCII (0x21 to 0x7E) or a space;
//  2. percent-decoding, exactly once: each % is followed by two hexadecimal
//     digits of either case, which become the byte they name; a % not so
//     followed is refused, and so is a decoded byte that is % or not
//     printable ASCII or a space (a value encoded twice is refused); + is an
//     ordinary byte;
//  3. split on runs of spaces, leading and trailing spaces ignored;
//  4. each token folded to ASCII lower case;
//  5. a token beginning with https://graph.microsoft.com/ loses that prefix,
//     and no other prefix is removed;
//  6. duplicates collapsed.
func MicrosoftGranted(scope string) ([]string, error) {
	decoded, ok := decodeOnce(scope)
	if !ok {
		return nil, ErrScope
	}
	tokens, ok := split(decoded)
	if !ok {
		return nil, ErrScope
	}
	var out []string
	for _, t := range tokens {
		t = strings.TrimPrefix(asciiLower(t), graphPrefix)
		switch {
		case slices.Contains(microsoftDropped, t):
		case t == MailRead || t == "user.read":
			out = append(out, t)
		default:
			return nil, ErrScope
		}
	}
	return allowed(out, MailRead)
}

// allowed sorts and collapses scopes, and refuses them without must.
func allowed(scopes []string, must string) ([]string, error) {
	slices.Sort(scopes)
	scopes = slices.Compact(scopes)
	if !slices.Contains(scopes, must) {
		return nil, ErrScope
	}
	return scopes, nil
}

// split is the tokens of a scope value: printable ASCII and spaces only,
// split on runs of spaces; none is a refusal.
func split(v string) ([]string, bool) {
	for i := 0; i < len(v); i++ {
		if (v[i] < 0x21 || v[i] > 0x7e) && v[i] != ' ' {
			return nil, false
		}
	}
	tokens := strings.FieldsFunc(v, func(r rune) bool { return r == ' ' })
	return tokens, len(tokens) > 0
}

// decodeOnce percent-decodes v exactly once (step 2), after step 1.
func decodeOnce(v string) (string, bool) {
	var b strings.Builder
	for i := 0; i < len(v); i++ {
		c := v[i]
		if (c < 0x21 || c > 0x7e) && c != ' ' {
			return "", false
		}
		if c != '%' {
			b.WriteByte(c)
			continue
		}
		if i+2 >= len(v) || !isHex(v[i+1]) || !isHex(v[i+2]) {
			return "", false
		}
		d := unhex(v[i+1])<<4 | unhex(v[i+2])
		if d == '%' || (d < 0x21 || d > 0x7e) && d != ' ' {
			return "", false
		}
		b.WriteByte(d)
		i += 2
	}
	return b.String(), true
}

func isHex(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

func unhex(c byte) byte {
	switch {
	case c >= 'a':
		return c - 'a' + 10
	case c >= 'A':
		return c - 'A' + 10
	}
	return c - '0'
}

// asciiLower folds ASCII letters to lower case and leaves every other byte.
func asciiLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}
