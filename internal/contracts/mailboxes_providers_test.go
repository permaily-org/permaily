package contracts

import (
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"
)

// ADR 0042, pull request 0: the shapes of a mailbox read from a provider and
// of connecting one. The web app reads these names (web/src/lib/api.ts), and
// web/tests/lib/mailbox-providers.test.ts writes the same values to the same
// JSON byte for byte: a change here is a change of the contract, in both.
func TestProviderMailboxShapes(t *testing.T) {
	at := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	cases := []struct {
		name string
		v    any
		want string
	}{
		{"a Gmail mailbox importing", Mailbox{
			ID: "mbx_g", Kind: MailboxGmail, Label: "Personal", State: MailboxImporting, CreatedAt: at,
			RetentionDays: 90, RetentionOptions: MailboxRetentionDays, Confirmations: []ForwardingConfirmation{},
			Sync: &MailboxSync{Display: "me@gmail.com", ConnectedAt: at, HistoryDays: 30, CheckedAt: at, Imported: MailboxImported{Stored: 1240}},
		}, `{"id":"mbx_g","kind":"gmail","address":"","label":"Personal","state":"importing","created_at":"2026-12-24T10:00:00Z","retention_days":90,"retention_options":[7,30,90,180,365],"confirmations":[],"sync":{"display":"me@gmail.com","connected_at":"2026-12-24T10:00:00Z","history_days":30,"checked_at":"2026-12-24T10:00:00Z","imported":{"stored":1240,"bounded":false},"too_large":0,"too_complex":0,"partial_folders":false,"caught_up":false}}`},
		{"an IMAP mailbox that needs its app password again", Mailbox{
			ID: "mbx_i", Kind: MailboxIMAP, State: MailboxNeedsReauth, CreatedAt: at,
			RetentionDays: 30, RetentionOptions: MailboxRetentionDays, Confirmations: []ForwardingConfirmation{},
			Sync: &MailboxSync{ConnectedAt: at, IMAPHost: "zoho-eu", ReauthWhy: ReauthIMAPDisabled, Imported: MailboxImported{Stored: 20000, Bounded: true}, TooLarge: 2, TooComplex: 1, PartialFolders: true, DeletionsDeferred: true, CaughtUp: true},
		}, `{"id":"mbx_i","kind":"imap","address":"","label":"","state":"needs_reauth","created_at":"2026-12-24T10:00:00Z","retention_days":30,"retention_options":[7,30,90,180,365],"confirmations":[],"sync":{"connected_at":"2026-12-24T10:00:00Z","history_days":0,"imap_host":"zoho-eu","reauth_why":"imap_disabled","imported":{"stored":20000,"bounded":true},"too_large":2,"too_complex":1,"partial_folders":true,"deletions_deferred":true,"caught_up":true}}`},
		{"an Outlook mailbox in backoff", MailboxSync{ConnectedAt: at, HistoryDays: 90, BackoffUntil: at},
			`{"connected_at":"2026-12-24T10:00:00Z","history_days":90,"backoff_until":"2026-12-24T10:00:00Z","imported":{"stored":0,"bounded":false},"too_large":0,"too_complex":0,"partial_folders":false,"caught_up":false}`},
		{"starting a new connection", ConnectStart{Provider: MailboxGmail, HistoryDays: 30, Label: "Work"},
			`{"provider":"gmail","history_days":30,"label":"Work"}`},
		{"starting to connect again", ConnectStart{Provider: MailboxOutlook, Mailbox: "mbx_o"},
			`{"provider":"outlook","history_days":0,"label":"","mailbox":"mbx_o"}`},
		{"where the browser goes", ConnectStarted{URL: "https://accounts.google.com/o/oauth2/v2/auth?state=s", ExpiresIn: 600},
			`{"url":"https://accounts.google.com/o/oauth2/v2/auth?state=s","expires_in":600}`},
		{"an IMAP connection", ConnectIMAP{Host: "fastmail", Username: "me@fastmail.com", AppPassword: "abcd efgh", HistoryDays: 0, Label: ""},
			`{"host":"fastmail","username":"me@fastmail.com","app_password":"abcd efgh","history_days":0,"label":""}`},
		{"an IMAP reconnection", ReconnectIMAP{AppPassword: "wxyz"}, `{"app_password":"wxyz"}`},
		{"what adding offers", MailboxProviders{
			Kinds:       []MailboxKind{MailboxGmail, MailboxIMAP},
			IMAP:        []IMAPProvider{{ID: "yahoo", Brand: "Yahoo", Host: "imap.mail.yahoo.com", AppPasswords: "https://help.yahoo.com/kb/SLN15241.html"}},
			HistoryDays: ProviderHistoryDays, HistoryDefault: ProviderHistoryDefault, GmailWeekly: true,
		}, `{"kinds":["gmail","imap"],"imap":[{"id":"yahoo","brand":"Yahoo","host":"imap.mail.yahoo.com","app_passwords":"https://help.yahoo.com/kb/SLN15241.html"}],"history_days":[0,30,90],"history_default":30,"gmail_weekly":true}`},
		{"what a dormant image offers", MailboxProviders{Kinds: []MailboxKind{}, IMAP: []IMAPProvider{}, HistoryDays: ProviderHistoryDays, HistoryDefault: ProviderHistoryDefault},
			`{"kinds":[],"imap":[],"history_days":[0,30,90],"history_default":30,"gmail_weekly":false}`},
	}
	for _, c := range cases {
		out, err := json.Marshal(c.v)
		if err != nil || string(out) != c.want {
			t.Errorf("%s:\n got %s %v\nwant %s", c.name, out, err, c.want)
		}
	}
}

