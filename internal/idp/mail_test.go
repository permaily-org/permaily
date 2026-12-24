package idp_test

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/idp"
	"github.com/permaily-org/permaily/internal/idp/idptest"
)

const (
	mailClient = "mail-client"
	mailNonce  = "nonce-of-the-trip"
	mailTenant     = "72f988bf-86f1-41af-91ab-2d7cd011db47"
	mailObject     = "00000000-0000-0000-66f3-3332eca7ea81"
)

// mailToken signs claims, the defaults of p's ID token changed by edit.
func mailToken(s *idptest.Server, p idp.Provider, now time.Time, edit func(map[string]any)) string {
	kid, _ := s.SigningKey()
	claims := map[string]any{
		"aud": mailClient, "iat": now.Unix(), "exp": now.Add(time.Hour).Unix(), "nonce": mailNonce,
		"name": "Ada Lovelace", "given_name": "Ada", "family_name": "Lovelace",
	}
	if p == idp.Google {
		maps.Copy(claims, map[string]any{"iss": "https://accounts.google.com", "sub": "1001", "email": "ada@gmail.com"})
	} else {
		maps.Copy(claims, map[string]any{
			"iss": "https://login.microsoftonline.com/" + mailTenant + "/v2.0", "sub": "pairwise-sub", "tid": mailTenant, "oid": mailObject,
			"preferred_username": "ada@contoso.com",
		})
	}
	if edit != nil {
		edit(claims)
	}
	header, _ := json.Marshal(map[string]any{"alg": "RS256", "typ": "JWT", "kid": kid})
	body, _ := json.Marshal(claims)
	return s.SignToken(header, body)
}

type counting struct {
	n    int
	next http.RoundTripper
}

func (c *counting) RoundTrip(r *http.Request) (*http.Response, error) {
	c.n++
	return c.next.RoundTrip(r)
}

func mailKeys(s *idptest.Server, p idp.Provider, now time.Time) (*idp.MailKeys, *counting) {
	rt := &counting{next: http.DefaultTransport}
	return &idp.MailKeys{HTTP: &http.Client{Transport: rt}, Address: s.Endpoints()[p].Keys, Now: func() time.Time { return now }}, rt
}

func check(p idp.Provider, now time.Time) idp.MailCheck {
	return idp.MailCheck{Provider: p, ClientID: mailClient, Nonce: mailNonce, IssuedAfter: now.Add(-10 * time.Minute)}
}

func TestMailIDTokenNamesTheAccount(t *testing.T) {
	s := idptest.New()
	defer s.Close()
	now := time.Now()
	keys, _ := mailKeys(s, idp.Google, now)
	id, err := keys.Verify(context.Background(), check(idp.Google, now), mailToken(s, idp.Google, now, nil))
	if err != nil || *id != (idp.MailIdentity{Subject: "1001", Display: "ada@gmail.com"}) {
		t.Fatalf("Google: %+v, %v", id, err)
	}
	keys, _ = mailKeys(s, idp.Microsoft, now)
	id, err = keys.Verify(context.Background(), check(idp.Microsoft, now), mailToken(s, idp.Microsoft, now, nil))
	if err != nil || *id != (idp.MailIdentity{Tenant: mailTenant, Object: mailObject, Display: "ada@contoso.com"}) {
		t.Fatalf("Microsoft: %+v, %v", id, err)
	}
	// email when there is no preferred_username; nothing that cannot be
	// shown.
	id, err = keys.Verify(context.Background(), check(idp.Microsoft, now), mailToken(s, idp.Microsoft, now, func(c map[string]any) {
		delete(c, "preferred_username")
		c["email"] = "ada@outlook.com"
	}))
	if err != nil || id.Display != "ada@outlook.com" {
		t.Fatalf("email: %+v, %v", id, err)
	}
	id, err = keys.Verify(context.Background(), check(idp.Microsoft, now), mailToken(s, idp.Microsoft, now, func(c map[string]any) {
		c["preferred_username"] = "line\nbreak"
	}))
	if err != nil || id.Display != "" {
		t.Fatalf("a display that cannot be shown: %+v, %v", id, err)
	}
	// The names profile adds are never read (T202): the identity has no
	// place for them, and its print holds none.
	if b, _ := json.Marshal(id); strings.Contains(string(b), "Ada") || strings.Contains(string(b), "Lovelace") {
		t.Fatalf("a name was kept: %s", b)
	}
}

