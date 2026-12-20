package rulewords

import (
	"encoding/json"
	"errors"
	"strings"
	"unicode"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/query"
)

// Reason says why an answer to words was unusable, in one word of a fixed
// set the code chooses (Reasons), never anything of the words, the answer,
// a value, a topic or a name: so it can be logged (ADR 0040, "The answer's
// check"). The check's own are ReasonSchema to ReasonTooLarge; Write's
// caller uses ReasonRefused, ReasonCut and ReasonWords, and the rules route
// ReasonAccount.
type Reason string

const (
	// ReasonSchema: not exactly the schema's JSON (a member unknown,
	// missing, twice or null where the schema has none, text after it).
	ReasonSchema Reason = "schema"
	// ReasonNotPossible: the model answered that no rule does it.
	ReasonNotPossible Reason = "not_possible"
	// ReasonName: an empty name, one too long or holding a rune no answer
	// should.
	ReasonName Reason = "name"
	// ReasonCriteria: none or too many criteria, a variable not offered, a
	// formula the language refuses or that never matches, a value holding
	// a rune no answer should, or too many conditions a model decides.
	ReasonCriteria Reason = "criteria"
	// ReasonEffect: an unknown effect, a hold with a removal or a removal
	// without one.
	ReasonEffect Reason = "effect"
	// ReasonRemoval: a removal empty, with too many topics, an unknown or
	// repeated part or shape, or a topic the language refuses or repeated.
	ReasonRemoval Reason = "removal"
	// ReasonJoinedAlternatives: a topic or a text value joining
	// alternatives: a disjunction, a question mark or a comma (single).
	ReasonJoinedAlternatives Reason = "joined_alternatives"
	// ReasonBrokenValue: a topic or a text value holding JSON's other
	// punctuation or a corner bracket, which the model wrote into broken
	// values (single).
	ReasonBrokenValue Reason = "broken_value"
	// ReasonMixedScripts: a topic or a text value with letters of more
	// than one script (single).
	ReasonMixedScripts Reason = "mixed_scripts"
	// ReasonTooLarge: the draft past contracts.MaxRuleBytes.
	ReasonTooLarge Reason = "too_large"
	// ReasonRefused: the model refused to answer.
	ReasonRefused Reason = "refused"
	// ReasonCut: the answer was cut at MaxOutputTokens.
	ReasonCut Reason = "cut"
	// ReasonWords: words ValidWords refuses, never sent.
	ReasonWords Reason = "words"
	// ReasonAccount: the account's own check refused the draft.
	ReasonAccount Reason = "account"
)

// Reasons is every Reason.
var Reasons = []Reason{
	ReasonSchema, ReasonNotPossible, ReasonName, ReasonCriteria, ReasonEffect, ReasonRemoval,
	ReasonJoinedAlternatives, ReasonBrokenValue, ReasonMixedScripts, ReasonTooLarge,
	ReasonRefused, ReasonCut, ReasonWords, ReasonAccount,
}

// refusal is a refusal of Read: contracts.ErrRuleWordsUnusable, which says
// nothing of the answer, with its reason.
type refusal struct{ reason Reason }

func (r *refusal) Error() string { return contracts.ErrRuleWordsUnusable.Error() }
func (r *refusal) Unwrap() error { return contracts.ErrRuleWordsUnusable }

// ReasonOf is the reason of a refusal of Read's, or false for any other
// error.
func ReasonOf(err error) (Reason, bool) {
	if r, ok := errors.AsType[*refusal](err); ok {
		return r.reason, true
	}
	return "", false
}

// unusable refuses an answer for reason.
func unusable(reason Reason) (contracts.RuleDraft, error) {
	return contracts.RuleDraft{}, &refusal{reason}
}

