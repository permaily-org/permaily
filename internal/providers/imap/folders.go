package imap

import (
	"slices"
	"strings"

	"github.com/emersion/go-imap/v2"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
)

// specialUse are the RFC 6154 attributes the precedence table reads.
var specialUse = []string{`\All`, `\Archive`, `\Drafts`, `\Flagged`, `\Junk`, `\Sent`, `\Trash`}

// listed is one folder as a LIST answered it, decoded from modified UTF-7
// by go-imap's decoder.
type listed struct {
	name  string
	delim string
	roles []string
}

// classify is ADR 0042's precedence table for IMAP ("Folders") over one
// complete or truncated LIST: \Junk, \Trash, \Sent and \Drafts, and their
// children, excluded (exclusion wins); \All, \Flagged, \Noselect and
// \NonExistent not read; INBOX and every other selectable folder included.
// The roles are the SPECIAL-USE attributes when the session offers
// SPECIAL-USE and its LIST carries them, and otherwise the host's pinned
// names, compared exactly after decoding. A folder whose role cannot be
// read (neither, or a pinned name missing for an excluded role), or whose
// ancestor a truncated listing may have left out, is ClassUnknown: not
// imported, and never evidence. Past MaxFolders, or deeper than
// MaxFolderDepth, the listing is incomplete.
func classify(data []listed, h Host, specialUseOffered bool) providers.FolderList {
	out := providers.FolderList{Complete: true}
	useSpecial := specialUseOffered && slices.ContainsFunc(data, func(d listed) bool {
		return slices.ContainsFunc(d.roles, func(r string) bool { return slices.Contains(specialUse, r) })
	})
	byName := map[string]listed{}
	var names []string
	for _, d := range data {
		if !folderOK(d.name) {
			out.Complete = false
			continue
		}
		if _, dup := byName[d.name]; dup {
			continue
		}
		roles := slices.DeleteFunc(slices.Clone(d.roles), func(r string) bool {
			return !useSpecial && slices.Contains(specialUse, r)
		})
		if !useSpecial {
			for _, role := range providers.IMAPExcludedRoles {
				if slices.Contains(h.Pinned[role], d.name) && !slices.Contains(roles, role) {
					roles = append(roles, role)
				}
			}
		}
		slices.Sort(roles)
		d.roles = roles
		if depth(d) > providers.MaxFolderDepth {
			out.Complete = false
			continue
		}
		byName[d.name] = d
		names = append(names, d.name)
	}
	slices.Sort(names)
	if len(names) > providers.MaxFolders {
		names, out.Complete = names[:providers.MaxFolders], false
	}
	readable := useSpecial || pinnedComplete(h)
	for _, n := range names {
		d := byName[n]
		out.Folders = append(out.Folders, providers.Folder{
			ID: n, Delimiter: d.delim, Roles: d.roles, Class: classOf(d, byName, out.Complete, readable),
		})
	}
	return out
}

// classOf places one folder: its own roles and its ancestors', by the
// delimiter's prefixes.
func classOf(d listed, byName map[string]listed, complete, readable bool) providers.Class {
	unknown := false
	for _, a := range ancestors(d) {
		p, ok := byName[a]
		if !ok {
			unknown = unknown || !complete
			continue
		}
		if excluded(p.roles) {
			return providers.ClassExcluded
		}
	}
	if excluded(d.roles) {
		return providers.ClassExcluded
	}
	for _, r := range d.roles {
		if slices.Contains(providers.IMAPNotReadRoles, r) {
			return providers.ClassNotRead
		}
	}
	if strings.EqualFold(d.name, "INBOX") && !unknown {
		return providers.ClassIncluded
	}
	if unknown || !readable {
		return providers.ClassUnknown
	}
	return providers.ClassIncluded
}

// pinnedComplete says the host pins a name for every excluded role.
func pinnedComplete(h Host) bool {
	for _, role := range providers.IMAPExcludedRoles {
		if len(h.Pinned[role]) == 0 {
			return false
		}
	}
	return true
}

func excluded(roles []string) bool {
	return slices.ContainsFunc(roles, func(r string) bool { return slices.Contains(providers.IMAPExcludedRoles, r) })
}

// ancestors are the names of d's parents, nearest last.
func ancestors(d listed) []string {
	if d.delim == "" {
		return nil
	}
	parts := strings.Split(d.name, d.delim)
	out := make([]string, 0, len(parts)-1)
	for i := 1; i < len(parts); i++ {
		out = append(out, strings.Join(parts[:i], d.delim))
	}
	return out
}

func depth(d listed) int {
	if d.delim == "" {
		return 1
	}
	return strings.Count(d.name, d.delim) + 1
}

// folderOK says a decoded name may name an occurrence.
func folderOK(name string) bool {
	return providers.Occurrence{Kind: contracts.MailboxIMAP, Folder: name, UIDValidity: 1, UID: 1}.Check() == nil
}

// fromList turns go-imap's LIST data into listed folders, keeping the
// attributes the table reads.
func fromList(data []*imap.ListData) []listed {
	out := make([]listed, 0, len(data))
	for _, d := range data {
		l := listed{name: d.Mailbox}
		if d.Delim != 0 {
			l.delim = string(d.Delim)
		}
		for _, a := range d.Attrs {
			v := canonicalAttr(string(a))
			if slices.Contains(specialUse, v) || slices.Contains(providers.IMAPNotReadRoles, v) {
				l.roles = append(l.roles, v)
			}
		}
		out = append(out, l)
	}
	return out
}

// canonicalAttr is a mailbox attribute in the case the table spells it
// (attributes are case-insensitive).
func canonicalAttr(v string) string {
	for _, known := range append(slices.Clone(specialUse), providers.IMAPNotReadRoles...) {
		if strings.EqualFold(v, known) {
			return known
		}
	}
	return v
}
