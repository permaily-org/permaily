package imap_test

import (
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/imap/imaptest"
	"github.com/permaily-org/permaily/internal/providers/providerstest"
)

// The contract every adapter keeps, against played hosts with and without
// CONDSTORE and SPECIAL-USE (pinned names then).
func TestContract(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts imaptest.Options
	}{
		{"condstore and special-use", imaptest.Options{CondStore: true, SpecialUse: true, ListExtended: true}},
		{"bare in-memory server, pinned names", imaptest.Options{}},
		{"login without AUTH=PLAIN", imaptest.Options{NoAuthPlain: true, SpecialUse: true}},
		{"ESEARCH and flag updates", imaptest.Options{CondStore: true, SpecialUse: true, ESearch: true, FlagUpdates: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			providerstest.Contract(t, providerstest.Harness{
				Kind: contracts.MailboxIMAP,
				New: func(tb testing.TB) (providers.Adapter, providers.Credential, providerstest.Mailbox) {
					s := imaptest.New(tb, tc.opts)
					return s.Adapter(5 * time.Second), imaptest.Credential(), s
				},
			})
		})
	}
}
