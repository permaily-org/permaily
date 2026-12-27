package inbox

import (
	"encoding/json"
	"reflect"
	"strings"
)

// A claim is kept whole (ADR 0042, "Launch: one barrier", 1): a member of
// its sealed value that this release does not know, written by a later one,
// at its top level or inside its provider occurrence, is kept as it was
// through every write this release makes of the claim (the writer's, a
// person's delete, the mailboxes service's transitions, which rebuild a
// claim through Kept), so a rollback loses nothing a later release keeps in
// a claim. A member that differs from a known one only in case is that
// one's, as encoding/json reads it, never kept beside it.

// jsonNames are the JSON names of a struct type's exported fields.
func jsonNames(t reflect.Type) map[string]bool {
	names := map[string]bool{}
	for i := range t.NumField() {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		names[name] = true
	}
	return names
}

var (
	seenNames     = jsonNames(reflect.TypeFor[SeenEntry]())
	providerNames = jsonNames(reflect.TypeFor[SeenProvider]())
)

// unknownMembers are the members of data, a JSON object, that names does
// not hold, compared without regard to case.
func unknownMembers(data []byte, names map[string]bool) map[string]json.RawMessage {
	var all map[string]json.RawMessage
	_ = json.Unmarshal(data, &all) // data decoded as the struct already: an object
	var out map[string]json.RawMessage
	for k, v := range all {
		known := false
		for n := range names {
			if strings.EqualFold(n, k) {
				known = true
				break
			}
		}
		if !known {
			if out == nil {
				out = map[string]json.RawMessage{}
			}
			out[k] = v
		}
	}
	return out
}

// withMembers is out, a JSON object, with the members of extra it lacks.
func withMembers(out []byte, extra map[string]json.RawMessage) ([]byte, error) {
	if len(extra) == 0 {
		return out, nil
	}
	all := map[string]json.RawMessage{}
	_ = json.Unmarshal(out, &all) // out is the struct's own encoding: an object
	for k, v := range extra {
		if _, ok := all[k]; !ok {
			all[k] = v
		}
	}
	return json.Marshal(all)
}

// UnmarshalJSON reads a claim and keeps the members it does not know.
func (s *SeenEntry) UnmarshalJSON(data []byte) error {
	type plain SeenEntry
	var p plain
	if err := json.Unmarshal(data, &p); err != nil {
		return err
	}
	*s = SeenEntry(p)
	s.extra = unknownMembers(data, seenNames)
	return nil
}

// MarshalJSON writes a claim with the members it kept.
func (s SeenEntry) MarshalJSON() ([]byte, error) {
	type plain SeenEntry
	out, err := json.Marshal(plain(s))
	if err != nil {
		return nil, err
	}
	return withMembers(out, s.extra)
}

// UnmarshalJSON reads a claim's occurrence and keeps the members it does
// not know.
func (p *SeenProvider) UnmarshalJSON(data []byte) error {
	type plain SeenProvider
	var v plain
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	*p = SeenProvider(v)
	p.extra = unknownMembers(data, providerNames)
	return nil
}

// MarshalJSON writes a claim's occurrence with the members it kept.
func (p SeenProvider) MarshalJSON() ([]byte, error) {
	type plain SeenProvider
	out, err := json.Marshal(plain(p))
	if err != nil {
		return nil, err
	}
	return withMembers(out, p.extra)
}

// Kept is with, the known fields of a claim rebuilt by a writer, with what
// s kept of a later release, at its top level and inside its occurrence
// when with names one: how a writer that rebuilds a claim from its own
// fields keeps it whole.
func (s SeenEntry) Kept(with SeenEntry) SeenEntry {
	with.extra = s.extra
	if with.Provider != nil && s.Provider != nil && len(s.Provider.extra) > 0 {
		p := *with.Provider
		p.extra = s.Provider.extra
		with.Provider = &p
	}
	return with
}
