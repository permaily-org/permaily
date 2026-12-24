package mailboxes_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/permaily-org/permaily/internal/inbox"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/store"
)

// T61, as the review of #306 extends it (P1, choice 11): a message the
// person deleted here does not come back while its claim lives, whatever
// the provider does. The person's delete writes the claim Deleted in the
// claim write that comes before anything of the message is deleted,
// whatever its state; nothing but the claim's expiry ends it.

// heldByThePerson checks that o's claim is the person's deletion, that the
// engine can neither move it nor import under it, that a restore at the
// provider copies nothing, and that nothing of the copy is left once the
// sweep's pass ran.
func (c *claims) heldByThePerson(t *testing.T, o providers.Occurrence, mid string) {
	t.Helper()
	b := c.step(t)
	st, err := c.e.Importer().Read(ctx, b, o)
	if err != nil || !st.Deleted || !st.Terminal() || st.Message != mid {
		t.Fatalf("not the person's deletion: %+v %v", st, err)
	}
	if !c.claimEntry(t, c.id, st.Key).ExpiresAt.Equal(st.ExpiresAt.Add(mailboxes.ClaimLifeAfterCopy)) {
		t.Fatal("the claim's expiry moved")
	}
	c.unchanged(t, "the engine over a person's deletion", func() {
		for _, w := range []mailboxes.ClaimWrite{
			{To: mailboxes.ClaimChecking}, {To: mailboxes.ClaimDeleting}, {To: mailboxes.ClaimStored},
			{To: mailboxes.ClaimGone}, {To: mailboxes.ClaimExcluded, ExcludedWhy: mailboxes.ExcludedPlace},
		} {
			cp := *st
			if err := c.e.Importer().Transit(ctx, b, &cp, w); !errors.Is(err, mailboxes.ErrTransition) {
				t.Errorf("%s over a person's deletion: %v", w.To, err)
			}
		}
		again, err := c.e.Importer().Claim(ctx, b, o)
		if err != nil || again.Acquired != mailboxes.HeldDeleted || again.MayImport() {
			t.Errorf("a restore at the provider: %+v %v", again, err)
		}
		if err := c.e.Importer().Import(ctx, b, again, mailboxes.ImportMessage{Raw: message("one"), Origin: mailboxes.OriginLive}); !errors.Is(err, mailboxes.ErrTransition) {
			t.Errorf("an import under a person's deletion: %v", err)
		}
		if _, err := again.Rejection(mailboxes.ClaimExcluded, mailboxes.ExcludedTooLarge); !errors.Is(err, mailboxes.ErrTransition) {
			t.Errorf("a rejection of a person's deletion: %v", err)
		}
	})
	c.sweptAfterGrace(t)
	if got := c.parts(c.id, mid); len(got) != 0 || len(c.ids()) != 0 {
		t.Fatalf("left: %v, %d items", got, len(c.ids()))
	}
	if again, err := c.e.Importer().Claim(ctx, c.step(t), o); err != nil || again.Acquired != mailboxes.HeldDeleted {
		t.Fatalf("after the sweep: %+v %v", again, err)
	}
}

// mirrorSteps are the engine's deletion order on o: checking, deleting,
// then Finish; each reports its error.
func (c *claims) mirrorSteps(t *testing.T, o providers.Occurrence) []func() error {
	t.Helper()
	b := c.step(t)
	var m *mailboxes.ProviderClaim
	return []func() error{
		func() error {
			var err error
			if m, err = c.e.Importer().Read(ctx, b, o); err != nil {
				return err
			}
			return c.e.Importer().Transit(ctx, b, m, mailboxes.ClaimWrite{To: mailboxes.ClaimChecking})
		},
		func() error {
			return c.e.Importer().Transit(ctx, b, m, mailboxes.ClaimWrite{To: mailboxes.ClaimDeleting, CheckedAt: c.clock.now()})
		},
		func() error { return c.e.Importer().Finish(ctx, b, m) },
	}
}

