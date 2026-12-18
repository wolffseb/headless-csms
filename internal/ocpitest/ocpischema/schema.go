// Package ocpischema checks OCPI 2.3.0 objects against the specification
// text: required fields, JSON types, string lengths and character sets
// (string(n), CiString(n)), enums, the DateTime and number formats, and the
// cross-field rules the spec states for an object.
//
// It is test tooling: the mock eMSP in internal/ocpitest/emsp runs every
// object it sees through it. Each object is a data-driven Object: a list of
// Fields, each with a cardinality and a Type, plus Rules for what one field
// cannot say alone. Every Field and Rule cites the section of the spec it
// comes from as "file § heading", so a Problem names the sentence it
// enforces.
//
// Unknown fields are not problems. transport_and_format.asciidoc § Non-specified
// JSON fields: "An OCPI Platform SHALL NOT reject request or response payloads
// based on the presence of JSON object field names that are not documented in
// this specification." They come back as Notes, which a test may read (a
// misspelt optional field shows up there) but which never fail it.
package ocpischema

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// Problem is one way a value breaks the specification.
type Problem struct {
	// Path is where in the value, e.g. "cdr_token.uid" or
	// "charging_periods[1].dimensions[0].volume"; empty for the value itself.
	Path string
	// Rule says what is wrong.
	Rule string
	// Ref is the spec section, as "file § heading".
	Ref string
	// Value is the offending value as JSON, cut short when long; empty when
	// the problem is that something is missing.
	Value string
}

func (p Problem) String() string {
	s := p.Rule
	if p.Path != "" {
		s = p.Path + ": " + s
	}
	if p.Value != "" {
		s += " (got " + p.Value + ")"
	}
	return s + " [" + p.Ref + "]"
}

// Note is something worth knowing that the spec allows, such as a field it
// does not define.
type Note struct {
	Path string
	Text string
}

func (n Note) String() string { return n.Path + ": " + n.Text }

// Result is what one validation found.
type Result struct {
	Problems []Problem
	Notes    []Note
}

// OK reports whether nothing broke the spec.
func (r Result) OK() bool { return len(r.Problems) == 0 }

// Merge appends other's findings to r.
func (r *Result) Merge(other Result) {
	r.Problems = append(r.Problems, other.Problems...)
	r.Notes = append(r.Notes, other.Notes...)
}

func (r Result) String() string {
	var b strings.Builder
	for _, p := range r.Problems {
		b.WriteString(p.String())
		b.WriteByte('\n')
	}
	return b.String()
}

// Card is a field's cardinality as the spec tables write it.
type Card int

const (
	// One is "1": required, exactly one.
	One Card = iota
	// Optional is "?": zero or one.
	Optional
	// Many is "*": an optional list.
	Many
	// OneOrMore is "+": a list with at least one element.
	OneOrMore
)

// Field is one property of an Object.
type Field struct {
	Name string
	Card Card
	Type Type
	// Ref overrides the Object's Ref for this field's problems.
	Ref string
}

// Rule is a cross-field check. It reports through c, with paths relative
// to the object (c prefixes them).
type Rule func(c *Checker, obj map[string]any)

// Object is an OCPI class or object.
type Object struct {
	Name   string
	Ref    string
	Fields []Field
	Rules  []Rule
}

// Type checks one JSON value.
type Type interface {
	check(c *Checker, path string, v any)
}

// Checker collects what a validation finds. Rules use its methods.
type Checker struct {
	prefix string
	res    *Result
}

// Fail records a problem at path (relative to the object being checked).
func (c *Checker) Fail(path, rule, ref string, value any) {
	c.res.Problems = append(c.res.Problems, Problem{
		Path: join(c.prefix, path), Rule: rule, Ref: ref, Value: render(value),
	})
}

// Missing records a missing value at path.
func (c *Checker) Missing(path, rule, ref string) {
	c.res.Problems = append(c.res.Problems, Problem{Path: join(c.prefix, path), Rule: rule, Ref: ref})
}

// Notef records a note at path.
func (c *Checker) Notef(path, format string, args ...any) {
	c.res.Notes = append(c.res.Notes, Note{Path: join(c.prefix, path), Text: fmt.Sprintf(format, args...)})
}

func join(prefix, path string) string {
	switch {
	case prefix == "":
		return path
	case path == "":
		return prefix
	case strings.HasPrefix(path, "["):
		return prefix + path
	default:
		return prefix + "." + path
	}
}

// render shows a value the way it was on the wire, cut at 120 bytes.
func render(v any) string {
	if v == nil {
		return ""
	}
	var s string
	if b, err := json.Marshal(v); err == nil {
		s = string(b)
	} else {
		s = fmt.Sprint(v)
	}
	if len(s) > 120 {
		s = s[:117] + "..."
	}
	return s
}

