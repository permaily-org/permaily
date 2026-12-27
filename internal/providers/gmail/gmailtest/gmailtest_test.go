package gmailtest_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/gmail/gmailtest"
)

func get(t *testing.T, rt http.RoundTripper, url string, header http.Header) (*http.Response, string, error) {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, url, http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range header {
		req.Header[k] = v
	}
	resp, err := rt.RoundTrip(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	return resp, string(b), err
}

const base = "https://" + gmailtest.Host + "/gmail/v1/users/me"

// The played egress refuses what the egress refuses, before sending.
func TestThePlayedEgressRefusesWhatTheEgressRefuses(t *testing.T) {
	s := gmailtest.New(t)
	tr := s.Transport()
	bearer := tr.Bearer(gmailtest.AccessToken)
	for name, c := range map[string]struct {
		rt     http.RoundTripper
		url    string
		header http.Header
	}{
		"no token":        {tr.Bearer(""), base + "/profile", nil},
		"another host":    {bearer, "https://www.googleapis.com/gmail/v1/users/me/profile", nil},
		"a port":          {bearer, "https://" + gmailtest.Host + ":443/gmail/v1/users/me/profile", nil},
		"http":            {bearer, "http://" + gmailtest.Host + "/gmail/v1/users/me/profile", nil},
		"another user":    {bearer, "https://" + gmailtest.Host + "/gmail/v1/users/someone/profile", nil},
		"another route":   {bearer, base + "/labels", nil},
		"an encoded dot":  {bearer, base + "/messages/%2e%2e", nil},
		"a nested id":     {bearer, base + "/messages/a/b", nil},
		"an empty id":     {bearer, base + "/messages/", nil},
		"a caller's auth": {bearer, base + "/profile", http.Header{"Authorization": {"Bearer x"}}},
		"a cookie":        {bearer, base + "/profile", http.Header{"Cookie": {"a=b"}}},
		"a fragment":      {bearer, base + "/profile#x", nil},
	} {
		if _, _, err := get(t, c.rt, c.url, c.header); !errors.Is(err, gmailtest.ErrRefused) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, base+"/profile", strings.NewReader("x"))
	if _, err := bearer.RoundTrip(req); !errors.Is(err, gmailtest.ErrRefused) {
		t.Fatalf("a post: %v", err)
	}
	if s.Requests() != 0 || tr.Sent() != 0 {
		t.Fatalf("%d requests reached the server", s.Requests())
	}
	// Without the token it reaches the server, which answers 401.
	resp, body, err := get(t, tr, base+"/profile", http.Header{"Accept": {"application/json"}})
	if err != nil || resp.StatusCode != http.StatusUnauthorized || !strings.Contains(body, "authError") || tr.Sent() != 1 {
		t.Fatalf("no credential: %v %v", resp, err)
	}
}

// The played server answers as Google documents a request it does not
// take: 400 for a bad parameter or page token, 404 for another path.
func TestThePlayedServerRefusesWhatItDoesNotTake(t *testing.T) {
	s := gmailtest.New(t)
	o := s.Add(t, []byte("Subject: a\r\n\r\nb\r\n"), time.Now())
	bearer := s.Transport().Bearer(gmailtest.AccessToken)
	for name, c := range map[string]struct {
		path   string
		status int
	}{
		"no start":            {"/history", 400},
		"maxResults past 500": {"/history?startHistoryId=1&maxResults=501", 400},
		"a token not issued":  {"/history?startHistoryId=1&pageToken=9-1", 400},
		"a token of a list":   {"/messages?pageToken=1-0", 400},
		"a query it lacks":    {"/messages?q=in:sent", 400},
		"a bad maxResults":    {"/messages?maxResults=x", 400},
		"a format it lacks":   {"/messages/" + o.ID + "?format=full", 400},
		"an unknown message":  {"/messages/ffff?format=raw", 404},
	} {
		resp, _, err := get(t, bearer, base+c.path, nil)
		if err != nil || resp.StatusCode != c.status {
			t.Fatalf("%s: %v %v", name, resp, err)
		}
	}
	if s.Calls("raw") != 1 || s.Calls("get") != 1 || s.Calls("history") != 3 || s.Calls("list") != 3 {
		t.Fatalf("calls: raw %d get %d history %d list %d", s.Calls("raw"), s.Calls("get"), s.Calls("history"), s.Calls("list"))
	}
}

// A page is paged by its token, from a snapshot; a raw body bound by its
// route.
func TestThePlayedServerPagesAndBounds(t *testing.T) {
	s := gmailtest.New(t)
	start := s.Head()
	first := s.Add(t, []byte("a"), time.Now())
	s.Add(t, []byte("b"), time.Now())
	s.LabelMany([]providers.Occurrence{first}, "STARRED")
	if s.HistoryIDOf(first) != s.Head() {
		t.Fatal("a relabelled message's history id")
	}
	bearer := s.Transport().Bearer(gmailtest.AccessToken)
	resp, body, err := get(t, bearer, base+"/history?startHistoryId="+strconv.FormatUint(start, 10)+"&maxResults=2", nil)
	if err != nil || resp.StatusCode != 200 || !strings.Contains(body, `"nextPageToken"`) {
		t.Fatalf("%s %v", body, err)
	}
	s.Configure(func(o *gmailtest.Options) { o.Unpadded = true })
	big := s.Add(t, []byte(strings.Repeat("x", 26<<20)), time.Now())
	if _, _, err := get(t, bearer, base+"/messages/"+big.ID+"?format=raw", nil); !errors.Is(err, gmailtest.ErrTooLarge) {
		t.Fatalf("past the route's bound: %v", err)
	}
	if s.Scope().Folder != "" || len(s.Queries()) != 2 {
		t.Fatal(s.Scope(), s.Queries())
	}
	s.AddExcluded(t, []byte("spam"), time.Now())
	if _, body, _ := get(t, bearer, base+"/profile", nil); !strings.Contains(body, `"messagesTotal":4`) {
		t.Fatalf("profile: %s", body)
	}
}

// As the egress (review of #304, finding 2): a failure keeps its status and
// Retry-After whatever it announces, its body read only to 64 KiB; a
// success announced past its route's bound is too large. Page tokens are
// padded to TokenBytes.
func TestThePlayedEgressKeepsAFailuresStatus(t *testing.T) {
	s := gmailtest.New(t)
	bearer := s.Transport().Bearer(gmailtest.AccessToken)
	var answer gmailtest.Answer
	s.Configure(func(o *gmailtest.Options) {
		o.Hook = func(*http.Request) *gmailtest.Answer { a := answer; return &a }
	})
	answer = gmailtest.ErrorAnswer(503, "global", "backendError")
	answer.Header.Set("Retry-After", "120")
	answer.Body = append(answer.Body, strings.Repeat(" ", 128<<10)...)
	resp, body, err := get(t, bearer, base+"/profile", nil)
	if resp == nil || resp.StatusCode != 503 || resp.Header.Get("Retry-After") != "120" || len(body) > 64<<10 || !errors.Is(err, gmailtest.ErrTooLarge) {
		t.Fatalf("a failure past the error bound: %v %d %v", resp, len(body), err)
	}
	answer = gmailtest.Answer{Status: 200, Header: http.Header{"Content-Length": {strconv.Itoa(64<<10 + 1)}}, Body: []byte("{}")}
	if _, _, err := get(t, bearer, base+"/profile", nil); !errors.Is(err, gmailtest.ErrTooLarge) {
		t.Fatalf("a success announced past its bound: %v", err)
	}
	s.Configure(func(o *gmailtest.Options) { o.Hook, o.TokenBytes = nil, 300 })
	start := s.Head()
	s.Add(t, []byte("a"), time.Now())
	s.Add(t, []byte("b"), time.Now())
	_, body, err = get(t, bearer, base+"/history?startHistoryId="+strconv.FormatUint(start, 10)+"&maxResults=1", nil)
	if err != nil || !strings.Contains(body, `"nextPageToken":"`+strings.Repeat("k", 300-4)) {
		t.Fatalf("a padded token: %s %v", body, err)
	}
}
