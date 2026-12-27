package imap

import (
	"slices"
	"strings"

	"github.com/permaily-org/permaily/internal/providers"
)

// Host is one host of the closed list (ADR 0042, "The closed list"): its
// documented data, and the spike's evidence for each cell of the release
// matrix, which only a release changes. A host is offered (Hosts, Open,
// Login) only once VerifiedOn names the day the spike's item 6 confirmed
// every cell; until then it is a candidate, compiled with what its provider
// documents and nothing it has not shown.
type Host struct {
	// ID names it in a grant and a connect request.
	ID string
	// Brand and Name are what the app shows: Name is the host dialled on
	// 993 with implicit TLS and verified by its certificate.
	Brand, Name string
	// FailureDomain groups the hosts that share connection limits.
	FailureDomain string
	// AppPassword says whether an app password is "required" or "offered"
	// (as documented on 2026-11-27); Notes is the table's note on the
	// username. AppPasswords is the provider's page about app passwords,
	// the address the spike checked: empty for a candidate.
	AppPassword, Notes, AppPasswords string

	// VerifiedOn is the date (YYYY-MM-DD) of the spike's evidence for every
	// cell below; empty for a candidate, which is never offered.
	VerifiedOn string
	// SpecialUse: the host marks its folders' roles with RFC 6154's
	// attributes. Without it, Pinned names them.
	SpecialUse bool
	// CondStore: the host offers RFC 7162's CONDSTORE.
	CondStore bool
	// Nonexistent: EXAMINE of a folder that does not exist answers
	// NO [NONEXISTENT] (choice 37). The adapter reads the code whatever
	// this says; it is the matrix's record.
	Nonexistent bool
	// StableUIDValidity: the spike saw each folder's UIDVALIDITY unchanged
	// on two days.
	StableUIDValidity bool
	// Sessions is the most sessions the spike saw the host accept at once
	// for one account.
	Sessions int
	// Pinned are, for a host without SPECIAL-USE, the decoded names of the
	// folders of each excluded role (\Junk, \Trash, \Sent, \Drafts): the
	// spike's, compared exactly after decoding.
	Pinned map[string][]string
}

// candidates are the nine hosts of ADR 0042's table, as documented on
// 2026-11-27, with no evidence yet: no IMAP account existed when this list
// was compiled, so none is verified and the image offers none (IMAP not
// ready, "Joint readiness"). A release that verifies a host fills its
// matrix from the spike's results and sets VerifiedOn.
var candidates = []Host{
	{ID: "yahoo", Brand: "Yahoo", Name: "imap.mail.yahoo.com", FailureDomain: "yahoo", AppPassword: "required", Notes: "Username is the full address"},
	{ID: "aol", Brand: "AOL", Name: "imap.aol.com", FailureDomain: "yahoo", AppPassword: "required"},
	{ID: "icloud", Brand: "iCloud", Name: "imap.mail.me.com", FailureDomain: "apple", AppPassword: "required", Notes: "Username: the address or its local part"},
	{ID: "fastmail", Brand: "Fastmail", Name: "imap.fastmail.com", FailureDomain: "fastmail", AppPassword: "required"},
	{ID: "gmx-com", Brand: "GMX", Name: "imap.gmx.com", FailureDomain: "gmx", AppPassword: "offered"},
	{ID: "gmx-net", Brand: "GMX", Name: "imap.gmx.net", FailureDomain: "gmx", AppPassword: "offered"},
	{ID: "zoho", Brand: "Zoho", Name: "imap.zoho.com", FailureDomain: "zoho-us", AppPassword: "offered"},
	{ID: "zoho-eu", Brand: "Zoho", Name: "imap.zoho.eu", FailureDomain: "zoho-eu", AppPassword: "offered"},
	{ID: "zoho-pro", Brand: "Zoho", Name: "imappro.zoho.com", FailureDomain: "zoho-us", AppPassword: "offered", Notes: "Organisations"},
}

// Candidates are the closed list's nine hosts, verified or not, in the
// order the app offers them: what docs/acceptance.md's release matrix
// lists. Hosts is the part a release offers.
func Candidates() []Host {
	out := make([]Host, len(candidates))
	for i, h := range candidates {
		out[i] = h.clone()
	}
	return out
}

func (h Host) clone() Host {
	h.Pinned = clonePinned(h.Pinned)
	return h
}

func clonePinned(p map[string][]string) map[string][]string {
	if p == nil {
		return nil
	}
	out := make(map[string][]string, len(p))
	for k, v := range p {
		out[k] = slices.Clone(v)
	}
	return out
}

// verified says whether h may be offered: a date of evidence, its names
// well formed, its app passwords' page, and its folders' roles readable (SPECIAL-USE, or a pinned
// name for each excluded role).
func (h Host) verified() bool {
	if h.VerifiedOn == "" || !idShape(h.ID) || !hostShape(h.Name) || h.FailureDomain == "" || !strings.HasPrefix(h.AppPasswords, "https://") {
		return false
	}
	return h.SpecialUse || pinnedComplete(h)
}

// offer is the IMAPHost the app shows of h.
func (h Host) offer() providers.IMAPHost {
	return providers.IMAPHost{ID: h.ID, Brand: h.Brand, Host: h.Name, FailureDomain: h.FailureDomain, AppPasswords: h.AppPasswords}
}

// idShape is a host identifier: lowercase letters, digits and '-', 1 to 32.
func idShape(v string) bool {
	if v == "" || len(v) > 32 {
		return false
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			return false
		}
	}
	return true
}

// hostShape is a DNS name of lowercase labels.
func hostShape(v string) bool {
	if v == "" || len(v) > 253 || strings.HasPrefix(v, ".") || strings.HasSuffix(v, ".") || strings.Contains(v, "..") {
		return false
	}
	for _, label := range strings.Split(v, ".") {
		if len(label) > 63 || strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
			return false
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
				return false
			}
		}
	}
	return true
}
