package graph

import (
	"net/url"
	"strings"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
)

// Graph's continuations (@odata.nextLink, @odata.deltaLink) are opaque URLs.
// Each is parsed and bound before it is returned to be stored or is followed
// (ADR 0042, "Continuations", G6, T140): the one origin with nothing between
// the scheme and the path (no userinfo, no port), /v1.0/me (the signed-in
// mailbox, never users/…), the same operation, a documented form of its
// path, the folder id, decoded, equal to the folder whose cursor or listing
// it is, and in its query only the parameters that operation allows. What
// passes is rebuilt from those typed parts in a canonical form, which is
// what is stored and what is sent; the opaque token is carried byte for
// byte.

// root is every continuation's prefix.
const root = "https://" + Host + "/v1.0/me/"

// deltaSelect is the $select the first delta request sends; a continuation
// may carry it again, and nothing else.
const deltaSelect = "id,receivedDateTime,parentFolderId"

// The delta path's two documented forms: mailFolders/{id}/messages/delta
// (the request's, and the links of the change-type example) and
// mailfolders('{id}')/messages/delta (the links of the first example), both
// on https://learn.microsoft.com/en-us/graph/delta-query-messages. The
// collection's name is accepted in the two spellings those pages show.
const (
	formPlain  = 1
	formQuoted = 2
)

const deltaTail = "/messages/delta"

// folderName is the documented collection's two spellings.
func folderName(seg string) bool { return seg == "mailFolders" || seg == "mailfolders" }

// deltaPath is the escaped delta path of folder in form.
func deltaPath(folder string, form int) string {
	if form == formQuoted {
		return "/v1.0/me/mailFolders('" + url.PathEscape(folder) + "')" + deltaTail
	}
	return "/v1.0/me/mailFolders/" + url.PathEscape(folder) + deltaTail
}

// bindDelta parses a delta continuation and binds it to folder: its
// canonical form, and the request that follows it. Anything else is
// ErrContinuationRefused.
func bindDelta(link, folder string) (string, request, error) {
	rest, ok := under(link)
	if !ok {
		return "", request{}, providers.ErrContinuationRefused
	}
	path, query, ok := strings.Cut(rest, "?")
	if !ok {
		return "", request{}, providers.ErrContinuationRefused
	}
	form, id, ok := deltaID(path)
	if !ok || id != folder || !segment(id, providers.MaxFolderBytes) {
		return "", request{}, providers.ErrContinuationRefused
	}
	params, ok := parseQuery(query)
	if !ok {
		return "", request{}, providers.ErrContinuationRefused
	}
	tok := ""
	for k, v := range params {
		switch k {
		case "$skiptoken", "$deltatoken":
			if tok != "" || !opaque(v) {
				return "", request{}, providers.ErrContinuationRefused
			}
			tok = k + "=" + v
		case "$select":
			if v != deltaSelect {
				return "", request{}, providers.ErrContinuationRefused
			}
		default:
			return "", request{}, providers.ErrContinuationRefused
		}
	}
	if tok == "" {
		return "", request{}, providers.ErrContinuationRefused
	}
	q := tok
	if _, ok := params["$select"]; ok {
		q += "&$select=" + deltaSelect
	}
	r := request{rawPath: deltaPath(folder, form), rawQuery: q, prefer: []string{preferPageSize, preferImmutable}, json: true}
	canonical := "https://" + Host + r.rawPath + "?" + r.rawQuery
	if (providers.Position{Link: canonical}).Check(contracts.MailboxOutlook) != nil {
		return "", request{}, providers.ErrContinuationRefused
	}
	return canonical, r, nil
}

// deltaID reads the folder id of a delta path (after /v1.0/me/), in either
// documented form: the segment percent-decoded, then, for the quoted form,
// its quotes removed.
func deltaID(path string) (int, string, bool) {
	body, ok := strings.CutSuffix(path, deltaTail)
	if !ok {
		return 0, "", false
	}
	seg, rest, found := strings.Cut(body, "/")
	if found {
		if !folderName(seg) || strings.Contains(rest, "/") {
			return 0, "", false
		}
		id, err := url.PathUnescape(rest)
		return formPlain, id, err == nil
	}
	i := strings.IndexByte(body, '(')
	if i < 0 || !folderName(body[:i]) || !strings.HasSuffix(body, ")") {
		return 0, "", false
	}
	inner, err := url.PathUnescape(body[i+1 : len(body)-1])
	if err != nil || len(inner) < 2 || inner[0] != '\'' || inner[len(inner)-1] != '\'' {
		return 0, "", false
	}
	return formQuoted, inner[1 : len(inner)-1], true
}

// The folder listings' requests: the root's and a folder's childFolders,
// with includeHiddenFolders=false and pages of folderTop.
const (
	folderTop    = "100"
	folderHidden = "false"
)

