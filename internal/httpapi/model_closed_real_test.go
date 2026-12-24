package httpapi_test

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/domain"
	"github.com/permaily-org/permaily/internal/httpapi"
	"github.com/permaily-org/permaily/internal/inbox"
	"github.com/permaily-org/permaily/internal/inbox/inboxtest"
	provider "github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/query"
	"github.com/permaily-org/permaily/internal/services/accountrules/accountrulestest"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/store"
)

// T84 (ADR 0042, the routes' half; E12), over the real accounts and
// mailboxes services: with the model's use of a provider kind closed by the
// image, the matches route, the rules' criteria preview and the removal
// preview open the mailbox with mailboxes.AccessModel and are refused
// source_closed before anything of its mail is read or asked, with the
// notices agreed and ask_model set or not; the person's own list, read,
// download, plain search and delete of the same mailbox work.
func TestT84TheModelsRoutesRefuseAClosedProvider(t *testing.T) {
	a := newApp(t)
	ctx := context.Background()
	me := a.signIn("ana@example.org")
	ask := &textAsker{}
	log := slog.New(slog.NewTextHandler(a.logs, nil))
	image := provider.Closed()
	image.Open, image.GoogleClientID = true, "client.apps.googleusercontent.com" // every use closed
	boxes, err := mailboxes.New(mailboxes.Config{
		Records: &store.Anchored{Records: a.mem, Commits: store.NewMemoryCommits(), Strict: true, OnlyNewest: true},
		Storage: a.mem, Keys: a.sealer, Accounts: a.svc, Domain: "inbox.permaily.test", Log: log, Providers: image,
	})
	if err != nil {
		t.Fatal(err)
	}
	matcher := &watchedMatcher{Matcher: inbox.NewMatcher(a.mem, query.Eval)}
	mine, previews := httpapi.MailboxesWithRulePreviews(httpapi.MailboxesConfig{
		Service: boxes, Reader: inbox.NewReader(a.mem), Matcher: matcher, Sessions: a.svc, ModelNotices: a.svc, Asker: ask, Log: log,
	})
	rules := &accountrulestest.Fake{Notice: rulesNotice, Now: time.Now}
	app := httpapi.NewAppMux()
	app.Handle("/api/v1/mailboxes/", mine)
	httpapi.MountRules(app, httpapi.RulesConfig{Rules: rules, Standing: a.svc, Previews: previews, Sessions: a.svc, Log: log, Notice: rulesNotice, Now: time.Now})
	app.Handle("/", httpapi.AccountsAPI(a.svc, log))
	a.h = httpapi.AppHost(app, mine)

	c := mailboxes.Caller{Account: me.Account.ID, ConfirmedUntil: time.Now().Add(time.Hour)}
	subject := provider.Subject{Kind: contracts.MailboxGmail, ID: "110248495921238986420"}
	box, err := boxes.ConnectProvider(ctx, c, mailboxes.NewProvider{
		Kind: contracts.MailboxGmail, Subject: subject, HistoryDays: 30, Label: "Gmail",
		Grant: mailboxes.Grant{
			RefreshToken: provider.NewSecret("1//0refresh"), Scopes: []string{"https://www.googleapis.com/auth/gmail.readonly"}, GrantedAt: time.Now(),
		},
		Baseline: func(context.Context) (uint64, error) { return 4242, nil },
		Standing: func(context.Context) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	b, err := boxes.Open(ctx, c, box.ID, mailboxes.AccessSearch)
	if err != nil || !b.ModelClosed {
		t.Fatalf("the person's search of a closed provider mailbox: %+v %v", b.ModelClosed, err)
	}
	at := time.Now().Add(-time.Minute)
	id := fmt.Sprintf("%016x%016x", at.UnixNano(), 1)
	raw := "From: sender@example.org\r\nSubject: Call " + marker + "\r\nContent-Type: text/plain\r\n\r\nRing 555 123 4567 about " + marker + ".\r\n"
	msg := inboxtest.FromRaw(ctx, id, at, 30, []byte(raw))
	msg.Meta.Source, msg.Meta.Origin = "gmail", "live"
	if err := inboxtest.Seed(ctx, a.mem, a.mem, b, msg); err != nil {
		t.Fatal(err)
	}
	read(t, a.call("POST", "/api/v1/account/model-notice", `{"version":"`+domain.ModelNoticeVersion+`"}`, nil), 200, nil)
	read(t, a.call("POST", "/api/v1/account/rules-notice", `{"version":"`+rulesNotice+`"}`, nil), 200, nil)

	about := formulaOf(cond("message", "about", marker+" invoices"))
	plain := formulaOf(cond("subject", "contains", marker))
	hold := `{"name":"Hold","criteria":[` + about + `],"effect":"hold","scope":{"to":"all"},"on":true}`
	removal := `{"name":"Calls","criteria":[` + plain + `],"effect":"remove",` +
		`"removal":{"parts":[],"shapes":["phone_number"],"topics":["phone calls"]},"scope":{"to":"all"},"on":true}`
	for _, model := range []string{`,"ask_model":true`, ""} {
		for name, call := range map[string][2]string{
			"matches about":   {"/api/v1/mailboxes/" + box.ID + "/matches", `{"formula":` + about + model + `}`},
			"matches plain":   {"/api/v1/mailboxes/" + box.ID + "/matches", `{"formula":` + plain + model + `}`},
			"criteria":        {"/api/v1/rules/preview", `{"draft":` + hold + `,"mailbox":"` + box.ID + `"` + model + `}`},
			"removal preview": {"/api/v1/rules/preview", `{"draft":` + removal + `,"mailbox":"` + box.ID + `","message":"` + id + `"` + model + `}`},
		} {
			rec := a.call("POST", call[0], call[1], nil)
			var e struct {
				Error struct {
					Code string `json:"code"`
				} `json:"error"`
			}
			_ = json.Unmarshal(rec.Body.Bytes(), &e)
			if rec.Code < 400 || e.Error.Code != "source_closed" {
				t.Errorf("%s%s: %d %s", name, model, rec.Code, rec.Body.String())
			}
		}
	}
	if got := matcher.asked(); len(got) != 0 {
		t.Fatalf("the matcher read the mailbox: %v", got)
	}
	if asked, texts, _ := ask.seen(); len(asked) != 0 || len(texts) != 0 {
		t.Fatal("the model was asked")
	}

	// The person's own uses of the same mailbox are not refused.
	base := "/api/v1/mailboxes/" + box.ID
	for _, path := range []string{base + "/messages", base + "/messages?q=" + marker, base + "/messages/" + id, base + "/messages/" + id + "/raw"} {
		if rec := a.call("GET", path, "", nil); rec.Code != 200 {
			t.Errorf("%s: %d %s", path, rec.Code, rec.Body.String())
		}
	}
	if rec := a.call("DELETE", base+"/messages/"+id, "", nil); rec.Code >= 300 {
		t.Errorf("delete: %d %s", rec.Code, rec.Body.String())
	}
	if out := a.logs.String(); strings.Contains(out, marker) {
		t.Fatalf("the log holds the mail:\n%s", out)
	}
}
