// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package review

import (
	"fmt"
	"sort"
	"strings"

	"github.com/itchyny/gojq"
)

// A misspelt path in a filter is not an error to jq: `.window.kye` is null,
// the check is false for ever, and the step reads as a failure of the game.
// This file walks a filter over the shape of what the app says it reports
// and finds the paths that are not there.

// shape is what is known of a value's form. The zero shape is "anything".
type shape struct {
	kind string // "", object, array, or a scalar's jq type name
	// fields of an object. An open object may have others: it was seen with
	// different fields at different times.
	fields map[string]*shape
	open   bool
	elem   *shape // an array's elements, all as one; nil when none was seen
}

var anything = &shape{}

func shapeOf(v any) *shape {
	switch v := v.(type) {
	case map[string]any:
		s := &shape{kind: "object", fields: map[string]*shape{}}
		for k, e := range v {
			s.fields[k] = shapeOf(e)
		}
		return s
	case []any:
		s := &shape{kind: "array"}
		for _, e := range v {
			if s.elem == nil {
				s.elem = shapeOf(e)
			} else {
				s.elem = s.elem.with(shapeOf(e), true)
			}
		}
		return s
	case nil:
		return anything // null says only that there is nothing now
	case bool:
		return &shape{kind: "boolean"}
	case string:
		return &shape{kind: "string"}
	}
	return &shape{kind: "number"}
}

// with is what is known from two sights of a value. Two sights of one object
// add up; two elements of an array (many) that have different fields say
// that an element may have fields neither showed.
func (s *shape) with(o *shape, many bool) *shape {
	switch {
	case s == nil || s.kind == "":
		return o
	case o == nil || o.kind == "":
		return s
	case s.kind != o.kind:
		return anything
	case s.kind == "object":
		out := &shape{kind: "object", fields: map[string]*shape{}, open: s.open || o.open}
		for k, e := range s.fields {
			out.fields[k] = e
			if o.fields[k] == nil && many {
				out.open = true
			}
		}
		for k, e := range o.fields {
			if s.fields[k] == nil && many {
				out.open = true
			}
			out.fields[k] = e.with(s.fields[k], many)
		}
		return out
	case s.kind == "array":
		return &shape{kind: "array", elem: s.elem.with(o.elem, true)}
	}
	return s
}

// lint walks one filter. It follows what it understands and lets the rest
// be anything, so that what it does report is wrong for certain.
type lint struct {
	root  *shape
	vars  map[string]*shape
	fault map[string]bool
}

// misses are the paths a check's filter reads that a value of shape s does
// not have.
func (c *Check) misses(s *shape) []string {
	if c.query == nil {
		return nil
	}
	l := &lint{root: s, vars: map[string]*shape{"$was": s, "$last": s}, fault: map[string]bool{}}
	l.query(c.query, s)
	var out []string
	for f := range l.fault {
		out = append(out, f)
	}
	sort.Strings(out)
	return out
}

func (l *lint) query(q *gojq.Query, in *shape) *shape {
	if q == nil {
		return in
	}
	if len(q.FuncDefs) > 0 {
		return anything // a filter that defines its own words is not followed
	}
	if q.Term != nil {
		return l.term(q.Term, in)
	}
	left := l.query(q.Left, in)
	if q.Op == gojq.OpPipe {
		if len(q.Patterns) > 0 {
			for _, p := range q.Patterns {
				if p.Name != "" {
					l.vars[p.Name] = left
				}
			}
			return l.query(q.Right, in)
		}
		return l.query(q.Right, left)
	}
	right := l.query(q.Right, in)
	switch q.Op {
	case gojq.OpComma:
		return left.with(right, true)
	case gojq.OpAlt:
		return left.with(right, false)
	case gojq.OpAnd, gojq.OpOr, gojq.OpEq, gojq.OpNe, gojq.OpGt, gojq.OpLt, gojq.OpGe, gojq.OpLe:
		return &shape{kind: "boolean"}
	case gojq.OpAdd:
		return left.with(right, true)
	case gojq.OpSub:
		return left
	}
	return anything
}