func TestMailIDTokenRefusals(t *testing.T) {
	s := idptest.New()
	defer s.Close()
	now := time.Now()
	cases := []struct {
		name  string
		p     idp.Provider
		edit  func(map[string]any)
		check func(*idp.MailCheck)
		token func(string) string
	}{
		{name: "another audience", p: idp.Google, edit: func(c map[string]any) { c["aud"] = "sign-in-client" }},
		{name: "another azp", p: idp.Google, edit: func(c map[string]any) { c["azp"] = "other" }},
		{name: "another nonce", p: idp.Google, edit: func(c map[string]any) { c["nonce"] = "other" }},
		{name: "no nonce", p: idp.Google, edit: func(c map[string]any) { delete(c, "nonce") }},
		{name: "another issuer", p: idp.Google, edit: func(c map[string]any) { c["iss"] = "https://accounts.example.com" }},
		{name: "an iat older than ten minutes, unexpired", p: idp.Google, edit: func(c map[string]any) { c["iat"] = now.Add(-11 * time.Minute).Unix() }},
		{name: "an iat in the future beyond the skew", p: idp.Google, edit: func(c map[string]any) { c["iat"] = now.Add(2 * time.Minute).Unix() }},
		{name: "expired", p: idp.Google, edit: func(c map[string]any) { c["exp"] = now.Add(-time.Second).Unix() }},
		{name: "not valid yet", p: idp.Google, edit: func(c map[string]any) { c["nbf"] = now.Add(2 * time.Minute).Unix() }},
		{name: "no sub", p: idp.Google, edit: func(c map[string]any) { delete(c, "sub") }},
		{name: "a sub with a colon", p: idp.Google, edit: func(c map[string]any) { c["sub"] = "a:b" }},
		{name: "no oid, though a sub", p: idp.Microsoft, edit: func(c map[string]any) { delete(c, "oid") }},
		{name: "an oid that is no GUID", p: idp.Microsoft, edit: func(c map[string]any) { c["oid"] = "OID" }},
		{name: "no tid", p: idp.Microsoft, edit: func(c map[string]any) { delete(c, "tid") }},
		{name: "an issuer of another mailTenant", p: idp.Microsoft, edit: func(c map[string]any) {
			c["iss"] = "https://login.microsoftonline.com/" + idptest.WorkTenant + "/v2.0"
		}},
		{name: "a refresh naming another mailTenant", p: idp.Microsoft, check: func(c *idp.MailCheck) {
			c.Refresh, c.Nonce, c.Tenant = true, "", idptest.WorkTenant
		}},
		{name: "a bad signature", p: idp.Google, token: func(tok string) string { return tok[:len(tok)-4] + "AAAA" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			keys, _ := mailKeys(s, tc.p, now)
			c := check(tc.p, now)
			if tc.check != nil {
				tc.check(&c)
			}
			tok := mailToken(s, tc.p, now, tc.edit)
			if tc.token != nil {
				tok = tc.token(tok)
			}
			if id, err := keys.Verify(context.Background(), c, tok); !errors.Is(err, idp.ErrInvalid) {
				t.Fatalf("taken: %+v, %v", id, err)
			}
		})
	}
	keys, _ := mailKeys(s, idp.Microsoft, now)
	_, err := keys.Verify(context.Background(), check(idp.Microsoft, now), mailToken(s, idp.Microsoft, now, func(c map[string]any) { delete(c, "oid") }))
	if !errors.Is(err, idp.ErrMailIdentity) {
		t.Fatalf("no oid is not the identity's refusal: %v", err)
	}
}

func TestMailIDTokenOfARefresh(t *testing.T) {
	s := idptest.New()
	defer s.Close()
	now := time.Now()
	keys, _ := mailKeys(s, idp.Microsoft, now)
	c := check(idp.Microsoft, now)
	c.Refresh, c.Nonce, c.Tenant = true, "", mailTenant
	// A refresh's token has no nonce, and is taken without one.
	id, err := keys.Verify(context.Background(), c, mailToken(s, idp.Microsoft, now, func(m map[string]any) { delete(m, "nonce") }))
	if err != nil || id.Object != mailObject {
		t.Fatalf("%+v, %v", id, err)
	}
	// A check that is a refresh and has a nonce, or neither, is the caller's
	// mistake.
	c.Nonce = "x"
	if _, err := keys.Verify(context.Background(), c, ""); err == nil || errors.Is(err, idp.ErrInvalid) {
		t.Fatalf("a refresh with a nonce: %v", err)
	}
	c = check(idp.Google, now)
	c.Nonce = ""
	if _, err := keys.Verify(context.Background(), c, ""); err == nil || errors.Is(err, idp.ErrInvalid) {
		t.Fatalf("a trip without a nonce: %v", err)
	}
	c = check(idp.Provider("github"), now)
	if _, err := keys.Verify(context.Background(), c, ""); err == nil {
		t.Fatal("a provider that does not read mail")
	}
}

