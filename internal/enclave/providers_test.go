package enclave

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"testing"

	"github.com/permaily-org/permaily/internal/providers/egress"
)

// ADR 0042, "Egress": the provider egress dials the allowlisted proxy
// (8000), never the vendor egress, and only for a request or an IMAP host
// its policy allows; a refused one dials nothing.
func TestTheProviderEgressDialsOnlyTheAllowlistedProxy(t *testing.T) {
	ports := recordDials(t)
	p, err := egress.New([]string{"imap.fastmail.com"}, false)
	if err != nil {
		t.Fatal(err)
	}
	cfg := egress.Config{Dial: ProviderEgressDial(8000)}
	tr := p.Transport(cfg)
	ctx := context.Background()

	for _, u := range []string{"https://kms.us-east-2.amazonaws.com/", "https://graph.microsoft.com/v1.0/me/messages/AAMk", "https://claude.ai/"} {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if _, err := tr.RoundTrip(req); !errors.Is(err, egress.ErrRefused) {
			t.Fatalf("%s: %v", u, err)
		}
	}
	if _, err := p.IMAP(cfg).Dial(ctx, "imap.gmail.com"); !errors.Is(err, egress.ErrRefused) {
		t.Fatalf("an unlisted IMAP host: %v", err)
	}
	if got := ports(); len(got) != 0 {
		t.Fatalf("refused requests dialled %v", got)
	}

	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://www.googleapis.com/oauth2/v3/certs", nil)
	if resp, err := tr.RoundTrip(req); err == nil {
		resp.Body.Close()
		t.Fatal("the provider egress reached a host in a test")
	}
	if _, err := p.IMAP(cfg).Dial(ctx, "imap.fastmail.com"); err == nil {
		t.Fatal("the IMAP dialer reached a host in a test")
	}
	if got := ports(); len(got) < 2 || slices.ContainsFunc(got, func(p uint32) bool { return p != 8000 }) {
		t.Fatalf("the provider egress dialled %v, want only 8000", got)
	}
}
