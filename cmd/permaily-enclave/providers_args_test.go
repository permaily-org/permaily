package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
)

// providersJSON is deploy/enclave.json's "providers", read strictly: a key
// it does not know fails the test of the build, never the boot (ADR 0042,
// T169).
type providersJSON struct {
	Open        *bool                      `json:"open"`
	OutlookOpen *bool                      `json:"outlook_open"`
	StagingMode *bool                      `json:"staging_mode"`
	Uses        map[string]map[string]bool `json:"uses"`
	Google      *struct {
		ClientID string `json:"client_id"`
	} `json:"google"`
	Microsoft *struct {
		ClientID string `json:"client_id"`
	} `json:"microsoft"`
	Determination []providers.Determination `json:"determination"`
	TestSubjects  []string                  `json:"test_subjects,omitempty"`
}

// readProviders reads the image's providers object, production's or
// staging's (staging's "providers" merged over production's, as
// nix/eif.nix merges it), refusing an unknown key at either level.
func readProviders(t *testing.T, staging bool) providersJSON {
	t.Helper()
	data, err := os.ReadFile("../../deploy/enclave.json")
	if err != nil {
		t.Fatal(err)
	}
	var top struct {
		Providers json.RawMessage `json:"providers"`
		Staging   struct {
			Providers json.RawMessage `json:"providers"`
		} `json:"staging"`
	}
	if err := json.Unmarshal(data, &top); err != nil {
		t.Fatal(err)
	}
	merged := map[string]json.RawMessage{}
	strict := func(raw json.RawMessage) {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		var check providersJSON
		if err := dec.Decode(&check); err != nil {
			t.Fatalf("deploy/enclave.json's providers: %v", err)
		}
		var keys map[string]json.RawMessage
		if err := json.Unmarshal(raw, &keys); err != nil {
			t.Fatal(err)
		}
		for k, v := range keys {
			merged[k] = v
		}
	}
	strict(top.Providers)
	if staging {
		if len(top.Staging.Providers) == 0 {
			t.Fatal("staging has no providers object")
		}
		strict(top.Staging.Providers)
	}
	whole, _ := json.Marshal(merged)
	var p providersJSON
	if err := json.Unmarshal(whole, &p); err != nil {
		t.Fatal(err)
	}
	if p.Open == nil || p.OutlookOpen == nil || p.StagingMode == nil || p.Uses == nil || p.Google == nil || p.Microsoft == nil || p.Determination == nil {
		t.Fatalf("a providers key is missing: %s", whole)
	}
	return p
}

// providersArgs are the entry point's arguments for p, as nix/eif.nix
// writes them: the booleans one argument each, the uses as
// builtins.toJSON writes an object (one line, its keys sorted, as Go's
// encoding/json writes a map), an empty value or list left out with its
// flag.
func providersArgs(t *testing.T, p providersJSON) []string {
	t.Helper()
	uses, err := json.Marshal(p.Uses)
	if err != nil {
		t.Fatal(err)
	}
	args := []string{
		"-providers-open=" + boolString(*p.Open), "-providers-outlook-open=" + boolString(*p.OutlookOpen), "-providers-uses", string(uses),
		"-providers-staging-mode=" + boolString(*p.StagingMode),
	}
	if p.Google.ClientID != "" {
		args = append(args, "-providers-google-client-id", p.Google.ClientID)
	}
	if p.Microsoft.ClientID != "" {
		args = append(args, "-providers-microsoft-client-id", p.Microsoft.ClientID)
	}
	if len(p.Determination) > 0 {
		d, _ := json.Marshal(p.Determination)
		args = append(args, "-providers-determination", string(d))
	}
	if len(p.TestSubjects) > 0 {
		s, _ := json.Marshal(p.TestSubjects)
		args = append(args, "-providers-test-subjects", string(s))
	}
	for _, a := range args {
		if strings.ContainsAny(a, "\n") || a == "" {
			t.Fatalf("an argument AWS's init would split or drop: %q", a)
		}
	}
	return args
}

