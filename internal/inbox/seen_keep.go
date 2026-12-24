package inbox

import (
	"encoding/json"
	"reflect"
	"strings"
)

// A claim is kept whole (ADR 0042, "Launch: one barrier", 1): a member of
// its sealed value that this release does not know, written by a later one,
// is kept as it was through every write this release makes of the claim
// (the writer's, a person's delete, the mailboxes service's transitions),
// so a rollback loses nothing a later release keeps in a claim. A member
// that differs from a known one only in case is that one's, as
// encoding/json reads it, never kept beside it.

// seenNames are the JSON names of SeenEntry's fields.
var seenNames = func() map[string]bool {
	names := map[string]bool{}
	t := reflect.TypeFor[SeenEntry]()
	for i := range t.NumField() {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		names[name] = true
	}
	return names
}()

// UnmarshalJSON reads a claim and keeps the members it does not know.
func (s *SeenEntry) UnmarshalJSON(data []byte) error {
	type plain SeenEntry
	var p plain
	if err := json.Unmarshal(data, &p); err != nil {
		return err
	}
	*s = SeenEntry(p)
	s.extra = nil
	var all map[string]json.RawMessage
	if json.Unmarshal(data, &all) != nil {
		return nil
	}
	for k, v := range all {
		known := false
		for n := range seenNames {
			if strings.EqualFold(n, k) {
				known = true
				break
			}
		}
		if !known {
			if s.extra == nil {
				s.extra = map[string]json.RawMessage{}
			}
			s.extra[k] = v
		}
	}
	return nil
}

// MarshalJSON writes a claim with the members it kept.
func (s SeenEntry) MarshalJSON() ([]byte, error) {
	type plain SeenEntry
	out, err := json.Marshal(plain(s))
	if err != nil || len(s.extra) == 0 {
		return out, err
	}
	var all map[string]json.RawMessage
	if err := json.Unmarshal(out, &all); err != nil {
		return nil, err
	}
	for k, v := range s.extra {
		if _, ok := all[k]; !ok {
			all[k] = v
		}
	}
	return json.Marshal(all)
}

// Kept is a copy of s that keeps what s kept of a later release and holds
// the known fields of with: how a writer that rebuilds a claim from its own
// fields keeps it whole.
func (s SeenEntry) Kept(with SeenEntry) SeenEntry {
	with.extra = s.extra
	return with
}
