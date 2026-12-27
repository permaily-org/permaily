package main

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"

	"github.com/permaily-org/permaily/pkg/attestation"
)

// stagingImage is what an open staging image in the providers' staging
// mode publishes: the image's own providers with the mode, open, two test
// subjects, not ready.
func stagingImage(t *testing.T) *attestation.ProvidersStatus {
	p := imageProviders(t)
	p.StagingMode, p.Open, p.TestSubjects = true, true, 2
	return p
}

// human runs the command against e and returns its exit status and what
// it printed for a person.
func (e *playedEnclave) human(t *testing.T, flags ...string) (int, string, string) {
	t.Helper()
	args := append([]string{"-pcrs", filepath.Join(e.dir, "pcrs.json"), "-ca-file", filepath.Join(e.dir, "ca.pem"), "-canary", filepath.Join(e.dir, "canary.json")}, flags...)
	var stdout, stderr bytes.Buffer
	code := run(append(args, e.srv.URL), &stdout, &stderr, e.fake.CA.Root)
	return code, stdout.String(), stderr.String()
}

// The staging mode, as a verifier sees it (ADR 0042, item 13): the
// production verification refuses every image in it, whatever else it
// says; a staging verification takes one only when asked by its own flag
// with its pins (test subjects, readiness), says so in other words and
// another last line, never takes a production image, and its pins never
// stand without it.
func TestTheStagingModeAsVerified(t *testing.T) {
	e := newPlayedEnclave(t)
	staging := []string{"-skip-kms-policy", "-staging-providers", "-staging-test-subjects", "2", "-staging-ready", "false"}

	e.providers.Store(stagingImage(t))
	code, out := e.cli(t, "-skip-kms-policy")
	if code != 1 || out.OK || !strings.Contains(out.Hosts[0].Error, "staging mode") || out.Hosts[0].Staging {
		t.Fatalf("production verification of a staging image: exit %d, %+v", code, out.Hosts[0])
	}
	code, out = e.cli(t, staging...)
	if code != 0 || !out.OK || !out.Hosts[0].Staging || out.Hosts[0].Providers == nil || !out.Hosts[0].Providers.StagingMode {
		t.Fatalf("staging verification of a staging image: exit %d, %+v", code, out.Hosts[0])
	}
	code, text, _ := e.human(t, staging...)
	if code != 0 || !strings.Contains(text, "STAGING PASS  ") || !strings.Contains(text, "STAGING VERIFICATION PASSED") ||
		!strings.Contains(text, "STAGING MODE: open for 2 test subjects") || strings.Contains(text, "\nPASS  ") {
		t.Fatalf("staging verification's words: exit %d\n%s", code, text)
	}
	for name, flags := range map[string][]string{
		"other test subjects": {"-skip-kms-policy", "-staging-providers", "-staging-test-subjects", "3", "-staging-ready", "false"},
		"ready asked":         {"-skip-kms-policy", "-staging-providers", "-staging-test-subjects", "2", "-staging-ready", "true"},
	} {
		if code, out := e.cli(t, flags...); code != 1 || out.OK || !strings.HasPrefix(out.Hosts[0].Error, "providers (STAGING verification): ") {
			t.Errorf("%s: exit %d, %+v", name, code, out.Hosts[0])
		}
	}

	// A production image: production passes; staging refuses it, and an
	// image that publishes no providers.
	e.providers.Store(imageProviders(t))
	if code, out := e.cli(t, "-skip-kms-policy"); code != 0 || !out.OK || out.Hosts[0].Staging {
		t.Fatalf("production verification of a production image: exit %d, %+v", code, out.Hosts[0])
	}
	if code, out := e.cli(t, staging...); code != 1 || out.OK || !strings.Contains(out.Hosts[0].Error, "not in the staging mode") {
		t.Fatalf("staging verification of a production image: exit %d, %+v", code, out.Hosts[0])
	}
	code, text, _ = e.human(t, staging...)
	if code != 1 || !strings.Contains(text, "STAGING FAIL  ") || !strings.Contains(text, "STAGING VERIFICATION FAILED") {
		t.Fatalf("staging verification failing: exit %d\n%s", code, text)
	}

	// An image older than providers: production says plainly that nothing
	// was checked; staging refuses it.
	e.providers.Store(nil)
	code, out = e.cli(t, "-skip-kms-policy")
	if code != 0 || !out.OK || !out.Hosts[0].ProvidersAbsent {
		t.Fatalf("an image without providers: exit %d, %+v", code, out.Hosts[0])
	}
	if code, text, _ := e.human(t, "-skip-kms-policy"); code != 0 || !strings.Contains(text, "publishes no providers section") || !strings.Contains(text, "does not mean they are closed") {
		t.Fatalf("an image without providers, said: exit %d\n%s", code, text)
	}
	if code, out := e.cli(t, staging...); code != 1 || !strings.Contains(out.Hosts[0].Error, "needs them") {
		t.Fatalf("staging verification of an image without providers: exit %d, %+v", code, out.Hosts[0])
	}

	// The pins stand only with the flag, and the flag only with both.
	for name, flags := range map[string][]string{
		"test subjects alone": {"-staging-test-subjects", "2"},
		"ready alone":         {"-staging-ready", "false"},
		"the flag alone":      {"-staging-providers"},
		"no test subjects":    {"-staging-providers", "-staging-ready", "false"},
		"zero test subjects":  {"-staging-providers", "-staging-test-subjects", "0", "-staging-ready", "false"},
		"ready not a bool":    {"-staging-providers", "-staging-test-subjects", "2", "-staging-ready", "yes"},
	} {
		if code, _, stderr := e.human(t, flags...); code != 2 || !strings.Contains(stderr, "staging") {
			t.Errorf("%s: exit %d, %s", name, code, stderr)
		}
	}
}
