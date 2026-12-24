//go:build dev

package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/oauth"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/store"
	"github.com/permaily-org/permaily/pkg/attestation"
)

// T71 (ADR 0042, E24), with T199's composed half, T118's and T68's local
// half, and T46 over the routes a dormant image serves: a test build with
// providers and Outlook open (a fake engine plugged in) leaves Gmail,
// Outlook and IMAP mailboxes in the storage; the production image's
// providers, dormant and without an engine, then run over it, as after a
// rollback: every connect route answers providers_closed and makes
// nothing, GET /api/v1/mailboxes/providers answers (no 404) and offers no
// kind, Import refuses every kind, nothing reaches the provider egress
// (a counting proxy sees no CONNECT, Outlook's mailbox included), /status
// publishes providers.open false with no Microsoft destination, the person
// still lists, reads, downloads and deletes their copies, and no log line
// holds a token, a password, a subject, an address or a word of the mail.
func TestT71TheDormantImageConnectsNothing(t *testing.T) {
	// The test build: providers and Outlook open, every use closed, an
	// engine of the test's.
	open := openProviders()
	open.OutlookOpen, open.MicrosoftClientID = true, "microsoft-mail-client"
	a := startProviders(t, nil, open, nil)
	ana, account := a.signUp("ana@example.org")
	boxes := map[contracts.MailboxKind][2]string{}
	for _, kind := range contracts.MailboxProviderKinds {
		id, msg := a.connectProvider(account, kind, "Heron schedule "+string(kind)+" 4d2e", "The heron flies at dawn "+string(kind)+".")
		boxes[kind] = [2]string{id, msg}
	}

	// The production image's providers, dormant, over the same storage:
	// it composes no engine.
	d := startProviders(t, a.shared, imageProviders(t), nil)
	var offered contracts.MailboxProviders
	d.decode(d.call(ana, "GET", "/api/v1/mailboxes/providers", ""), 200, &offered)
	if len(offered.Kinds) != 0 || len(offered.IMAP) != 0 || offered.GmailWeekly {
		t.Fatalf("a dormant image offers %+v", offered)
	}
	closed := func(a mailAnswer) bool { return a.code >= 400 && strings.Contains(a.body, `"providers_closed"`) }
	for _, kind := range []contracts.MailboxKind{contracts.MailboxGmail, contracts.MailboxOutlook} {
		if r := d.call(ana, "POST", "/api/v1/mailboxes/connect/start", `{"provider":"`+string(kind)+`","history_days":30,"label":"New"}`); !closed(r) || len(r.header.Values("Set-Cookie")) != 0 {
			t.Errorf("start %s: %d %s", kind, r.code, r.body)
		}
		if r := d.call(ana, "POST", "/api/v1/mailboxes/connect/start", `{"provider":"`+string(kind)+`","mailbox":"`+boxes[kind][0]+`"}`); !closed(r) {
			t.Errorf("start %s again: %d %s", kind, r.code, r.body)
		}
	}
	if r := d.call(ana, "POST", "/api/v1/mailboxes/connect/imap", `{"host":"fastmail","username":"osprey@fastmail.com","app_password":"osprey-app-password-new","history_days":30,"label":"New"}`); !closed(r) {
		t.Errorf("connect imap: %d %s", r.code, r.body)
	}
	if r := d.call(ana, "POST", "/api/v1/mailboxes/"+boxes[contracts.MailboxIMAP][0]+"/reconnect/imap", `{"app_password":"osprey-app-password-new"}`); !closed(r) {
		t.Errorf("reconnect imap: %d %s", r.code, r.body)
	}
	back := d.call(ana, "GET", "/api/v1/mailboxes/connect/callback?"+url.Values{"state": {oauth.NewState()}, "code": {"4/0Ab-code"}}.Encode(), "")
	if back.code != 303 || back.header.Get("Location") != "/mailboxes#connect_error=providers_closed" {
		t.Errorf("the callback: %d %s", back.code, back.header.Get("Location"))
	}
	// Malformed, every connect route answers the same: the barrier comes
	// before anything sent is read.
	for path, body := range map[string]string{
		"/api/v1/mailboxes/connect/start":                                          `not json`,
		"/api/v1/mailboxes/connect/imap":                                           `{"host":`,
		"/api/v1/mailboxes/" + boxes[contracts.MailboxIMAP][0] + "/reconnect/imap": `[1,2]`,
	} {
		if r := d.call(ana, "POST", path, body); !closed(r) {
			t.Errorf("%s malformed: %d %s", path, r.code, r.body)
		}
	}
	for _, q := range []string{"", "state=short", "code=a&code=b"} {
		if r := d.call(ana, "GET", "/api/v1/mailboxes/connect/callback?"+q, ""); r.code != 303 || r.header.Get("Location") != "/mailboxes#connect_error=providers_closed" {
			t.Errorf("the callback %q: %d %s", q, r.code, r.header.Get("Location"))
		}
	}
	for _, e := range d.shared.mem.AllEntries() {
		if strings.HasPrefix(e.Partition, "pending#mailconnect#") {
			t.Fatal("a trip was kept")
		}
	}
	// Import refuses every kind: nothing is read or stored.
	for kind, b := range boxes {
		if _, err := d.p.mailboxes.Importer().OpenProvider(context.Background(), b[0]); !errors.Is(err, mailboxes.ErrProviderOff) {
			t.Errorf("%s opened for a step: %v", kind, err)
		}
	}
	// The person's own copies stay hers: listed, read, downloaded, deleted.
	var list contracts.MailboxList
	d.decode(d.call(ana, "GET", "/api/v1/mailboxes", ""), 200, &list)
	if len(list.Mailboxes) != 3 {
		t.Fatalf("Ana's mailboxes: %+v", list)
	}
	for _, m := range list.Mailboxes {
		if m.State != contracts.MailboxProviderOff {
			t.Errorf("%s is %s in a dormant image", m.Kind, m.State)
		}
	}
	for kind, b := range boxes {
		var page contracts.MessagePage
		d.decode(d.call(ana, "GET", "/api/v1/mailboxes/"+b[0]+"/messages", ""), 200, &page)
		if len(page.Messages) != 1 || !strings.HasPrefix(page.Messages[0].Subject, "Heron schedule") {
			t.Fatalf("%s's messages: %+v", kind, page)
		}
		if r := d.call(ana, "GET", "/api/v1/mailboxes/"+b[0]+"/messages/"+b[1], ""); r.code != 200 || !strings.Contains(r.body, "heron flies") {
			t.Errorf("%s's message: %d", kind, r.code)
		}
		if r := d.call(ana, "GET", "/api/v1/mailboxes/"+b[0]+"/messages/"+b[1]+"/raw", ""); r.code != 200 || !strings.Contains(r.body, "heron flies") {
			t.Errorf("%s's raw message: %d", kind, r.code)
		}
	}
	gmail := boxes[contracts.MailboxGmail]
	if r := d.call(ana, "DELETE", "/api/v1/mailboxes/"+gmail[0]+"/messages/"+gmail[1], ""); r.code >= 300 {
		t.Fatalf("delete: %d %s", r.code, r.body)
	}
	if r := d.call(ana, "GET", "/api/v1/mailboxes/"+gmail[0]+"/messages/"+gmail[1], ""); r.code != 404 {
		t.Fatalf("a deleted copy: %d", r.code)
	}
	// /status: dormant, no Microsoft destination.
	var st attestation.Status
	d.decode(d.call(ana, "GET", "/status", ""), 200, &st)
	if st.Providers == nil || st.Providers.Open || st.Providers.OutlookOpen || st.Providers.Ready {
		t.Fatalf("/status's providers: %+v", st.Providers)
	}
	raw, _ := json.Marshal(st.Providers)
	if strings.Contains(string(raw), `"host":"graph.microsoft.com"`) || strings.Contains(string(raw), `"host":"login.microsoftonline.com"`) {
		t.Fatalf("a Microsoft destination while Outlook is off: %s", raw)
	}
	if a.dials.count() != 0 || d.dials.count() != 0 {
		t.Fatalf("the provider egress was dialled %d and %d times", a.dials.count(), d.dials.count())
	}
	for _, w := range []*provWorld{a, d} {
		out := w.logs.String()
		for _, secret := range []string{"osprey", "1//0", "M.C5_BAY", "110248495921238986420", "9188040d", "66f3-3332", "fastmail.com", "Heron", "heron", "4d2e",
			"ana@example.org", account, gmail[0], gmail[1], "provider.example", "kestrel"} {
			if strings.Contains(out, secret) {
				t.Fatalf("the log holds %q:\n%s", secret, out)
			}
		}
	}
}

