package accounts

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/idp"
)

// TestSessionOpen is the export connecting a mailbox checks immediately
// before its commit (ADR 0042, "The trip", step 6; T114): the session still
// there, of the same sign-out generation.
func TestSessionOpen(t *testing.T) {
	w, ctx := newWorld(t), context.Background()
	me, cookie := w.signUp("ana@example.org")
	who := w.who(cookie)
	open := func(id string, gen int) bool {
		t.Helper()
		ok, err := w.svc.SessionOpen(ctx, me.Account.ID, id, gen)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if !open(who.Session.ID, who.SignOuts()) {
		t.Fatal("a running session is not open")
	}
	if open(who.Session.ID, who.SignOuts()+1) {
		t.Fatal("open at another generation")
	}
	if ok, err := w.svc.SessionOpen(ctx, "acc_nope", who.Session.ID, 0); ok || err != nil {
		t.Fatal("an account that is no identifier", ok, err)
	}
	// Every device signed out: closed, though its entry is still there.
	_, second := w.signIn("ana@example.org")
	other := w.who(second)
	if _, err := w.svc.CloseAccountSessions(ctx, me.Account.ID); err != nil {
		t.Fatal(err)
	}
	if open(who.Session.ID, who.SignOuts()) || open(other.Session.ID, other.SignOuts()) {
		t.Fatal("open after every device was signed out")
	}
	// A session closed: closed.
	_, third := w.signIn("ana@example.org")
	last := w.who(third)
	if !open(last.Session.ID, last.SignOuts()) || last.SignOuts() == who.SignOuts() {
		t.Fatalf("the new session: open %v, generation %d", open(last.Session.ID, last.SignOuts()), last.SignOuts())
	}
	if err := w.svc.CloseSession(ctx, last, last.Session.ID); err != nil {
		t.Fatal(err)
	}
	if open(last.Session.ID, last.SignOuts()) {
		t.Fatal("open after it was closed")
	}
}

// TestMailApps is the operator's mail applications in the providers'
// applications' record (ADR 0042, "The applications"; T16's service half).
func TestMailApps(t *testing.T) {
	w, ctx := newWorld(t), context.Background()
	w.on(idp.Google)
	const secret = "GOCSPX-mail~Secret_0001"
	if _, _, set, err := w.svc.MailApp(ctx, MailAppGoogle); set || err != nil {
		t.Fatal("set before it was", err)
	}
	if _, err := w.svc.MailAppInfo(ctx, MailAppGoogle); !errors.Is(err, contracts.ErrNotFound) {
		t.Fatal(err)
	}
	got, err := w.svc.SetMailApp(ctx, MailAppGoogle, contracts.ProviderAppSet{ClientID: "mail.apps.googleusercontent.com", ClientSecret: secret})
	if err != nil || *got != (contracts.ProviderApp{Provider: MailAppGoogle, ClientID: "mail.apps.googleusercontent.com", SetAt: w.now}) {
		t.Fatal(got, err)
	}
	id, s, set, err := w.svc.MailApp(ctx, MailAppGoogle)
	if err != nil || !set || id != "mail.apps.googleusercontent.com" || s != secret {
		t.Fatal(id, set, err)
	}
	if info, err := w.svc.MailAppInfo(ctx, MailAppGoogle); err != nil || *info != *got {
		t.Fatal(info, err)
	}
	// Sealed with signing in's, never readable in the storage; signing in's
	// own list and providers do not show it, and it signs nobody in.
	if left := w.stored(secret, "googleusercontent"); len(left) != 0 {
		t.Fatalf("readable: %q", left)
	}
	list, err := w.svc.ProviderApps(ctx)
	if err != nil || len(list.Providers) != 1 || list.Providers[0].Provider != "google" {
		t.Fatalf("signing in's list: %+v %v", list, err)
	}
	on, err := w.svc.ProvidersOn(ctx)
	if err != nil || strings.Contains(fmt.Sprint(on.Providers), "mail") {
		t.Fatal(on, err)
	}
	if _, _, err := w.svc.StartProvider(ctx, nil, contracts.ProviderStart{Provider: MailAppGoogle}); !errors.Is(err, contracts.ErrProviderOff) {
		t.Fatalf("a mail application signs in: %v", err)
	}
	// Signing in's application changed leaves the mail one, and back.
	if _, err := w.svc.SetProviderApp(ctx, "google", contracts.ProviderAppSet{ClientID: "signin", ClientSecret: "Secret-9"}); err != nil {
		t.Fatal(err)
	}
	if err := w.svc.RemoveProviderApp(ctx, "google"); err != nil {
		t.Fatal(err)
	}
	if _, _, set, _ := w.svc.MailApp(ctx, MailAppGoogle); !set {
		t.Fatal("removing signing in's removed mail's")
	}
	// Not a mail application, or not one.
	for _, name := range []string{"google", "", "outlook-mail", "Google-mail"} {
		if _, err := w.svc.SetMailApp(ctx, name, contracts.ProviderAppSet{ClientID: "id", ClientSecret: "Secret-9"}); !errors.Is(err, contracts.ErrNotFound) {
			t.Errorf("%q: %v", name, err)
		}
		if err := w.svc.RemoveMailApp(ctx, name); !errors.Is(err, contracts.ErrNotFound) {
			t.Errorf("%q: %v", name, err)
		}
		if _, _, set, err := w.svc.MailApp(ctx, name); set || err != nil {
			t.Errorf("%q: %v", name, err)
		}
		if _, err := w.svc.MailAppInfo(ctx, name); !errors.Is(err, contracts.ErrNotFound) {
			t.Errorf("%q: %v", name, err)
		}
	}
	if _, err := w.svc.SetMailApp(ctx, MailAppMicrosoft, contracts.ProviderAppSet{ClientID: "two words", ClientSecret: secret}); !errors.Is(err, contracts.ErrInvalidProviderApp) || strings.Contains(err.Error(), secret) {
		t.Fatal(err)
	}
	// Removed: not set, through another enclave within appsFresh.
	if err := w.svc.RemoveMailApp(ctx, MailAppGoogle); err != nil {
		t.Fatal(err)
	}
	if err := w.svc.RemoveMailApp(ctx, MailAppGoogle); err != nil {
		t.Fatal("removing what is not set", err)
	}
	w.now = w.now.Add(time.Minute)
	if _, _, set, _ := w.svc.MailApp(ctx, MailAppGoogle); set {
		t.Fatal("set after it was removed")
	}
	w.quiet(secret, "googleusercontent")
}
