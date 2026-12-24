package egress

import (
	"errors"
	"reflect"
	"slices"
	"testing"
)

// The table of ADR 0042's "Egress", written out here and not derived from
// the code: what /status will publish and permaily-verify will pin.
func wantGoogle() []Destination {
	return []Destination{
		{Host: "gmail.googleapis.com", Port: 443, Protocol: HTTPS, Version: HTTP2, Routes: []Route{
			{"GET", "/gmail/v1/users/me/profile", 64 << 10},
			{"GET", "/gmail/v1/users/me/history", 4 << 20},
			{"GET", "/gmail/v1/users/me/messages", 4 << 20},
			{"GET", "/gmail/v1/users/me/messages/{id}", 34 << 20},
		}},
		{Host: "oauth2.googleapis.com", Port: 443, Protocol: HTTPS, Version: HTTP2, Routes: []Route{
			{"POST", "/token", 64 << 10},
		}},
		{Host: "www.googleapis.com", Port: 443, Protocol: HTTPS, Version: HTTP2, Routes: []Route{
			{"GET", "/oauth2/v3/certs", 64 << 10},
		}},
	}
}

func wantMicrosoft() []Destination {
	return []Destination{
		{Host: "graph.microsoft.com", Port: 443, Protocol: HTTPS, Version: HTTP2, Routes: []Route{
			{"GET", "/v1.0/me/mailFolders", 4 << 20},
			{"GET", "/v1.0/me/mailFolders/{id}", 64 << 10},
			{"GET", "/v1.0/me/mailFolders/{id}/childFolders", 4 << 20},
			{"GET", "/v1.0/me/mailFolders/{id}/messages/delta", 4 << 20},
			{"GET", "/v1.0/me/mailFolders('{id}')/messages/delta", 4 << 20},
			{"GET", "/v1.0/me/messages/{id}", 64 << 10},
			{"GET", "/v1.0/me/messages/{id}/$value", 25<<20 + 1},
		}},
		{Host: "login.microsoftonline.com", Port: 443, Protocol: HTTPS, Version: HTTP1, Routes: []Route{
			{"POST", "/common/oauth2/v2.0/token", 64 << 10},
			{"POST", "/{tenant}/oauth2/v2.0/token", 64 << 10},
			{"GET", "/common/discovery/v2.0/keys", 64 << 10},
		}},
	}
}

func wantIMAP() []Destination {
	var out []Destination
	for _, h := range closedList {
		out = append(out, Destination{Host: h, Port: 993, Protocol: IMAP})
	}
	return out
}

func sorted(ds []Destination) []Destination {
	slices.SortFunc(ds, func(a, b Destination) int {
		if a.Host < b.Host {
			return -1
		}
		return 1
	})
	return ds
}

// The policy is the record's table: Google's rows and the closed list, and
// Microsoft's rows only while Outlook is open (T199, decision 18).
func TestThePolicyIsTheRecordsTable(t *testing.T) {
	off := policy(t, false)
	if got, want := off.Destinations(), sorted(append(wantGoogle(), wantIMAP()...)); !reflect.DeepEqual(got, want) {
		t.Errorf("with Outlook off the policy is\n%+v\nwant\n%+v", got, want)
	}
	on := policy(t, true)
	if got, want := on.Destinations(), sorted(append(append(wantGoogle(), wantMicrosoft()...), wantIMAP()...)); !reflect.DeepEqual(got, want) {
		t.Errorf("with Outlook open the policy is\n%+v\nwant\n%+v", got, want)
	}
	hp := off.HostPorts()
	if len(hp) != 12 || !slices.Contains(hp, "gmail.googleapis.com:443") || !slices.Contains(hp, "imappro.zoho.com:993") || !slices.IsSorted(hp) {
		t.Errorf("host ports %v", hp)
	}
	// What a caller gets is a copy.
	d := off.Destinations()
	d[0].Routes[0].Path = "/"
	if off.Destinations()[0].Routes[0].Path == "/" {
		t.Error("the caller changed the policy")
	}
	var zero *Policy
	if zero.Destinations() != nil || zero.HostPorts() != nil || zero.destination("gmail.googleapis.com", HTTPS) != nil {
		t.Error("a nil policy allows something")
	}
}

// T57 (the policy's HTTP version per destination): every HTTPS row has a
// version, from the spike's item 8.
func TestT57EveryHTTPSRowHasItsVersion(t *testing.T) {
	for _, d := range policy(t, true).Destinations() {
		switch {
		case d.Protocol == HTTPS && d.Version != HTTP2 && d.Version != HTTP1:
			t.Errorf("%s has no HTTP version", d.Host)
		case d.Protocol == IMAP && (d.Version != "" || d.Routes != nil || d.Port != 993):
			t.Errorf("%s is not IMAP on 993 alone", d.Host)
		}
	}
}

