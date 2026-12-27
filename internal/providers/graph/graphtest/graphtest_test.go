package graphtest

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/providers/providerstest"
)

var at = time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

// Every script names its page and says whether it documents the answer,
// once.
func TestScripts(t *testing.T) {
	seen := map[string]bool{}
	for _, s := range Scripts {
		if s.ID == "" || seen[s.ID] || s.What == "" || !strings.HasPrefix(s.Source, "https://learn.microsoft.com/") ||
			(s.Status != Documented && s.Status != Undocumented) {
			t.Errorf("script %+v", s)
		}
		seen[s.ID] = true
	}
}

type client struct {
	t   *testing.T
	srv *Server
	c   *http.Client
}

func newClient(t *testing.T, srv *Server) *client {
	return &client{t: t, srv: srv, c: &http.Client{Transport: srv.Transport(), CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

// get sends a GET and answers its status, headers and JSON body.
func (c *client) get(url string, prefer ...string) (int, http.Header, map[string]any) {
	c.t.Helper()
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	req.Header.Set("Authorization", "Bearer "+AccessToken)
	for _, p := range prefer {
		req.Header.Add("Prefer", p)
	}
	resp, err := c.c.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	var out map[string]any
	_ = json.Unmarshal(b, &out)
	if out == nil {
		out = map[string]any{"raw": string(b)}
	}
	return resp.StatusCode, resp.Header, out
}

func code(body map[string]any) string {
	e, _ := body["error"].(map[string]any)
	c, _ := e["code"].(string)
	return c
}

func TestServer(t *testing.T) {
	srv := New(t)
	c := newClient(t, srv)
	const g = "https://graph.microsoft.com/v1.0/me/"

	// bearer-401.
	req, _ := http.NewRequest(http.MethodGet, g+"mailFolders", nil)
	resp, err := c.c.Do(req)
	if err != nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no token: %v %v", resp, err)
	}
	resp.Body.Close()
	// Anything else: 400.
	if st, _, body := c.get(g + "contacts"); st != http.StatusBadRequest || code(body) != "BadRequest" {
		t.Fatalf("contacts: %d %v", st, body)
	}
	if st, _, _ := c.get("https://graph.microsoft.com/v1.0/users/x/mailFolders"); st != http.StatusBadRequest {
		t.Fatalf("another user: %d", st)
	}

	// Folders: well-known lookups, a missing one, a hidden folder.
	if st, _, body := c.get(g + "mailFolders/JunkEmail"); st != http.StatusOK || body["id"] != srv.WellKnownID("junkemail") {
		t.Fatalf("junk: %d %v", st, body)
	}
	if st, _, body := c.get(g + "mailFolders/scheduled"); st != http.StatusNotFound || code(body) != "ErrorItemNotFound" {
		t.Fatalf("scheduled: %d %v", st, body)
	}
	if st, _, _ := c.get(g + "mailFolders/nothing/childFolders"); st != http.StatusNotFound {
		t.Fatalf("children of nothing: %d", st)
	}
	if st, _, _ := c.get(g + "mailFolders/nothing/messages/delta"); st != http.StatusNotFound {
		t.Fatalf("delta of nothing: %d", st)
	}
	hidden := srv.CreateHiddenFolder("inbox", "Clutter")
	_, _, body := c.get(g + "mailFolders/inbox/childFolders")
	if n := len(body["value"].([]any)); n != 0 {
		t.Fatalf("a hidden folder listed: %v", body)
	}
	_, _, body = c.get(g + "mailFolders/inbox/childFolders?includeHiddenFolders=true")
	if v := body["value"].([]any); len(v) != 1 || v[0].(map[string]any)["id"] != hidden {
		t.Fatalf("hidden folders asked: %v", body)
	}
	// Paging: 10 by default, $top, the nextLink's form.
	for i := range 12 {
		srv.CreateFolder("archive", "f"+string(rune('a'+i)))
	}
	_, _, body = c.get(g + "mailFolders/archive/childFolders")
	next, _ := body["@odata.nextLink"].(string)
	if len(body["value"].([]any)) != 10 || next != "https://graph.microsoft.com/v1.0/me/mailFolders/AQMk-archive==/childFolders?%24skip=10" {
		t.Fatalf("a listing's first page: %q", next)
	}
	_, _, body = c.get(next)
	if len(body["value"].([]any)) != 2 || body["@odata.nextLink"] != nil {
		t.Fatalf("its second page: %v", body)
	}
	_, _, body = c.get(g + "mailFolders/archive/childFolders?$top=5&includeHiddenFolders=false")
	if next, _ = body["@odata.nextLink"].(string); !strings.Contains(next, "%24top=5") || !strings.Contains(next, "includeHiddenFolders=false") {
		t.Fatalf("the request's own parameters again: %q", next)
	}

	// Messages: immutable and regular ids, a move, a purge, a malformed id.
	id := srv.Deliver("inbox", at, []byte("mime"))
	_, _, body = c.get(g + "messages/" + id + "?$select=parentFolderId")
	reg, _ := body["id"].(string)
	if !strings.HasPrefix(reg, "AAMkReg") || body["parentFolderId"] != srv.WellKnownID("inbox") || body["receivedDateTime"] != nil {
		t.Fatalf("without the preference: %v", body)
	}
	srv.MarkRead(id)
	if !srv.IsRead(id) {
		t.Fatal("not read")
	}
	srv.Move(id, "archive")
	if st, _, body := c.get(g + "messages/" + reg); st != http.StatusNotFound || code(body) != "ErrorItemNotFound" {
		t.Fatalf("an old regular id: %d %v", st, body)
	}
	if st, _, body := c.get(g+"messages/"+id, `IdType="ImmutableId"`); st != http.StatusOK || body["id"] != id || body["isRead"] != true {
		t.Fatalf("the immutable id after a move: %d %v", st, body)
	}
	for _, bad := range []string{"xyz", "AAMkRegx-1=", "AAMkReg1-x="} {
		if st, _, body := c.get(g + "messages/" + bad); st != http.StatusBadRequest || code(body) != "ErrorInvalidIdMalformed" {
			t.Fatalf("%s: %d %v", bad, st, body)
		}
	}
	if st, _, body := c.get(g + "messages/" + id + "/$value"); st != http.StatusOK || body["raw"] != "mime" {
		t.Fatalf("$value: %d %v", st, body)
	}
	srv.Purge(id)
	if st, _, _ := c.get(g + "messages/" + id + "/$value"); st != http.StatusNotFound {
		t.Fatalf("$value after a purge: %d", st)
	}

	// Scripted answers, with headers.
	srv.Respond(OpFolders, 1, Answer{Status: http.StatusForbidden, Code: "Forbidden", Header: http.Header{"Www-Authenticate": {`Bearer error="insufficient_claims"`}}})
	if st, h, _ := c.get(g + "mailFolders"); st != http.StatusForbidden || !strings.Contains(h.Get("WWW-Authenticate"), "insufficient_claims") {
		t.Fatalf("a challenge: %d %v", st, h)
	}
	if len(srv.Log()) != srv.Requests() || srv.Count(OpValue) != 2 {
		t.Fatalf("%d logged, %d requests, %d values", len(srv.Log()), srv.Requests(), srv.Count(OpValue))
	}
}

func TestDelta(t *testing.T) {
	srv := New(t)
	c := newClient(t, srv)
	for i := range 12 {
		srv.Deliver("inbox", at.Add(time.Duration(i)*time.Minute), providerstest.Message(i))
	}
	_, _, body := c.get("https://graph.microsoft.com/v1.0/me/mailFolders/inbox/messages/delta?$select=id")
	next, _ := body["@odata.nextLink"].(string)
	if len(body["value"].([]any)) != 10 || !strings.HasPrefix(next, "https://graph.microsoft.com/v1.0/me/mailfolders('AQMk-inbox==')/messages/delta?$skiptoken=") {
		t.Fatalf("a round's first page by default: %q", next)
	}
	_, _, body = c.get(next, "odata.maxpagesize=100")
	delta, _ := body["@odata.deltaLink"].(string)
	if len(body["value"].([]any)) != 2 || delta == "" {
		t.Fatalf("its last page: %v", body)
	}
	srv.SetLinkForm(FormPlain)
	id := srv.Deliver("inbox", at, []byte("x"))
	_, _, body = c.get(delta)
	if v := body["value"].([]any); len(v) != 1 || !strings.HasPrefix(body["@odata.deltaLink"].(string), "https://graph.microsoft.com/v1.0/me/mailFolders/AQMk-inbox==/messages/delta?$deltatoken=") {
		t.Fatalf("a delta, plain: %v", body)
	}
	srv.Move(id, "junkemail")
	_, _, body = c.get(delta)
	removed := false
	for _, it := range body["value"].([]any) {
		_, removed = it.(map[string]any)["@removed"]
	}
	if !removed {
		t.Fatalf("a message moved out: %v", body)
	}
	srv.ResetSync()
	if st, h, body := c.get(delta); st != http.StatusGone || code(body) != "resyncRequired" || !strings.HasSuffix(h.Get("Location"), "$deltatoken=") {
		t.Fatalf("a reset: %d %v", st, body)
	}
	srv.ExpireDeltaTokens()
	if st, _, body := c.get(next); st != http.StatusBadRequest || code(body) != "syncStateNotFound" {
		t.Fatalf("an expired skip token: %d %v", st, body)
	}
	if st, _, body := c.get("https://graph.microsoft.com/v1.0/me/mailFolders/inbox/messages/delta?$deltatoken=unknown"); st != http.StatusBadRequest || code(body) != "syncStateNotFound" {
		t.Fatalf("an unknown token: %d %v", st, body)
	}
	srv.RewriteLinks(func(v string) string { return "bent" })
	if _, _, body := c.get("https://graph.microsoft.com/v1.0/me/mailFolders/inbox/messages/delta"); body["@odata.nextLink"] != "bent" {
		t.Fatalf("a rewrite: %v", body)
	}
}

// What the person does in Outlook, as the played mailbox keeps it.
func TestMailbox(t *testing.T) {
	srv := New(t)
	if err := srv.MoveFolder(srv.WellKnownID("junkemail"), "inbox"); !errors.Is(err, ErrWellKnown) {
		t.Fatalf("moving junk: %v", err)
	}
	f := srv.CreateFolder("inbox", "F")
	sub := srv.CreateFolder(f, "S")
	o := srv.Add(t, []byte("a"), at)
	srv.Move(o.ID, sub)
	if err := srv.DeleteFolder(f); err != nil {
		t.Fatal(err)
	}
	srv.EmptyDeletedItems()
	c := newClient(t, srv)
	if st, _, _ := c.get("https://graph.microsoft.com/v1.0/me/messages/" + o.ID); st != http.StatusNotFound {
		t.Fatalf("emptied: %d", st)
	}
	if st, _, _ := c.get("https://graph.microsoft.com/v1.0/me/mailFolders/" + sub); st != http.StatusNotFound {
		t.Fatalf("a folder emptied: %d", st)
	}
	ex := srv.AddExcluded(t, []byte("b"), at)
	if got := srv.Exclude(t, ex); got != ex {
		t.Fatal("exclude changed the id")
	}
	srv.Delete(t, ex)
	srv.LosePosition(t)
	srv.SetAccessToken("other")
	if srv.Credential().AccessToken.Reveal() != "other" || srv.Scope().Folder != srv.WellKnownID("inbox") {
		t.Fatal("credential or scope")
	}
	srv.SetChunkedValue(true)
	srv.SetFolderPage(1)
	srv.OnRequest(func(Request) {})
	es := NewLocalised(t, "xx") // an unknown locale is English
	_ = es
}

// Bearer attaches the token, as the egress does, to a clone of the request;
// Addr and Roots reach and verify the server through a proxy.
func TestBearer(t *testing.T) {
	srv := New(t)
	for tok, want := range map[string]int{AccessToken: http.StatusOK, "wrong": http.StatusUnauthorized} {
		req, _ := http.NewRequest(http.MethodGet, "https://graph.microsoft.com/v1.0/me/mailFolders", nil)
		resp, err := srv.Bearer(tok).RoundTrip(req)
		if err != nil || resp.StatusCode != want || req.Header.Get("Authorization") != "" {
			t.Fatalf("%s: %v %v", tok, resp, err)
		}
		resp.Body.Close()
	}
	if srv.Addr() == "" || srv.Roots() == nil {
		t.Fatal("no address or roots")
	}
}

// The hostile answers are what they say: a code twice, and a failure that
// announces past every bound with its Retry-After.
func TestHostileAnswers(t *testing.T) {
	a := DuplicateCode(404, "A", "Code", "B")
	if a.Status != 404 || string(a.Body) != `{"error":{"code":"A","Code":"B"}}` {
		t.Fatalf("%+v %s", a, a.Body)
	}
	b := BigFailure(503, "X", "120")
	if b.Status != 503 || b.RetryAfter != "120" || b.Header.Get("Content-Length") != "40000000" || !json.Valid(b.Body) {
		t.Fatalf("%+v", b)
	}
}
