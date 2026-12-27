package attestation

import (
	"encoding/json"
	"strings"
	"testing"
)

// ADR 0042, pull request 0: the shape of /status's providers, golden, as a
// dormant image will publish it once pull request 9 composes it; and a
// Status without it keeps the JSON it had.
func TestProvidersStatusShape(t *testing.T) {
	no := false
	st := ProvidersStatus{
		Determination: []ProvidersDetermination{},
		Uses: map[string]ProvidersUses{
			"gmail": {}, "outlook": {}, "imap": {},
		},
		Kinds: map[string]ProvidersKind{"gmail": {SecretSet: &no}, "outlook": {SecretSet: &no}, "imap": {}},
		Scopes: map[string]ProvidersScopes{
			"gmail": {Requested: []string{"openid", "email", "https://www.googleapis.com/auth/gmail.readonly"}, Must: []string{"https://www.googleapis.com/auth/gmail.readonly"}, May: []string{"openid", "email"}},
		},
		ReadOnly: true, PollSeconds: ProvidersPollSeconds, HistoryDays: []int{0, 30, 90},
		ClientIDs: map[string]string{"google": "", "microsoft": ""},
		Egress: ProvidersEgress{
			Destinations: []ProvidersDestination{{Host: "oauth2.googleapis.com", Port: 443, HTTP: "h2", Routes: []ProvidersRoute{{Method: "POST", Path: "/token"}}}},
			IMAP:         []ProvidersIMAPHost{{ID: "yahoo", Host: "imap.mail.yahoo.com", Port: 993, TLS: ProvidersIMAPTLS}},
		},
		TokenStorage: ProvidersTokenStorage,
	}
	out, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"open":false,"outlook_open":false,"staging_mode":false,"determination":[],"uses":{"gmail":{"model":false,"vendors":false,"dkim":false},"imap":{"model":false,"vendors":false,"dkim":false},"outlook":{"model":false,"vendors":false,"dkim":false}},` +
		`"ready":false,"kinds":{"gmail":{"secret_set":false},"imap":{},"outlook":{"secret_set":false}},` +
		`"scopes":{"gmail":{"requested":["openid","email","https://www.googleapis.com/auth/gmail.readonly"],"must":["https://www.googleapis.com/auth/gmail.readonly"],"may":["openid","email"]}},` +
		`"read_only":true,"push":false,"revokes":false,"poll_seconds":300,"history_days":[0,30,90],"client_ids":{"google":"","microsoft":""},` +
		`"egress":{"destinations":[{"host":"oauth2.googleapis.com","port":443,"http":"h2","routes":[{"method":"POST","path":"/token"}]}],"imap":[{"id":"yahoo","host":"imap.mail.yahoo.com","port":993,"tls":"implicit"}]},` +
		`"token_storage":"sealed_per_mailbox"}`
	if string(out) != want {
		t.Fatalf("got  %s\nwant %s", out, want)
	}
	var back ProvidersStatus
	if err := json.Unmarshal(out, &back); err != nil || back.PollSeconds != 300 || back.Egress.IMAP[0].TLS != "implicit" {
		t.Fatalf("%+v %v", back, err)
	}
	staging := ProvidersStatus{TestSubjects: 3}
	if out, _ := json.Marshal(staging); !strings.Contains(string(out), `"test_subjects":3`) {
		t.Errorf("staging: %s", out)
	}
	if out, _ := json.Marshal(Status{Commit: "abc"}); strings.Contains(string(out), "providers") {
		t.Errorf("a status without providers: %s", out)
	}
}