func TestNewRefusesAnIMAPHostThatIsNotAName(t *testing.T) {
	for _, hosts := range [][]string{
		{"Imap.mail.yahoo.com"}, {"imap.mail.yahoo.com:993"}, {"127.0.0.1"}, {"[::1]"}, {"localhost"},
		{"imap.mail.yahoo.com."}, {"-imap.yahoo.com"}, {"imap-.yahoo.com"}, {"imap..yahoo.com"}, {""},
		{"imap_mail.yahoo.com"}, {"imap.yahoo.123"}, {string(make([]byte, 254))},
		{"a." + string(slices.Repeat([]byte("a"), 64)) + ".com"},
		{"imap.aol.com", "imap.aol.com"}, {"gmail.googleapis.com"},
	} {
		if _, err := New(hosts, false); !errors.Is(err, ErrPolicy) {
			t.Errorf("%q: %v", hosts, err)
		}
	}
	if _, err := New([]string{"login.microsoftonline.com"}, true); !errors.Is(err, ErrPolicy) {
		t.Errorf("an IMAP host on a Microsoft row: %v", err)
	}
	p, err := New(nil, false)
	if err != nil || len(p.Destinations()) != 3 {
		t.Fatalf("no IMAP host: %v %v", p, err)
	}
}

func TestPathTemplates(t *testing.T) {
	for _, c := range []struct {
		template, path string
		ok             bool
	}{
		{"/gmail/v1/users/me/messages/{id}", "/gmail/v1/users/me/messages/18c0ffee", true},
		{"/gmail/v1/users/me/messages/{id}", "/gmail/v1/users/me/messages/a%20b", true},
		{"/gmail/v1/users/me/messages/{id}", "/gmail/v1/users/me/messages/", false},
		{"/gmail/v1/users/me/messages/{id}", "/gmail/v1/users/me/messages/..", false},
		{"/gmail/v1/users/me/messages/{id}", "/gmail/v1/users/me/messages/.", false},
		{"/gmail/v1/users/me/messages/{id}", "/gmail/v1/users/me/messages/a%2Fb", false},
		{"/gmail/v1/users/me/messages/{id}", "/gmail/v1/users/me/messages/a%2fb", false},
		{"/gmail/v1/users/me/messages/{id}", "/gmail/v1/users/me/messages/%2E%2E", false},
		{"/gmail/v1/users/me/messages/{id}", "/gmail/v1/users/me/messages/a%5Cb", false},
		{"/gmail/v1/users/me/messages/{id}", "/gmail/v1/users/me/messages/a%2", false},
		{"/gmail/v1/users/me/messages/{id}", "/gmail/v1/users/me/messages/a%zz", false},
		{"/gmail/v1/users/me/messages/{id}", "/gmail/v1/users/me/messages/a/b", false},
		{"/gmail/v1/users/me/messages/{id}", "/gmail/v1/users/me/messages/a;b", false},
		{"/gmail/v1/users/me/messages/{id}", "gmail/v1/users/me/messages/a", false},
		{"/gmail/v1/users/me/messages/{id}", "/gmail/v1/users/other/messages/a", false},
		{"/v1.0/me/mailFolders('{id}')/messages/delta", "/v1.0/me/mailFolders('AAMk')/messages/delta", true},
		{"/v1.0/me/mailFolders('{id}')/messages/delta", "/v1.0/me/mailFolders('')/messages/delta", false},
		{"/v1.0/me/mailFolders('{id}')/messages/delta", "/v1.0/me/mailFolders(')/messages/delta", false},
		{"/v1.0/me/mailFolders('{id}')/messages/delta", "/v1.0/me/mailFolders(%27AAMk%27)/messages/delta", false},
		{"/v1.0/me/messages/{id}/$value", "/v1.0/me/messages/AAMk/$value", true},
		{"/v1.0/me/messages/{id}/$value", "/v1.0/me/messages/AAMk/%24value", false},
		{"/{tenant}/oauth2/v2.0/token", "/9188040d-6c67-4c5b-b112-36a304b66dad/oauth2/v2.0/token", true},
		{"/{tenant}/oauth2/v2.0/token", "/9188040D-6c67-4c5b-b112-36a304b66dad/oauth2/v2.0/token", false},
		{"/{tenant}/oauth2/v2.0/token", "/9188040d-6c67-4c5b-b112-36a304b66da/oauth2/v2.0/token", false},
		{"/{tenant}/oauth2/v2.0/token", "/9188040d-6c67-4c5b-b112_36a304b66dad/oauth2/v2.0/token", false},
		{"/{tenant}/oauth2/v2.0/token", "/common/oauth2/v2.0/token", false},
		{"/{tenant}/oauth2/v2.0/token", "/organizations/oauth2/v2.0/token", false},
	} {
		if got := pathFits(c.template, c.path); got != c.ok {
			t.Errorf("%s against %s: %v, want %v", c.path, c.template, got, c.ok)
		}
	}
}
