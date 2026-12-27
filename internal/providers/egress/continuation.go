package egress

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
)

// Listing is a Graph operation whose answers continue in an opaque link.
type Listing int

const (
	// FolderListing is `GET /v1.0/me/mailFolders`.
	FolderListing Listing = iota + 1
	// ChildFolderListing is `GET /v1.0/me/mailFolders/{id}/childFolders`.
	ChildFolderListing
	// MessagesDelta is a folder's messages' delta, in either documented
	// form: `/v1.0/me/mailFolders/{id}/messages/delta` or
	// `/v1.0/me/mailFolders('{id}')/messages/delta`.
	MessagesDelta
)

// Cursor is what a continuation must stay bound to: its operation, the
// folder whose cursor or listing it is (none for FolderListing), and the
// query parameters its first request sent, each empty if it sent none:
// `$select` for any operation, and for a folder listing `$top` and
// `includeHiddenFolders`, which Microsoft's documented paging repeats.
type Cursor struct {
	Listing              Listing
	Folder               string
	Select               string
	Top                  string
	IncludeHiddenFolders string
}

// ErrContinuation is a continuation that is not bound to its cursor: the
// folder or listing starts again from its beginning (ADR 0042, T140).
var ErrContinuation = errors.New("egress: a continuation that is not bound to its cursor")

const graphHost = "graph.microsoft.com"

// Continuation binds Graph's `@odata.nextLink` or `@odata.deltaLink` link to
// c before it is stored or followed (ADR 0042, "Egress", G6), and returns the
// URL to follow, rebuilt from its checked parts: https, Graph's host with no
// port, userinfo or fragment, `/v1.0/me` (never `users/…`), c's operation in
// one of its documented path forms, the folder id once percent-decoded (and
// for the `('…')` form unquoted) equal to c's folder (a delta's collection
// also in Microsoft's lowercase `mailfolders`, rebuilt as `mailFolders`),
// and as its query, each
// parameter once: a delta exactly one `$skiptoken` or `$deltatoken` and at
// most the `$select` c's request sent; a folder listing exactly one
// `$skiptoken` or `$skip` (a plain decimal of at most 9 digits) and at most
// the `$select`, `$top` and `includeHiddenFolders` c's request sent, each
// with the value it sent (amended while building pull request 2,
// 2026-12-24: Microsoft documents a folder listing's next page with `$top`
// and `$skip`). A link the policy would refuse is refused too, so
// nothing continues to Graph while Outlook is off. Anything else is
// ErrContinuation.
func (p *Policy) Continuation(link string, c Cursor) (*url.URL, error) {
	u, err := url.Parse(link)
	if err != nil || u.Scheme != "https" || u.Host != graphHost || u.User != nil || u.Opaque != "" || u.Fragment != "" || u.RawFragment != "" {
		return nil, ErrContinuation
	}
	path, ok := continuationPath(u.EscapedPath(), c)
	if !ok {
		return nil, ErrContinuation
	}
	query, ok := continuationQuery(u.RawQuery, c)
	if !ok {
		return nil, ErrContinuation
	}
	next, err := url.Parse("https://" + graphHost + path + "?" + query)
	if err != nil {
		return nil, ErrContinuation
	}
	dest := p.destination(graphHost, HTTPS)
	if dest == nil || dest.match(http.MethodGet, next.EscapedPath()) == nil {
		return nil, ErrContinuation
	}
	return next, nil
}

