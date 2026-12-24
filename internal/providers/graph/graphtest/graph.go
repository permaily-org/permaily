package graphtest

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// serve answers one request: recorded and counted first, then OnRequest,
// then a queued answer or the mailbox's.
func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	req := parse(r)
	s.mu.Lock()
	req.Authorized = r.Header.Get("Authorization") == "Bearer "+s.token
	s.requests++
	s.log = append(s.log, req)
	hook := s.onRequest
	s.mu.Unlock()
	if hook != nil {
		hook(req)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if host, _, err := net.SplitHostPort(r.Host); r.Host != Host && (err != nil || host != Host) {
		graphError(w, http.StatusMisdirectedRequest, "BadRequest", "Misdirected.")
		return
	}
	if !req.Authorized {
		// bearer-401.
		graphError(w, http.StatusUnauthorized, "InvalidAuthenticationToken", "Access token is empty or invalid.")
		return
	}
	for i := range s.queue {
		q := &s.queue[i]
		if q.op != "" && q.op != req.Op {
			continue
		}
		q.times--
		a := q.a
		if q.times <= 0 {
			s.queue = slices.Delete(s.queue, i, i+1)
		}
		writeAnswer(w, a)
		return
	}
	b := s.box
	q := r.URL.Query()
	switch req.Op {
	case OpFolders:
		s.listFolders(w, q, b.byWK["msgfolderroot"], "/v1.0/me/mailFolders")
	case OpChildFolders:
		f, ok := b.resolve(req.Folder)
		if !ok {
			graphError(w, http.StatusNotFound, "ErrorItemNotFound", "The specified object was not found in the store.") // folder-not-found
			return
		}
		s.listFolders(w, q, f.id, "/v1.0/me/mailFolders/"+url.PathEscape(f.id)+"/childFolders")
	case OpFolder:
		f, ok := b.resolve(req.Folder)
		if !ok {
			// well-known-missing, folder-not-found.
			graphError(w, http.StatusNotFound, "ErrorItemNotFound", "The specified object was not found in the store.")
			return
		}
		writeJSON(w, folderJSON(b, f)) // well-known-names
	case OpDelta:
		f, ok := b.resolve(req.Folder)
		if !ok {
			graphError(w, http.StatusNotFound, "ErrorItemNotFound", "The specified object was not found in the store.") // folder-not-found
			return
		}
		s.delta(w, r, q, f, req.ImmutableID)
	case OpMessage:
		m, ok := lookupMessage(w, b, req.Message)
		if !ok {
			return
		}
		writeJSON(w, messageJSON(m, selects(q.Get("$select")), req.ImmutableID)) // message-select
	case OpValue:
		m, ok := lookupMessage(w, b, req.Message)
		if !ok {
			return
		}
		// mime-value.
		w.Header().Set("Content-Type", "text/plain")
		if !s.chunked {
			w.Header().Set("Content-Length", strconv.Itoa(len(m.mime)))
			_, _ = w.Write(m.mime)
			return
		}
		half := len(m.mime) / 2
		_, _ = w.Write(m.mime[:half])
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		_, _ = w.Write(m.mime[half:])
	default:
		graphError(w, http.StatusBadRequest, "BadRequest", "Resource not found for the segment.")
	}
}