// T169's DKIM half (ADR 0042, question 9), over the composed image: a
// provider message with two DKIM signatures goes through the real Import;
// with the kind's dkim use closed (every release up to the opening one)
// the resolver is never asked and the copy has no DKIM result; with it
// open, it is asked once a signature.
func TestT169DKIMFollowsTheImagesUse(t *testing.T) {
	for _, dkim := range []bool{false, true} {
		var mu sync.Mutex
		var asked []string
		pc := openProviders()
		pc.Uses[contracts.MailboxGmail] = providers.Uses{DKIM: dkim}
		devMailProviders.Store(nil)
		w := startProvidersWith(t, pc, func(name string) {
			mu.Lock()
			asked = append(asked, name)
			mu.Unlock()
		})
		w.headers = "DKIM-Signature: v=1; a=rsa-sha256; d=signer-one.example; s=sel1; c=relaxed/relaxed; h=from:subject; bh=47DEQpj8HBSa+/TImW+5JCeuQeRkm5NMpJWZG3hSuFU=; b=AAAA\r\n" +
			"DKIM-Signature: v=1; a=rsa-sha256; d=signer-two.example; s=sel2; c=relaxed/relaxed; h=from:subject; bh=47DEQpj8HBSa+/TImW+5JCeuQeRkm5NMpJWZG3hSuFU=; b=AAAA\r\n"
		_, account := w.signUp("dkim@example.org")
		mbx, msg := w.connectProvider(account, contracts.MailboxGmail, "Signed ledger", "Signed twice.")
		mu.Lock()
		got := slices.Clone(asked)
		mu.Unlock()
		box, err := w.p.mailboxes.Open(context.Background(), mailboxes.Caller{Account: account}, mbx, mailboxes.AccessReadMessage)
		if err != nil {
			t.Fatal(err)
		}
		m, err := w.p.reader.Get(context.Background(), box, msg)
		if err != nil {
			t.Fatal(err)
		}
		switch {
		case !dkim && (len(got) != 0 || len(m.Auth) != 0):
			t.Errorf("dkim closed: asked %v, results %+v", got, m.Auth)
		case dkim && (!slices.Equal(sorted(got), []string{"sel1._domainkey.signer-one.example", "sel2._domainkey.signer-two.example"}) || len(m.Auth) != 2):
			t.Errorf("dkim open: asked %v, results %+v", got, m.Auth)
		}
	}
}