// folderList is the first request of a listing: the root's when parent is
// "", else parent's childFolders.
func folderList(parent string) request {
	p := "/v1.0/me/mailFolders"
	if parent != "" {
		p += "/" + url.PathEscape(parent) + "/childFolders"
	}
	return request{rawPath: p, rawQuery: "includeHiddenFolders=" + folderHidden + "&$top=" + folderTop, json: true}
}

// bindFolders parses a folder listing's @odata.nextLink and binds it to the
// listing it continues (the root's when parent is "", else parent's
// childFolders): the documented plain path in its documented spelling,
// which is the egress's, and as its query exactly one of
// $skip (a plain decimal of at most 9 digits) and $skiptoken, with $top and
// includeHiddenFolders only with the very value the request sent ($select is
// not sent, so never), each once, and nothing else (ADR 0042,
// "Continuations", as amended while building pull request 2). The answer is the request that
// follows it; anything else is ErrContinuationRefused.
func bindFolders(link, parent string) (request, error) {
	rest, ok := under(link)
	if !ok {
		return request{}, providers.ErrContinuationRefused
	}
	path, query, ok := strings.Cut(rest, "?")
	if !ok {
		return request{}, providers.ErrContinuationRefused
	}
	if parent == "" {
		if path != "mailFolders" {
			return request{}, providers.ErrContinuationRefused
		}
	} else {
		parts := strings.Split(path, "/")
		if len(parts) != 3 || parts[0] != "mailFolders" || parts[2] != "childFolders" {
			return request{}, providers.ErrContinuationRefused
		}
		if id, err := url.PathUnescape(parts[1]); err != nil || id != parent {
			return request{}, providers.ErrContinuationRefused
		}
	}
	params, ok := parseQuery(query)
	if !ok {
		return request{}, providers.ErrContinuationRefused
	}
	next := ""
	for k, v := range params {
		switch k {
		case "$skip":
			if next != "" || !decimal(v) {
				return request{}, providers.ErrContinuationRefused
			}
			next = "$skip=" + v
		case "$skiptoken":
			if next != "" || !opaque(v) {
				return request{}, providers.ErrContinuationRefused
			}
			next = "$skiptoken=" + v
		case "$top":
			if v != folderTop {
				return request{}, providers.ErrContinuationRefused
			}
		case "includeHiddenFolders":
			if v != folderHidden {
				return request{}, providers.ErrContinuationRefused
			}
		default:
			return request{}, providers.ErrContinuationRefused
		}
	}
	if next == "" {
		return request{}, providers.ErrContinuationRefused
	}
	r := folderList(parent)
	r.rawQuery += "&" + next
	if len(r.rawPath)+len(r.rawQuery) > providers.MaxLinkBytes {
		return request{}, providers.ErrContinuationRefused
	}
	return r, nil
}

// under is what follows root in link, when link is printable ASCII without
// a space or a fragment, at most MaxLinkBytes, and begins exactly with root:
// the scheme, the host with nothing before or after it, /v1.0/me/.
func under(link string) (string, bool) {
	if link == "" || len(link) > providers.MaxLinkBytes || strings.Contains(link, "#") {
		return "", false
	}
	for i := 0; i < len(link); i++ {
		if link[i] < 0x21 || link[i] > 0x7e {
			return "", false
		}
	}
	return strings.CutPrefix(link, root)
}

// parseQuery splits a continuation's query into its parameters, each key
// percent-decoded and each value kept as given: no key twice, none empty,
// every value's escapes well-formed.
func parseQuery(q string) (map[string]string, bool) {
	out := map[string]string{}
	if q == "" {
		return out, false
	}
	for _, part := range strings.Split(q, "&") {
		rawKey, v, ok := strings.Cut(part, "=")
		if !ok {
			return nil, false
		}
		k, err := url.QueryUnescape(rawKey)
		if err != nil || k == "" {
			return nil, false
		}
		if _, dup := out[k]; dup {
			return nil, false
		}
		if _, err := url.QueryUnescape(v); err != nil {
			return nil, false
		}
		if k == "$select" || k == "$top" || k == "$skip" || k == "includeHiddenFolders" {
			// Compared decoded: Graph may escape the commas of a $select.
			v, _ = url.QueryUnescape(v)
		}
		out[k] = v
	}
	return out, true
}

// decimal is a plain decimal of 1 to 9 digits ($skip, ADR 0042, "Changed
// while building pull request 2").
func decimal(v string) bool {
	if v == "" || len(v) > 9 {
		return false
	}
	for i := 0; i < len(v); i++ {
		if v[i] < '0' || v[i] > '9' {
			return false
		}
	}
	return true
}

// opaque is a state token's shape, as the egress lets a query value be:
// not empty, letters, digits, '-', '_', '.', '~', '=', ',' and well-formed
// percent-escapes.
func opaque(v string) bool {
	if v == "" {
		return false
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', strings.IndexByte("-_.~=,", c) >= 0:
		case c == '%' && i+2 < len(v) && hexDigit(v[i+1]) && hexDigit(v[i+2]):
			i += 2
		default:
			return false
		}
	}
	return true
}

func hexDigit(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}