// Read checks the text of an answer and makes it a draft (ADR 0040, "What
// the person confirms"): exactly the schema's JSON, nothing before or after
// it, no member it does not list and none null but a hold's removal and the
// value of exists (a null is never read as its zero value); possible; a name of 1 to
// contracts.MaxRuleNameRunes characters with no control character; 1 to
// contracts.MaxRuleCriteria criteria, each a formula the query language
// accepts (its own limits, never "never", no mailbox: the model knows none
// of the account's) with at most contracts.MaxRuleModelConditions
// conditions a model decides over them all; hold with no removal, or remove
// with a removal of known parts and shapes, each at most once, and at most
// contracts.MaxRuleTopics topics the language accepts, not all three empty;
// within contracts.MaxRuleBytes; no topic and no value but a date or a size
// joining alternatives, broken or of mixed scripts (single). Anything else is
// contracts.ErrRuleWordsUnusable, whose reason ReasonOf says.
//
// The draft is for every connection (ScopeAll) and on, its criteria and
// topics canonical and the removal's lists in their canonical order. The
// account's own check (accountrules.Rules.Check: its mailboxes, its rules'
// bounds, the sentence) is the caller's.
func Read(text string) (contracts.RuleDraft, error) {
	var a wireAnswer
	if !strictly([]byte(text), &a, []string{"possible", "name", "effect", "criteria", "removal"}, "removal") {
		return unusable(ReasonSchema)
	}
	if !a.Possible {
		return unusable(ReasonNotPossible)
	}
	d := contracts.RuleDraft{Scope: contracts.RuleScope{To: contracts.ScopeAll}, On: true}
	var ok bool
	if d.Name, ok = ruleName(a.Name); !ok {
		return unusable(ReasonName)
	}
	var why Reason
	if d.Criteria, why = criteria(a.Criteria); why != "" {
		return unusable(why)
	}
	d.Effect = contracts.RuleEffect(a.Effect)
	switch d.Effect {
	case contracts.EffectHold:
		if string(a.Removal) != "null" {
			return unusable(ReasonEffect)
		}
	case contracts.EffectRemove:
		if string(a.Removal) == "null" {
			return unusable(ReasonEffect)
		}
		if d.Removal, why = removal(a.Removal); why != "" {
			return unusable(why)
		}
	default:
		return unusable(ReasonEffect)
	}
	if b, err := json.Marshal(d); err != nil || len(b) > contracts.MaxRuleBytes {
		return unusable(ReasonTooLarge)
	}
	return d, nil
}

// The answer as the schema writes it.
type wireAnswer struct {
	Possible bool            `json:"possible"`
	Name     string          `json:"name"`
	Effect   string          `json:"effect"`
	Criteria json.RawMessage `json:"criteria"`
	Removal  json.RawMessage `json:"removal"`
}

type wireFormula struct {
	All json.RawMessage `json:"all"`
}

type wireGroup struct {
	Any json.RawMessage `json:"any"`
}

type wireCondition struct {
	Var   string  `json:"var"`
	Op    string  `json:"op"`
	Value *string `json:"value"`
	Not   bool    `json:"not"`
}

type wireRemoval struct {
	Parts  json.RawMessage `json:"parts"`
	Shapes json.RawMessage `json:"shapes"`
	Topics json.RawMessage `json:"topics"`
}

// strictly decodes one JSON object into v when it has exactly the members
// named, each once, none null but those also named in nullable (the
// schema's only nullable members: the answer's removal and a condition's
// value), and nothing follows it. A null is never read as its zero value.
func strictly(data []byte, v any, members []string, nullable ...string) bool {
	var m map[string]json.RawMessage
	if !one(data, &m) || m == nil || len(m) != len(members) || !distinctMembers(data, len(members)) {
		return false
	}
	for _, k := range members {
		raw, ok := m[k]
		if !ok || (string(raw) == "null" && !named(nullable, k)) {
			return false
		}
	}
	return one(data, v)
}

// named says k is one of names.
func named(names []string, k string) bool {
	for _, n := range names {
		if n == k {
			return true
		}
	}
	return false
}

// list decodes a JSON array into out when it is one and holds no null.
func list[T any](raw json.RawMessage, out *[]T) bool {
	var items []json.RawMessage
	if !one(raw, &items) || items == nil {
		return false
	}
	for _, it := range items {
		if string(it) == "null" {
			return false
		}
	}
	return one(raw, out) && *out != nil
}

// one decodes exactly one JSON value into v, with no unknown member and
// nothing after it.
func one(data []byte, v any) bool {
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	if dec.Decode(v) != nil {
		return false
	}
	return strings.Trim(string(data[dec.InputOffset():]), " \t\r\n") == ""
}