// The review's sequence: imported, deleted by the person, the mark swept,
// then the provider's deletion mirrored and the message restored there.
func TestT61APersonsDeleteOutlivesAMirroredDeletion(t *testing.T) {
	for route, del := range deleteRoutes {
		t.Run(route, func(t *testing.T) {
			c := newClaims(t)
			o := gmailMsg("18c1")
			cl := c.e.imported(t, c.step(t), o, message("one"))
			if _, err := del(c.r, c.person(t), cl.Message); err != nil {
				t.Fatal(err)
			}
			c.sweptAfterGrace(t)
			for _, step := range c.mirrorSteps(t, o) {
				if err := step(); err == nil {
					t.Fatal("the mirror moved a person's deletion")
				} else {
					break
				}
			}
			c.heldByThePerson(t, o, cl.Message)
		})
	}
}

// The person's delete in every state the claim can be in when it reads it:
// importing (a writer stopped before its mark), stored, checking, deleting
// (a mirror committed, not finished), gone (a mirror that finished after the
// delete read the item, before it read the claim).
func TestT61APersonsDeleteInEveryState(t *testing.T) {
	o := gmailMsg("18c1")
	for _, at := range []int{-1, 0, 1, 2, 3} {
		name := map[int]string{-1: "importing", 0: "stored", 1: "checking", 2: "deleting", 3: "gone"}[at]
		t.Run(name, func(t *testing.T) {
			c := newClaims(t)
			var mid string
			if at < 0 {
				mid = c.stoppedBeforeMark(t, c.e, o, message("one")).Message
			} else {
				mid = c.e.imported(t, c.step(t), o, message("one")).Message
			}
			steps := c.mirrorSteps(t, o)
			for i := range max(0, min(at, 2)) {
				if err := steps[i](); err != nil {
					t.Fatal(err)
				}
			}
			person := c.person(t)
			if at == 3 {
				// The delete reads the item, then the mirror finishes, then
				// the delete reads the claim: gone.
				st, _ := c.e.Importer().Read(ctx, c.step(t), o)
				reached, resume := make(chan struct{}), make(chan struct{})
				var held atomic.Bool
				c.setInterrupt(func(_ context.Context, s store.Step, _, k string) error {
					if s == store.StepRead && k == st.Key && held.CompareAndSwap(false, true) {
						close(reached)
						<-resume
					}
					return nil
				})
				done := make(chan error, 1)
				go func() { _, err := c.r.Delete(ctx, person, []string{mid}); done <- err }()
				<-reached
				if err := steps[2](); err != nil {
					t.Error(err)
				}
				close(resume)
				if err := <-done; err != nil {
					t.Fatal(err)
				}
				c.setInterrupt(nil)
				if st, _ := c.e.Importer().Read(ctx, c.step(t), o); st.State != mailboxes.ClaimGone {
					t.Fatalf("not gone: %+v", st)
				}
			} else if _, err := c.r.Delete(ctx, person, []string{mid}); err != nil {
				t.Fatal(err)
			}
			if at == 2 {
				// The mirror's finish meets the person's write: done, the
				// claim kept as the person left it.
				if err := steps[2](); err != nil {
					t.Fatalf("the finish over a person's deletion: %v", err)
				}
			}
			c.heldByThePerson(t, o, mid)
		})
	}
}

