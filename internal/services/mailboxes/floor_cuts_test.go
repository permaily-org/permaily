package mailboxes_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/inbox"
	"github.com/permaily-org/permaily/internal/keys"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/store"
)

// The floor's operations cut at every store call (ADR 0042, "Effect
// boundaries"): the k-th call of the operation fails, for every k until one
// passes them all. After each cut the floor's invariants hold: never a
// grant without its mailbox's record (T64), a claim stored only with its
// copy there, a claim gone only with nothing of its copy left, and the
// operation's error is the cut's or one of its own, never a panic.

// cutAt fails the k-th store call from now on; hit says whether it came.
func (w *world) cutAt(k int32) (hit func() bool) {
	var n atomic.Int32
	w.setInterrupt(func(context.Context, store.Step, string, string) error {
		if n.Add(1) == k {
			return errStopped
		}
		return nil
	})
	return func() bool { return n.Load() >= k }
}

// sweepCuts runs op once for every cut until a run meets none.
func sweepCuts(t *testing.T, name string, setup func(t *testing.T) (*claims, func() error), check func(t *testing.T, c *claims, err error)) {
	t.Helper()
	for k := int32(1); k < 200; k++ {
		c, op := setup(t)
		hit := c.cutAt(k)
		err := op()
		c.setInterrupt(nil)
		if !hit() {
			if err != nil {
				t.Fatalf("%s with no cut: %v", name, err)
			}
			return
		}
		check(t, c, err)
	}
	t.Fatalf("%s: more than 200 store calls", name)
}

