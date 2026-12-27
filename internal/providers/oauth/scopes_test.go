package oauth_test

import (
	"errors"
	"slices"
	"testing"

	"github.com/permaily-org/permaily/internal/providers/oauth"
)

// TestMicrosoftScopeCanonicalised is T203's table (the spike's
// TestScopeRenderingsAgainstTheADRsComparison) and T9's Microsoft rows.
func TestMicrosoftScopeCanonicalised(t *testing.T) {
	accepted := []string{
		"Mail.Read", "mail.read", "MAIL.READ", "https://graph.microsoft.com/Mail.Read",
		"https%3A%2F%2Fgraph.microsoft.com%2Fmail.read", "https%3a%2f%2fgraph.microsoft.com%2fmail.read",
		"Mail.Read offline_access", "https%3A%2F%2Fgraph.microsoft.com%2Fmail.read offline_access",
		"Mail.Read%20openid", "https%3a%2f%2fgraph.microsoft.com%2fmail.read%20openid",
		"Mail.Read Mail.Read", "mail.read https://graph.microsoft.com/MAIL.READ",
		"  openid   profile email offline_access Mail.Read  ",
	}
	for _, v := range accepted {
		got, err := oauth.MicrosoftGranted(v)
		if err != nil || !slices.Equal(got, []string{"mail.read"}) {
			t.Errorf("%q: %v %v", v, got, err)
		}
	}
	if got, err := oauth.MicrosoftGranted("Mail.Read User.Read"); err != nil || !slices.Equal(got, []string{"mail.read", "user.read"}) {
		t.Errorf("User.Read may hold: %v %v", got, err)
	}
	refused := []string{
		"https%3A%2F%2Fgraph.microsoft.com%2Fmail.readwrite", "mail.send", "Mail.Read Mail.Send", "Mail.ReadWrite",
		"https://outlook.office.com/mail.read", "Mail.Read unknown.scope",
		"https%253A%252F%252Fgraph.microsoft.com%252Fmail.read", // encoded twice
		"%2", "Mail.Read%2", "%zz", "Mail.Read %0A", "Mail.Read %7F", "Mail.Read %C3%A9",
		"Mail.Read\u00e9", "Mail.Read\tUser.Read", "Mail.Read+offline_access", "mail.read+openid",
		"", "   ", "openid offline_access", "User.Read", "%25",
	}
	for _, v := range refused {
		if got, err := oauth.MicrosoftGranted(v); !errors.Is(err, oauth.ErrScope) || got != nil {
			t.Errorf("%q taken: %v %v", v, got, err)
		}
	}
}

// TestGoogleScopeAllowlist is T9's Google rows: compared as before T203.
func TestGoogleScopeAllowlist(t *testing.T) {
	for v, want := range map[string][]string{
		"https://www.googleapis.com/auth/gmail.readonly":                                                       {oauth.GmailReadonly},
		"openid https://www.googleapis.com/auth/userinfo.email https://www.googleapis.com/auth/gmail.readonly": {"email", oauth.GmailReadonly, "openid"},
		"email openid https://www.googleapis.com/auth/gmail.readonly email":                                    {"email", oauth.GmailReadonly, "openid"},
	} {
		if got, err := oauth.GoogleGranted(v); err != nil || !slices.Equal(got, want) {
			t.Errorf("%q: %v %v", v, got, err)
		}
	}
	for _, v := range []string{
		"openid email", "", "openid email https://www.googleapis.com/auth/gmail.modify",
		"https://www.googleapis.com/auth/gmail.readonly https://mail.google.com/", "https://www.googleapis.com/auth/GMAIL.READONLY",
		"https%3A%2F%2Fwww.googleapis.com%2Fauth%2Fgmail.readonly", "profile https://www.googleapis.com/auth/gmail.readonly",
		"https://www.googleapis.com/auth/gmail.readonly\temail",
	} {
		if got, err := oauth.GoogleGranted(v); !errors.Is(err, oauth.ErrScope) || got != nil {
			t.Errorf("%q taken: %v %v", v, got, err)
		}
	}
}
