package mailboxes_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/inbox"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/store"
)

var allUses = providers.Uses{Model: true, Vendors: true, DKIM: true}

// T1: a legacy record without kind reads as forwarding (no kind in what
// the person sees, its address and pointer as before); a provider record
// has no address and no pointer, its list entry no recipient, and RCPT TO
// of any address never finds it.
func TestT1KindsAndAddresses(t *testing.T) {
	f := newFloor(t, open(allUses, true))
	e := f.enclave()
	me := caller("acc_me", f.clock)
	fwd := e.mustCreate(t, me)
	gmail := e.connect(t, me, gmailSubject)
	list, err := e.List(ctx, me)
	if err != nil || len(list.Mailboxes) != 2 {
		t.Fatal(list, err)
	}
	for _, m := range list.Mailboxes {
		switch m.ID {
		case fwd.ID:
			if m.Kind != "" || m.Address == "" || m.Sync != nil || m.State != contracts.MailboxWaiting {
				t.Fatalf("forwarding: %+v", m)
			}
		case gmail.ID:
			if m.Kind != contracts.MailboxGmail || m.Address != "" || m.Source != nil || m.Sync == nil || m.Sync.Display != "me@example.com" ||
				m.Sync.HistoryDays != 30 || m.Sync.ConnectedAt.IsZero() || len(m.Confirmations) != 0 || m.Confirmations == nil {
				t.Fatalf("gmail: %+v %+v", m, m.Sync)
			}
		}
	}
	pointers := 0
	for _, en := range f.mem.AllEntries() {
		if strings.HasPrefix(en.Partition, "rcpt#") {
			pointers++
		}
	}
	if pointers != 1 {
		t.Fatalf("%d pointers, want forwarding's alone", pointers)
	}
	if _, err := e.Accept(ctx, fwd.Address); err != nil {
		t.Fatal(err)
	}
	for _, a := range []string{"x@" + domain, "me@example.com", ""} {
		if _, err := e.Accept(ctx, a); !errors.Is(err, mailboxes.ErrNoSuchMailbox) {
			t.Fatalf("%q: %v", a, err)
		}
	}
	// The operator's view counts both, and shows the kind's state.
	if r, err := e.Record(ctx, gmail.ID); err != nil || r.State != contracts.MailboxSyncing {
		t.Fatalf("the operator's record: %+v %v", r, err)
	}
}