func TestTheFloorsOperationsCutAtEveryCall(t *testing.T) {
	noGrantWithoutRecord := func(t *testing.T, c *claims, _ error) {
		t.Helper()
		for _, e := range c.mem.AllEntries() {
			if e.Key == mailboxes.KeyGrant {
				id := strings.TrimPrefix(e.Partition, "mailbox#")
				if _, err := c.e.Record(ctx, id); err != nil {
					t.Fatalf("a grant without its record: %v", err)
				}
				if _, err := c.mem.GetEntry(ctx, e.Partition, mailboxes.KeyDeletions); err != nil {
					t.Fatalf("a grant without its deletion allowance: %v", err)
				}
			}
		}
	}
	sweepCuts(t, "ConnectProvider", func(t *testing.T) (*claims, func() error) {
		f := newFloor(t, open(allUses, true))
		c := &claims{floor: f, e: f.enclave(), r: inbox.NewReaderAt(f.mem, f.clock.now)}
		return c, func() error {
			_, err := c.e.ConnectProvider(ctx, caller("acc_me", f.clock), newProvider(gmailSubject))
			return err
		}
	}, noGrantWithoutRecord)
	sweepCuts(t, "ReconnectProvider", func(t *testing.T) (*claims, func() error) {
		c := newClaims(t)
		return c, func() error {
			_, err := c.e.ReconnectProvider(ctx, caller("acc_me", c.clock), c.id, mailboxes.Reconnection{Subject: gmailSubject, RefreshToken: providers.NewSecret("1//0n"), Standing: signedIn})
			return err
		}
	}, noGrantWithoutRecord)
	sweepCuts(t, "the view", func(t *testing.T) (*claims, func() error) {
		c := newClaims(t)
		return c, func() error {
			_, err := c.e.List(ctx, caller("acc_me", c.clock))
			return err
		}
	}, func(*testing.T, *claims, error) {})

	storedHasCopy := func(o providers.Occurrence) func(t *testing.T, c *claims, err error) {
		return func(t *testing.T, c *claims, _ error) {
			t.Helper()
			cl, err := c.e.Importer().Read(ctx, c.step(t), o)
			if errors.Is(err, store.ErrNotFound) {
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			got := c.parts(c.id, cl.Message)
			switch cl.State {
			case mailboxes.ClaimStored:
				if len(got) == 0 && !c.mark(c.id, cl.Message) {
					t.Fatalf("stored with no copy and no deletion: %+v", cl)
				}
			case mailboxes.ClaimGone:
				if len(got) != 0 {
					t.Fatalf("gone with %v left", got)
				}
			}
		}
	}
	o := gmailMsg("18c1")
	sweepCuts(t, "Claim and Import", func(t *testing.T) (*claims, func() error) {
		c := newClaims(t)
		b := c.step(t)
		return c, func() error {
			cl, err := c.e.Importer().Claim(ctx, b, o)
			if err != nil {
				return err
			}
			return c.e.Importer().Import(ctx, b, cl, mailboxes.ImportMessage{Raw: message("one"), Origin: mailboxes.OriginLive, CheckedIn: "n1"})
		}
	}, storedHasCopy(o))
	sweepCuts(t, "a refused import of a stale takeover", func(t *testing.T) (*claims, func() error) {
		c := newClaims(t)
		c.stoppedBeforeMark(t, c.e, o, message("first"))
		c.clock.add(mailboxes.ClaimStale)
		b := c.step(t)
		return c, func() error {
			cl, err := c.e.Importer().Claim(ctx, b, o)
			if err != nil {
				return err
			}
			big := make([]byte, providers.MaxMessageBytes+1)
			if err := c.e.Importer().Import(ctx, b, cl, mailboxes.ImportMessage{Raw: big, Origin: mailboxes.OriginLive}); !errors.Is(err, providers.ErrTooLarge) {
				return errors.Join(errors.New("not refused"), err)
			}
			return nil
		}
	}, storedHasCopy(o))
	sweepCuts(t, "the deletion order", func(t *testing.T) (*claims, func() error) {
		c := newClaims(t)
		c.e.imported(t, c.step(t), o, message("one"))
		b := c.step(t)
		return c, func() error {
			cl, err := c.e.Importer().Read(ctx, b, o)
			if err != nil {
				return err
			}
			for _, to := range []mailboxes.ClaimState{mailboxes.ClaimChecking, mailboxes.ClaimDeleting} {
				if err := c.e.Importer().Transit(ctx, b, cl, mailboxes.ClaimWrite{To: to}); err != nil {
					return err
				}
			}
			return c.e.Importer().Finish(ctx, b, cl)
		}
	}, storedHasCopy(o))
	sweepCuts(t, "a step's reads, the grant and a scope's claims", func(t *testing.T) (*claims, func() error) {
		c := newClaims(t)
		return c, func() error {
			b, err := c.e.Importer().OpenProvider(ctx, c.id)
			if err != nil {
				return err
			}
			if _, err := c.e.Grant(ctx, b); err != nil {
				return err
			}
			_, err = c.e.Importer().List(ctx, b, o.Scope(), "", 10)
			return err
		}
	}, func(*testing.T, *claims, error) {})
	sweepCuts(t, "a person's delete of a message being stored", func(t *testing.T) (*claims, func() error) {
		c := newClaims(t)
		a := c.stoppedBeforeMark(t, c.e, o, message("one"))
		person := c.person(t)
		return c, func() error {
			_, err := c.r.Delete(ctx, person, []string{a.Message})
			return err
		}
	}, func(t *testing.T, c *claims, err error) {
		t.Helper()
		// Nothing is deleted before the claim is written stored.
		cl, rerr := c.e.Importer().Read(ctx, c.step(t), o)
		if rerr != nil {
			t.Fatal(rerr)
		}
		if cl.State == mailboxes.ClaimImporting && len(c.parts(c.id, cl.Message)) < 3 {
			t.Fatalf("deleted before the claim's write: %v", c.parts(c.id, cl.Message))
		}
	})
}

// stoppableKeys is the key service, failing while fail is set.
type stoppableKeys struct {
	mailboxes.Keys
	fail atomic.Bool
}

func (k *stoppableKeys) NewDataKey(ctx context.Context, c map[string]string) (keys.DataKey, error) {
	if k.fail.Load() {
		return keys.DataKey{}, errStopped
	}
	return k.Keys.NewDataKey(ctx, c)
}

func (k *stoppableKeys) Unwrap(ctx context.Context, wrapped []byte, c map[string]string) ([]byte, error) {
	if k.fail.Load() {
		return nil, errStopped
	}
	return k.Keys.Unwrap(ctx, wrapped, c)
}

// TestTheFloorWhenItsDependenciesFail: a key service that fails, an account
// that is blocked and a record whose sealed subject does not read each
// refuse the floor's operations, writing no grant and opening no step.
func TestTheFloorWhenItsDependenciesFail(t *testing.T) {
	f := newFloor(t, open(allUses, true))
	k := &stoppableKeys{Keys: f.keys}
	e := f.enclaveWith(func(c *mailboxes.Config) { c.Scheduler = f.sched; c.Keys = k })
	me := caller("acc_me", f.clock)
	m := e.connect(t, me, gmailSubject)
	k.fail.Store(true)
	if _, err := e.ConnectProvider(ctx, me, newProvider(imapSubject)); !errors.Is(err, errStopped) {
		t.Fatalf("connect with no key service: %v", err)
	}
	if _, err := e.ReconnectProvider(ctx, me, m.ID, mailboxes.Reconnection{Subject: gmailSubject, RefreshToken: providers.NewSecret("1//0n"), Standing: signedIn}); !errors.Is(err, errStopped) {
		t.Fatalf("reconnect with no key service: %v", err)
	}
	if _, err := e.Importer().OpenProvider(ctx, m.ID); !errors.Is(err, errStopped) {
		t.Fatalf("a step with no key service: %v", err)
	}
	k.fail.Store(false)
	other := providers.Subject{Kind: contracts.MailboxGmail, ID: "220248495921238986421"}
	k.fail.Store(true)
	if _, err := e.ConnectProvider(ctx, me, newProvider(other)); err == nil {
		t.Fatal("a connect whose in-use check could not open a mailbox")
	}
	k.fail.Store(false)

	f.accounts.Block(me.Account)
	if _, err := e.ConnectProvider(ctx, me, newProvider(other)); !errors.Is(err, contracts.ErrUnauthorized) {
		t.Fatalf("blocked: %v", err)
	}
	if _, err := e.ReconnectProvider(ctx, me, m.ID, mailboxes.Reconnection{Subject: gmailSubject, RefreshToken: providers.NewSecret("1//0n"), Standing: signedIn}); !errors.Is(err, contracts.ErrUnauthorized) {
		t.Fatalf("blocked: %v", err)
	}

	// A record whose sealed subject does not read (written by a release
	// that wrote one this one cannot parse).
	g := newFloor(t, open(allUses, true))
	ge := g.enclave()
	gme := caller("acc_me", g.clock)
	bad, err := mailboxes.MakeProviderRecord(ctx, ge.Service, gme.Account, providers.Subject{Kind: contracts.MailboxGmail, ID: ""})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ge.Importer().OpenProvider(ctx, bad); err == nil {
		t.Fatal("a step of a record whose subject does not read")
	}
	if _, err := ge.ReconnectProvider(ctx, gme, bad, mailboxes.Reconnection{Subject: gmailSubject, RefreshToken: providers.NewSecret("1//0n"), Standing: signedIn}); err == nil {
		t.Fatal("reconnected a record whose subject does not read")
	}
	if _, err := ge.Get(ctx, gme, bad); err == nil {
		t.Fatal("viewed a record whose subject does not read")
	}
}

// TestARefusedImportCutAtEveryCall: an import past the preflight, of a new
// claim and of a stale takeover, cut at every store call, never leaves the
// claim terminal over a readable item.
func TestARefusedImportCutAtEveryCall(t *testing.T) {
	defer mailboxes.SetPreflight(func([]byte) error { return errors.New("past a bound") })()
	o := gmailMsg("18c1")
	check := func(t *testing.T, c *claims, _ error) {
		t.Helper()
		cl, err := c.e.Importer().Read(ctx, c.step(t), o)
		if errors.Is(err, store.ErrNotFound) {
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		if cl.Terminal() && slices.Contains(c.parts(c.id, cl.Message), "item") && cl.State != mailboxes.ClaimStored {
			t.Fatalf("%s over a readable item", cl.State)
		}
	}
	for _, stale := range []bool{false, true} {
		sweepCuts(t, "a refused import", func(t *testing.T) (*claims, func() error) {
			c := newClaims(t)
			if stale {
				restore := mailboxes.SetPreflight(func([]byte) error { return nil })
				c.stoppedBeforeMark(t, c.e, o, message("first"))
				restore()
				c.clock.add(mailboxes.ClaimStale)
			}
			b := c.step(t)
			return c, func() error {
				cl, err := c.e.Importer().Claim(ctx, b, o)
				if err != nil {
					return err
				}
				if err := c.e.Importer().Import(ctx, b, cl, mailboxes.ImportMessage{Raw: message("one"), Origin: mailboxes.OriginLive}); !errors.Is(err, mailboxes.ErrTooComplex) {
					return errors.Join(errors.New("not refused"), err)
				}
				return nil
			}
		}, check)
	}
}

// arrivalsSeen counts what an import told the webhooks.
type arrivalsSeen struct{ n atomic.Int32 }

func (a *arrivalsSeen) Arrived(string, time.Time) { a.n.Add(1) }

// failingSync is a poller's view that cannot be read.
type failingSync struct{}

func (failingSync) SyncView(context.Context, inbox.Box, contracts.MailboxKind) (contracts.MailboxState, contracts.MailboxSync, error) {
	return "", contracts.MailboxSync{}, errStopped
}

// TestTheFloorsLesserPaths: a grant given no time is granted now; an
// enclave with no schedule connects; an import tells the arrivals once its
// mark is written; connecting again refuses an account that has not agreed,
// a forwarding mailbox, a login outside its shape and a standing changed at
// the commit; a wait for a slot ends with its context; Import, Finish and a
// takeover of a stale checking claim write nothing near the claim's expiry;
// a claim in a state the floor does not know is no claim; the view says why
// an IMAP grant broke and fails when the poller's view does.
func TestTheFloorsLesserPaths(t *testing.T) {
	f := newFloor(t, open(allUses, true))
	arrived := &arrivalsSeen{}
	e := f.enclaveWith(func(c *mailboxes.Config) { c.Arrivals = arrived })
	me := caller("acc_me", f.clock)
	n := newProvider(gmailSubject)
	n.Grant.GrantedAt = time.Time{}
	m, err := e.ConnectProvider(ctx, me, n)
	if err != nil {
		t.Fatal(err)
	}
	b := e.box(t, m.ID)
	if g, err := e.Grant(ctx, b); err != nil || !g.GrantedAt.Equal(f.clock.now()) {
		t.Fatalf("granted at: %v", err)
	}
	e.imported(t, b, gmailMsg("18c1"), message("one"))
	if arrived.n.Load() != 1 {
		t.Fatalf("arrivals told %d times", arrived.n.Load())
	}

	recon := func(id string, s providers.Subject, r mailboxes.Reconnection) error {
		r.Subject = s
		if r.Standing == nil {
			r.Standing = signedIn
		}
		_, err := e.ReconnectProvider(ctx, caller("acc_me", f.clock), id, r)
		return err
	}
	fwd := e.mustCreate(t, me)
	if err := recon(fwd.ID, gmailSubject, mailboxes.Reconnection{RefreshToken: providers.NewSecret("1//0n")}); !errors.Is(err, contracts.ErrNotFound) {
		t.Fatalf("a forwarding mailbox: %v", err)
	}
	im := e.connect(t, me, imapSubject)
	if err := recon(im.ID, imapSubject, mailboxes.Reconnection{AppPassword: providers.NewSecret(strings.Repeat("a", contracts.MaxIMAPAppPassword+1))}); err == nil {
		t.Fatal("an app password outside its shape")
	}
	changed := func(context.Context) error {
		f.accounts.Set(me.Account, mailboxes.Standing{TermsAgreed: false})
		return nil
	}
	if err := recon(m.ID, gmailSubject, mailboxes.Reconnection{RefreshToken: providers.NewSecret("1//0n"), Standing: changed}); !errors.Is(err, contracts.ErrConnectFailed) {
		t.Fatalf("the terms changed at the commit: %v", err)
	}
	if err := recon(m.ID, gmailSubject, mailboxes.Reconnection{RefreshToken: providers.NewSecret("1//0n")}); !errors.Is(err, contracts.ErrTermsNeeded) {
		t.Fatalf("not agreed: %v", err)
	}
	f.accounts.Set(me.Account, mailboxes.Standing{TermsAgreed: true})

	// A wait for a slot ends with its context.
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	cl, err := e.Importer().Claim(ctx, b, gmailMsg("18c2"))
	if err != nil {
		t.Fatal(err)
	}
	defer mailboxes.SetImportWait(mailboxes.SetImportWait(time.Hour))
	release := mailboxes.FillImportSlots(e.Service)
	if err := e.Importer().Import(cancelled, b, cl, mailboxes.ImportMessage{Raw: message("two"), Origin: mailboxes.OriginLive}); !errors.Is(err, context.Canceled) {
		t.Fatalf("a cancelled wait: %v", err)
	}
	release()

	// Near the claim's expiry: Import, Finish, a stale checking takeover.
	chk := gmailMsg("18c3")
	e.imported(t, b, chk, message("three"))
	ck, _ := e.Importer().Read(ctx, b, chk)
	if err := e.Importer().Transit(ctx, b, ck, mailboxes.ClaimWrite{To: mailboxes.ClaimChecking}); err != nil {
		t.Fatal(err)
	}
	del, _ := e.Importer().Read(ctx, b, chk)
	del.State = mailboxes.ClaimDeleting
	expires := cl.ExpiresAt.Add(mailboxes.ClaimLifeAfterCopy)
	f.clock.set(expires.Add(-mailboxes.IngestDeadline))
	late := e.box(t, m.ID)
	if err := e.Importer().Import(ctx, late, cl, mailboxes.ImportMessage{Raw: message("two"), Origin: mailboxes.OriginLive}); !errors.Is(err, mailboxes.ErrClaimTooOld) {
		t.Fatalf("an import near the expiry: %v", err)
	}
	if err := e.Importer().Finish(ctx, late, del); !errors.Is(err, mailboxes.ErrClaimTooOld) {
		t.Fatalf("a finish near the expiry: %v", err)
	}
	if _, err := e.Importer().Claim(ctx, late, chk); !errors.Is(err, mailboxes.ErrClaimTooOld) {
		t.Fatalf("a checking takeover near the expiry: %v", err)
	}

	// A claim in a state the floor does not know.
	f.clock.set(start)
	g := newFloor(t, open(allUses, true))
	gm := g.enclave().connect(t, caller("acc_me", g.clock), imapSubject)
	ge := g.enclaveWith(func(c *mailboxes.Config) { c.Sync = failingSync{} })
	gb := ge.box(t, gm.ID)
	o := providers.Occurrence{Kind: contracts.MailboxIMAP, Folder: "INBOX", UIDValidity: 1, UID: 1}
	k, _ := inbox.ProviderSeenKey(gb.Box.Key, o.Scope(), o.Identifier())
	k = inbox.KeySeen + k
	sealed, _ := inbox.SealSeen(gb.Box, k, &inbox.SeenEntry{Message: inbox.NewMessageID(start), State: "lost", Provider: &inbox.SeenProvider{Kind: "imap", Folder: "INBOX", UIDValidity: 1, UID: 1}})
	g.mem.SetEntry(store.Entry{Partition: inbox.Partition(gm.ID), Key: k, Value: sealed, Version: 1})
	if _, err := ge.Importer().Claim(ctx, gb, o); err == nil {
		t.Fatal("claimed a claim in a state the floor does not know")
	}
	// The view: the poller's view fails; an IMAP grant broken by its login.
	if _, err := ge.Get(ctx, caller("acc_me", g.clock), gm.ID); !errors.Is(err, errStopped) {
		t.Fatalf("the poller's view failed: %v", err)
	}
	for why, want := range map[string]string{providers.WhyLoginFailed: contracts.ReauthLoginFailed, providers.WhyLoginDisabled: contracts.ReauthIMAPDisabled} {
		gr, err := ge.Grant(ctx, gb)
		if err != nil {
			t.Fatal(err)
		}
		gr.State, gr.BrokenAt, gr.BreakID, gr.BrokenWhy, gr.Noticed = mailboxes.GrantBroken, start, strings.Repeat("ab", 16), why, false
		if err := ge.PutGrant(ctx, gb, gr); err != nil {
			t.Fatal(err)
		}
		v, err := ge.Get(ctx, caller("acc_me", g.clock), gm.ID)
		if err != nil || v.Sync.ReauthWhy != want {
			t.Fatalf("%s: %+v %v", why, v, err)
		}
		gr.State, gr.BrokenAt, gr.BreakID, gr.BrokenWhy = mailboxes.GrantOK, time.Time{}, "", ""
		if err := ge.PutGrant(ctx, gb, gr); err != nil {
			t.Fatal(err)
		}
	}
}

// History must never wake the new-mail webhook worker, including on the
// ordinary Import path. A live copy still wakes it after the mark.
func TestOnlyLiveImportsSignalArrivals(t *testing.T) {
	f := newFloor(t, open(allUses, true))
	arrived := &arrivalsSeen{}
	e := f.enclaveWith(func(c *mailboxes.Config) { c.Arrivals = arrived })
	m := e.connect(t, caller("acc_me", f.clock), gmailSubject)
	b := e.box(t, m.ID)
	i := e.Importer()
	c, err := i.Claim(ctx, b, gmailMsg("18c1"))
	if err != nil {
		t.Fatal(err)
	}
	if err := i.Import(ctx, b, c, mailboxes.ImportMessage{Raw: message("past"), Origin: mailboxes.OriginHistory}); err != nil {
		t.Fatal(err)
	}
	if n := arrived.n.Load(); n != 0 {
		t.Errorf("history signalled %d arrivals", n)
	}
	e.imported(t, b, gmailMsg("18c2"), message("new"))
	if n := arrived.n.Load(); n != 1 {
		t.Errorf("one live copy signalled %d arrivals", n)
	}
}
