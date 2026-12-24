package attestation

import (
	"strings"
	"testing"
)

// providersPinned is a pin of a dormant release, and providersPublished
// what such a release publishes.
func providersPinned() ProvidersPin {
	return ProvidersPin{
		Determination: []ProvidersDetermination{},
		Uses:          map[string]ProvidersUses{"gmail": {}, "outlook": {}, "imap": {}},
		Egress: ProvidersEgress{
			Destinations: []ProvidersDestination{
				{Host: "gmail.googleapis.com", Port: 443, HTTP: "h2", Routes: []ProvidersRoute{{Method: "GET", Path: "/gmail/v1/users/me/profile"}, {Method: "GET", Path: "/gmail/v1/users/me/messages/{id}"}}},
				{Host: "oauth2.googleapis.com", Port: 443, HTTP: "h2", Routes: []ProvidersRoute{{Method: "POST", Path: "/token"}}},
			},
			IMAP: []ProvidersIMAPHost{{ID: "fastmail", Host: "imap.fastmail.com", Port: 993, TLS: ProvidersIMAPTLS}},
		},
		ReadOnlyScopes: map[string][]string{
			"gmail":   {"openid", "email", "https://www.googleapis.com/auth/gmail.readonly"},
			"outlook": {"openid", "email", "profile", "offline_access", "https://graph.microsoft.com/Mail.Read", "mail.read", "user.read"},
		},
	}
}

func providersPublished() *ProvidersStatus {
	no := false
	return &ProvidersStatus{
		Determination: []ProvidersDetermination{},
		Uses:          map[string]ProvidersUses{"gmail": {}, "outlook": {}, "imap": {}},
		Kinds:         map[string]ProvidersKind{"gmail": {SecretSet: &no}, "outlook": {SecretSet: &no}, "imap": {}},
		Scopes: map[string]ProvidersScopes{
			"gmail":   {Requested: []string{"openid", "email", "https://www.googleapis.com/auth/gmail.readonly"}, Must: []string{"https://www.googleapis.com/auth/gmail.readonly"}, May: []string{"email", "openid"}},
			"outlook": {Requested: []string{"openid", "email", "profile", "offline_access", "https://graph.microsoft.com/Mail.Read"}, Must: []string{"mail.read"}, May: []string{"user.read"}},
		},
		ReadOnly: true, PollSeconds: ProvidersPollSeconds, HistoryDays: []int{0, 30, 90},
		ClientIDs: map[string]string{"google": "", "microsoft": ""},
		Egress: ProvidersEgress{
			Destinations: []ProvidersDestination{
				{Host: "gmail.googleapis.com", Port: 443, HTTP: "h2", Routes: []ProvidersRoute{{Method: "GET", Path: "/gmail/v1/users/me/profile"}, {Method: "GET", Path: "/gmail/v1/users/me/messages/{id}"}}},
				{Host: "oauth2.googleapis.com", Port: 443, HTTP: "h2", Routes: []ProvidersRoute{{Method: "POST", Path: "/token"}}},
			},
			IMAP: []ProvidersIMAPHost{{ID: "fastmail", Host: "imap.fastmail.com", Port: 993, TLS: ProvidersIMAPTLS}},
		},
		TokenStorage: ProvidersTokenStorage,
	}
}

