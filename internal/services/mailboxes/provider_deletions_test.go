package mailboxes_test

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/inbox"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/store"
)

func TestRetainedCopyRefusesProviderChecksAndDeletions(t *testing.T) {
	c := mailboxes.ProviderClaim{
		Occurrence: providers.Occurrence{Kind: contracts.MailboxIMAP, Folder: "INBOX", UIDValidity: 1, UID: 2},
		State:      mailboxes.ClaimStored, Kept: true,
	}
	for _, state := range []mailboxes.ClaimState{mailboxes.ClaimChecking, mailboxes.ClaimDeleting} {
		if err := c.Allows(mailboxes.ClaimWrite{To: state}); !errors.Is(err, mailboxes.ErrTransition) {
			t.Errorf("a retained copy allowed %s: %v", state, err)
		}
	}
}

func (c *claims) checking(t *testing.T, id int) *mailboxes.ProviderClaim {
	t.Helper()
	b := c.step(t)
	o := gmailMsg(fmt.Sprintf("%x", 0xa000+id))
	c.e.imported(t, b, o, message("one"))
	cl := c.claimState(t, o)
	if err := c.e.Importer().Transit(ctx, b, cl, mailboxes.ClaimWrite{To: mailboxes.ClaimChecking}); err != nil {
		t.Fatal(err)
	}
	return cl
}

// Both enclaves read the same version with one slot left. Whichever
// commits first, the other's conditional write must lose and re-read.
func TestTwoEnclavesShareTheLastDeletion(t *testing.T) {
	c := newClaims(t)
	other := c.enclave()
	b := c.step(t)
	commit := mailboxes.ClaimWrite{To: mailboxes.ClaimDeleting}
	for i := range 299 {
		if err := c.e.Importer().Transit(ctx, b, c.checking(t, i), commit); err != nil {
			t.Fatal(err)
		}
	}
	a, z := c.checking(t, 300), c.checking(t, 301)
	b2 := other.box(t, c.id)
	first, resume := make(chan struct{}), make(chan struct{})
	var writes atomic.Int32
	c.setInterrupt(func(_ context.Context, step store.Step, partition, key string) error {
		if step == store.StepEntry && partition == inbox.Partition(c.id) && key == mailboxes.KeyDeletions && writes.Add(1) == 1 {
			close(first)
			<-resume
		}
		return nil
	})
	done := make(chan error, 1)
	go func() { done <- c.e.Importer().Transit(ctx, b, a, commit) }()
	select {
	case <-first:
	case err := <-done:
		t.Fatalf("committed without reserving the last slot: %v", err)
	}
	err := other.Importer().Transit(ctx, b2, z, commit)
	close(resume)
	if got := <-done; err != nil || !errors.Is(got, mailboxes.ErrDeletionLimited) || writes.Load() != 2 {
		t.Fatalf("winner=%v, loser=%v, writes=%d", err, got, writes.Load())
	}
	if cl := c.claimState(t, a.Occurrence); cl.State != mailboxes.ClaimChecking || cl.Version != a.Version {
		t.Fatal("the refused deletion changed its claim")
	}
	me := caller("acc_me", c.clock)
	if _, err := other.ReconnectProvider(ctx, me, c.id, mailboxes.Reconnection{
		Subject: gmailSubject, RefreshToken: providers.NewSecret("1//0new"), Standing: signedIn,
	}); err != nil {
		t.Fatal(err)
	}
	if err := other.Importer().Transit(ctx, c.step(t), a, commit); !errors.Is(err, mailboxes.ErrDeletionLimited) {
		t.Fatalf("reconnecting reset the deletion window: %v", err)
	}
	// A second mailbox of the same person has a separate allowance.
	second := other.connect(t, me, imapSubject)
	another := other.box(t, second.ID)
	o := providers.Occurrence{Kind: contracts.MailboxIMAP, Folder: "INBOX", UIDValidity: 1, UID: 1}
	other.imported(t, another, o, message("two"))
	independent, err := other.Importer().Read(ctx, another, o)
	if err != nil {
		t.Fatal(err)
	}
	if err := other.Importer().Transit(ctx, another, independent, commit); err != nil {
		t.Fatalf("another mailbox could not use its own allowance: %v", err)
	}
	if err := c.e.Importer().Finish(ctx, b, z); err != nil {
		t.Fatalf("finishing a committed deletion asked for another slot: %v", err)
	}
	if n, err := c.r.Delete(ctx, c.person(t), []string{a.Message}); n != 1 || err != nil {
		t.Fatalf("person's delete at the limit: %d, %v", n, err)
	}
}