// The person's delete cut at each of its writes, then asked again; and its
// claim write answered ambiguously: the first try deletes nothing, the
// retry ends the same.
func TestT61APersonsDeleteCutAtEachWrite(t *testing.T) {
	o := gmailMsg("18c1")
	var mid string
	sweepCuts(t, "a person's delete", func(t *testing.T) (*claims, func() error) {
		c := newClaims(t)
		mid = c.e.imported(t, c.step(t), o, message("one")).Message
		person := c.person(t)
		return c, func() error { _, err := c.r.Delete(ctx, person, []string{mid}); return err }
	}, func(t *testing.T, c *claims, err error) {
		t.Helper()
		if err == nil {
			return
		}
		if st, _ := c.e.Importer().Read(ctx, c.step(t), o); !st.Deleted && len(c.parts(c.id, mid)) != 3 {
			t.Fatalf("deleted before the claim's write: %v", c.parts(c.id, mid))
		}
		if _, err := c.r.Delete(ctx, c.person(t), []string{mid}); err != nil {
			t.Fatalf("the retry: %v", err)
		}
		c.heldByThePerson(t, o, mid)
	})

	c := newClaims(t)
	mid = c.e.imported(t, c.step(t), o, message("one")).Message
	amb := &ambiguous{Storage: c.mem}
	r := inbox.NewReaderAt(amb, c.clock.now)
	key := c.claimState(t, o).Key
	amb.set(func(s store.Step, _, k string) bool { return s == store.StepEntry && k == key })
	if _, err := r.Delete(ctx, c.person(t), []string{mid}); !errors.Is(err, errAmbiguous) {
		t.Fatalf("an ambiguous claim write: %v", err)
	}
	amb.set(nil)
	if got := c.parts(c.id, mid); len(got) != 3 || c.mark(c.id, mid) {
		t.Fatalf("deleted after an ambiguous claim write: %v", got)
	}
	if _, err := r.Delete(ctx, c.person(t), []string{mid}); err != nil {
		t.Fatal(err)
	}
	c.heldByThePerson(t, o, mid)
}

// A mirror cut at each of its writes, the person's delete then, and the
// mirror's step tried again: it ends with the person's deletion.
func TestT61AMirrorCutThenAPersonsDelete(t *testing.T) {
	o := gmailMsg("18c1")
	for k := int32(1); k < 60; k++ {
		c := newClaims(t)
		mid := c.e.imported(t, c.step(t), o, message("one")).Message
		steps := c.mirrorSteps(t, o)
		hit := c.cutAt(k)
		var err error
		for _, step := range steps {
			if err = step(); err != nil {
				break
			}
		}
		c.setInterrupt(nil)
		if !hit() {
			if err != nil {
				t.Fatal(err)
			}
			return
		}
		if len(c.ids()) == 1 {
			if _, err := c.r.Delete(ctx, c.person(t), []string{mid}); err != nil {
				t.Fatalf("cut %d, the person's delete: %v", k, err)
			}
		}
		st, err := c.e.Importer().Read(ctx, c.step(t), o)
		if err != nil {
			t.Fatal(err)
		}
		if st.Deleted {
			c.heldByThePerson(t, o, mid)
			continue
		}
		// The mirror finished before the person's delete found the item:
		// the person deleted nothing, and the claim is the mirror's.
		if st.State != mailboxes.ClaimGone && st.State != mailboxes.ClaimDeleting {
			t.Fatalf("cut %d: %+v", k, st)
		}
	}
}

// A stale takeover and a rejection meet a person's deletion: neither ends
// it, and the copy is not stored again.
func TestT61ATakeoverAndARejectionKeepAPersonsDeletion(t *testing.T) {
	o := gmailMsg("18c1")
	for _, refused := range []bool{false, true} {
		c := newClaims(t)
		a := c.stoppedBeforeMark(t, c.e, o, message("one"))
		c.clock.add(mailboxes.ClaimStale)
		b := c.step(t)
		taken, err := c.e.Importer().Claim(ctx, b, o)
		if err != nil || taken.Acquired != mailboxes.AcquiredStale {
			t.Fatal(taken, err)
		}
		if _, err := c.r.Delete(ctx, c.person(t), []string{a.Message}); err != nil {
			t.Fatal(err)
		}
		raw := message("one")
		if refused {
			raw = make([]byte, providers.MaxMessageBytes+1)
		}
		err = c.e.Importer().Import(ctx, b, taken, mailboxes.ImportMessage{Raw: raw, Origin: mailboxes.OriginLive})
		if refused && err == nil {
			t.Fatal("a rejection over a person's deletion succeeded")
		}
		c.heldByThePerson(t, o, a.Message)
	}
}