// parse reads a request's operation from its path, in either documented
// form of a delta's (delta-link-forms), the collections' names in any case.
func parse(r *http.Request) Request {
	req := Request{Op: OpOther, Path: r.URL.Path, RawQuery: r.URL.RawQuery}
	for _, v := range r.Header.Values("Prefer") {
		for _, p := range strings.Split(v, ",") {
			p = strings.TrimSpace(p)
			req.Prefer = append(req.Prefer, p)
			req.ImmutableID = req.ImmutableID || strings.EqualFold(p, `IdType="ImmutableId"`)
		}
	}
	rest, ok := strings.CutPrefix(r.URL.Path, "/v1.0/me/")
	if !ok {
		return req
	}
	var parts []string
	for _, p := range strings.Split(rest, "/") {
		if i := strings.Index(p, "('"); i > 0 && strings.HasSuffix(p, "')") {
			parts = append(parts, p[:i], p[i+2:len(p)-2])
			continue
		}
		parts = append(parts, p)
	}
	is := func(i int, name string) bool { return i < len(parts) && strings.EqualFold(parts[i], name) }
	switch {
	case len(parts) == 1 && is(0, "mailFolders"):
		req.Op = OpFolders
	case len(parts) == 2 && is(0, "mailFolders"):
		req.Op, req.Folder = OpFolder, parts[1]
	case len(parts) == 3 && is(0, "mailFolders") && is(2, "childFolders"):
		req.Op, req.Folder = OpChildFolders, parts[1]
	case len(parts) == 4 && is(0, "mailFolders") && is(2, "messages") && is(3, "delta"):
		req.Op, req.Folder = OpDelta, parts[1]
	case len(parts) == 2 && is(0, "messages"):
		req.Op, req.Message = OpMessage, parts[1]
	case len(parts) == 3 && is(0, "messages") && parts[2] == "$value":
		req.Op, req.Message = OpValue, parts[1]
	}
	return req
}

// listFolders lists parent's children, without the hidden ones unless asked
// (folder-list-root, folder-list-hidden), paged by $top (10 by default) and
// $skip, with a nextLink that repeats the request's $top and
// includeHiddenFolders and adds $skip (folder-list-paging,
// folder-list-next-form).
func (s *Server) listFolders(w http.ResponseWriter, q url.Values, parent, path string) {
	b := s.box
	hidden := strings.EqualFold(q.Get("includeHiddenFolders"), "true")
	var list []*folder
	for _, f := range b.folders {
		if f.parent == parent && (hidden || !f.hidden) {
			list = append(list, f)
		}
	}
	sort.Slice(list, func(i, j int) bool { return list[i].id < list[j].id })
	top := 10
	if v, err := strconv.Atoi(q.Get("$top")); err == nil && v > 0 {
		top = v
	}
	page := top
	if s.folderPage > 0 {
		page = min(page, s.folderPage)
	}
	skip, _ := strconv.Atoi(q.Get("$skip"))
	skip = min(max(skip, 0), len(list))
	end := min(skip+page, len(list))
	value := []map[string]any{}
	for _, f := range list[skip:end] {
		value = append(value, folderJSON(b, f))
	}
	resp := map[string]any{"@odata.context": "https://" + Host + "/v1.0/$metadata#users('me')/mailFolders", "value": value}
	if end < len(list) {
		next := url.Values{"$skip": {strconv.Itoa(end)}}
		if q.Has("$top") {
			next.Set("$top", q.Get("$top"))
		}
		if q.Has("includeHiddenFolders") {
			next.Set("includeHiddenFolders", q.Get("includeHiddenFolders"))
		}
		resp["@odata.nextLink"] = s.link("https://" + Host + path + "?" + next.Encode())
	}
	writeJSON(w, resp)
}

func folderJSON(b *mailbox, f *folder) map[string]any {
	children, total, unread := 0, 0, 0
	for _, c := range b.folders {
		if c.parent == f.id {
			children++
		}
	}
	for _, m := range b.messages {
		if !m.purged && m.folder == f.id {
			total++
			if !m.read {
				unread++
			}
		}
	}
	out := map[string]any{
		"id": f.id, "displayName": f.name, "parentFolderId": f.parent, "childFolderCount": children,
		"totalItemCount": total, "unreadItemCount": unread, "isHidden": f.hidden,
	}
	if f.search {
		out["@odata.type"] = "#microsoft.graph.mailSearchFolder" // search-folder-type
	}
	return out
}

// link applies the test's rewrite to a link about to be sent.
func (s *Server) link(v string) string {
	if s.rewrite != nil {
		return s.rewrite(v)
	}
	return v
}