func TestALostDeletionWindowWaitsBeforeRefilling(t *testing.T) {
	for _, damage := range []string{"lost", "unreadable"} {
		t.Run(damage, func(t *testing.T) {
			c := newClaims(t)
			cl := c.checking(t, 1)
			p := inbox.Partition(c.id)
			ent, err := c.mem.GetEntry(ctx, p, mailboxes.KeyDeletions)
			if err != nil {
				t.Fatalf("no allowance before the first poll: %v", err)
			}
			if damage == "lost" {
				if err := c.mem.DeleteEntry(ctx, p, ent.Key); err != nil {
					t.Fatal(err)
				}
			} else {
				ent.Value[0] ^= 1
				c.mem.SetEntry(*ent)
			}
			deleting := func() error {
				return c.e.Importer().Transit(ctx, c.step(t), cl, mailboxes.ClaimWrite{To: mailboxes.ClaimDeleting})
			}
			for _, advance := range []time.Duration{0, time.Hour, mailboxes.ClockSkew + mailboxes.IngestDeadline - time.Second} {
				c.clock.add(advance)
				if err := deleting(); !errors.Is(err, mailboxes.ErrDeletionLimited) {
					t.Fatalf("after %s: %v", advance, err)
				}
			}
			c.clock.add(2 * time.Minute)
			if err := deleting(); err != nil {
				t.Fatalf("did not recover: %v", err)
			}
		})
	}
}

func TestStaleImportCannotBypassTheDeletionWindow(t *testing.T) {
	c := newClaims(t)
	o := gmailMsg("abf1")
	first := c.stoppedBeforeMark(t, c.e, o, message("one"))
	c.clock.add(mailboxes.ClaimStale + time.Second)
	b := c.step(t)
	imp := c.enclave().Importer()
	take, err := imp.Claim(ctx, b, o)
	if err != nil || take.Acquired != mailboxes.AcquiredStale {
		t.Fatalf("takeover: %v", err)
	}
	w, err := take.Rejection(mailboxes.ClaimGone, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := c.mem.DeleteEntry(ctx, inbox.Partition(c.id), mailboxes.KeyDeletions); err != nil {
		t.Fatal(err)
	}
	if err := imp.Transit(ctx, b, take, w); !errors.Is(err, mailboxes.ErrDeletionLimited) {
		t.Fatalf("removing a published copy under an unfinished claim: %v", err)
	}
	if got := c.claimState(t, o); got.State != mailboxes.ClaimImporting || got.Message != first.Message || len(c.ids()) != 1 {
		t.Fatal("a deferred cleanup lost its claim or published copy")
	}
	c.clock.add(time.Hour + 5*time.Minute)
	b = c.step(t)
	again, err := imp.Claim(ctx, b, o)
	if err != nil {
		t.Fatal(err)
	}
	if err := imp.Transit(ctx, b, again, w); err != nil {
		t.Fatal(err)
	}
	if err := imp.Finish(ctx, b, again); err != nil || len(c.ids()) != 0 {
		t.Fatalf("the interrupted copy outlived its committed deletion: %v", err)
	}
}

func TestReservingADeletionRespectsItsStep(t *testing.T) {
	for _, reason := range []string{"conflicts", "storage", "deadline"} {
		t.Run(reason, func(t *testing.T) {
			c := newClaims(t)
			cl := c.checking(t, 1)
			v := cl.Version
			writes := 0
			want := mailboxes.ErrDeletionLimited
			c.setInterrupt(func(_ context.Context, step store.Step, _, key string) error {
				if step != store.StepEntry || key != mailboxes.KeyDeletions {
					return nil
				}
				writes++
				switch reason {
				case "conflicts":
					return store.ErrConflict
				case "storage":
					want = errStopped
					return errStopped
				default:
					want = context.DeadlineExceeded
					c.clock.add(mailboxes.IngestDeadline)
					return nil
				}
			})
			err := c.e.Importer().Transit(ctx, c.step(t), cl, mailboxes.ClaimWrite{To: mailboxes.ClaimDeleting})
			if !errors.Is(err, want) || cl.Version != v || c.claimState(t, cl.Occurrence).Version != v {
				t.Fatalf("commit=%v, want %v and no claim write", err, want)
			}
			if reason == "conflicts" && writes != 2 {
				t.Fatalf("%d attempts, want 2", writes)
			}
		})
	}
}
