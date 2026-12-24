package graph

import (
	"testing"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/graph/graphtest"
	"github.com/permaily-org/permaily/internal/providers/providerstest"
)

// TestContract runs providerstest's contract, which every adapter keeps,
// against graphtest's played server.
func TestContract(t *testing.T) {
	providerstest.Contract(t, providerstest.Harness{
		Kind: contracts.MailboxOutlook,
		New: func(tb testing.TB) (providers.Adapter, providers.Credential, providerstest.Mailbox) {
			srv := graphtest.New(tb)
			return New(srv.Transport()), srv.Credential(), srv
		},
	})
}