// Decode reads raw JSON the way the validators expect it: numbers kept as
// json.Number, so a number's digits are checked as sent.
func Decode(raw []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if dec.More() {
		return nil, fmt.Errorf("unexpected data after the JSON value")
	}
	return v, nil
}

// Validate checks v (as Decode returns it) as a whole object.
func (o *Object) Validate(v any) Result {
	var res Result
	c := &Checker{res: &res}
	o.check(c, "", v)
	return res
}

// ValidateJSON decodes raw and checks it as a whole object.
func (o *Object) ValidateJSON(raw []byte) Result {
	v, err := Decode(raw)
	if err != nil {
		return Result{Problems: []Problem{{Rule: "not valid JSON: " + err.Error(), Ref: refStatusCodes}}}
	}
	return o.Validate(v)
}

// ValidatePatch checks v as the body of a PATCH: only the fields present
// are checked, cross-field rules are skipped (the other half of a pair may
// be unchanged), and last_updated is required, as every module with a PATCH
// says: "Any request to the PATCH method SHALL contain the last_updated
// field."
func (o *Object) ValidatePatch(v any, ref string) Result {
	var res Result
	c := &Checker{res: &res}
	m, ok := v.(map[string]any)
	if !ok {
		c.Fail("", "a PATCH body must be a JSON object", ref, v)
		return res
	}
	if _, ok := m["last_updated"]; !ok || m["last_updated"] == nil {
		c.Missing("last_updated", "a PATCH must contain last_updated", ref)
	}
	o.fields(c, m, true)
	return res
}

// ValidateList checks v as a JSON array of the object.
func (o *Object) ValidateList(v any) Result {
	var res Result
	c := &Checker{res: &res}
	list, ok := v.([]any)
	if !ok {
		c.Fail("", "expected a JSON array of "+o.Name, refResponseFormat, v)
		return res
	}
	for i, e := range list {
		o.check(&Checker{prefix: fmt.Sprintf("[%d]", i), res: &res}, "", e)
	}
	return res
}

func (o *Object) check(c *Checker, path string, v any) {
	m, ok := v.(map[string]any)
	if !ok {
		c.Fail(path, o.Name+" must be a JSON object", o.Ref, v)
		return
	}
	sub := &Checker{prefix: join(c.prefix, path), res: c.res}
	o.fields(sub, m, false)
	for _, r := range o.Rules {
		r(sub, m)
	}
}

func (o *Object) fields(c *Checker, m map[string]any, patch bool) {
	known := make(map[string]bool, len(o.Fields))
	for _, f := range o.Fields {
		known[f.Name] = true
		ref := f.Ref
		if ref == "" {
			ref = o.Ref
		}
		v, present := m[f.Name]
		if v == nil {
			// JSON null is an absent value: "Fields that are not specified
			// may be considered as null values."
			present = false
		}
		if !present {
			if !patch && (f.Card == One || f.Card == OneOrMore) {
				c.Missing(f.Name, fmt.Sprintf("required field %s of %s is missing", f.Name, o.Name), ref)
			}
			continue
		}
		switch f.Card {
		case One, Optional:
			f.Type.check(c, f.Name, v)
		case Many, OneOrMore:
			list, ok := v.([]any)
			if !ok {
				c.Fail(f.Name, fmt.Sprintf("%s of %s must be a JSON array (cardinality %s)", f.Name, o.Name, f.Card), ref, v)
				continue
			}
			if f.Card == OneOrMore && len(list) == 0 {
				c.Fail(f.Name, fmt.Sprintf("%s of %s must hold at least one element (cardinality +)", f.Name, o.Name), ref, v)
			}
			for i, e := range list {
				f.Type.check(c, fmt.Sprintf("%s[%d]", f.Name, i), e)
			}
		}
	}
	var unknown []string
	for k := range m {
		if !known[k] {
			unknown = append(unknown, k)
		}
	}
	sort.Strings(unknown)
	for _, k := range unknown {
		c.Notef(k, "field not defined for %s in OCPI 2.3.0 (allowed: non-specified JSON fields)", o.Name)
	}
}

func (c Card) String() string {
	switch c {
	case One:
		return "1"
	case Optional:
		return "?"
	case Many:
		return "*"
	default:
		return "+"
	}
}

// Field returns the named field's definition, for tests and for callers
// that check one field alone.
func (o *Object) Field(name string) (Field, bool) {
	for _, f := range o.Fields {
		if f.Name == name {
			return f, true
		}
	}
	return Field{}, false
}

// CheckValue checks one value against a Type, for a value that is not
// inside an object (a header, a URL segment, a query parameter).
func CheckValue(t Type, path string, v any) Result {
	var res Result
	t.check(&Checker{res: &res}, path, v)
	return res
}

// CheckRule runs one cross-field rule on an object, for rules that hold on
// a partial object (a PATCH body).
func CheckRule(r Rule, m map[string]any) Result {
	var res Result
	r(&Checker{res: &res}, m)
	return res
}