func boolString(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

// parseImage parses args with the image's own flags (newConfig).
func parseImage(args []string) (*config, error) {
	fs := flag.NewFlagSet("permaily-enclave", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	cfg := newConfig(fs)
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	if fs.NArg() != 0 {
		return nil, errors.New("arguments left over")
	}
	return cfg, nil
}

// T169 (pull request 0's half): the image's providers arguments, as
// nix/eif.nix passes them from deploy/enclave.json, production's and
// staging's, are read into the binary's configuration, which is dormant
// (open and outlook_open false, every kind named, every use closed), and
// passes the dormant start check. Pull request 9 checks /status's public
// providers.open of the composed image.
func TestT169TheImageReadsItsProvidersDormant(t *testing.T) {
	for _, staging := range []bool{false, true} {
		p := readProviders(t, staging)
		cfg, err := parseImage(providersArgs(t, p))
		if err != nil {
			t.Fatalf("staging %t: %v", staging, err)
		}
		got := cfg.providers
		if got.Open || got.OutlookOpen || got.StagingMode || !got.Dormant() || got.GoogleClientID != p.Google.ClientID || got.MicrosoftClientID != "" ||
			len(got.Determination) != 0 || len(got.TestSubjects) != len(p.TestSubjects) {
			t.Fatalf("staging %t: %+v", staging, got)
		}
		if len(got.Uses) != len(contracts.MailboxProviderKinds) {
			t.Fatalf("staging %t: uses %v", staging, got.Uses)
		}
		for _, k := range contracts.MailboxProviderKinds {
			if u, ok := got.Uses[k]; !ok || u != (providers.Uses{}) {
				t.Fatalf("staging %t: %s's uses %+v", staging, k, u)
			}
		}
		if err := providersStartable(got, providers.Production); err != nil {
			t.Fatalf("staging %t: the start check: %v", staging, err)
		}
	}
	// Without the arguments (dev mode, a test's configuration): closed.
	cfg, err := parseImage(nil)
	if err != nil || !cfg.providers.Dormant() || providersStartable(cfg.providers, providers.Production) != nil || providersStartable(config{}.providers, providers.Production) != nil {
		t.Fatalf("no arguments: %+v %v", cfg, err)
	}
}

// An argument the binary does not know, or a malformed one, fails here,
// in a test of the build; so does a configuration ADR 0042 does not allow,
// or one that is not dormant, which the start check refuses before
// anything starts.
func TestT169MalformedProvidersFailTheBuildsTest(t *testing.T) {
	closed := `{"gmail":{"dkim":false,"model":false,"vendors":false},"imap":{"dkim":false,"model":false,"vendors":false},"outlook":{"dkim":false,"model":false,"vendors":false}}`
	for name, args := range map[string][]string{
		"an unknown argument":         {"-providers-push=true"},
		"a switch with a value apart": {"-providers-open", "maybe"},
		"uses not JSON":               {"-providers-uses", "gmail"},
		"uses of an unknown kind":     {"-providers-uses", `{"pop3":{"dkim":false,"model":false,"vendors":false}}`},
		"uses with an unknown bit":    {"-providers-uses", `{"gmail":{"dkim":false,"model":false,"vendors":false,"push":false}}`},
		"a malformed determination":   {"-providers-determination", `[{"date":"x"}`},
		"a malformed test subject":    {"-providers-test-subjects", `["gmail:"]`},
	} {
		if _, err := parseImage(args); err == nil {
			t.Errorf("%s: parsed", name)
		}
	}
	for name, args := range map[string][]string{
		"open":                  {"-providers-open=true", "-providers-uses", closed, "-providers-google-client-id", "g", "-providers-determination", `[{"date":"2027-01-15","sha256":"` + strings.Repeat("0", 64) + `"}]`},
		"outlook open":          {"-providers-outlook-open=true", "-providers-uses", closed},
		"a use open":            {"-providers-uses", strings.Replace(closed, `"model":false`, `"model":true`, 1)},
		"a kind missing":        {"-providers-uses", `{"gmail":{"dkim":false,"model":false,"vendors":false}}`},
		"open without its gate": {"-providers-open=true", "-providers-uses", closed},
	} {
		cfg, err := parseImage(args)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if err := providersStartable(cfg.providers, providers.Production); err == nil {
			t.Errorf("%s: passed the start check", name)
		}
		var logs bytes.Buffer
		if err := run(*cfg, slog.New(slog.NewJSONHandler(&logs, nil))); err == nil || logs.Len() != 0 {
			t.Errorf("%s: started: %v %s", name, err, logs.String())
		}
	}
	if cfg, _ := parseImage([]string{"-providers-open=true", "-providers-uses", closed, "-providers-google-client-id", "g", "-providers-determination", `[{"date":"2027-01-15","sha256":"` + strings.Repeat("0", 64) + `"}]`}); !errors.Is(providersStartable(cfg.providers, providers.Production), errNoProviderSync) {
		t.Error("an open image allowed by ADR 0042 is refused as not dormant")
	}
}
