package emsp

import (
	"strings"

	"github.com/wolffseb/cli-cpms/internal/ocpitest/ocpischema"
)

// check collects the violations of one message, so a handler can decide
// how to answer from whether the message was broken, then record them all.
type check struct {
	e      *EMSP
	dir    Direction
	module string
	call   string
	vs     []Violation
	notes  []string
}

func (e *EMSP) newCheck(dir Direction, module, call string) *check {
	return &check{e: e, dir: dir, module: module, call: call}
}

func (e *EMSP) inboundCheck(in *inbound) *check { return e.newCheck(DirRequest, in.module, in.call) }

func (c *check) fail(rule, ref, path string, value any) {
	c.vs = append(c.vs, Violation{Kind: Broken, Direction: c.dir, Module: c.module, Call: c.call,
		Rule: rule, Ref: ref, Path: path, Value: renderValue(value)})
}

func (c *check) dup(rule, ref string, value any) {
	c.vs = append(c.vs, Violation{Kind: Duplicate, Direction: c.dir, Module: c.module, Call: c.call,
		Rule: rule, Ref: ref, Value: renderValue(value)})
}

func (c *check) note(text string) { c.notes = append(c.notes, text) }

// result adds a validator's findings, with paths under prefix.
func (c *check) result(res ocpischema.Result, prefix string) {
	for _, p := range res.Problems {
		path := p.Path
		switch {
		case prefix == "":
		case path == "" || strings.HasPrefix(path, "["):
			path = prefix + path
		default:
			path = prefix + "." + path
		}
		c.vs = append(c.vs, Violation{Kind: Broken, Direction: c.dir, Module: c.module, Call: c.call,
			Rule: p.Rule, Ref: p.Ref, Path: path, Value: p.Value})
	}
	for _, n := range res.Notes {
		c.notes = append(c.notes, n.String())
	}
}

// broken reports whether any Broken violation was found.
func (c *check) broken() bool {
	for _, v := range c.vs {
		if v.Kind == Broken {
			return true
		}
	}
	return false
}

// summary is the first problem, for a status_message.
func (c *check) summary() string {
	for _, v := range c.vs {
		if v.Kind == Broken {
			s := v.Rule
			if v.Path != "" {
				s = v.Path + ": " + s
			}
			return s
		}
	}
	return ""
}

func (c *check) commit() {
	for _, v := range c.vs {
		c.e.record(v)
	}
	for _, n := range c.notes {
		c.e.note(c.call, n)
	}
}

func renderValue(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	s := canonical(v)
	if len(s) > 120 {
		s = s[:117] + "..."
	}
	return s
}