// deltaBase is the delta path of folder f in the server's form.
func (s *Server) deltaBase(f *folder) string {
	if s.form == FormPlain {
		return "https://" + Host + "/v1.0/me/mailFolders/" + url.PathEscape(f.id) + "/messages/delta"
	}
	return "https://" + Host + "/v1.0/me/mailfolders('" + url.PathEscape(f.id) + "')/messages/delta"
}

// delta answers one page of a folder's delta (delta-per-folder): a new
// round of what the folder holds now, the changes after a delta token, or
// the rest a skip token stands for, in pages of odata.maxpagesize (10 by
// default, delta-maxpagesize), with a nextLink or a deltaLink, never both
// (delta-links).
func (s *Server) delta(w http.ResponseWriter, r *http.Request, q url.Values, f *folder, immutable bool) {
	b := s.box
	page := maxPageSize(r, 10)
	var st *state
	switch {
	case q.Has("$skiptoken"):
		t := b.skips[q.Get("$skiptoken")]
		if t == nil || t.folder != f.id || t.expired {
			// delta-token-expired.
			graphError(w, http.StatusBadRequest, "syncStateNotFound", "The sync state generation is not found.")
			return
		}
		st = t // next-link-reusable: a skip token answers the same page again
	case q.Has("$deltatoken"):
		t := b.deltas[q.Get("$deltatoken")]
		switch {
		case t == nil || t.folder != f.id || t.expired:
			graphError(w, http.StatusBadRequest, "syncStateNotFound", "The sync state generation is not found.") // delta-token-expired
			return
		case t.reset:
			// delta-reset-410; its code, delta-reset-code.
			w.Header().Set("Location", s.deltaBase(f)+"?$deltatoken=")
			graphError(w, http.StatusGone, "resyncRequired", "Resync required.")
			return
		}
		seen := map[int]bool{}
		st = &state{folder: f.id, endSeq: b.seq, selects: t.selects}
		for _, e := range b.events {
			if e.seq <= t.seq || e.folder != f.id || seen[e.msg] {
				continue
			}
			seen[e.msg] = true
			m := b.messages[e.msg]
			st.items = append(st.items, item{msg: e.msg, removed: m.purged || m.folder != f.id}) // delta-removed
		}
	default:
		// A new round: every message the folder holds now, newest first.
		st = &state{folder: f.id, endSeq: b.seq, selects: selects(q.Get("$select"))}
		var ms []*message
		for _, n := range sortedMessages(b.messages) {
			if m := b.messages[n]; !m.purged && m.folder == f.id {
				ms = append(ms, m)
			}
		}
		sort.SliceStable(ms, func(i, j int) bool { return ms[i].received.After(ms[j].received) })
		for _, m := range ms {
			st.items = append(st.items, item{msg: m.n})
		}
	}
	n := min(page, len(st.items))
	value := []map[string]any{}
	for _, it := range st.items[:n] {
		m := b.messages[it.msg]
		if it.removed {
			id := m.regularID()
			if immutable {
				id = m.immutableID()
			}
			value = append(value, map[string]any{"@odata.type": "#microsoft.graph.message", "id": id, "@removed": map[string]string{"reason": "deleted"}})
			continue
		}
		value = append(value, messageJSON(m, st.selects, immutable))
	}
	resp := map[string]any{"@odata.context": "https://" + Host + "/v1.0/$metadata#Collection(message)", "value": value}
	s.seq++
	if n < len(st.items) {
		tok := fmt.Sprintf("GwcBskip%d_-", s.seq)
		b.skips[tok] = &state{folder: st.folder, items: st.items[n:], endSeq: st.endSeq, selects: st.selects}
		resp["@odata.nextLink"] = s.link(s.deltaBase(f) + "?$skiptoken=" + tok)
	} else {
		tok := fmt.Sprintf("GwcBdelta%d_-", s.seq)
		b.deltas[tok] = &state{folder: st.folder, seq: st.endSeq, selects: st.selects}
		resp["@odata.deltaLink"] = s.link(s.deltaBase(f) + "?$deltatoken=" + tok)
	}
	writeJSON(w, resp)
}