// The takeover that finds the message's deletion mark (a delete that did
// not write the claim) writes the person's deletion itself.
func TestT61ATakeoverThatFindsTheMarkWritesThePersonsDeletion(t *testing.T) {
	c := newClaims(t)
	o := gmailMsg("18c1")
	a := c.stoppedBeforeMark(t, c.e, o, message("one"))
	c.deletedBeforeTheFloor(t, c.id, a.Message)
	c.clock.add(mailboxes.ClaimStale)
	if cl, err := c.e.Importer().Claim(ctx, c.step(t), o); err != nil || cl.Acquired != mailboxes.HeldDeleted {
		t.Fatalf("the takeover: %+v %v", cl, err)
	}
	c.heldByThePerson(t, o, a.Message)
}

// The review of #306 (P2), through the real Import: boundaries go-message
// reads across folds, with white space before the field's colon, or as an
// encoded word, with a part header past MaxHeaderBytes, are refused as too
// complex and nothing is stored.
func TestImportRefusesBoundariesTheParserReadsAcrossFolds(t *testing.T) {
	for name, ct := range map[string]string{
		"value folded":       "Content-Type: multipart/mixed; boundary=\r\n b1",
		"equals folded":      "Content-Type: multipart/mixed; boundary\r\n =b1",
		"space before colon": "Content-Type : multipart/mixed; boundary=b1",
		"an encoded word":    `Content-Type: multipart/mixed; boundary="=?utf-8?q?b1?="`,
	} {
		t.Run(name, func(t *testing.T) {
			c := newClaims(t)
			b := c.step(t)
			raw := "From: a@example.org\r\n" + ct + "\r\n\r\n--b1\r\nX-Pad: " + strings.Repeat("a", inbox.MaxHeaderBytes+10) +
				"\r\nContent-Type: text/plain\r\n\r\nhi\r\n--b1--\r\n"
			cl, err := c.e.Importer().Claim(ctx, b, gmailMsg("18c1"))
			if err != nil {
				t.Fatal(err)
			}
			if err := c.e.Importer().Import(ctx, b, cl, mailboxes.ImportMessage{Raw: []byte(raw), Origin: mailboxes.OriginLive}); !errors.Is(err, mailboxes.ErrTooComplex) {
				t.Fatalf("imported: %v", err)
			}
			if len(c.ids()) != 0 {
				t.Fatal("stored")
			}
		})
	}
}

// The re-review of #306 (P2): ordinary mail is stored. An attachment named
// in RFC 2231 form, and every message of the inbox's real-shaped corpus,
// are imported whole, not refused as too complex.
func TestImportStoresOrdinaryMail(t *testing.T) {
	invoice := "From: a@example.org\r\nSubject: factura\r\nContent-Type: multipart/mixed; boundary=b1\r\n\r\n--b1\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nadjunta\r\n" +
		"--b1\r\nContent-Type: application/pdf; name*=utf-8''factura-%C3%B1.pdf\r\nContent-Disposition: attachment; filename*=utf-8''factura-%C3%B1.pdf\r\n\r\nJVBERi0=\r\n--b1--\r\n"
	messages := map[string][]byte{"rfc 2231 attachment": []byte(invoice)}
	files, err := filepath.Glob("../../inbox/testdata/mail/*.eml")
	if err != nil || len(files) < 12 {
		t.Fatalf("the corpus: %d files, %v", len(files), err)
	}
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		messages[filepath.Base(f)] = raw
	}
	c := newClaims(t)
	b := c.step(t)
	n := 0
	for name, raw := range messages {
		n++
		cl, err := c.e.Importer().Claim(ctx, b, gmailMsg(fmt.Sprintf("18c%d", n)))
		if err != nil {
			t.Fatal(err)
		}
		if err := c.e.Importer().Import(ctx, b, cl, mailboxes.ImportMessage{Raw: raw, Origin: mailboxes.OriginLive}); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	if got := len(c.ids()); got != len(messages) {
		t.Fatalf("%d of %d stored", got, len(messages))
	}
}