// A forwarding mailbox, and what the operator sees of one, keep the JSON
// they had before ADR 0042: the kind and the sync are absent, not empty.
func TestAForwardingMailboxIsWrittenAsBefore(t *testing.T) {
	at := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	out, _ := json.Marshal(Mailbox{ID: "mbx_x", Address: "a@inbox.permaily.com", State: MailboxWaiting, CreatedAt: at, RetentionOptions: []int{}, Confirmations: []ForwardingConfirmation{}})
	if want := `{"id":"mbx_x","address":"a@inbox.permaily.com","label":"","state":"waiting","created_at":"2026-12-24T10:00:00Z","retention_days":0,"retention_options":[],"confirmations":[]}`; string(out) != want {
		t.Fatalf("got %s", out)
	}
	out, _ = json.Marshal(MailboxRecord{ID: "mbx_x", Account: "acc_y", State: MailboxReceiving, CreatedAt: at})
	if want := `{"id":"mbx_x","account":"acc_y","state":"receiving","created_at":"2026-12-24T10:00:00Z","retention_days":0,"verified":false}`; string(out) != want {
		t.Fatalf("got %s", out)
	}
}

// The kinds: forwarding is not a provider's, the three others are, and an
// empty kind (a record written before ADR 0042) is forwarding's.
func TestMailboxKinds(t *testing.T) {
	for _, k := range MailboxProviderKinds {
		if !k.FromProvider() {
			t.Errorf("%s is not from a provider", k)
		}
	}
	for _, k := range []MailboxKind{MailboxForwarding, "", "Gmail", "pop3"} {
		if k.FromProvider() {
			t.Errorf("%q is from a provider", k)
		}
	}
	if !slices.Equal(MailboxProviderKinds, []MailboxKind{"gmail", "outlook", "imap"}) {
		t.Errorf("%v", MailboxProviderKinds)
	}
}

// The callback's fixed reasons are exactly ADR 0042's, in its order, each
// the code of an error the routes answer; provider_failed is the code of
// sign-in's ErrProviderFailed too, with words for a mailbox.
func TestTheConnectReasonsAreTheRecords(t *testing.T) {
	want := []string{
		"cancelled", "admin_approval_needed", "scope_not_granted", "provider_account_in_use", "provider_account_mismatch",
		"too_many_mailboxes", "too_many_reconnects", "signed_out", "providers_closed", "provider_failed",
	}
	if !slices.Equal(ConnectReasons, want) {
		t.Fatalf("%v", ConnectReasons)
	}
	if !errors.Is(ErrConnectFailed, ErrProviderFailed) || ErrConnectFailed.Message == ErrProviderFailed.Message {
		t.Error("provider_failed: the same code, other words")
	}
	codes := map[string]bool{}
	for _, e := range []*Error{
		ErrConnectCancelled, ErrAdminApprovalNeeded, ErrScopeNotGranted, ErrProviderAccountInUse, ErrProviderAccountMismatch,
		ErrTooManyReconnects, ErrSignedOut, ErrProvidersClosed, ErrConnectFailed, ErrInvalidHistory, ErrIMAPHostUnknown,
		ErrIMAPLoginFailed, ErrIMAPDisabled, ErrSourceClosed,
	} {
		if codes[e.Code] || e.Message == "" {
			t.Errorf("%s: repeated or without words", e.Code)
		}
		codes[e.Code] = true
	}
	if !slices.Equal(ProviderHistoryDays, []int{0, 30, 90}) || ProviderHistoryDefault != 30 || !slices.Contains(ProviderHistoryDays, ProviderHistoryDefault) {
		t.Error("the history choices")
	}
	if MaxReconnects != 10 || MaxReconnectsPeriod != 30*24*time.Hour {
		t.Error("the reconnections' bound")
	}
}
