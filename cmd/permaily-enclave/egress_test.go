package main

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/permaily-org/permaily/internal/decide/openai"
	"github.com/permaily-org/permaily/internal/idp"
	"github.com/permaily-org/permaily/internal/providers/egress"
)

// The host lets the enclave reach only what its allowlist names, and does
// not link the code that knows where the providers are. So the list is
// written out there, and this fails when a provider's address changes and
// the list does not: signing in with it would stop in production, and
// nowhere else.
func TestEgressAllowsTheProviders(t *testing.T) {
	list := hostAllowlist(t)
	hosts := idp.Hosts()
	if len(hosts) == 0 {
		t.Fatal("no provider has an address")
	}
	for _, host := range hosts {
		if !strings.Contains(list, `"`+host+`",`) {
			t.Errorf("the host does not let the enclave reach %s", host)
		}
	}
	// Nothing of a provider is allowed that is not asked: where the browser
	// is sent is the person's to reach, not the enclave's.
	for _, never := range []string{"accounts.google.com", "www.facebook.com"} {
		if strings.Contains(list, never) {
			t.Errorf("the host lets the enclave reach %s, which only a browser goes to", never)
		}
	}
}

// hostAllowlist is the source of the host's allowlist.
func hostAllowlist(t *testing.T) string {
	t.Helper()
	source, err := os.ReadFile("../permaily-host/main.go")
	if err != nil {
		t.Fatal(err)
	}
	_, list, ok := strings.Cut(string(source), "var defaultEgress = []string{")
	list, _, closed := strings.Cut(list, "\n}\n")
	if !ok || !closed {
		t.Fatal("the host's allowlist is not where it was")
	}
	return list
}

// hostEgressBefore is every destination the host's allowlist held before
// ADR 0042, written out here and derived from neither list (T45): AWS,
// ACME, DNS over HTTPS, signing in's providers and the model.
var hostEgressBefore = []string{
	"acme-v02.api.letsencrypt.org:443",
	"acme-staging-v02.api.letsencrypt.org:443",
	"kms.us-east-2.amazonaws.com:443",
	"dynamodb.us-east-2.amazonaws.com:443",
	"s3.us-east-2.amazonaws.com:443",
	"email.us-east-2.amazonaws.com:443",
	"cloudflare-dns.com:443",
	"oauth2.googleapis.com:443",
	"www.googleapis.com:443",
	"github.com:443",
	"api.github.com:443",
	"graph.facebook.com:443",
	"login.microsoftonline.com:443",
	"api.openai.com:443",
}

// hostEntries are the host:port entries of the host's allowlist source.
func hostEntries(list string) []string {
	var got []string
	for line := range strings.Lines(list) {
		if _, entry, ok := strings.Cut(line, `"`); ok {
			entry, _, _ = strings.Cut(entry, `"`)
			got = append(got, entry)
		}
	}
	return got
}

// hostEgressDiff says how got, the host's allowlist, differs from the union
// of hostEgressBefore and the provider egress's policy as the image
// compiles it (the closed IMAP list from internal/providers/imap, Outlook
// off), host and port: every entry missing, extra or twice.
func hostEgressDiff(t *testing.T, got []string) []string {
	t.Helper()
	names, _ := imapListed()
	if len(names) != 9 {
		t.Fatalf("the closed IMAP list has %d hosts", len(names))
	}
	pol, err := egress.New(names, false)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{}
	for _, e := range append(slices.Clone(hostEgressBefore), pol.HostPorts()...) {
		want[e] = true
	}
	var diff []string
	seen := map[string]bool{}
	for _, e := range got {
		switch {
		case seen[e]:
			diff = append(diff, "twice: "+e)
		case !want[e]:
			diff = append(diff, "extra: "+e)
		}
		seen[e] = true
	}
	for e := range want {
		if !seen[e] {
			diff = append(diff, "missing: "+e)
		}
	}
	slices.Sort(diff)
	return diff
}

// T45 (ADR 0042, G18, H14), with A5 (ADR 0028): the host's allowlist is
// exactly the union of what it held before ADR 0042 and the destinations
// of the provider egress's policy, host and port, the nine IMAP hosts
// taken from internal/providers/imap: the model's provider at the address
// its client calls, and nothing else.
func TestT45TheHostsEgressIsTheUnion(t *testing.T) {
	list := hostAllowlist(t)
	for _, host := range openai.Hosts() {
		if !strings.Contains(list, `"`+host+`",`) {
			t.Errorf("the host does not let the enclave reach %s", host)
		}
	}
	before := append(slices.Clone(hostEgressBefore[:7]), append(idp.Hosts(), openai.Hosts()...)...)
	if slices.Sort(before); !slices.Equal(before, sortedCopy(hostEgressBefore)) {
		t.Fatalf("the list before ADR 0042 is not AWS, ACME, DNS, sign-in's providers and the model: %v", before)
	}
	if diff := hostEgressDiff(t, hostEntries(list)); len(diff) != 0 {
		t.Fatalf("the host's allowlist differs: %v", diff)
	}
}

// T168 (ADR 0042, H14): each mutation of the host's allowlist fails T45:
// an unknown extra destination, a provider host on another port, a
// changed destination that is not a provider's, and a provider
// destination missing.
func TestT168MutationsOfTheHostsEgressFail(t *testing.T) {
	real := hostEntries(hostAllowlist(t))
	replace := func(old, new string) []string {
		out := slices.Clone(real)
		i := slices.Index(out, old)
		if i < 0 {
			t.Fatalf("%s is not in the list", old)
		}
		out[i] = new
		return out
	}
	for name, mutated := range map[string][]string{
		"an unknown extra destination":    append(slices.Clone(real), "attacker.example:443"),
		"a provider host on another port": replace("imap.fastmail.com:993", "imap.fastmail.com:143"),
		"the Gmail API on another port":   replace("gmail.googleapis.com:443", "gmail.googleapis.com:80"),
		"a changed destination":           replace("kms.us-east-2.amazonaws.com:443", "kms.us-west-2.amazonaws.com:443"),
		"a provider destination missing":  slices.DeleteFunc(slices.Clone(real), func(e string) bool { return e == "imap.zoho.eu:993" }),
		"a destination twice":             append(slices.Clone(real), "gmail.googleapis.com:443"),
		"Graph while Outlook is off":      append(slices.Clone(real), "graph.microsoft.com:443"),
	} {
		if diff := hostEgressDiff(t, mutated); len(diff) == 0 {
			t.Errorf("%s: passed T45", name)
		}
	}
}