// T53, T199 (ADR 0042): the verifier fails on each of its failure
// conditions, one broken part at a time, with the words of its check; on a
// missing, extra or duplicate egress entry; and on a Microsoft row while
// Outlook is off. What is run-time state (ready, a secret) is never
// pinned.
func TestT53ProvidersCheckRefusesEachDifference(t *testing.T) {
	if err := providersPublished().Check(providersPinned()); err != nil {
		t.Fatalf("a dormant release's providers: %v", err)
	}
	yes := true
	ready := providersPublished()
	ready.Ready = true
	ready.Kinds["gmail"] = ProvidersKind{SecretSet: &yes}
	ready.ClientIDs["google"] = "client.apps.googleusercontent.com"
	if err := ready.Check(providersPinned()); err != nil {
		t.Fatalf("run-time state was pinned: %v", err)
	}
	var nothing *ProvidersStatus
	if err := nothing.Check(providersPinned()); err == nil || !strings.Contains(err.Error(), "publishes nothing") {
		t.Fatal(err)
	}
	route := func(p *ProvidersStatus) *ProvidersDestination { return &p.Egress.Destinations[0] }
	for name, tc := range map[string]struct {
		breakIt func(*ProvidersStatus)
		says    string
	}{
		"not read-only":     {func(p *ProvidersStatus) { p.ReadOnly = false }, "read_only is false"},
		"push":              {func(p *ProvidersStatus) { p.Push = true }, "push is true"},
		"polled more often": {func(p *ProvidersStatus) { p.PollSeconds = 299 }, "more often than every 300"},
		"open":              {func(p *ProvidersStatus) { p.Open = true }, "providers.open is true"},
		"outlook open":      {func(p *ProvidersStatus) { p.OutlookOpen = true }, "providers.outlook_open is true"},
		"a determination": {func(p *ProvidersStatus) {
			p.Determination = []ProvidersDetermination{{Date: "2027-01-15", SHA256: strings.Repeat("0", 64)}}
		}, "the determination is"},
		"a use open":            {func(p *ProvidersStatus) { p.Uses["gmail"] = ProvidersUses{Model: true} }, "the uses of gmail"},
		"a vendor use open":     {func(p *ProvidersStatus) { p.Uses["imap"] = ProvidersUses{Vendors: true} }, "the uses of imap"},
		"DKIM approved":         {func(p *ProvidersStatus) { p.Uses["outlook"] = ProvidersUses{DKIM: true} }, "the uses of outlook"},
		"a kind's uses missing": {func(p *ProvidersStatus) { delete(p.Uses, "imap") }, "the uses name 2 kinds"},
		"another kind's uses":   {func(p *ProvidersStatus) { delete(p.Uses, "imap"); p.Uses["proton"] = ProvidersUses{} }, "do not name imap"},
		"graph while off": {func(p *ProvidersStatus) {
			p.Egress.Destinations = append(p.Egress.Destinations, ProvidersDestination{Host: "graph.microsoft.com", Port: 443, HTTP: "h2", Routes: []ProvidersRoute{{Method: "GET", Path: "/v1.0/me/messages/{id}"}}})
		}, "graph.microsoft.com while Outlook is off"},
		"login while off": {func(p *ProvidersStatus) {
			p.Egress.Destinations = append(p.Egress.Destinations, ProvidersDestination{Host: "login.microsoftonline.com", Port: 443, HTTP: "http/1.1"})
		}, "login.microsoftonline.com while Outlook is off"},
		"a Microsoft host as IMAP": {func(p *ProvidersStatus) {
			p.Egress.IMAP = append(p.Egress.IMAP, ProvidersIMAPHost{ID: "x", Host: "graph.microsoft.com", Port: 993, TLS: ProvidersIMAPTLS})
		}, "graph.microsoft.com while Outlook is off"},
		"a destination missing": {func(p *ProvidersStatus) { p.Egress.Destinations = p.Egress.Destinations[1:] }, "does not hold gmail.googleapis.com"},
		"a destination extra": {func(p *ProvidersStatus) {
			p.Egress.Destinations = append(p.Egress.Destinations, ProvidersDestination{Host: "www.googleapis.com", Port: 443, HTTP: "h2"})
		}, "holds www.googleapis.com, which the verifier does not"},
		"a destination twice": {func(p *ProvidersStatus) {
			p.Egress.Destinations = append(p.Egress.Destinations, p.Egress.Destinations[1])
		}, "names oauth2.googleapis.com twice"},
		"another port":         {func(p *ProvidersStatus) { route(p).Port = 8443 }, "on port 8443"},
		"another version":      {func(p *ProvidersStatus) { route(p).HTTP = "http/1.1" }, `speaks "http/1.1"`},
		"another method":       {func(p *ProvidersStatus) { route(p).Routes[0].Method = "POST" }, "lets POST /gmail/v1/users/me/profile"},
		"another path":         {func(p *ProvidersStatus) { route(p).Routes[0].Path = "/gmail/v1/users/me/labels" }, "lets GET /gmail/v1/users/me/labels"},
		"a route missing":      {func(p *ProvidersStatus) { route(p).Routes = route(p).Routes[:1] }, "does not let GET /gmail/v1/users/me/messages/{id}"},
		"a route twice":        {func(p *ProvidersStatus) { route(p).Routes = append(route(p).Routes, route(p).Routes[0]) }, "twice"},
		"an IMAP host missing": {func(p *ProvidersStatus) { p.Egress.IMAP = nil }, "does not hold IMAP host imap.fastmail.com"},
		"an IMAP host extra": {func(p *ProvidersStatus) {
			p.Egress.IMAP = append(p.Egress.IMAP, ProvidersIMAPHost{ID: "proton", Host: "imap.proton.me", Port: 993, TLS: ProvidersIMAPTLS})
		}, "holds IMAP host imap.proton.me"},
		"an IMAP host twice":   {func(p *ProvidersStatus) { p.Egress.IMAP = append(p.Egress.IMAP, p.Egress.IMAP[0]) }, "IMAP host imap.fastmail.com twice"},
		"an IMAP host on 143":  {func(p *ProvidersStatus) { p.Egress.IMAP[0].Port = 143 }, "reaches IMAP host imap.fastmail.com as"},
		"an IMAP host's TLS":   {func(p *ProvidersStatus) { p.Egress.IMAP[0].TLS = "starttls" }, "reaches IMAP host imap.fastmail.com as"},
		"an IMAP host renamed": {func(p *ProvidersStatus) { p.Egress.IMAP[0].ID = "fm" }, "reaches IMAP host imap.fastmail.com as"},
		"a scope that writes": {func(p *ProvidersStatus) {
			s := p.Scopes["gmail"]
			s.Requested = append(s.Requested, "https://www.googleapis.com/auth/gmail.modify")
			p.Scopes["gmail"] = s
		}, `"https://www.googleapis.com/auth/gmail.modify"`},
		"a grant that may send": {func(p *ProvidersStatus) {
			s := p.Scopes["outlook"]
			s.May = append(s.May, "mail.send")
			p.Scopes["outlook"] = s
		}, `"mail.send"`},
		"a must that writes": {func(p *ProvidersStatus) {
			s := p.Scopes["outlook"]
			s.Must = []string{"mail.readwrite"}
			p.Scopes["outlook"] = s
		}, `"mail.readwrite"`},
		"scopes for IMAP": {func(p *ProvidersStatus) { p.Scopes["imap"] = ProvidersScopes{Requested: []string{"openid"}} }, "scopes are published for imap"},
	} {
		p := providersPublished()
		tc.breakIt(p)
		err := p.Check(providersPinned())
		if err == nil || !strings.Contains(err.Error(), tc.says) {
			t.Errorf("%s: %v, want it to say %q", name, err, tc.says)
		}
	}
}

