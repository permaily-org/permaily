//go:build dev

package main

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/decide/decidetest"
	"github.com/permaily-org/permaily/internal/domain"
	"github.com/permaily-org/permaily/internal/httpapi"
	"github.com/permaily-org/permaily/internal/mcpapi"
	"github.com/permaily-org/permaily/internal/oauth"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/query"
	"github.com/permaily-org/permaily/internal/router"
	"github.com/permaily-org/permaily/internal/rules"
)

// The words of the provider mail in the gate's tests: a subject and a
// text that must never reach the model, a vendor or a webhook.
const (
	gateSubject = "Osprey ledger q7v3"
	gateText    = "The osprey ledger shows kestrel-29fd."
)

// gateVendor is the vendor's own client: it offers h2 and http/1.1, and is
// given http/1.1 on the api and mcp hosts.
func (w *provWorld) gateVendor(method, rawURL, token, contentType, body string) mailAnswer {
	w.t.Helper()
	client := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true, NextProtos: []string{"h2", "http/1.1"}}, //nolint:gosec // dev mode self-signed certificate
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "tcp", fmt.Sprintf("127.0.0.1:%d", w.cfg.port))
			},
			ForceAttemptHTTP2: true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	req, err := http.NewRequest(method, rawURL, strings.NewReader(body))
	if err != nil {
		w.t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if strings.Contains(rawURL, "://mcp.") {
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Mcp-Protocol-Version", "2025-06-18")
	}
	res, err := client.Do(req)
	if err != nil {
		w.t.Fatal(err)
	}
	defer res.Body.Close()
	out, _ := io.ReadAll(res.Body)
	return mailAnswer{code: res.StatusCode, header: res.Header, body: string(out)}
}

// gateConnect makes a connection of clientID to resource over mailboxes,
// through the app's routes, as a person allows one, and exchanges its
// code: the vendor's tokens.
func (w *provWorld) gateConnect(b provBrowser, clientID, resource string, mailboxes []string) connectionsTokens {
	w.t.Helper()
	cfg := oauthConfig(router.HostsForDomain(w.cfg.domain), w.cfg.oauthPort())
	verifier := randomURLSafe(w.t)
	sum := sha256.Sum256([]byte(verifier))
	state := "st-" + randomURLSafe(w.t)[:12]
	q := url.Values{
		"response_type": {"code"}, "client_id": {clientID}, "redirect_uri": {e2eRedirect}, "state": {state},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}, "code_challenge_method": {"S256"},
		"resource": {resource}, "scope": {"mail.sender mail.subject mail.body mail.attachments"},
	}
	body, _ := json.Marshal(contracts.AuthorizationStart{Query: q.Encode()})
	var started contracts.AuthorizationStarted
	w.decode(w.call(b, "POST", "/api/v1/oauth/requests", string(body)), 200, &started)
	r := started.Request
	draft := contracts.ConsentDraft{Mailboxes: mailboxes, Since: contracts.MailSince{At: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)}}
	preview, _ := json.Marshal(contracts.ConsentPreview{Draft: draft, Mailbox: mailboxes[0]})
	var page contracts.ConsentPreviewPage
	w.decode(w.call(b, "POST", "/api/v1/oauth/requests/"+r.ID+"/matches", string(preview)), 200, &page)
	decision, _ := json.Marshal(contracts.AuthorizationDecision{Allow: true, Draft: &draft, ModelNotice: r.ModelNotice, Snapshot: &page.Snapshot})
	var answer contracts.AuthorizationAnswer
	w.decode(w.call(b, "POST", "/api/v1/oauth/requests/"+r.ID+"/decision", string(decision)), 200, &answer)
	back, err := url.Parse(answer.Redirect)
	if err != nil {
		w.t.Fatal(err)
	}
	form := url.Values{
		"grant_type": {"authorization_code"}, "code": {back.Query().Get("code")}, "code_verifier": {verifier}, "redirect_uri": {e2eRedirect},
		"client_id": {clientID}, "resource": {resource},
	}
	a := w.gateVendor("POST", cfg.Issuer+oauth.PathToken, "", "application/x-www-form-urlencoded", form.Encode())
	var tok connectionsTokens
	if a.code != 200 || json.Unmarshal([]byte(a.body), &tok) != nil {
		w.t.Fatalf("the exchange: %d %s", a.code, a.body)
	}
	return tok
}

// gateWorld is a composed image with providers open (Gmail and IMAP, a
// fake engine plugged in) and, per kind, the uses uses: Bea, signed in,
// agreed to the model's notice, owning a forwarding mailbox with a lunch
// message and a Gmail and an IMAP mailbox each holding the osprey ledger;
// the model's key set, a played model provider that records every
// request, played vendors, a webhook egress that reaches nothing; and an
// app connected over the API and an agent over MCP, both covering the
// three mailboxes.
type gateWorld struct {
	*provWorld
	bea                  provBrowser
	account              string
	fwd, fwdMsg          string
	gmail, gmailMsg      string
	imap, imapMsg        string
	model                *decidetest.Provider
	vendor               *playedVendor
	app, agent           connectionsTokens
	hosts                composedHosts
	muxes                []*httpapi.AppMux
	issuer, api, mcp     string
	modelTab             *decidetest.Table
	beaAddress, modelKey string
}

