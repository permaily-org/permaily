package providersync

import (
	"errors"
	"testing"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
)

// The twins of X8 (docs/testing.md, "Twins"): TestAResumedUnitJudgesARefusalAgain
// checks runUnit given placeMarked; these check what each provider gives
// it. IMAP marks a refusal for place on its folder's fold# (passed_over,
// X7), so a resumed IMAP unit judges such a refusal again only when the
// mark is gone; Gmail needs no mark (a label change is a later history
// record), so a resumed Gmail unit never judges one again.

// errTwinClaimed stops the effect a refusal judged again starts: what the
// tests look for is that it started.
var errTwinClaimed = errors.New("judged again: the claim was asked for")

func TestTwinX8IMAPResumedUnitJudgesARefusalAgainOnlyWithoutItsMark(t *testing.T) {
	for _, marked := range []bool{false, true} {
		st, _ := boxStep(t, contracts.MailboxIMAP)
		o := providers.Occurrence{Kind: contracts.MailboxIMAP, Folder: "INBOX", UIDValidity: 1, UID: 5}
		judged := false
		st.e.cfg.Importer = &stubImporter{
			read: func() (*mailboxes.ProviderClaim, error) {
				return &mailboxes.ProviderClaim{Occurrence: o, State: mailboxes.ClaimExcluded, ExcludedWhy: mailboxes.ExcludedPlace, CheckedIn: "nonce"}, nil
			},
			claim: []func() (*mailboxes.ProviderClaim, error){func() (*mailboxes.ProviderClaim, error) {
				judged = true
				return nil, errTwinClaimed
			}},
		}
		fe := &foldEntry{key: foldKey("00112233445566778899aabbccddeeff"), c: &FolderCursor{V: 1, Name: "INBOX", UIDValidity: 1, BaselineUIDNext: 1}}
		if marked {
			fe.c.PassedOver = st.e.now()
		}
		u := providers.Unit{ID: "1:5:5", Changes: []providers.Change{{Occurrence: o, Kind: providers.ChangeAdded, Date: st.e.now(), Class: providers.ClassIncluded}}}
		fe.c.Unit = &UnitStart{ID: st.unitID("imap\x00INBOX", u), Digest: st.unitDigest(u), Nonce: "nonce"}
		_, err := st.imapUnit(fe, u, false)
		if err != nil && !errors.Is(err, errTwinClaimed) {
			t.Fatalf("marked %v: %v", marked, err)
		}
		if judged == marked {
			t.Errorf("an IMAP refusal for place under its unit's nonce, its fold# marked %v: judged again %v", marked, judged)
		}
	}
}

func TestTwinX8GmailResumedUnitKeepsARefusalForPlace(t *testing.T) {
	st, _ := boxStep(t, contracts.MailboxGmail)
	o := providers.Occurrence{Kind: contracts.MailboxGmail, ID: "m1"}
	judged := false
	st.e.cfg.Importer = &stubImporter{
		read: func() (*mailboxes.ProviderClaim, error) {
			return &mailboxes.ProviderClaim{Occurrence: o, State: mailboxes.ClaimExcluded, ExcludedWhy: mailboxes.ExcludedPlace, CheckedIn: "nonce"}, nil
		},
		claim: []func() (*mailboxes.ProviderClaim, error){func() (*mailboxes.ProviderClaim, error) {
			judged = true
			return nil, errTwinClaimed
		}},
	}
	u := providers.Unit{ID: "7", Changes: []providers.Change{{Occurrence: o, Kind: providers.ChangeAdded, Class: providers.ClassIncluded, Labels: []string{"INBOX"}}}}
	st.sync.Unit = &UnitStart{ID: st.unitID("live", u), Digest: st.unitDigest(u), Nonce: "nonce"}
	_, err := st.gmailUnit(u)
	if err != nil && !errors.Is(err, errTwinClaimed) {
		t.Fatal(err)
	}
	if judged {
		t.Error("a Gmail refusal for place under its unit's nonce was judged again: a label change is a later history record, and the unit proves it")
	}
}
