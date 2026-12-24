package attestation

import (
	"strings"
	"testing"
)

// A corrupt embedded root stops the verifier instead of trusting nothing,
// or anything: AWSRoot panics, and never returns a certificate.
func TestAWSRootPanicsOnACorruptEmbeddedRoot(t *testing.T) {
	good := awsRootPEM
	t.Cleanup(func() { awsRootPEM = good })
	for name, tc := range map[string]struct {
		pem  []byte
		text string
	}{
		"not PEM":         {[]byte("not a certificate"), "is not PEM"},
		"PEM, not a cert": {[]byte("-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----\n"), "embedded AWS root:"},
	} {
		t.Run(name, func(t *testing.T) {
			awsRootPEM = tc.pem
			defer func() {
				r := recover()
				if s, ok := r.(string); !ok || !strings.Contains(s, tc.text) {
					t.Fatalf("recovered %v, want a panic with %q", r, tc.text)
				}
			}()
			c := AWSRoot()
			t.Fatalf("returned %v", c)
		})
	}
}