// stagingPublished is what an open staging image in the staging mode
// publishes, and stagingPinned what a staging verification pins of it.
func stagingPublished() *ProvidersStatus {
	p := providersPublished()
	p.Open, p.StagingMode, p.TestSubjects, p.Ready = true, true, 3, false
	return p
}

func stagingPinned() ProvidersStagingPin {
	pin := providersPinned()
	return ProvidersStagingPin{TestSubjects: 3, Ready: false, Egress: pin.Egress, ReadOnlyScopes: pin.ReadOnlyScopes}
}

// The staging mode (ADR 0042, item 13): the production verifier refuses
// every image in it, whatever else it says; a staging verification, asked
// for, pins the mode, open, no determination, every use closed, the number
// of test subjects and readiness, and checks the egress, the scopes and
// the constants as production's does. Each refusal one part at a time.
func TestProvidersStagingCheck(t *testing.T) {
	if err := stagingPublished().Check(providersPinned()); err == nil || !strings.Contains(err.Error(), "staging mode") {
		t.Fatalf("production verified a staging image: %v", err)
	}
	dormantMode := providersPublished()
	dormantMode.StagingMode = true
	if err := dormantMode.Check(providersPinned()); err == nil || !strings.Contains(err.Error(), "staging mode") {
		t.Fatalf("production verified an image in staging mode: %v", err)
	}
	if err := stagingPublished().CheckStaging(stagingPinned()); err != nil {
		t.Fatalf("a staging image: %v", err)
	}
	var nothing *ProvidersStatus
	if err := nothing.CheckStaging(stagingPinned()); err == nil {
		t.Fatal("nothing passed")
	}
	for name, tc := range map[string]struct {
		breakIt func(*ProvidersStatus)
		says    string
	}{
		"not in staging mode": {func(p *ProvidersStatus) { p.StagingMode = false }, "not in the staging mode"},
		"dormant":             {func(p *ProvidersStatus) { p.Open = false }, "providers.open is false"},
		"outlook open":        {func(p *ProvidersStatus) { p.OutlookOpen = true }, "providers.outlook_open is true"},
		"a determination": {func(p *ProvidersStatus) {
			p.Determination = []ProvidersDetermination{{Date: "2027-01-15", SHA256: strings.Repeat("0", 64)}}
		}, "compiles a determination"},
		"the model open":      {func(p *ProvidersStatus) { p.Uses["gmail"] = ProvidersUses{Model: true} }, "the uses of gmail"},
		"vendors open":        {func(p *ProvidersStatus) { p.Uses["imap"] = ProvidersUses{Vendors: true} }, "the uses of imap"},
		"DKIM approved":       {func(p *ProvidersStatus) { p.Uses["gmail"] = ProvidersUses{DKIM: true} }, "the uses of gmail"},
		"a kind missing":      {func(p *ProvidersStatus) { delete(p.Uses, "outlook") }, "the uses name 2 kinds"},
		"other test subjects": {func(p *ProvidersStatus) { p.TestSubjects = 4 }, "4 test subjects, not 3"},
		"no test subjects":    {func(p *ProvidersStatus) { p.TestSubjects = 0 }, "0 test subjects, not 3"},
		"ready":               {func(p *ProvidersStatus) { p.Ready = true }, "ready is true, not false"},
		"not read-only":       {func(p *ProvidersStatus) { p.ReadOnly = false }, "read_only is false"},
		"push":                {func(p *ProvidersStatus) { p.Push = true }, "push is true"},
		"polled more often":   {func(p *ProvidersStatus) { p.PollSeconds = 60 }, "more often than every 300"},
		"a destination extra": {func(p *ProvidersStatus) {
			p.Egress.Destinations = append(p.Egress.Destinations, ProvidersDestination{Host: "evil.example", Port: 443, HTTP: "h2"})
		}, "holds evil.example"},
		"graph while off": {func(p *ProvidersStatus) {
			p.Egress.Destinations = append(p.Egress.Destinations, ProvidersDestination{Host: "graph.microsoft.com", Port: 443, HTTP: "h2"})
		}, "while Outlook is off"},
		"an IMAP host missing": {func(p *ProvidersStatus) { p.Egress.IMAP = nil }, "does not hold IMAP host"},
		"a scope that writes": {func(p *ProvidersStatus) {
			s := p.Scopes["gmail"]
			s.May = append(s.May, "https://mail.google.com/")
			p.Scopes["gmail"] = s
		}, `"https://mail.google.com/"`},
	} {
		p := stagingPublished()
		tc.breakIt(p)
		if err := p.CheckStaging(stagingPinned()); err == nil || !strings.Contains(err.Error(), tc.says) {
			t.Errorf("%s: %v, want it to say %q", name, err, tc.says)
		}
	}
}