func newGateWorld(t *testing.T, uses providers.Uses) *gateWorld {
	t.Helper()
	modelTab := devCanary(decidetest.NewTable())
	const modelKey = "pm-gate-model-key-3b9e"
	modelTab.RequireKey(modelKey)
	model := decidetest.NewProvider(t, modelTab)
	devModelClient.Store(model.Client())
	t.Cleanup(func() { devModelClient.Store(nil) })
	vendor := newPlayedVendor(t, "apps.vendor-e2e.org", "agents.vendor-e2e.org")
	devVendors.Store(vendor.client())
	t.Cleanup(func() { devVendors.Store(nil) })
	// Webhook notices reach nothing: no target, so dev mode's sender dials
	// nothing (errNoVendor).
	devWebhooks.Store(nil)
	withSync(t)
	pc := openProviders()
	pc.Uses[contracts.MailboxGmail], pc.Uses[contracts.MailboxIMAP] = uses, uses
	w := &gateWorld{provWorld: startProviders(t, nil, pc, nil), model: model, vendor: vendor, modelTab: modelTab, modelKey: modelKey, beaAddress: "bea@example.org"}
	w.vendor.serve(t, e2eAppClient, e2eClientDocument(e2eAppClient, "Gate Mail App"))
	w.vendor.serve(t, e2eAgentClient, e2eClientDocument(e2eAgentClient, "Gate Agent"))
	w.bea, w.account = w.signUp(w.beaAddress)
	w.decode(w.call(w.bea, "POST", "/api/v1/account/model-notice", `{"version":"`+domain.ModelNoticeVersion+`"}`), 200, nil)
	w.decode(w.call(w.browser(), "PUT", "https://api.permaily.test/v1/admin/model-key", `{"key":"`+modelKey+`"}`), 200, nil)
	var fwd contracts.Mailbox
	w.decode(w.call(w.bea, "POST", "/api/v1/mailboxes", `{"label":"Forwarded"}`), 201, &fwd)
	w.fwd = fwd.ID
	w.send("From: Carol <carol@example.net>\r\nTo: "+fwd.Address+"\r\nSubject: Lunch plans penguin-5c1a\r\nContent-Type: text/plain\r\n\r\nShall we meet at the pier penguin-5c1a?\r\n", fwd.Address)
	var page contracts.MessagePage
	for range 50 {
		w.decode(w.call(w.bea, "GET", "/api/v1/mailboxes/"+w.fwd+"/messages", ""), 200, &page)
		if len(page.Messages) > 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if len(page.Messages) == 0 {
		t.Fatal("the forwarded message did not arrive")
	}
	w.fwdMsg = page.Messages[0].ID
	w.gmail, w.gmailMsg = w.connectProvider(w.account, contracts.MailboxGmail, gateSubject, gateText)
	w.imap, w.imapMsg = w.connectProvider(w.account, contracts.MailboxIMAP, gateSubject, gateText)
	w.confirm(w.bea, w.beaAddress)
	cfg := oauthConfig(router.HostsForDomain(w.cfg.domain), w.cfg.oauthPort())
	w.issuer, w.api, w.mcp = cfg.Issuer, cfg.APIResource, cfg.MCPResource
	w.app = w.gateConnect(w.bea, e2eAppClient, cfg.APIResource, []string{w.fwd, w.gmail, w.imap})
	w.agent = w.gateConnect(w.bea, e2eAgentClient, cfg.MCPResource, []string{w.fwd, w.gmail, w.imap})
	// The muxes the image composes, outer and inner, for their patterns:
	// those made from here on are this composition's.
	before := len(httpapi.RegisteredMuxes())
	w.hosts = composeHosts(w.cfg, router.HostsForDomain(w.cfg.domain), w.p, slog.New(slog.DiscardHandler))
	w.muxes = httpapi.RegisteredMuxes()[before:]
	return w
}

// leaked says whether s holds anything of the provider mail.
func leaked(s string) bool {
	return strings.Contains(s, "Osprey") || strings.Contains(s, "osprey ledger") || strings.Contains(s, "kestrel-29fd") || strings.Contains(s, "q7v3")
}

// modelSaw says whether the played model was asked anything of the
// provider mail.
func (w *gateWorld) modelSaw() bool {
	for _, r := range w.model.Requests() {
		if leaked(string(r.Body)) {
			return true
		}
	}
	return false
}

// mcpTool calls one MCP tool with args.
func (w *gateWorld) mcpTool(tool, args string) mailAnswer {
	return w.gateVendor("POST", w.mcp, w.agent.AccessToken, "application/json", `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"`+tool+`","arguments":`+args+`}}`)
}

// expand puts the world's identifiers in place of {gmail}, {gmailMsg},
// {imap}, {imapMsg}, {fwd} and {fwdMsg}.
func (w *gateWorld) expand(s string) string {
	return strings.NewReplacer("{gmail}", w.gmail, "{gmailMsg}", w.gmailMsg, "{imap}", w.imap, "{imapMsg}", w.imapMsg, "{fwd}", w.fwd, "{fwdMsg}", w.fwdMsg).Replace(s)
}

// gateCase is how the gate asks one route of the composed muxes: a
// person's (as), the operator's (admin), a vendor's app over the API
// (vendor), the issuer's (issuer), or anyone's (anon); its method and
// path, with the world's identifiers in place of {gmail}, {gmailMsg},
// {imap}, {imapMsg}, {fwd} and {fwdMsg}; and its body. own marks the
// person's own reads of their own copy, which show it to them and to
// nobody else (ADR 0042, "The owner's legal gate": never closed).
type gateCase struct {
	who, method, path, body string
	own                     bool
}

func person(method, path, body string) gateCase { return gateCase{"person", method, path, body, false} }
func own(method, path string) gateCase          { return gateCase{"person", method, path, "", true} }
func anon(method, path string) gateCase         { return gateCase{"anon", method, path, "{}", false} }
func admin(method, path string) gateCase        { return gateCase{"admin", method, path, "", false} }
func vendor(method, path, body string) gateCase { return gateCase{"vendor", method, path, body, false} }
func issuer(method, path string) gateCase       { return gateCase{"issuer", method, path, "", false} }

// operatorUnsigned is an operator's change asked without the admin token:
// its route runs to the token's check, and nothing changes.
func operatorUnsigned(method, path string) gateCase {
	return gateCase{"unsigned", method, path, "", false}
}

// aboutF is a formula whose truth needs the model for every message, and
// plainF one that needs none: what would put the provider mail to the
// model if its use were open, and what reads it without one.
const (
	aboutF = `{"v":1,"all":[{"any":[{"var":"message","op":"about","value":"bird watching ledgers"}]}]}`
	plainF = `{"v":1,"all":[{"any":[{"var":"subject","op":"contains","value":"ledger"}]}]}`
)

// removalDraft is a rule that removes by meaning, for the removal's preview.
const removalDraft = `{"name":"Ledgers","criteria":[` + plainF + `],"effect":"remove","removal":{"parts":[],"shapes":["phone_number"],"topics":["bird watching"]},"scope":{"to":"all"},"on":true}`

// gateRoutes is a case for every pattern the composed image registers, on
// the app's host (its own and every inner mux's), the api host and the
// mcp host. A pattern without one fails T116.
func gateRoutes() map[string]gateCase {
	hold := `{"name":"Hold","criteria":[` + aboutF + `],"effect":"hold","scope":{"to":"all"},"on":true}`
	return map[string]gateCase{
		// Every host's fallback and the operator's tools on the api host:
		// they read no mail (TestTheMailboxRoutesCannotReadMailOrDisconnect).
		"app /":                                  anon("GET", "/"),
		"api /":                                  issuer("GET", "https://api.permaily.test/"),
		"mcp /":                                  issuer("GET", "https://mcp.permaily.test/"),
		"api /v1/admin/accounts":                 admin("GET", "https://api.permaily.test/v1/admin/accounts"),
		"api /v1/admin/accounts/":                admin("GET", "https://api.permaily.test/v1/admin/accounts/acc_x/mailboxes"),
		"api /v1/admin/invitations":              admin("GET", "https://api.permaily.test/v1/admin/invitations"),
		"api /v1/admin/invitations/":             admin("GET", "https://api.permaily.test/v1/admin/invitations/x"),
		"api /v1/admin/mailboxes":                admin("GET", "https://api.permaily.test/v1/admin/mailboxes?address=x@inbox.permaily.test"),
		"api /v1/admin/mailboxes/":               admin("GET", "https://api.permaily.test/v1/admin/mailboxes/{gmail}"),
		"api /v1/admin/model-key":                admin("GET", "https://api.permaily.test/v1/admin/model-key"),
		"api /v1/admin/providers":                admin("GET", "https://api.permaily.test/v1/admin/providers"),
		"api /v1/admin/providers/":               admin("GET", "https://api.permaily.test/v1/admin/providers/google"),
		"api /v1/admin/providers/google-mail":    admin("GET", "https://api.permaily.test/v1/admin/providers/google-mail"),
		"api /v1/admin/providers/microsoft-mail": admin("GET", "https://api.permaily.test/v1/admin/providers/microsoft-mail"),
		// The issuer and the resources' metadata, and the API for apps
		// over the provider mailboxes and their messages.
		"api /.well-known/oauth-authorization-server":   issuer("GET", "https://api.permaily.test/.well-known/oauth-authorization-server"),
		"mcp /.well-known/oauth-protected-resource":     issuer("GET", "https://mcp.permaily.test/.well-known/oauth-protected-resource"),
		"mcp /.well-known/oauth-protected-resource/mcp": issuer("GET", "https://mcp.permaily.test/.well-known/oauth-protected-resource/mcp"),
		"api /.well-known/oauth-protected-resource/v1":  issuer("GET", "https://api.permaily.test/.well-known/oauth-protected-resource/v1"),
		"api /.well-known/permaily-webhook-keys":        issuer("GET", "https://api.permaily.test/.well-known/permaily-webhook-keys"),
		"api /oauth/":                                   issuer("POST", "https://api.permaily.test/oauth/revoke"),
		"app /oauth/authorize":                          anon("GET", "/oauth/authorize"),
		"api /v1/connection":                            vendor("GET", "/connection", ""),
		"api /v1/messages/":                             vendor("POST", "/messages/search", `{"formula":`+plainF+`}`),
		"mcp /mcp":                                      {who: "mcp"},
		"app /dev/outbox":                               anon("GET", "/dev/outbox"),
		"app /dev/terms":                                anon("GET", "/dev/terms"),
		"app /api/":                                     anon("GET", "/api/v1/nothing"),
		"app /api/v1/admin/":                            person("GET", "/api/v1/admin/accounts", ""),
		"app /api/v1/account/rules-notice":              person("POST", "/api/v1/account/rules-notice", `{"version":"`+domain.RulesNoticeVersion+`"}`),
		"app POST /api/v1/account/rules-notice":         person("POST", "/api/v1/account/rules-notice", `{"version":"`+domain.RulesNoticeVersion+`"}`),
		// The person's connections, and the consent screen's preview over
		// a provider mailbox.
		"app /api/v1/connections":                                   person("GET", "/api/v1/connections", ""),
		"app /api/v1/connections/":                                  person("GET", "/api/v1/connections/x/y", ""),
		"app /api/v1/connections/{id}":                              person("PUT", "/api/v1/connections/con_x", ""),
		"app /api/v1/connections/{id}/devices/{device}/revoke":      person("GET", "/api/v1/connections/con_x/devices/dev_x/revoke", ""),
		"app /api/v1/connections/{id}/renew":                        person("GET", "/api/v1/connections/con_x/renew", ""),
		"app /api/v1/connections/{id}/revoke":                       person("GET", "/api/v1/connections/con_x/revoke", ""),
		"app /api/v1/connections/{id}/webhook/off":                  person("GET", "/api/v1/connections/con_x/webhook/off", ""),
		"app GET /api/v1/connections":                               person("GET", "/api/v1/connections", ""),
		"app GET /api/v1/connections/{id}":                          person("GET", "/api/v1/connections/con_x", ""),
		"app POST /api/v1/connections/{id}/devices/{device}/revoke": person("POST", "/api/v1/connections/con_x/devices/dev_x/revoke", "{}"),
		"app POST /api/v1/connections/{id}/renew":                   person("POST", "/api/v1/connections/con_x/renew", "{}"),
		"app POST /api/v1/connections/{id}/revoke":                  person("POST", "/api/v1/connections/con_x/revoke", "{}"),
		"app POST /api/v1/connections/{id}/webhook/off":             person("POST", "/api/v1/connections/con_x/webhook/off", `{"version":1}`),
		"app /api/v1/oauth/":                                        person("GET", "/api/v1/oauth/x", ""),
		"app /api/v1/oauth/requests":                                person("GET", "/api/v1/oauth/requests", ""),
		"app /api/v1/oauth/requests/{id}/decision":                  person("GET", "/api/v1/oauth/requests/x/decision", ""),
		"app /api/v1/oauth/requests/{id}/matches":                   person("GET", "/api/v1/oauth/requests/x/matches", ""),
		"app POST /api/v1/oauth/requests":                           person("POST", "/api/v1/oauth/requests", `{"query":""}`),
		"app POST /api/v1/oauth/requests/{id}/decision":             person("POST", "/api/v1/oauth/requests/req_x/decision", `{"allow":false}`),
		"app POST /api/v1/oauth/requests/{id}/matches":              person("POST", "/api/v1/oauth/requests/req_x/matches", `{"draft":{"mailboxes":["{gmail}"],"since":{"at":"2020-01-01T00:00:00Z"}},"mailbox":"{gmail}"}`),
		// The person's mailboxes and their mail: their own reads show
		// them their own copy; everything that may ask the model is closed.
		"app /api/v1/mailboxes":                                                 own("GET", "/api/v1/mailboxes"),
		"app /api/v1/mailboxes/":                                                own("GET", "/api/v1/mailboxes/{gmail}"),
		"app /api/v1/mailboxes/connect/callback":                                person("POST", "/api/v1/mailboxes/connect/callback", ""),
		"app /api/v1/mailboxes/connect/imap":                                    person("GET", "/api/v1/mailboxes/connect/imap", ""),
		"app /api/v1/mailboxes/connect/start":                                   person("GET", "/api/v1/mailboxes/connect/start", ""),
		"app /api/v1/mailboxes/{id}":                                            person("PUT", "/api/v1/mailboxes/{gmail}", ""),
		"app /api/v1/mailboxes/{id}/matches":                                    person("GET", "/api/v1/mailboxes/{gmail}/matches", ""),
		"app /api/v1/mailboxes/{id}/messages":                                   person("PUT", "/api/v1/mailboxes/{gmail}/messages?q=ledger", ""),
		"app /api/v1/mailboxes/{id}/messages/{message}":                         person("PUT", "/api/v1/mailboxes/{gmail}/messages/{gmailMsg}", ""),
		"app /api/v1/mailboxes/{id}/messages/{message}/attachments/{index}":     person("PUT", "/api/v1/mailboxes/{gmail}/messages/{gmailMsg}/attachments/0", ""),
		"app /api/v1/mailboxes/{id}/messages/{message}/raw":                     person("PUT", "/api/v1/mailboxes/{gmail}/messages/{gmailMsg}/raw", ""),
		"app /api/v1/mailboxes/{id}/reconnect/imap":                             person("GET", "/api/v1/mailboxes/{imap}/reconnect/imap", ""),
		"app DELETE /api/v1/mailboxes/providers":                                person("DELETE", "/api/v1/mailboxes/providers", ""),
		"app PATCH /api/v1/mailboxes/providers":                                 person("PATCH", "/api/v1/mailboxes/providers", "{}"),
		"app POST /api/v1/mailboxes/providers":                                  person("POST", "/api/v1/mailboxes/providers", "{}"),
		"app PUT /api/v1/mailboxes/providers":                                   person("PUT", "/api/v1/mailboxes/providers", "{}"),
		"app GET /api/v1/mailboxes/providers":                                   person("GET", "/api/v1/mailboxes/providers", ""),
		"app DELETE /api/v1/mailboxes/{id}":                                     person("DELETE", "/api/v1/mailboxes/mbx_aaaaaaaaaaaaaaaaaaaaaaaaaa", ""),
		"app DELETE /api/v1/mailboxes/{id}/messages/{message}":                  person("DELETE", "/api/v1/mailboxes/{imap}/messages/00000000000000000000000000000000", ""),
		"app GET /api/v1/mailboxes":                                             own("GET", "/api/v1/mailboxes"),
		"app GET /api/v1/mailboxes/connect/callback":                            person("GET", "/api/v1/mailboxes/connect/callback?state="+strings.Repeat("a", 43)+"&code=c", ""),
		"app GET /api/v1/mailboxes/{id}":                                        own("GET", "/api/v1/mailboxes/{gmail}"),
		"app GET /api/v1/mailboxes/{id}/messages":                               own("GET", "/api/v1/mailboxes/{gmail}/messages?q=ledger"),
		"app GET /api/v1/mailboxes/{id}/messages/{message}":                     own("GET", "/api/v1/mailboxes/{gmail}/messages/{gmailMsg}"),
		"app GET /api/v1/mailboxes/{id}/messages/{message}/attachments/{index}": own("GET", "/api/v1/mailboxes/{gmail}/messages/{gmailMsg}/attachments/0"),
		"app GET /api/v1/mailboxes/{id}/messages/{message}/html":                own("GET", "/api/v1/mailboxes/{gmail}/messages/{gmailMsg}/html"),
		"app GET /api/v1/mailboxes/{id}/messages/{message}/links/{link}":        own("GET", "/api/v1/mailboxes/{gmail}/messages/{gmailMsg}/links/0.Mhw80zyWKGnmqy03"),
		"app GET /api/v1/mailboxes/{id}/messages/{message}/raw":                 own("GET", "/api/v1/mailboxes/{gmail}/messages/{gmailMsg}/raw"),
		"app PATCH /api/v1/mailboxes/{id}":                                      own("PATCH", "/api/v1/mailboxes/{gmail}"),
		"app POST /api/v1/mailboxes":                                            person("POST", "/api/v1/mailboxes", `{"label":"Another"}`),
		"app POST /api/v1/mailboxes/connect/imap":                               person("POST", "/api/v1/mailboxes/connect/imap", `{"host":"fastmail","username":"x@fastmail.com","app_password":"p","history_days":30,"label":"X"}`),
		"app POST /api/v1/mailboxes/connect/start":                              person("POST", "/api/v1/mailboxes/connect/start", `{"provider":"gmail","mailbox":"{gmail}"}`),
		"app POST /api/v1/mailboxes/{id}/matches":                               person("POST", "/api/v1/mailboxes/{gmail}/matches", `{"formula":`+aboutF+`,"ask_model":true}`),
		"app POST /api/v1/mailboxes/{id}/messages/delete":                       person("POST", "/api/v1/mailboxes/{imap}/messages/delete", `{"messages":["00000000000000000000000000000000"]}`),
		"app POST /api/v1/mailboxes/{id}/reconnect/imap":                        person("POST", "/api/v1/mailboxes/{imap}/reconnect/imap", `{"app_password":"p"}`),
		// Formulas, receipts, rules and their previews over the provider
		// mailbox.
		"app /api/v1/queries":                person("GET", "/api/v1/queries", ""),
		"app /api/v1/queries/":               person("GET", "/api/v1/queries/x", ""),
		"app /api/v1/queries/check":          person("GET", "/api/v1/queries/check", ""),
		"app POST /api/v1/queries/check":     person("POST", "/api/v1/queries/check", `{"formula":`+aboutF+`}`),
		"app /api/v1/receipts":               person("GET", "/api/v1/receipts", ""),
		"app /api/v1/receipts/":              person("GET", "/api/v1/receipts/x", ""),
		"app /api/v1/receipts/export":        person("PUT", "/api/v1/receipts/export", ""),
		"app GET /api/v1/receipts":           person("GET", "/api/v1/receipts", ""),
		"app GET /api/v1/receipts/export":    person("GET", "/api/v1/receipts/export", ""),
		"app /api/v1/rules":                  person("GET", "/api/v1/rules", ""),
		"app /api/v1/rules/":                 person("GET", "/api/v1/rules/x/y", ""),
		"app /api/v1/rules/{id}":             person("POST", "/api/v1/rules/preview", `{"draft":`+hold+`,"mailbox":"{gmail}","ask_model":true}`),
		"app /api/v1/rules/{id}/delete":      person("GET", "/api/v1/rules/r_x/delete", ""),
		"app GET /api/v1/rules":              person("GET", "/api/v1/rules", ""),
		"app POST /api/v1/rules":             person("POST", "/api/v1/rules", "{}"),
		"app POST /api/v1/rules/{id}/delete": person("POST", "/api/v1/rules/r_x/delete", "{}"),
		// The leaf routes of the inner muxes (the operator's and the admin panel's, the issuer's, the API for apps), and the paths every host answers. An operator's change is asked without its token, so nothing changes; everything else as the operator, an admin who is not one (Bea), the issuer or the app.
		"api /oauth/par":                                      issuer("POST", "https://api.permaily.test/oauth/par"),
		"api /oauth/revoke":                                   issuer("POST", "https://api.permaily.test/oauth/revoke"),
		"api /oauth/token":                                    issuer("POST", "https://api.permaily.test/oauth/token"),
		"api /v1/admin/accounts/{id}":                         admin("PUT", "https://api.permaily.test/v1/admin/accounts/acc_aaaaaaaaaaaaaaaaaaaaaaaaaa"),
		"api /v1/admin/accounts/{id}/block":                   admin("GET", "https://api.permaily.test/v1/admin/accounts/acc_aaaaaaaaaaaaaaaaaaaaaaaaaa/block"),
		"api /v1/admin/accounts/{id}/delete":                  admin("GET", "https://api.permaily.test/v1/admin/accounts/acc_aaaaaaaaaaaaaaaaaaaaaaaaaa/delete"),
		"api /v1/admin/accounts/{id}/delete/cancel":           admin("GET", "https://api.permaily.test/v1/admin/accounts/acc_aaaaaaaaaaaaaaaaaaaaaaaaaa/delete/cancel"),
		"api /v1/admin/accounts/{id}/mailboxes":               admin("PUT", "https://api.permaily.test/v1/admin/accounts/acc_aaaaaaaaaaaaaaaaaaaaaaaaaa/mailboxes"),
		"api /v1/admin/accounts/{id}/sessions/close":          admin("GET", "https://api.permaily.test/v1/admin/accounts/acc_aaaaaaaaaaaaaaaaaaaaaaaaaa/sessions/close"),
		"api /v1/admin/accounts/{id}/unblock":                 admin("GET", "https://api.permaily.test/v1/admin/accounts/acc_aaaaaaaaaaaaaaaaaaaaaaaaaa/unblock"),
		"api /v1/admin/invitations/{id}":                      admin("GET", "https://api.permaily.test/v1/admin/invitations/inv_x"),
		"api /v1/admin/mailboxes/{id}/pause":                  admin("GET", "https://api.permaily.test/v1/admin/mailboxes/{gmail}/pause"),
		"api /v1/admin/mailboxes/{id}/resume":                 admin("GET", "https://api.permaily.test/v1/admin/mailboxes/{gmail}/resume"),
		"api /v1/admin/providers/{provider}":                  admin("GET", "https://api.permaily.test/v1/admin/providers/google"),
		"api /v1/messages/search":                             vendor("POST", "/messages/search", `{"formula":`+plainF+`}`),
		"api /v1/messages/{id}":                               vendor("GET", "/messages/{gmail}.{gmailMsg}", ""),
		"api /v1/messages/{id}/attachments/{index}":           vendor("GET", "/messages/{imap}.{imapMsg}/attachments/0", ""),
		"api DELETE /v1/admin/invitations/{id}":               operatorUnsigned("DELETE", "https://api.permaily.test/v1/admin/invitations/inv_x"),
		"api DELETE /v1/admin/model-key":                      operatorUnsigned("DELETE", "https://api.permaily.test/v1/admin/model-key"),
		"api DELETE /v1/admin/providers/google-mail":          operatorUnsigned("DELETE", "https://api.permaily.test/v1/admin/providers/google-mail"),
		"api DELETE /v1/admin/providers/microsoft-mail":       operatorUnsigned("DELETE", "https://api.permaily.test/v1/admin/providers/microsoft-mail"),
		"api DELETE /v1/admin/providers/{provider}":           operatorUnsigned("DELETE", "https://api.permaily.test/v1/admin/providers/google"),
		"api GET /v1/admin/accounts":                          admin("GET", "https://api.permaily.test/v1/admin/accounts"),
		"api GET /v1/admin/accounts/{id}":                     admin("GET", "https://api.permaily.test/v1/admin/accounts/acc_aaaaaaaaaaaaaaaaaaaaaaaaaa"),
		"api GET /v1/admin/accounts/{id}/mailboxes":           admin("GET", "https://api.permaily.test/v1/admin/accounts/acc_aaaaaaaaaaaaaaaaaaaaaaaaaa/mailboxes"),
		"api GET /v1/admin/invitations":                       admin("GET", "https://api.permaily.test/v1/admin/invitations"),
		"api GET /v1/admin/mailboxes":                         admin("GET", "https://api.permaily.test/v1/admin/mailboxes"),
		"api GET /v1/admin/model-key":                         admin("GET", "https://api.permaily.test/v1/admin/model-key"),
		"api GET /v1/admin/providers":                         admin("GET", "https://api.permaily.test/v1/admin/providers"),
		"api GET /v1/admin/providers/google-mail":             admin("GET", "https://api.permaily.test/v1/admin/providers/google-mail"),
		"api GET /v1/admin/providers/microsoft-mail":          admin("GET", "https://api.permaily.test/v1/admin/providers/microsoft-mail"),
		"api POST /v1/admin/accounts/{id}/block":              operatorUnsigned("POST", "https://api.permaily.test/v1/admin/accounts/acc_aaaaaaaaaaaaaaaaaaaaaaaaaa/block"),
		"api POST /v1/admin/accounts/{id}/delete":             operatorUnsigned("POST", "https://api.permaily.test/v1/admin/accounts/acc_aaaaaaaaaaaaaaaaaaaaaaaaaa/delete"),
		"api POST /v1/admin/accounts/{id}/delete/cancel":      operatorUnsigned("POST", "https://api.permaily.test/v1/admin/accounts/acc_aaaaaaaaaaaaaaaaaaaaaaaaaa/delete/cancel"),
		"api POST /v1/admin/accounts/{id}/sessions/close":     operatorUnsigned("POST", "https://api.permaily.test/v1/admin/accounts/acc_aaaaaaaaaaaaaaaaaaaaaaaaaa/sessions/close"),
		"api POST /v1/admin/accounts/{id}/unblock":            operatorUnsigned("POST", "https://api.permaily.test/v1/admin/accounts/acc_aaaaaaaaaaaaaaaaaaaaaaaaaa/unblock"),
		"api POST /v1/admin/invitations":                      operatorUnsigned("POST", "https://api.permaily.test/v1/admin/invitations"),
		"api POST /v1/admin/mailboxes/{id}/pause":             operatorUnsigned("POST", "https://api.permaily.test/v1/admin/mailboxes/{gmail}/pause"),
		"api POST /v1/admin/mailboxes/{id}/resume":            operatorUnsigned("POST", "https://api.permaily.test/v1/admin/mailboxes/{gmail}/resume"),
		"api PUT /v1/admin/model-key":                         operatorUnsigned("PUT", "https://api.permaily.test/v1/admin/model-key"),
		"api PUT /v1/admin/providers/google-mail":             operatorUnsigned("PUT", "https://api.permaily.test/v1/admin/providers/google-mail"),
		"api PUT /v1/admin/providers/microsoft-mail":          operatorUnsigned("PUT", "https://api.permaily.test/v1/admin/providers/microsoft-mail"),
		"api PUT /v1/admin/providers/{provider}":              operatorUnsigned("PUT", "https://api.permaily.test/v1/admin/providers/google"),
		"app /api/v1/admin/accounts":                          person("PUT", "/api/v1/admin/accounts", "{}"),
		"app /api/v1/admin/accounts/{id}":                     person("PUT", "/api/v1/admin/accounts/acc_aaaaaaaaaaaaaaaaaaaaaaaaaa", "{}"),
		"app /api/v1/admin/accounts/{id}/block":               person("GET", "/api/v1/admin/accounts/acc_aaaaaaaaaaaaaaaaaaaaaaaaaa/block", "{}"),
		"app /api/v1/admin/accounts/{id}/delete":              person("GET", "/api/v1/admin/accounts/acc_aaaaaaaaaaaaaaaaaaaaaaaaaa/delete", "{}"),
		"app /api/v1/admin/accounts/{id}/delete/cancel":       person("GET", "/api/v1/admin/accounts/acc_aaaaaaaaaaaaaaaaaaaaaaaaaa/delete/cancel", "{}"),
		"app /api/v1/admin/accounts/{id}/mailboxes":           person("PUT", "/api/v1/admin/accounts/acc_aaaaaaaaaaaaaaaaaaaaaaaaaa/mailboxes", "{}"),
		"app /api/v1/admin/accounts/{id}/sessions/close":      person("GET", "/api/v1/admin/accounts/acc_aaaaaaaaaaaaaaaaaaaaaaaaaa/sessions/close", "{}"),
		"app /api/v1/admin/accounts/{id}/unblock":             person("GET", "/api/v1/admin/accounts/acc_aaaaaaaaaaaaaaaaaaaaaaaaaa/unblock", "{}"),
		"app /api/v1/admin/admins":                            person("PUT", "/api/v1/admin/admins", "{}"),
		"app /api/v1/admin/admins/{id}":                       person("GET", "/api/v1/admin/admins/acc_aaaaaaaaaaaaaaaaaaaaaaaaaa", "{}"),
		"app /api/v1/admin/invitations":                       person("PUT", "/api/v1/admin/invitations", "{}"),
		"app /api/v1/admin/invitations/{id}":                  person("GET", "/api/v1/admin/invitations/inv_x", "{}"),
		"app /api/v1/admin/log":                               person("PUT", "/api/v1/admin/log", "{}"),
		"app /api/v1/admin/mailboxes":                         person("PUT", "/api/v1/admin/mailboxes", "{}"),
		"app /api/v1/admin/mailboxes/{id}/pause":              person("GET", "/api/v1/admin/mailboxes/{gmail}/pause", "{}"),
		"app /api/v1/admin/mailboxes/{id}/resume":             person("GET", "/api/v1/admin/mailboxes/{gmail}/resume", "{}"),
		"app /api/v1/admin/providers":                         person("PUT", "/api/v1/admin/providers", "{}"),
		"app /api/v1/admin/providers/{provider}":              person("GET", "/api/v1/admin/providers/google", "{}"),
		"app /api/v1/admin/stats":                             person("PUT", "/api/v1/admin/stats", "{}"),
		"app DELETE /api/v1/admin/admins/{id}":                person("DELETE", "/api/v1/admin/admins/acc_aaaaaaaaaaaaaaaaaaaaaaaaaa", "{}"),
		"app DELETE /api/v1/admin/invitations/{id}":           person("DELETE", "/api/v1/admin/invitations/inv_x", "{}"),
		"app DELETE /api/v1/admin/providers/{provider}":       person("DELETE", "/api/v1/admin/providers/google", "{}"),
		"app GET /api/v1/admin/accounts":                      person("GET", "/api/v1/admin/accounts", "{}"),
		"app GET /api/v1/admin/accounts/{id}":                 person("GET", "/api/v1/admin/accounts/acc_aaaaaaaaaaaaaaaaaaaaaaaaaa", "{}"),
		"app GET /api/v1/admin/accounts/{id}/mailboxes":       person("GET", "/api/v1/admin/accounts/acc_aaaaaaaaaaaaaaaaaaaaaaaaaa/mailboxes", "{}"),
		"app GET /api/v1/admin/admins":                        person("GET", "/api/v1/admin/admins", "{}"),
		"app GET /api/v1/admin/invitations":                   person("GET", "/api/v1/admin/invitations", "{}"),
		"app GET /api/v1/admin/log":                           person("GET", "/api/v1/admin/log", "{}"),
		"app GET /api/v1/admin/mailboxes":                     person("GET", "/api/v1/admin/mailboxes", "{}"),
		"app GET /api/v1/admin/providers":                     person("GET", "/api/v1/admin/providers", "{}"),
		"app GET /api/v1/admin/stats":                         person("GET", "/api/v1/admin/stats", "{}"),
		"app POST /api/v1/admin/accounts/{id}/block":          person("POST", "/api/v1/admin/accounts/acc_aaaaaaaaaaaaaaaaaaaaaaaaaa/block", "{}"),
		"app POST /api/v1/admin/accounts/{id}/delete":         person("POST", "/api/v1/admin/accounts/acc_aaaaaaaaaaaaaaaaaaaaaaaaaa/delete", "{}"),
		"app POST /api/v1/admin/accounts/{id}/delete/cancel":  person("POST", "/api/v1/admin/accounts/acc_aaaaaaaaaaaaaaaaaaaaaaaaaa/delete/cancel", "{}"),
		"app POST /api/v1/admin/accounts/{id}/sessions/close": person("POST", "/api/v1/admin/accounts/acc_aaaaaaaaaaaaaaaaaaaaaaaaaa/sessions/close", "{}"),
		"app POST /api/v1/admin/accounts/{id}/unblock":        person("POST", "/api/v1/admin/accounts/acc_aaaaaaaaaaaaaaaaaaaaaaaaaa/unblock", "{}"),
		"app POST /api/v1/admin/invitations":                  person("POST", "/api/v1/admin/invitations", "{}"),
		"app POST /api/v1/admin/mailboxes/{id}/pause":         person("POST", "/api/v1/admin/mailboxes/{gmail}/pause", "{}"),
		"app POST /api/v1/admin/mailboxes/{id}/resume":        person("POST", "/api/v1/admin/mailboxes/{gmail}/resume", "{}"),
		"app PUT /api/v1/admin/admins/{id}":                   person("PUT", "/api/v1/admin/admins/acc_aaaaaaaaaaaaaaaaaaaaaaaaaa", "{}"),
		"app PUT /api/v1/admin/providers/{provider}":          person("PUT", "/api/v1/admin/providers/google", "{}"),
		"common /attestation":                                 anon("GET", "/attestation?nonce=0000000000000000000000000000000000000000000000000000000000000000"),
		"common /status":                                      anon("GET", "/status"),
		"common /version":                                     anon("GET", "/version"),
		// The account, signing in and the person's devices: nothing of a
		// mailbox, asked by someone signed out so nothing changes.
		"app DELETE /api/v1/passkeys/{id}":              anon("DELETE", "/api/v1/passkeys/x"),
		"app DELETE /api/v1/providers/{provider}":       anon("DELETE", "/api/v1/providers/google"),
		"app DELETE /api/v1/sessions/{id}":              anon("DELETE", "/api/v1/sessions/x"),
		"app GET /api/v1/auth/confirm":                  anon("GET", "/api/v1/auth/confirm"),
		"app GET /api/v1/auth/provider/callback":        anon("GET", "/api/v1/auth/provider/callback"),
		"app GET /api/v1/auth/provider/pending":         anon("GET", "/api/v1/auth/provider/pending"),
		"app GET /api/v1/auth/providers":                anon("GET", "/api/v1/auth/providers"),
		"app GET /api/v1/me":                            person("GET", "/api/v1/me", ""),
		"app GET /api/v1/passkeys":                      anon("GET", "/api/v1/passkeys"),
		"app GET /api/v1/providers":                     anon("GET", "/api/v1/providers"),
		"app GET /api/v1/sessions":                      anon("GET", "/api/v1/sessions"),
		"app PATCH /api/v1/account":                     anon("PATCH", "/api/v1/account"),
		"app PATCH /api/v1/passkeys/{id}":               anon("PATCH", "/api/v1/passkeys/x"),
		"app POST /api/v1/account/address/finish":       anon("POST", "/api/v1/account/address/finish"),
		"app POST /api/v1/account/address/start":        anon("POST", "/api/v1/account/address/start"),
		"app POST /api/v1/account/delete":               anon("POST", "/api/v1/account/delete"),
		"app POST /api/v1/account/delete/cancel":        anon("POST", "/api/v1/account/delete/cancel"),
		"app POST /api/v1/account/model-notice":         anon("POST", "/api/v1/account/model-notice"),
		"app POST /api/v1/account/passkey-only":         anon("POST", "/api/v1/account/passkey-only"),
		"app POST /api/v1/account/recovery-codes":       anon("POST", "/api/v1/account/recovery-codes"),
		"app POST /api/v1/account/terms":                anon("POST", "/api/v1/account/terms"),
		"app POST /api/v1/auth/confirm/email/finish":    anon("POST", "/api/v1/auth/confirm/email/finish"),
		"app POST /api/v1/auth/confirm/email/start":     anon("POST", "/api/v1/auth/confirm/email/start"),
		"app POST /api/v1/auth/confirm/passkey/finish":  anon("POST", "/api/v1/auth/confirm/passkey/finish"),
		"app POST /api/v1/auth/confirm/passkey/start":   anon("POST", "/api/v1/auth/confirm/passkey/start"),
		"app POST /api/v1/auth/email/finish":            anon("POST", "/api/v1/auth/email/finish"),
		"app POST /api/v1/auth/email/look":              anon("POST", "/api/v1/auth/email/look"),
		"app POST /api/v1/auth/email/start":             anon("POST", "/api/v1/auth/email/start"),
		"app POST /api/v1/auth/passkey/finish":          anon("POST", "/api/v1/auth/passkey/finish"),
		"app POST /api/v1/auth/passkey/start":           anon("POST", "/api/v1/auth/passkey/start"),
		"app POST /api/v1/auth/provider/confirm/finish": anon("POST", "/api/v1/auth/provider/confirm/finish"),
		"app POST /api/v1/auth/provider/confirm/start":  anon("POST", "/api/v1/auth/provider/confirm/start"),
		"app POST /api/v1/auth/provider/start":          anon("POST", "/api/v1/auth/provider/start"),
		"app POST /api/v1/auth/recovery":                anon("POST", "/api/v1/auth/recovery"),
		"app POST /api/v1/auth/sign-out":                anon("POST", "/api/v1/auth/sign-out"),
		"app POST /api/v1/passkeys/finish":              anon("POST", "/api/v1/passkeys/finish"),
		"app POST /api/v1/passkeys/start":               anon("POST", "/api/v1/passkeys/start"),
		"app POST /api/v1/providers/start":              anon("POST", "/api/v1/providers/start"),
	}
}

// ask asks one case of the gate: the answer, whatever its status.
// target is the address c asks.
func (w *gateWorld) target(c gateCase) *url.URL {
	raw := w.expand(c.path)
	switch {
	case c.who == "mcp":
		raw = w.mcp
	case c.who == "vendor":
		raw = w.api + raw
	case !strings.HasPrefix(raw, "https://"):
		raw = "https://app.permaily.test" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		w.t.Fatal(err)
	}
	return u
}

func (c gateCase) methodOrPost() string {
	if c.method == "" {
		return http.MethodPost
	}
	return c.method
}

func (w *gateWorld) ask(c gateCase) mailAnswer {
	path := w.expand(c.path)
	switch c.who {
	case "person":
		return w.call(w.bea, c.method, path, w.expand(c.body))
	case "anon":
		return w.call(w.browser(), c.method, path, c.body)
	case "admin":
		return w.call(w.browser(), c.method, path, "")
	case "unsigned":
		return w.gateVendor(c.method, path, "", "application/json", "{}")
	case "issuer":
		return w.gateVendor(c.method, path, "", "application/x-www-form-urlencoded", "token=x")
	case "vendor":
		return w.gateVendor(c.method, w.api+path, w.app.AccessToken, "application/json", w.expand(c.body))
	}
	w.t.Fatalf("no way to ask as %q", c.who)
	return mailAnswer{}
}

// T116 (ADR 0042, E12), pull request 9's half: every route on the composed
// image's muxes and every MCP tool, over provider mailboxes in an image
// with their model and vendor uses closed, a model whose every request is
// recorded and a webhook egress that reaches nothing: nothing of the
// provider mail is asked of the model, given to a vendor or sent; the
// person's own reads show them their own copy. A route or a tool added
// without a case here fails it.
func TestT116EveryRouteAndToolWithBothUsesClosed(t *testing.T) {
	w := newGateWorld(t, providers.Uses{})
	routes := gateRoutes()
	// Every pattern of every mux the composition made, by the host it
	// serves ("app", "api", "mcp"; inner muxes too), and every common path.
	owner := map[string]*httpapi.AppMux{}
	for _, m := range w.muxes {
		for _, p := range m.Patterns() {
			if k := m.Label() + " " + p; owner[k] == nil {
				owner[k] = m
			}
		}
	}
	registered := map[string]bool{}
	for k := range owner {
		registered[k] = true
	}
	for _, path := range w.hosts.common {
		registered["common "+path] = true
	}
	if len(registered) < 150 || len(w.hosts.common) != 3 {
		t.Fatalf("%d routes, common %v", len(registered), w.hosts.common)
	}
	var missing, stale []string
	for k := range registered {
		if _, ok := routes[k]; !ok {
			missing = append(missing, k)
		}
	}
	for k := range routes {
		if !registered[k] {
			stale = append(stale, k)
		}
	}
	sort.Strings(missing)
	sort.Strings(stale)
	if len(missing) != 0 || len(stale) != 0 {
		t.Fatalf("routes with no case in T116 (add one, saying what it may do with a provider mailbox):\n%s\ncases of no route:\n%s",
			strings.Join(missing, "\n"), strings.Join(stale, "\n"))
	}
	keys := make([]string, 0, len(routes))
	for k := range routes {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		c := routes[k]
		// Each case is a request its own pattern answers, on its own mux.
		if m := owner[k]; m != nil {
			req := httptest.NewRequest(c.methodOrPost(), w.target(c).String(), nil)
			if _, got := m.Handler(req); got != strings.TrimPrefix(k, m.Label()+" ") {
				t.Errorf("%s: its case is answered by %q", k, got)
			}
		} else if path := strings.TrimPrefix(k, "common "); w.target(c).Path != path {
			t.Errorf("%s: its case asks %s", k, w.target(c).Path)
		}
		if c.who == "mcp" {
			continue // the tools, below
		}
		a := w.ask(c)
		if a.code >= 500 && a.code != 503 {
			t.Errorf("%s: %d %s", k, a.code, a.body)
		}
		if !c.own && leaked(a.body) {
			t.Errorf("%s: answered the provider mail: %s", k, a.body)
		}
	}
	if a := w.ask(person("POST", "/api/v1/rules/preview", `{"draft":`+removalDraft+`,"mailbox":"{gmail}","message":"{gmailMsg}","ask_model":true}`)); !strings.Contains(a.body, `"source_closed"`) {
		t.Errorf("the removal's preview asking the model: %d %s", a.code, a.body)
	}
	// The model's routes over the provider mailbox are closed by the
	// image's uses (source_closed), and the person's own read still shows
	// their copy.
	if a := w.ask(routes["app POST /api/v1/mailboxes/{id}/matches"]); !strings.Contains(a.body, `"source_closed"`) {
		t.Errorf("the matches route asking the model: %d %s", a.code, a.body)
	}
	if a := w.ask(routes["app /api/v1/rules/{id}"]); !strings.Contains(a.body, `"source_closed"`) {
		t.Errorf("the rules' preview asking the model: %d %s", a.code, a.body)
	}
	if a := w.ask(routes["app GET /api/v1/mailboxes/{id}/messages/{message}"]); a.code != 200 || !leaked(a.body) {
		t.Errorf("the person's own read: %d", a.code)
	}

	// The API for apps over every provider message: never found.
	for _, msg := range []string{w.gmail + "." + w.gmailMsg, w.imap + "." + w.imapMsg} {
		for _, path := range []string{"/messages/" + msg, "/messages/" + msg + "/attachments/0"} {
			if a := w.gateVendor("GET", w.api+path, w.app.AccessToken, "", ""); a.code != 404 || leaked(a.body) {
				t.Errorf("%s: %d %s", path, a.code, a.body)
			}
		}
	}
	search := w.gateVendor("POST", w.api+"/messages/search", w.app.AccessToken, "application/json", `{}`)
	if search.code != 200 || leaked(search.body) || !strings.Contains(search.body, "penguin-5c1a") {
		t.Errorf("a search over the three mailboxes: %d %s", search.code, search.body)
	}

	// Every MCP tool, each with a case: a tool added without one fails.
	tools := map[string]string{
		mcpapi.ToolConnectionInfo: `{}`,
		mcpapi.ToolSearchMail:     `{}`,
		mcpapi.ToolReadMessage:    `{"id":"` + w.gmail + "." + w.gmailMsg + `"}`,
		mcpapi.ToolGetAttachment:  `{"id":"` + w.imap + "." + w.imapMsg + `","index":0}`,
	}
	list := w.gateVendor("POST", w.mcp, w.agent.AccessToken, "application/json", `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`)
	var listed struct {
		Result struct{ Tools []struct{ Name string } }
	}
	if list.code != 200 || json.Unmarshal([]byte(list.body), &listed) != nil || len(listed.Result.Tools) == 0 {
		t.Fatalf("tools/list: %d %s", list.code, list.body)
	}
	for _, tl := range listed.Result.Tools {
		args, ok := tools[tl.Name]
		if !ok {
			t.Errorf("the tool %s has no case in T116", tl.Name)
			continue
		}
		if a := w.mcpTool(tl.Name, args); a.code != 200 || leaked(a.body) {
			t.Errorf("%s: %d %s", tl.Name, a.code, a.body)
		}
	}
	if a := w.mcpTool(mcpapi.ToolSearchMail, `{}`); !strings.Contains(a.body, "penguin-5c1a") {
		t.Errorf("search_mail over the three mailboxes: %s", a.body)
	}

	// Nothing of the provider mail reached the model, a vendor, a webhook
	// or the provider egress; nothing of anyone reached the log (T46).
	if w.modelSaw() {
		t.Fatal("the model was asked about the provider mail")
	}
	for _, got := range w.vendor.asked() {
		if !strings.HasSuffix(got, "/client.json") {
			t.Errorf("a vendor was reached: %s", got)
		}
	}
	if w.dials.count() != 0 {
		t.Errorf("the provider egress was dialled %d times", w.dials.count())
	}
	out := w.logs.String()
	for _, secret := range []string{"osprey", "Osprey", "kestrel", "q7v3", "1//0", "110248495921238986420", "penguin", "bea@example.org", w.account, w.gmail, w.gmailMsg, w.imap,
		w.app.AccessToken, w.agent.AccessToken, w.app.RefreshToken, w.modelKey, "provider.example"} {
		if secret != "" && strings.Contains(out, secret) {
			t.Fatalf("the log holds %q", secret)
		}
	}
}

// T141 (ADR 0042, G7), pull request 9's composed half: the four
// combinations of the model and vendor bits for Gmail and IMAP, through
// the composed image's REST and MCP connection routes, the person's
// matches route asking the model, and the consent screen's preview, with
// the model's every request recorded. Vendors open and the model closed:
// the default rule needs the model for every message, so the provider
// mail is held and the model never asked; vendors closed: the mailboxes
// withheld, the person's own model routes working when the model is open;
// both open: the provider mail reaches the vendor after the model was
// asked; both closed: T116's outcome.
func TestT141TheFourCombinationsComposed(t *testing.T) {
	for _, uses := range []providers.Uses{{}, {Model: true}, {Vendors: true}, {Model: true, Vendors: true}} {
		t.Run(fmt.Sprintf("model %t vendors %t", uses.Model, uses.Vendors), func(t *testing.T) {
			w := newGateWorld(t, uses)
			// The model answers every topic of the default rule low, so a
			// message it is asked about is not held.
			for _, f := range rules.Default().Formulas {
				for _, g := range f.Formula.All {
					for _, c := range g.Any {
						if c.Op == contracts.OpAbout {
							w.modelTab.Set(query.Atom{Var: c.Var, Op: c.Op, Topic: c.Value}, 0.02)
						}
					}
				}
			}
			api := w.gateVendor("POST", w.api+"/messages/search", w.app.AccessToken, "application/json", `{}`)
			mcp := w.mcpTool(mcpapi.ToolSearchMail, `{}`)
			read := w.gateVendor("GET", w.api+"/messages/"+w.gmail+"."+w.gmailMsg, w.app.AccessToken, "", "")
			for name, a := range map[string]mailAnswer{"the API's search": api, "search_mail": mcp} {
				if a.code != 200 || !strings.Contains(a.body, "penguin-5c1a") {
					t.Fatalf("%s: %d %s", name, a.code, a.body)
				}
			}
			disclosed := uses.Vendors && uses.Model
			for name, a := range map[string]mailAnswer{"the API's search": api, "search_mail": mcp, "a read": read} {
				if leaked(a.body) != disclosed {
					t.Errorf("%s: disclosed %t, want %t: %s", name, leaked(a.body), disclosed, a.body)
				}
			}
			matches := w.call(w.bea, "POST", "/api/v1/mailboxes/"+w.gmail+"/matches", `{"formula":`+aboutF+`,"ask_model":true}`)
			if closed := strings.Contains(matches.body, `"source_closed"`); closed == uses.Model {
				t.Errorf("the person's matches asking the model: %d %s", matches.code, matches.body)
			}
			if w.modelSaw() != uses.Model {
				t.Errorf("the model was asked about the provider mail: %t, want %t", w.modelSaw(), uses.Model)
			}
			// The consent screen's preview of a provider mailbox shows
			// nothing of its mail when vendors are closed.
			q := url.Values{
				"response_type": {"code"}, "client_id": {e2eAppClient}, "redirect_uri": {e2eRedirect}, "state": {"st-preview"},
				"code_challenge": {base64.RawURLEncoding.EncodeToString(make([]byte, 32))}, "code_challenge_method": {"S256"},
				"resource": {w.api}, "scope": {"mail.sender mail.subject mail.body"},
			}
			body, _ := json.Marshal(contracts.AuthorizationStart{Query: q.Encode()})
			var started contracts.AuthorizationStarted
			w.decode(w.call(w.bea, "POST", "/api/v1/oauth/requests", string(body)), 200, &started)
			draft := contracts.ConsentDraft{Mailboxes: []string{w.gmail}, Since: contracts.MailSince{At: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)}}
			preview, _ := json.Marshal(contracts.ConsentPreview{Draft: draft, Mailbox: w.gmail})
			p := w.call(w.bea, "POST", "/api/v1/oauth/requests/"+started.Request.ID+"/matches", string(preview))
			if !uses.Vendors && leaked(p.body) {
				t.Errorf("the consent preview of a mailbox closed to vendors: %d %s", p.code, p.body)
			}
			for _, got := range w.vendor.asked() {
				if !strings.HasSuffix(got, "/client.json") {
					t.Errorf("a vendor was reached: %s", got)
				}
			}
		})
	}
}
