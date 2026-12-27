package mailboxes

import (
	"encoding/json"
	"reflect"
	"strings"
	"sync"
)

// From the floor on (ADR 0042, "Launch: one barrier", 1) every release
// reads, keeps and rewrites a mailbox's record, its sealed part and an
// account's list whole: a member of their JSON that this release does not
// know, written by a later one, is kept as it was through every rewrite,
// never dropped, so a rollback onto this release loses nothing a later
// release wrote. A member it knows is always its own field's.

// unknown are the members of a JSON object this release does not know.
type unknown map[string]json.RawMessage

var knownNames sync.Map // reflect.Type → map[string]bool

// known are the JSON names of a struct type's fields.
func known(t reflect.Type) map[string]bool {
	if v, ok := knownNames.Load(t); ok {
		return v.(map[string]bool)
	}
	names := map[string]bool{}
	for i := range t.NumField() {
		f := t.Field(i)
		tag := f.Tag.Get("json")
		if tag == "-" || !f.IsExported() {
			continue
		}
		name, _, _ := strings.Cut(tag, ",")
		if name == "" {
			name = f.Name
		}
		names[name] = true
	}
	knownNames.Store(t, names)
	return names
}

// unknownOf reads the members of data that v's type does not name. Names are
// compared exactly: encoding/json matches a member to a field without
// regard to case, so a member that differs from a field's name only in case
// is that field's, never kept.
func unknownOf(data []byte, v any) unknown {
	var all map[string]json.RawMessage
	if json.Unmarshal(data, &all) != nil {
		return nil
	}
	names := known(reflect.TypeOf(v))
	var out unknown
	for k, m := range all {
		if names[k] {
			continue
		}
		folded := false
		for n := range names {
			if strings.EqualFold(n, k) {
				folded = true
				break
			}
		}
		if folded {
			continue
		}
		if out == nil {
			out = unknown{}
		}
		out[k] = m
	}
	return out
}

// withUnknown is data, a JSON object, with the members of u added.
func withUnknown(data []byte, u unknown) ([]byte, error) {
	if len(u) == 0 {
		return data, nil
	}
	var all map[string]json.RawMessage
	if err := json.Unmarshal(data, &all); err != nil {
		return nil, err
	}
	for k, m := range u {
		if _, ok := all[k]; !ok {
			all[k] = m
		}
	}
	return json.Marshal(all)
}

// The types kept whole (the record, its sealed part and that part's
// source, the list and its entries), each through a plain copy of itself,
// which has their fields and none of these methods.

func (d *mailboxDoc) UnmarshalJSON(data []byte) error {
	type plain mailboxDoc
	var p plain
	if err := json.Unmarshal(data, &p); err != nil {
		return err
	}
	*d = mailboxDoc(p)
	d.extra = unknownOf(data, p)
	return nil
}

func (d mailboxDoc) MarshalJSON() ([]byte, error) {
	type plain mailboxDoc
	b, err := json.Marshal(plain(d))
	if err != nil {
		return nil, err
	}
	return withUnknown(b, d.extra)
}

func (p *privateDoc) UnmarshalJSON(data []byte) error {
	type plain privateDoc
	var v plain
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	*p = privateDoc(v)
	p.extra = unknownOf(data, v)
	return nil
}

func (p privateDoc) MarshalJSON() ([]byte, error) {
	type plain privateDoc
	b, err := json.Marshal(plain(p))
	if err != nil {
		return nil, err
	}
	return withUnknown(b, p.extra)
}

func (l *listDoc) UnmarshalJSON(data []byte) error {
	type plain listDoc
	var v plain
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	*l = listDoc(v)
	l.extra = unknownOf(data, v)
	return nil
}

func (l listDoc) MarshalJSON() ([]byte, error) {
	type plain listDoc
	b, err := json.Marshal(plain(l))
	if err != nil {
		return nil, err
	}
	return withUnknown(b, l.extra)
}

func (s *sourceDoc) UnmarshalJSON(data []byte) error {
	type plain sourceDoc
	var v plain
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	*s = sourceDoc(v)
	s.extra = unknownOf(data, v)
	return nil
}

func (s sourceDoc) MarshalJSON() ([]byte, error) {
	type plain sourceDoc
	b, err := json.Marshal(plain(s))
	if err != nil {
		return nil, err
	}
	return withUnknown(b, s.extra)
}

func (e *listEntry) UnmarshalJSON(data []byte) error {
	type plain listEntry
	var v plain
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	*e = listEntry(v)
	e.extra = unknownOf(data, v)
	return nil
}

func (e listEntry) MarshalJSON() ([]byte, error) {
	type plain listEntry
	b, err := json.Marshal(plain(e))
	if err != nil {
		return nil, err
	}
	return withUnknown(b, e.extra)
}