// T2: a provider mailbox counts against the five and the ten creations in
// thirty days like any other: with four mailboxes, two connections through
// A and B at once make one, and the other is too_many_mailboxes; ten
// creations of any kinds, then none.
func TestT2TheFiveAndTheTen(t *testing.T) {
	f := newFloor(t, open(allUses, true))
	a, b := f.enclave(), f.enclave()
	me := caller("acc_me", f.clock)
	for range 4 {
		a.mustCreate(t, me)
	}
	var errB error
	once := onlyOnce{}
	a.records.set(func(op, name string) error {
		if op == "put" && name == "mailboxes-"+me.Account {
			once.Do(func() { _, errB = b.ConnectProvider(ctx, me, newProvider(imapSubject)) })
		}
		return nil
	})
	_, errA := a.ConnectProvider(ctx, me, newProvider(gmailSubject))
	a.records.set(nil)
	if errB != nil || !errors.Is(errA, contracts.ErrTooManyMailboxes) {
		t.Fatalf("A %v, B %v", errA, errB)
	}
	list, _ := a.List(ctx, me)
	if len(list.Mailboxes) != 5 {
		t.Fatalf("%d mailboxes", len(list.Mailboxes))
	}
	// Five made so far; disconnect and make again, across kinds, up to ten.
	subjects := []providers.Subject{gmailSubject, outlookSubject, {Kind: contracts.MailboxIMAP, Host: "yahoo", ID: "me@yahoo.com"}, {Kind: contracts.MailboxGmail, ID: "2"}, {Kind: contracts.MailboxGmail, ID: "3"}}
	for i := range 5 {
		if err := a.Disconnect(ctx, me, list.Mailboxes[i].ID); err != nil {
			t.Fatal(err)
		}
		if i%2 == 0 {
			a.connect(t, me, subjects[i])
		} else {
			a.mustCreate(t, me)
		}
	}
	all, _ := a.List(ctx, me)
	if err := a.Disconnect(ctx, me, all.Mailboxes[0].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.ConnectProvider(ctx, me, newProvider(providers.Subject{Kind: contracts.MailboxGmail, ID: "4"})); !errors.Is(err, contracts.ErrTooManyRequests) {
		t.Fatalf("the eleventh creation, a provider's: %v", err)
	}
	if _, err := a.Create(ctx, me, contracts.MailboxCreate{}); !errors.Is(err, contracts.ErrTooManyRequests) {
		t.Fatalf("the eleventh creation, forwarding's: %v", err)
	}
}

// T5 and T40: disconnecting a provider mailbox. After the terminal commit no
// step opens it and its grant does not open (the key is gone from the
// record); the sweep deletes every key its life wrote in its partition
// (grant, sync, fold#, away#, provider seen#, the copies and their
// entries, the settings) and its schedule entry; the same provider account
// connects again at once, as a new mailbox.
func TestT5T40DisconnectingAndTheSweep(t *testing.T) {
	f := newFloor(t, open(allUses, true))
	e := f.enclave()
	me := caller("acc_me", f.clock)
	m := e.connect(t, me, gmailSubject)
	other := e.connect(t, me, imapSubject)
	b := e.box(t, m.ID)
	if g, err := e.Grant(ctx, b); err != nil || g.State != mailboxes.GrantOK || g.RefreshToken.Reveal() != "1//0refresh" {
		t.Fatalf("the grant: %v", err)
	}
	c := e.imported(t, b, gmailMsg("18c1"), message("one"))
	if _, err := inbox.NewKeptStore(f.mem).Keep(ctx, b.Box, c.Message, c.ExpiresAt, decisionsFor("x")); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{mailboxes.KeySync, mailboxes.KeyFold + "ab", mailboxes.KeyAway + "cd"} {
		if err := f.mem.PutEntry(ctx, &store.Entry{Partition: inbox.Partition(m.ID), Key: k, Value: []byte("sealed")}); err != nil {
			t.Fatal(err)
		}
	}
	keys := f.partition(m.ID)
	for _, p := range []string{mailboxes.KeyGrant, mailboxes.KeySync, mailboxes.KeyDeletions, mailboxes.KeyFold, mailboxes.KeyAway, mailboxes.KeyProviderSeen, inbox.KeySearch, inbox.KeyDecision, inbox.KeySettings} {
		if keysWith(keys, p) == 0 {
			t.Fatalf("no %s to sweep: %v", p, keys)
		}
	}
	if !f.sched.has(m.ID) || len(f.messages(m.ID)) != 1 {
		t.Fatal("no schedule or copy")
	}
	if err := e.Disconnect(ctx, me, m.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Importer().OpenProvider(ctx, m.ID); !errors.Is(err, mailboxes.ErrProviderEnded) {
		t.Fatalf("a step after the commit: %v", err)
	}
	if _, err := e.Open(ctx, me, m.ID, mailboxes.AccessListMessages); !errors.Is(err, contracts.ErrNotFound) {
		t.Fatalf("opened after the commit: %v", err)
	}
	if _, err := e.Grant(ctx, mailboxes.ProviderBox{Box: inbox.Box{MailboxID: m.ID, Key: make([]byte, 32)}, Kind: b.Kind, Subject: b.Subject}); !errors.Is(err, mailboxes.ErrNoGrant) {
		t.Fatalf("the grant under another key: %v", err)
	}
	again := e.connect(t, me, gmailSubject)
	if again.ID == m.ID {
		t.Fatal("the same identifier")
	}
	f.sweptFully(t, e)
	if left := f.partition(m.ID); len(left) != 0 || len(f.messages(m.ID)) != 0 || f.sched.has(m.ID) {
		t.Fatalf("left after the sweep: %v, %d copies, schedule %v", left, len(f.messages(m.ID)), f.sched.has(m.ID))
	}
	if !f.sched.has(other.ID) || !f.sched.has(again.ID) || len(f.partition(other.ID)) == 0 {
		t.Fatal("the sweep took another mailbox's")
	}
	if _, err := f.mem.GetEntry(ctx, "mailboxes", m.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("its index entry: %v", err)
	}
}

// T6 and T145: the account's removal ends a provider mailbox as ADR
// 0026's M20 does a forwarding one; a step admitted before it writes nothing
// once IngestDeadline from its reads has passed; a removal that closes the
// list and fails before ending the mailbox refuses every step from the
// close (listed), and provisioning writes no grant; accounts blocked,
// closing or awaiting terms are polled, as forwarded mail is received.
func TestT6T145TheAccountsRemoval(t *testing.T) {
	f := newFloor(t, open(allUses, true))
	e := f.enclave()
	me := caller("acc_me", f.clock)
	m := e.connect(t, me, gmailSubject)
	for _, st := range []mailboxes.Standing{{}, {Closing: true}, {Closing: true, TermsAgreed: true}} {
		f.accounts.Set(me.Account, st)
		if _, err := e.Importer().OpenProvider(ctx, m.ID); err != nil {
			t.Fatalf("%+v: %v", st, err)
		}
	}
	f.accounts.Block(me.Account)
	if _, err := e.Importer().OpenProvider(ctx, m.ID); err != nil {
		t.Fatalf("blocked: %v", err)
	}
	f.accounts.Set(me.Account, mailboxes.Standing{TermsAgreed: true})
	inFlight := e.box(t, m.ID)
	// The removal closes the list and fails before it ends the mailbox.
	stop := e.records.set
	stop(func(op, name string) error {
		if op == "put" && strings.HasPrefix(name, "mailbox-") {
			return errStopped
		}
		return nil
	})
	if err := e.RemoveAccount(ctx, me.Account); !errors.Is(err, errStopped) {
		t.Fatalf("the removal: %v", err)
	}
	stop(nil)
	if _, err := e.Importer().OpenProvider(ctx, m.ID); !errors.Is(err, mailboxes.ErrProviderEnded) {
		t.Fatalf("a step after the close: %v", err)
	}
	// The step in flight writes within its deadline (the sweep's last pass
	// covers it), and nothing after it.
	if _, err := e.Importer().Claim(ctx, inFlight, gmailMsg("18c1")); err != nil {
		t.Fatalf("within the step's deadline: %v", err)
	}
	f.clock.add(mailboxes.IngestDeadline)
	before := len(f.partition(m.ID))
	if _, err := e.Importer().Claim(ctx, inFlight, gmailMsg("18c2")); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("after the step's deadline: %v", err)
	}
	if err := e.PutGrant(ctx, inFlight, &mailboxes.Grant{}); err == nil || len(f.partition(m.ID)) != before {
		t.Fatal("wrote after the deadline")
	}
	if err := e.RemoveAccount(ctx, me.Account); err != nil {
		t.Fatal(err)
	}
	if r, err := e.Record(ctx, m.ID); err == nil {
		t.Fatalf("still a mailbox: %+v", r)
	}
	f.sweptFully(t, e)
	if left := f.partition(m.ID); len(left) != 0 || f.sched.has(m.ID) {
		t.Fatalf("left: %v", left)
	}
}

// T64: provisioning stopped after each step. Before the record, nothing but
// a reservation that ADR 0026's settler fences, and never a grant; after the
// record an active mailbox, shown "Connect again" until its grant is
// written, counted, removable; the person's list remakes a missing index
// entry and schedule (T147's first half).
func TestT64ProvisioningStoppedAtEachStep(t *testing.T) {
	f := newFloor(t, open(allUses, true))
	e := f.enclave()
	me := caller("acc_me", f.clock)

	// Stopped before the record: Gmail's baseline fails, then the commit.
	n := newProvider(gmailSubject)
	n.Baseline = func(context.Context) (uint64, error) { return 0, errStopped }
	if _, err := e.ConnectProvider(ctx, me, n); !errors.Is(err, contracts.ErrConnectFailed) {
		t.Fatalf("a baseline that fails: %v", err)
	}
	e.records.set(func(op, name string) error {
		if op == "create" && strings.HasPrefix(name, "mailbox-") {
			return errStopped
		}
		return nil
	})
	if _, err := e.ConnectProvider(ctx, me, newProvider(gmailSubject)); !errors.Is(err, errStopped) {
		t.Fatal(err)
	}
	e.records.set(nil)
	for _, en := range f.mem.AllEntries() {
		if en.Key == mailboxes.KeyGrant {
			t.Fatal("a grant without a record")
		}
	}
	f.clock.add(mailboxes.ReservationAge)
	if list, err := e.List(ctx, me); err != nil || len(list.Mailboxes) != 0 {
		t.Fatalf("a reservation shown: %+v %v", list, err)
	}

	// Stopped after the record, before the grant.
	undo := f.failing(store.StepEntry, mailboxes.KeyGrant, errStopped)
	if _, err := e.ConnectProvider(ctx, me, newProvider(gmailSubject)); !errors.Is(err, errStopped) {
		t.Fatalf("the grant's write: %v", err)
	}
	undo()
	list, err := e.List(ctx, me)
	if err != nil || len(list.Mailboxes) != 1 {
		t.Fatal(list, err)
	}
	m := list.Mailboxes[0]
	if m.State != contracts.MailboxNeedsReauth || m.Sync.ReauthWhy != contracts.ReauthMissing {
		t.Fatalf("not Connect again: %+v %+v", m, m.Sync)
	}
	if n, _ := e.Count(ctx, me.Account); n != 1 {
		t.Fatalf("counted %d", n)
	}
	// Connecting again writes the grant.
	r := mailboxes.Reconnection{Subject: gmailSubject, RefreshToken: providers.NewSecret("1//0new"), Scopes: []string{"https://www.googleapis.com/auth/gmail.readonly"}, Standing: signedIn}
	if got, err := e.ReconnectProvider(ctx, me, m.ID, r); err != nil || got.State != contracts.MailboxSyncing {
		t.Fatalf("connected again: %+v %v", got, err)
	}
	if err := e.Disconnect(ctx, me, m.ID); err != nil {
		t.Fatal(err)
	}

	// Stopped after the record and its grant, before the index entry and
	// the schedule: the person's list remakes both.
	f.sched.fail = errStopped
	undo = f.failing(store.StepEntry, "mbx_", errStopped) // the index entry's key is the mailbox's identifier
	_, err = e.ConnectProvider(ctx, me, newProvider(imapSubject))
	undo()
	f.sched.fail = nil
	if err == nil {
		t.Fatal("no failure")
	}
	list, _ = e.List(ctx, me)
	if len(list.Mailboxes) != 1 {
		t.Fatalf("%+v", list)
	}
	id := list.Mailboxes[0].ID
	if _, err := f.mem.GetEntry(ctx, "mailboxes", id); err != nil || !f.sched.has(id) {
		t.Fatalf("not remade: %v %v", err, f.sched.has(id))
	}
	if total, _ := e.Total(ctx); total < 1 {
		t.Fatal("not counted for the operator")
	}
}

// T70: the account's removal during provisioning, before the record's
// commit: no mailbox appears, and the removal completes.
func TestT70RemovalDuringProvisioning(t *testing.T) {
	f := newFloor(t, open(allUses, true))
	e := f.enclave()
	me := caller("acc_me", f.clock)
	n := newProvider(imapSubject)
	n.Standing = func(ctx context.Context) error { return e.RemoveAccount(ctx, me.Account) }
	if _, err := e.ConnectProvider(ctx, me, n); err == nil {
		t.Fatal("made a mailbox of a removed account")
	}
	recs, err := e.Records(ctx, me.Account)
	if err != nil || len(recs.Mailboxes) != 0 {
		t.Fatalf("%+v %v", recs, err)
	}
	for _, en := range f.mem.AllEntries() {
		if en.Key == mailboxes.KeyGrant {
			t.Fatal("a grant")
		}
	}
	if _, err := e.ConnectProvider(ctx, me, newProvider(imapSubject)); !errors.Is(err, contracts.ErrAccountClosing) {
		t.Fatalf("after the removal: %v", err)
	}
}

// T125 (choice 3): connecting a provider account already connected in the
// same Permaily account is provider_account_in_use; two such connections
// at once may both succeed, and both work; another Permaily account may
// connect it.
func TestT125OneProviderAccountOneMailbox(t *testing.T) {
	f := newFloor(t, open(allUses, true))
	a, b := f.enclave(), f.enclave()
	me, you := caller("acc_me", f.clock), caller("acc_you", f.clock)
	first := a.connect(t, me, imapSubject)
	if _, err := a.ConnectProvider(ctx, me, newProvider(imapSubject)); !errors.Is(err, contracts.ErrProviderAccountInUse) {
		t.Fatalf("again: %v", err)
	}
	b.connect(t, you, imapSubject)
	if err := a.Disconnect(ctx, me, first.ID); err != nil {
		t.Fatal(err)
	}
	// A reserved, B connects before A's record: both succeed.
	var made contracts.Mailbox
	var errB error
	once := onlyOnce{}
	a.records.set(func(op, name string) error {
		if op == "create" && strings.HasPrefix(name, "mailbox-") {
			once.Do(func() { made, errB = b.ConnectProvider(ctx, me, newProvider(imapSubject)) })
		}
		return nil
	})
	got, errA := a.ConnectProvider(ctx, me, newProvider(imapSubject))
	a.records.set(nil)
	if errA != nil || errB != nil || got.ID == made.ID {
		t.Fatalf("A %v, B %v", errA, errB)
	}
	for _, id := range []string{got.ID, made.ID} {
		if _, err := a.Importer().OpenProvider(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
}

// T118: a dormant image over a store with provider mailboxes made by an
// open one. Its pause, label change, list writes, disconnect of another and
// account removal keep every provider field and entry; it polls and
// connects nothing, and stores nothing.
func TestT118ADormantImageKeepsProviderMailboxes(t *testing.T) {
	f := newFloor(t, open(allUses, true))
	o := f.enclave()
	me := caller("acc_me", f.clock)
	m := o.connect(t, me, gmailSubject)
	gone := o.connect(t, me, imapSubject)
	b := o.box(t, m.ID)
	o.imported(t, b, gmailMsg("18c1"), message("one"))
	before := f.partition(m.ID)
	want, _ := o.Get(ctx, me, m.ID)

	d := f.dormant()
	if _, err := d.Importer().OpenProvider(ctx, m.ID); !errors.Is(err, mailboxes.ErrProviderOff) {
		t.Fatalf("a dormant step: %v", err)
	}
	if _, err := d.ConnectProvider(ctx, me, newProvider(providers.Subject{Kind: contracts.MailboxGmail, ID: "9"})); !errors.Is(err, contracts.ErrProvidersClosed) {
		t.Fatalf("a dormant connection: %v", err)
	}
	if _, err := d.ReconnectProvider(ctx, me, m.ID, mailboxes.Reconnection{Subject: gmailSubject, RefreshToken: providers.NewSecret("x"), Standing: signedIn}); !errors.Is(err, contracts.ErrProvidersClosed) {
		t.Fatalf("a dormant reconnection: %v", err)
	}
	c, _ := o.Importer().Claim(ctx, b, gmailMsg("18c2"))
	if err := d.Importer().Import(ctx, b, c, mailboxes.ImportMessage{Raw: message("two"), Origin: mailboxes.OriginLive}); !errors.Is(err, contracts.ErrProvidersClosed) {
		t.Fatalf("a dormant import: %v", err)
	}
	if got, _ := d.Get(ctx, me, m.ID); got.State != contracts.MailboxProviderOff {
		t.Fatalf("shown %s", got.State)
	}
	label := "Renamed"
	if _, _, err := d.Pause(ctx, m.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Update(ctx, me, m.ID, contracts.MailboxUpdate{Label: &label}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := d.Resume(ctx, m.ID); err != nil {
		t.Fatal(err)
	}
	d.mustCreate(t, me) // a list write
	if err := d.Disconnect(ctx, me, gone.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.List(ctx, me); err != nil {
		t.Fatal(err)
	}
	// Back on the open image: every field and entry is there.
	got, err := o.Get(ctx, me, m.ID)
	if err != nil || got.Kind != want.Kind || got.Label != label || got.Sync.Display != want.Sync.Display ||
		!got.Sync.ConnectedAt.Equal(want.Sync.ConnectedAt) || got.Sync.HistoryDays != want.Sync.HistoryDays || got.State != contracts.MailboxSyncing {
		t.Fatalf("after the dormant image: %+v %+v %v", got, got.Sync, err)
	}
	again := o.box(t, m.ID)
	if again.Subject != gmailSubject || again.GmailBaseline != 4242 || !again.ConnectedAt.Equal(b.ConnectedAt) {
		t.Fatalf("the sealed part: %+v", again.Subject)
	}
	after := f.partition(m.ID)
	for k := range before {
		if _, ok := after[k]; !ok {
			t.Fatalf("%s lost", k)
		}
	}
	if _, err := o.Grant(ctx, again); err != nil {
		t.Fatal(err)
	}
	// The dormant image's account removal ends it whole.
	if err := d.RemoveAccount(ctx, me.Account); err != nil {
		t.Fatal(err)
	}
	if _, err := o.Importer().OpenProvider(ctx, m.ID); !errors.Is(err, mailboxes.ErrProviderEnded) {
		t.Fatal(err)
	}
}

// T147: a provider mailbox disconnected during a seven-day backoff has its
// schedule entry deleted by the sweep of its partition; so does a dormant
// rollback's sweep.
func TestT147TheSweepDeletesTheSchedule(t *testing.T) {
	f := newFloor(t, open(allUses, true))
	o := f.enclave()
	me := caller("acc_me", f.clock)
	m := o.connect(t, me, gmailSubject)
	n := o.connect(t, me, imapSubject)
	if err := o.Disconnect(ctx, me, m.ID); err != nil {
		t.Fatal(err)
	}
	f.clock.add(7 * 24 * time.Hour)
	f.sweptFully(t, o)
	if f.sched.has(m.ID) || !f.sched.has(n.ID) {
		t.Fatal("the schedule entry")
	}
	me = caller(me.Account, f.clock)
	if err := o.Disconnect(ctx, me, n.ID); err != nil {
		t.Fatal(err)
	}
	f.sweptFully(t, f.dormant())
	if f.sched.has(n.ID) {
		t.Fatal("a dormant sweep left the schedule entry")
	}
}

// T197 and T198 (decision 18): with Outlook switched off, connecting an
// Outlook mailbox, new or again, is providers_closed and makes nothing, and
// Import refuses the kind; Outlook mailboxes made by an image with the
// switch on are, read by one with it off, not stepped (the grant never
// opened), shown provider_off, readable, deletable and disconnectable, their
// model and vendor uses refused; Gmail and IMAP beside them are read as
// before.
func TestT197T198OutlookOff(t *testing.T) {
	f := newFloor(t, open(allUses, true))
	on := f.enclave()
	me := caller("acc_me", f.clock)
	ol := on.connect(t, me, outlookSubject)
	g := on.connect(t, me, gmailSubject)
	b := on.box(t, ol.ID)
	c := on.imported(t, b, providers.Occurrence{Kind: contracts.MailboxOutlook, ID: "AAMk1"}, message("one"))

	f.providers = open(allUses, false)
	off := f.enclave()
	entries := len(f.mem.AllEntries())
	if _, err := off.ConnectProvider(ctx, me, newProvider(providers.Subject{Kind: contracts.MailboxOutlook, Tenant: "t", Object: "o2"})); !errors.Is(err, contracts.ErrProvidersClosed) {
		t.Fatalf("connect: %v", err)
	}
	if _, err := off.ReconnectProvider(ctx, me, ol.ID, mailboxes.Reconnection{Subject: outlookSubject, RefreshToken: providers.NewSecret("x"), Standing: signedIn}); !errors.Is(err, contracts.ErrProvidersClosed) {
		t.Fatalf("connect again: %v", err)
	}
	if len(f.mem.AllEntries()) != entries {
		t.Fatal("a refused connection wrote")
	}
	if _, err := off.Importer().OpenProvider(ctx, ol.ID); !errors.Is(err, mailboxes.ErrProviderOff) {
		t.Fatalf("a step: %v", err)
	}
	c2, _ := on.Importer().Claim(ctx, b, providers.Occurrence{Kind: contracts.MailboxOutlook, ID: "AAMk2"})
	if err := off.Importer().Import(ctx, b, c2, mailboxes.ImportMessage{Raw: message("two"), Origin: mailboxes.OriginLive}); !errors.Is(err, contracts.ErrProvidersClosed) {
		t.Fatalf("an import: %v", err)
	}
	if _, err := off.Importer().OpenProvider(ctx, g.ID); err != nil {
		t.Fatalf("gmail beside it: %v", err)
	}
	got, _ := off.Get(ctx, me, ol.ID)
	if got.State != contracts.MailboxProviderOff {
		t.Fatalf("shown %s", got.State)
	}
	if _, err := off.Open(ctx, me, ol.ID, mailboxes.AccessModel); !errors.Is(err, contracts.ErrSourceClosed) {
		t.Fatal(err)
	}
	if _, err := off.OpenForConnection(ctx, me.Account, ol.ID); !errors.Is(err, contracts.ErrSourceClosed) {
		t.Fatal(err)
	}
	r := inbox.NewReaderAt(f.mem, f.clock.now)
	ob, err := off.Open(ctx, me, ol.ID, mailboxes.AccessReadMessage)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Raw(ctx, ob, c.Message); err != nil {
		t.Fatalf("download: %v", err)
	}
	if n, err := r.Delete(ctx, ob, []string{c.Message}); err != nil || n != 1 {
		t.Fatalf("delete: %d %v", n, err)
	}
	if err := off.Disconnect(ctx, me, ol.ID); err != nil {
		t.Fatal(err)
	}
	if len(f.notices.Sent()) == 0 {
		t.Fatal("no notices at all")
	}
}
