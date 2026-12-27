package mailboxes

import (
	"errors"
	"testing"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
)

// Re-review of #294, finding E: a reason only with excluded, a known one;
// none with any other state.
func TestAReasonOnlyWithExcluded(t *testing.T) {
	gm := providers.Occurrence{Kind: contracts.MailboxGmail, ID: "m1"}
	for _, to := range []ClaimState{ClaimDeleting, ClaimStored, ClaimChecking, ClaimGone} {
		for _, why := range []string{"unexpected", ExcludedPlace} {
			c := &ProviderClaim{Occurrence: gm, State: ClaimChecking, Acquired: AcquiredNew}
			if to == ClaimGone {
				c.State = ClaimImporting
			}
			if err := c.Allows(ClaimWrite{To: to, ExcludedWhy: why}); !errors.Is(err, ErrTransition) {
				t.Errorf("%s with %q: %v", to, why, err)
			}
		}
	}
	c := &ProviderClaim{Occurrence: gm, State: ClaimImporting, Acquired: AcquiredNew}
	if err := c.Allows(ClaimWrite{To: ClaimExcluded}); !errors.Is(err, ErrTransition) {
		t.Error("excluded without a reason")
	}
}

// The counts' ruling: why an import was refused goes only with a stale
// takeover's write to deleting, as one of the reasons, and the claim keeps
// it through deleting and gone, where Counts reads it.
func TestARefusalIsKeptOnlyByItsDeletingWrite(t *testing.T) {
	gm := providers.Occurrence{Kind: contracts.MailboxGmail, ID: "m1"}
	importing := &ProviderClaim{Occurrence: gm, State: ClaimImporting, Acquired: AcquiredStale}
	checking := &ProviderClaim{Occurrence: gm, State: ClaimChecking}
	for _, c := range []struct {
		name  string
		claim *ProviderClaim
		w     ClaimWrite
	}{
		{"to gone", importing, ClaimWrite{To: ClaimGone, Refused: ExcludedTooLarge}},
		{"an unknown reason", importing, ClaimWrite{To: ClaimDeleting, Refused: "tired"}},
		{"a place, which is no content reason", importing, ClaimWrite{To: ClaimDeleting, Refused: ExcludedPlace}},
		{"a deletion's check", checking, ClaimWrite{To: ClaimDeleting, Refused: ExcludedTooLarge}},
	} {
		if err := c.claim.Allows(c.w); !errors.Is(err, ErrTransition) {
			t.Errorf("%s: %v", c.name, err)
		}
	}
	if err := importing.Allows(ClaimWrite{To: ClaimDeleting, Refused: ExcludedTooComplex}); err != nil {
		t.Fatal(err)
	}
	for _, state := range []ClaimState{ClaimDeleting, ClaimGone} {
		c := ProviderClaim{State: state, Refused: ExcludedTooComplex}
		if got := c.Counts(); got != (ClaimCounts{TooComplex: 1}) {
			t.Errorf("%s: %+v", state, got)
		}
	}
	if got := (&ProviderClaim{State: ClaimStored, Refused: ExcludedTooLarge}).Counts(); got != (ClaimCounts{}) {
		t.Errorf("a refusal outside deleting and gone counted: %+v", got)
	}
	if got := (ClaimCounts{1, 2, 3, 4}).Add(ClaimCounts{1, 1, 1, 1}).Less(ClaimCounts{2, 3, 4, 5}); got != (ClaimCounts{}) {
		t.Errorf("sums: %+v", got)
	}
}

// Re-review of #294, finding A: a message read and refused (by the
// preflight, by its size, or because the provider says it does not exist)
// ends as its acquisition allows. A claim made new, or taken over from gone
// or excluded, holds nothing published and ends excluded with the reason,
// or gone; a stale importing takeover may hold an earlier writer's parts,
// so it is written deleting, and Finish removes them: never a terminal
// exclusion over a readable item. Every rejection Allows.
func TestARejectionEndsAsItsAcquisitionAllows(t *testing.T) {
	gm := providers.Occurrence{Kind: contracts.MailboxGmail, ID: "m1"}
	for _, why := range []string{ExcludedPlace, ExcludedTooLarge, ExcludedTooComplex} {
		// Only a content reason is kept by the deleting write (R6).
		refused := why
		if why == ExcludedPlace {
			refused = ""
		}
		for a, want := range map[Acquisition]ClaimWrite{
			AcquiredNew:   {To: ClaimExcluded, ExcludedWhy: why},
			AcquiredFresh: {To: ClaimExcluded, ExcludedWhy: why},
			AcquiredStale: {To: ClaimDeleting, Refused: refused},
		} {
			c := &ProviderClaim{Occurrence: gm, State: ClaimImporting, Acquired: a}
			w, err := c.Rejection(ClaimExcluded, why)
			if err != nil || w != want || c.Allows(w) != nil {
				t.Errorf("%s, excluded %s: %+v %v", a, why, w, err)
			}
		}
	}
	for a, want := range map[Acquisition]ClaimWrite{AcquiredNew: {To: ClaimGone}, AcquiredFresh: {To: ClaimGone}, AcquiredStale: {To: ClaimDeleting}} {
		c := &ProviderClaim{Occurrence: gm, State: ClaimImporting, Acquired: a}
		if w, err := c.Rejection(ClaimGone, ""); err != nil || w != want || c.Allows(w) != nil {
			t.Errorf("%s, gone: %+v %v", a, w, err)
		}
	}
	refused := []struct {
		c   *ProviderClaim
		to  ClaimState
		why string
	}{
		{&ProviderClaim{Occurrence: gm, State: ClaimImporting}, ClaimExcluded, ExcludedPlace}, // read, not acquired
		{&ProviderClaim{Occurrence: gm, State: ClaimStored, Acquired: HeldStored}, ClaimExcluded, ExcludedPlace},
		{&ProviderClaim{Occurrence: gm, State: ClaimImporting, Acquired: AcquiredNew}, ClaimStored, ""},
		{&ProviderClaim{Occurrence: gm, State: ClaimImporting, Acquired: AcquiredNew}, ClaimExcluded, "tired"},
		{&ProviderClaim{Occurrence: gm, State: ClaimImporting, Acquired: AcquiredNew}, ClaimGone, ExcludedPlace},
	}
	for _, r := range refused {
		if w, err := r.c.Rejection(r.to, r.why); !errors.Is(err, ErrTransition) {
			t.Errorf("%+v to %s %q: %+v %v", r.c, r.to, r.why, w, err)
		}
	}
}