// distinctMembers says the object's top level lists n members, so that a
// member written twice (which a map keeps once) is refused.
func distinctMembers(data []byte, n int) bool {
	dec := json.NewDecoder(strings.NewReader(string(data)))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return false
	}
	count := 0
	for dec.More() {
		if _, err := dec.Token(); err != nil { // the key
			return false
		}
		var skip json.RawMessage
		if dec.Decode(&skip) != nil {
			return false
		}
		count++
	}
	return count == n
}

// ruleName is the answer's name, trimmed, when it is 1 to
// contracts.MaxRuleNameRunes characters with no unwritten rune.
func ruleName(s string) (string, bool) {
	s = strings.TrimSpace(s)
	n := 0
	for _, r := range s {
		if unwritten(r) {
			return "", false
		}
		n++
	}
	return s, n > 0 && n <= contracts.MaxRuleNameRunes
}

// unwritten says r is a rune no answer of the model's should hold: a
// control or format character, or U+FFFD, which stands for bytes that were
// not text.
func unwritten(r rune) bool {
	return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == '\uFFFD'
}

// clean says s holds no unwritten rune.
func clean(s string) bool { return strings.IndexFunc(s, unwritten) < 0 }

// criteria are the answer's criteria as canonical formulas, or why not.
func criteria(raw json.RawMessage) ([]contracts.Formula, Reason) {
	var formulas []json.RawMessage
	if !list(raw, &formulas) {
		return nil, ReasonSchema
	}
	if len(formulas) == 0 || len(formulas) > contracts.MaxRuleCriteria {
		return nil, ReasonCriteria
	}
	out := make([]contracts.Formula, 0, len(formulas))
	model := 0
	for _, fr := range formulas {
		var wf wireFormula
		var groups []json.RawMessage
		if !strictly(fr, &wf, []string{"all"}) || !list(wf.All, &groups) {
			return nil, ReasonSchema
		}
		f := contracts.Formula{V: contracts.FormulaVersion, All: []contracts.Group{}}
		for _, gr := range groups {
			var wg wireGroup
			var conds []json.RawMessage
			if !strictly(gr, &wg, []string{"any"}) || !list(wg.Any, &conds) {
				return nil, ReasonSchema
			}
			g := contracts.Group{Any: []contracts.Condition{}}
			for _, cr := range conds {
				var wc wireCondition
				if !strictly(cr, &wc, []string{"var", "op", "value", "not"}, "value") ||
					(wc.Value == nil && contracts.Operator(wc.Op) != contracts.OpExists) {
					return nil, ReasonSchema
				}
				c := contracts.Condition{Var: contracts.Variable(wc.Var), Op: contracts.Operator(wc.Op), Not: wc.Not}
				if wc.Value != nil {
					c.Value = *wc.Value
				}
				if !clean(c.Value) || !offered(c.Var) {
					return nil, ReasonCriteria
				}
				g.Any = append(g.Any, c)
			}
			f.All = append(f.All, g)
		}
		c, err := query.Canonicalise(f)
		if err != nil || c.Never {
			return nil, ReasonCriteria
		}
		for _, g := range c.Formula.All {
			for _, cond := range g.Any {
				if cond.Op == contracts.OpAbout || cond.Op == contracts.OpMentions {
					model++
				}
				if typed(cond.Op) {
					continue
				}
				if why := single(cond.Value); why != "" {
					return nil, why
				}
			}
		}
		out = append(out, c.Formula)
	}
	if model > contracts.MaxRuleModelConditions {
		return nil, ReasonCriteria
	}
	return out, ""
}

// offered says v is one of the schema's variables.
func offered(v contracts.Variable) bool {
	for _, w := range variables {
		if v == w {
			return true
		}
	}
	return false
}