func (l *lint) term(t *gojq.Term, in *shape) *shape {
	out := anything
	switch t.Type {
	case gojq.TermTypeIdentity:
		out = in
	case gojq.TermTypeIndex:
		out = l.index(t.Index, in, in)
	case gojq.TermTypeFunc:
		out = l.fn(t.Func, in)
	case gojq.TermTypeQuery:
		out = l.query(t.Query, in)
	case gojq.TermTypeArray:
		out = &shape{kind: "array"}
		if t.Array.Query != nil {
			out.elem = l.query(t.Array.Query, in)
		}
	case gojq.TermTypeObject:
		out = &shape{kind: "object", fields: map[string]*shape{}}
		for _, kv := range t.Object.KeyVals {
			switch {
			case kv.KeyQuery != nil || kv.KeyString != nil && len(kv.KeyString.Queries) > 0:
				out.open = true
				l.query(kv.Val, in)
			case kv.Val != nil:
				name := kv.Key
				if kv.KeyString != nil {
					name = kv.KeyString.Str
				}
				out.fields[name] = l.query(kv.Val, in)
			case strings.HasPrefix(kv.Key, "$"):
				out.fields[kv.Key[1:]] = l.variable(kv.Key)
			default:
				out.fields[kv.Key] = l.field(in, kv.Key)
			}
		}
	case gojq.TermTypeIf:
		l.query(t.If.Cond, in)
		out = l.query(t.If.Then, in).with(l.query(t.If.Else, in), true)
		for _, e := range t.If.Elif {
			l.query(e.Cond, in)
			out = out.with(l.query(e.Then, in), true)
		}
	case gojq.TermTypeTry:
		out = l.query(t.Try.Body, in)
	case gojq.TermTypeNumber, gojq.TermTypeUnary:
		out = &shape{kind: "number"}
	case gojq.TermTypeString, gojq.TermTypeFormat:
		out = &shape{kind: "string"}
	case gojq.TermTypeTrue, gojq.TermTypeFalse:
		out = &shape{kind: "boolean"}
	}
	for _, s := range t.SuffixList {
		switch {
		case s.Iter:
			out = out.each()
		case s.Index != nil:
			out = l.index(s.Index, out, in)
		}
	}
	return out
}

func (s *shape) each() *shape {
	switch s.kind {
	case "array":
		if s.elem != nil {
			return s.elem
		}
	case "object":
		var all *shape
		for _, f := range s.fields {
			all = all.with(f, true)
		}
		if all != nil {
			return all
		}
	}
	return anything
}

func (l *lint) index(i *gojq.Index, on, in *shape) *shape {
	switch {
	case i.Name != "":
		return l.field(on, i.Name)
	case i.Str != nil:
		if len(i.Str.Queries) == 0 {
			return l.field(on, i.Str.Str)
		}
		return on.each()
	case i.IsSlice:
		return on
	}
	l.query(i.Start, in)
	return on.each()
}

func (l *lint) field(on *shape, name string) *shape {
	switch on.kind {
	case "":
		return anything
	case "object":
		if f := on.fields[name]; f != nil {
			return f
		}
		if on.open {
			return anything
		}
		var has []string
		for k := range on.fields {
			has = append(has, k)
		}
		sort.Strings(has)
		l.fault[fmt.Sprintf("there is no .%s: it has %s", name, strings.Join(has, ", "))] = true
		return anything
	}
	l.fault[fmt.Sprintf("there is no .%s: it is one %s", name, on.kind)] = true
	return anything
}

func (l *lint) variable(name string) *shape {
	if v := l.vars[name]; v != nil {
		return v
	}
	return anything
}

func (l *lint) fn(f *gojq.Func, in *shape) *shape {
	if strings.HasPrefix(f.Name, "$") {
		return l.variable(f.Name)
	}
	arg := func(i int, on *shape) *shape { return l.query(f.Args[i], on) }
	switch fmt.Sprintf("%s/%d", f.Name, len(f.Args)) {
	case "map/1":
		return &shape{kind: "array", elem: arg(0, in.each())}
	case "select/1":
		arg(0, in)
		return in
	case "any/1", "all/1":
		arg(0, in.each())
		return &shape{kind: "boolean"}
	case "any/2", "all/2":
		arg(1, arg(0, in))
		return &shape{kind: "boolean"}
	case "sort_by/1", "unique_by/1":
		arg(0, in.each())
		return in
	case "min_by/1", "max_by/1":
		arg(0, in.each())
		return in.each()
	case "group_by/1":
		arg(0, in.each())
		return &shape{kind: "array", elem: in}
	case "first/1", "last/1":
		return arg(0, in)
	case "first/0", "last/0", "min/0", "max/0":
		return in.each()
	case "sort/0", "unique/0", "reverse/0":
		return in
	case "not/0", "contains/1", "test/1", "startswith/1", "endswith/1", "has/1", "inside/1", "index/1", "isempty/1":
		for i := range f.Args {
			arg(i, in)
		}
		return &shape{kind: map[bool]string{true: "number", false: "boolean"}[f.Name == "index"]}
	case "length/0", "fabs/0", "floor/0", "round/0", "ceil/0", "tonumber/0", "abs/0":
		return &shape{kind: "number"}
	case "keys/0":
		return &shape{kind: "array"}
	}
	return anything
}