func sorted(s []string) []string { s = slices.Clone(s); slices.Sort(s); return s }

// The dormant image composes no engine (ADR 0042, "Changed while building
// pull request 9, second half"): the production image's providers, run as
// the image runs them (its poller not left to the test), make no engine,
// hold no pool, run no Run, dial no provider and read nothing of the
// poller's partitions (the schedule, the due minutes) nor the index of
// mailboxes the repair walks, while idle; an open image, the positive
// control, makes its engine and reads its due index at once.
func TestTheDormantImageComposesNoEngine(t *testing.T) {
	made := 0
	prev := newProviderSync
	t.Cleanup(func() { newProviderSync = prev })
	newProviderSync = func(p providerSyncParts) (providerSync, error) { made++; return prev(p) }
	watch := func() (*devStorage, func() int) {
		shared, err := newDevStorage()
		if err != nil {
			t.Fatal(err)
		}
		var mu sync.Mutex
		reads := 0
		shared.mem.Interrupt = func(_ context.Context, step store.Step, partition, key string) error {
			if strings.HasPrefix(partition, "providers#") || partition == "mailboxes" && step == store.StepRead && key == "" {
				mu.Lock()
				reads++
				mu.Unlock()
			}
			return nil
		}
		return shared, func() int { mu.Lock(); defer mu.Unlock(); return reads }
	}
	running := func(c *config) { c.providersManual = false }

	shared, reads := watch()
	d := startProvidersLookup(t, shared, imageProviders(t), nil, running)
	time.Sleep(2 * time.Second)
	if made != 0 || d.p.providers.sync != nil || d.p.providers.pool != nil || d.p.providers.done != nil || d.p.providers.slot != nil {
		t.Fatalf("the dormant image composed an engine: made %d", made)
	}
	if n := reads(); n != 0 || d.dials.count() != 0 {
		t.Fatalf("the dormant image read the poller's partitions %d times, dialled %d", n, d.dials.count())
	}

	shared, reads = watch()
	o := startProvidersLookup(t, shared, openProviders(), nil, running)
	for i := 0; reads() == 0 && i < 300; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if made != 1 || o.p.providers.sync == nil || o.p.providers.pool == nil || o.p.providers.done == nil || reads() == 0 {
		t.Fatalf("the open image: made %d, read %d", made, reads())
	}
}