// continuationPath is the escaped path of c's operation for the folder the
// link names, in the link's own form, when that folder is c's. A delta's
// link may spell the collection `mailfolders`, as Microsoft's own example
// links do (https://learn.microsoft.com/en-us/graph/delta-query-messages);
// it is rebuilt in the canonical `mailFolders`, the policy's spelling.
func continuationPath(escaped string, c Cursor) (string, bool) {
	const base = "/v1.0/me/mailFolders"
	if rest, ok := strings.CutPrefix(escaped, "/v1.0/me/mailfolders"); ok && c.Listing == MessagesDelta {
		escaped = base + rest
	}
	if c.Listing == FolderListing {
		return base, escaped == base && c.Folder == ""
	}
	if c.Folder == "" || !idValue(c.Folder) || strings.ContainsRune(c.Folder, '%') {
		return "", false
	}
	switch {
	case c.Listing == ChildFolderListing && strings.HasPrefix(escaped, base+"/") && strings.HasSuffix(escaped, "/childFolders"):
		id, ok := folderID(strings.TrimSuffix(strings.TrimPrefix(escaped, base+"/"), "/childFolders"), false)
		return base + "/" + c.Folder + "/childFolders", ok && id == c.Folder
	case c.Listing == MessagesDelta && strings.HasPrefix(escaped, base+"/") && strings.HasSuffix(escaped, "/messages/delta"):
		id, ok := folderID(strings.TrimSuffix(strings.TrimPrefix(escaped, base+"/"), "/messages/delta"), false)
		return base + "/" + c.Folder + "/messages/delta", ok && id == c.Folder
	case c.Listing == MessagesDelta && strings.HasPrefix(escaped, base+"(") && strings.HasSuffix(escaped, ")/messages/delta"):
		id, ok := folderID(strings.TrimSuffix(strings.TrimPrefix(escaped, base+"("), ")/messages/delta"), true)
		return base + "('" + c.Folder + "')/messages/delta", ok && id == c.Folder
	}
	return "", false
}

// folderID is one escaped path segment percent-decoded once, then, for the
// `('…')` form, stripped of its quotes.
func folderID(segment string, quoted bool) (string, bool) {
	if strings.Contains(segment, "/") {
		return "", false
	}
	id, err := url.PathUnescape(segment)
	if err != nil {
		return "", false
	}
	if quoted {
		if len(id) < 2 || id[0] != '\'' || id[len(id)-1] != '\'' {
			return "", false
		}
		id = id[1 : len(id)-1]
	}
	return id, id != ""
}

// continuationQuery is the link's raw query when it holds exactly one
// position and nothing but what its operation allows, each once.
func continuationQuery(raw string, c Cursor) (string, bool) {
	if raw == "" {
		return "", false
	}
	listing := c.Listing == FolderListing || c.Listing == ChildFolderListing
	sent := map[string]string{"$select": c.Select}
	if listing {
		sent["$top"] = c.Top
		sent["includeHiddenFolders"] = c.IncludeHiddenFolders
	}
	seen := map[string]bool{}
	positions := 0
	for _, part := range strings.Split(raw, "&") {
		k, v, ok := strings.Cut(part, "=")
		if !ok || v == "" || !tokenText(v) {
			return "", false
		}
		key, err := url.QueryUnescape(k)
		if err != nil || seen[key] {
			return "", false
		}
		seen[key] = true
		switch want, bound := sent[key]; {
		case key == "$skiptoken", key == "$deltatoken" && !listing, key == "$skip" && listing && decimal(v):
			positions++
		case bound:
			// A value is never empty, so a parameter the request did not
			// send (want == "") never matches.
			if got, err := url.QueryUnescape(v); err != nil || got != want {
				return "", false
			}
		default:
			return "", false
		}
	}
	return raw, positions == 1
}

// decimal is a plain decimal of 1 to 9 digits.
func decimal(v string) bool {
	return len(v) >= 1 && len(v) <= 9 && strings.Trim(v, "0123456789") == ""
}

// tokenText is a query value of letters, digits, `-`, `_`, `.`, `~`, `=`,
// `,` and percent-escapes.
func tokenText(v string) bool {
	for i := 0; i < len(v); i++ {
		c := v[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', strings.IndexByte("-_.~=,", c) >= 0:
		case c == '%':
			if i+2 >= len(v) || !hex(v[i+1]) || !hex(v[i+2]) {
				return false
			}
			i += 2
		default:
			return false
		}
	}
	return true
}