func maxPageSize(r *http.Request, def int) int {
	for _, v := range r.Header.Values("Prefer") {
		for _, p := range strings.Split(v, ",") {
			if rest, ok := strings.CutPrefix(strings.TrimSpace(p), "odata.maxpagesize="); ok {
				if n, err := strconv.Atoi(rest); err == nil && n > 0 {
					return n
				}
			}
		}
	}
	return def
}

// lookupMessage finds a message by its immutable or regular id: a
// malformed id answers 400 (malformed-id); a message deleted for good, or
// named by a regular id from before a move, 404 ErrorItemNotFound
// (item-not-found).
func lookupMessage(w http.ResponseWriter, b *mailbox, id string) (*message, bool) {
	n, gen := 0, -1
	switch {
	case strings.HasPrefix(id, "AAMkImm") && strings.HasSuffix(id, "="):
		n, _ = strconv.Atoi(id[len("AAMkImm") : len(id)-1])
	case strings.HasPrefix(id, "AAMkReg") && strings.HasSuffix(id, "="):
		a, g, _ := strings.Cut(id[len("AAMkReg"):len(id)-1], "-")
		n, _ = strconv.Atoi(a)
		var err error
		if gen, err = strconv.Atoi(g); err != nil {
			n = 0
		}
	}
	if n <= 0 {
		graphError(w, http.StatusBadRequest, "ErrorInvalidIdMalformed", "Id is malformed.")
		return nil, false
	}
	m := b.messages[n]
	if m == nil || m.purged || (gen >= 0 && gen != m.gen) {
		graphError(w, http.StatusNotFound, "ErrorItemNotFound", "The specified object was not found in the store.")
		return nil, false
	}
	return m, true
}

func selects(q string) []string {
	if q == "" {
		return nil
	}
	return strings.Split(q, ",")
}

func messageJSON(m *message, sel []string, immutable bool) map[string]any {
	id := m.regularID()
	if immutable {
		id = m.immutableID()
	}
	out := map[string]any{"@odata.type": "#microsoft.graph.message", "@odata.etag": fmt.Sprintf(`W/"gt-%d-%d"`, m.n, m.gen), "id": id}
	want := func(p string) bool {
		return len(sel) == 0 || slices.ContainsFunc(sel, func(s string) bool { return strings.EqualFold(strings.TrimSpace(s), p) })
	}
	if want("receivedDateTime") {
		out["receivedDateTime"] = m.received.UTC().Format(time.RFC3339)
	}
	if want("parentFolderId") {
		out["parentFolderId"] = m.folder
	}
	if want("isRead") {
		out["isRead"] = m.read
	}
	if want("subject") {
		out["subject"] = "played"
	}
	return out
}

func writeJSON(w http.ResponseWriter, v any) {
	b, _ := json.Marshal(v)
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(b)
}

func writeAnswer(w http.ResponseWriter, a Answer) {
	for k, vs := range a.Header {
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	if a.RetryAfter != "" {
		w.Header().Set("Retry-After", a.RetryAfter)
	}
	if a.Body != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(a.Status)
		_, _ = w.Write(a.Body)
		return
	}
	graphError(w, a.Status, a.Code, "Scripted.")
}

// graphError writes Graph's documented error body (error-shape).
func graphError(w http.ResponseWriter, status int, code, msg string) {
	b, _ := json.Marshal(map[string]any{"error": map[string]any{
		"code":       code,
		"message":    msg,
		"innerError": map[string]string{"date": "2026-12-24T12:00:00", "request-id": "00000000-0000-0000-0000-000000000000"},
	}})
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(b)
}
