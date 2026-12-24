package imap_test

import (
	"github.com/permaily-org/permaily/internal/providers/egress"
	"github.com/permaily-org/permaily/internal/providers/imap"
)

// The adapter's dial is the egress's IMAP dialer, which pull request 9
// composes with it: the adapter never imports the egress (depguard), and
// this keeps the two shapes one.
var _ imap.Dial = (*egress.IMAPDialer)(nil).Dial