func TestMailKeysAreFetchedOnceAndCharged(t *testing.T) {
	s := idptest.New()
	defer s.Close()
	now := time.Now()
	keys, rt := mailKeys(s, idp.Google, now)
	charged := 0
	c := check(idp.Google, now)
	c.Charge = func(context.Context) error { charged++; return nil }
	for range 2 {
		if _, err := keys.Verify(context.Background(), c, mailToken(s, idp.Google, now, nil)); err != nil {
			t.Fatal(err)
		}
	}
	if rt.n != 1 || charged != 1 {
		t.Fatalf("%d fetches, %d charges", rt.n, charged)
	}
	// A refused charge fetches nothing.
	keys, rt = mailKeys(s, idp.Google, now)
	refused := errors.New("budget")
	c.Charge = func(context.Context) error { return refused }
	if _, err := keys.Verify(context.Background(), c, mailToken(s, idp.Google, now, nil)); !errors.Is(err, refused) || rt.n != 0 {
		t.Fatalf("%v, %d fetches", err, rt.n)
	}
	// Keys that cannot be read.
	keys = &idp.MailKeys{HTTP: http.DefaultClient, Address: s.URL + "/nowhere", Now: func() time.Time { return now }}
	if _, err := keys.Verify(context.Background(), check(idp.Google, now), mailToken(s, idp.Google, now, nil)); !errors.Is(err, idp.ErrUnreachable) {
		t.Fatal(err)
	}
	// A token too long, or not one.
	if _, err := keys.Verify(context.Background(), check(idp.Google, now), strings.Repeat("a", idp.MaxIDToken+1)); !errors.Is(err, idp.ErrInvalid) {
		t.Fatal(err)
	}
	if _, err := keys.Verify(context.Background(), check(idp.Google, now), "a.b"); !errors.Is(err, idp.ErrInvalid) {
		t.Fatal(err)
	}
	if _, err := (&idp.MailKeys{}).Verify(context.Background(), check(idp.Google, now), "a.b"); err == nil || errors.Is(err, idp.ErrInvalid) {
		t.Fatal(err)
	}
}

func TestMailKeyOfAnotherIssuer(t *testing.T) {
	s := idptest.New()
	defer s.Close()
	now := time.Now()
	// Microsoft's key for personal accounts alone, used for a work mailTenant.
	s.Misbehave(idp.Microsoft, idptest.Faults{EditKeys: func(keys []map[string]any) []map[string]any {
		keys[0]["issuer"] = "https://login.microsoftonline.com/" + idptest.PersonalTenant + "/v2.0"
		return keys
	}})
	keys, _ := mailKeys(s, idp.Microsoft, now)
	if _, err := keys.Verify(context.Background(), check(idp.Microsoft, now), mailToken(s, idp.Microsoft, now, nil)); !errors.Is(err, idp.ErrInvalid) {
		t.Fatal(err)
	}
	// A key published for another algorithm.
	s.Misbehave(idp.Google, idptest.Faults{EditKeys: func(keys []map[string]any) []map[string]any {
		keys[0]["alg"] = "RS512"
		return keys
	}})
	keys, _ = mailKeys(s, idp.Google, now)
	if _, err := keys.Verify(context.Background(), check(idp.Google, now), mailToken(s, idp.Google, now, nil)); !errors.Is(err, idp.ErrInvalid) {
		t.Fatal(err)
	}
	// Claims that are not one mailObject.
	kid, _ := s.SigningKey()
	header, _ := json.Marshal(map[string]any{"alg": "RS256", "typ": "JWT", "kid": kid})
	s.Misbehave(idp.Google, idptest.Faults{})
	keys, _ = mailKeys(s, idp.Google, now)
	if _, err := keys.Verify(context.Background(), check(idp.Google, now), s.SignToken(header, []byte(`[1]`))); !errors.Is(err, idp.ErrInvalid) {
		t.Fatal(err)
	}
}