// removal is the answer's removal, its lists in their canonical order, or
// why not.
func removal(raw json.RawMessage) (*contracts.RuleRemoval, Reason) {
	var wr wireRemoval
	var ps, shapes, topics []string
	if !strictly(raw, &wr, []string{"parts", "shapes", "topics"}) ||
		!list(wr.Parts, &ps) || !list(wr.Shapes, &shapes) || !list(wr.Topics, &topics) {
		return nil, ReasonSchema
	}
	if len(ps)+len(shapes)+len(topics) == 0 || len(topics) > contracts.MaxRuleTopics {
		return nil, ReasonRemoval
	}
	r := &contracts.RuleRemoval{}
	var ok bool
	if r.Parts, ok = inOrder(ps, parts); !ok {
		return nil, ReasonRemoval
	}
	if r.Shapes, ok = inOrder(shapes, contracts.ShapeKinds); !ok {
		return nil, ReasonRemoval
	}
	seen := map[string]bool{}
	for _, t := range topics {
		if !clean(t) {
			return nil, ReasonRemoval
		}
		f := contracts.Formula{V: contracts.FormulaVersion, All: []contracts.Group{{Any: []contracts.Condition{
			{Var: contracts.VarMessage, Op: contracts.OpMentions, Value: t},
		}}}}
		c, err := query.Canonicalise(f)
		if err != nil || c.Never || len(c.Formula.All) != 1 || len(c.Formula.All[0].Any) != 1 {
			return nil, ReasonRemoval
		}
		topic := c.Formula.All[0].Any[0].Value
		if why := single(topic); why != "" {
			return nil, why
		}
		if seen[topic] {
			return nil, ReasonRemoval
		}
		seen[topic] = true
		r.Topics = append(r.Topics, topic)
	}
	return r, ""
}

// inOrder is values in the order of known, or false when one is not known
// or is given twice; nil when there are none.
func inOrder[T ~string](values []string, known []T) ([]T, bool) {
	given := map[string]bool{}
	for _, v := range values {
		if given[v] {
			return nil, false
		}
		given[v] = true
	}
	var out []T
	for _, k := range known {
		if given[string(k)] {
			out = append(out, k)
			delete(given, string(k))
		}
	}
	return out, len(given) == 0
}

// typed says op takes a date or a number, which query.Canonicalise parses
// whole; every other value is text the model wrote.
func typed(op contracts.Operator) bool {
	return op == contracts.OpSince || op == contracts.OpBefore || op == contracts.OpAtLeast || op == contracts.OpBelow
}

// single says why a topic or a text value, canonical, does not name one
// thing as the prompt asks, or "" when it does: JSON's punctuation but the
// comma, or a corner bracket, which the model wrote into broken values
// (ReasonBrokenValue); a disjunction joining alternatives in the corpus's
// languages, a question mark or a comma (ReasonJoinedAlternatives); letters of
// more than one script, CJK's counted as one (ReasonMixedScripts). The
// model joins alternatives into one topic now and then whatever the prompt
// says, which protects less than asked; such an answer is unusable instead,
// and the person writes conditions (ADR 0040, "Words, as built").
func single(s string) Reason {
	if strings.ContainsAny(s, "{}[]\"\\:「」『』") {
		return ReasonBrokenValue
	}
	if strings.ContainsAny(s, "?¿؟？,") {
		return ReasonJoinedAlternatives
	}
	for _, w := range []string{"或", "または"} {
		if strings.Contains(s, w) {
			return ReasonJoinedAlternatives
		}
	}
	for _, w := range strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.Is(unicode.M, r) }) {
		switch w {
		case "or", "o", "ou", "oder", "или":
			return ReasonJoinedAlternatives
		}
	}
	first := ""
	for _, r := range s {
		if !unicode.IsLetter(r) {
			continue
		}
		sc := script(r)
		if sc == "" {
			continue
		}
		if first == "" {
			first = sc
		} else if sc != first {
			return ReasonMixedScripts
		}
	}
	return ""
}

// cjk are the scripts written together in Chinese, Japanese and Korean.
var cjk = []*unicode.RangeTable{unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul, unicode.Bopomofo}

// script names the script of the letter r, CJK's as one; none ("") for a
// letter of no one script (Common or Inherited, as Japanese's long vowel
// mark "ー").
func script(r rune) string {
	if unicode.Is(unicode.Common, r) || unicode.Is(unicode.Inherited, r) {
		return ""
	}
	if unicode.Is(unicode.Latin, r) {
		return "Latin"
	}
	for _, t := range cjk {
		if unicode.Is(t, r) {
			return "CJK"
		}
	}
	for name, t := range unicode.Scripts {
		if unicode.Is(t, r) {
			return name
		}
	}
	return ""
}
