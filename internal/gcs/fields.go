package gcs

import (
	"fmt"
	"strings"
)

// A field mask is the value of the "fields" query parameter of the GCS API:
// comma-separated names, "a/b" for a nested field, "a(b,c)" for several nested
// fields (also of every element of a list), and "*" for everything at that
// level. For example "name,size,items(name,metadata/executable)".

type maskNode struct {
	// children is nil for a leaf, which selects the whole value.
	children map[string]*maskNode
}

// FilterFields returns resource reduced to the fields in mask. An empty mask
// returns the resource unchanged.
func FilterFields(resource map[string]any, mask string) (map[string]any, error) {
	if mask == "" {
		return resource, nil
	}
	p := &maskParser{s: mask}
	root, err := p.list()
	if err != nil {
		return nil, err
	}
	if p.i != len(p.s) {
		return nil, fmt.Errorf("invalid fields mask %q: unexpected %q at position %d", mask, p.s[p.i], p.i)
	}
	out, _ := root.filter(resource).(map[string]any)
	return out, nil
}

type maskParser struct {
	s string
	i int
}

func (p *maskParser) name() string {
	start := p.i
	for p.i < len(p.s) && !strings.ContainsRune(",()/", rune(p.s[p.i])) {
		p.i++
	}
	return p.s[start:p.i]
}

func (p *maskParser) list() (*maskNode, error) {
	n := &maskNode{children: map[string]*maskNode{}}
	for {
		name := p.name()
		if name == "" {
			return nil, fmt.Errorf("invalid fields mask %q: empty field name at position %d", p.s, p.i)
		}
		child, err := p.rest()
		if err != nil {
			return nil, err
		}
		n.children[name] = merge(n.children[name], child)
		if p.i < len(p.s) && p.s[p.i] == ',' {
			p.i++
			continue
		}
		return n, nil
	}
}

// rest parses what may follow a field name: "/name...", "(list)", or nothing.
func (p *maskParser) rest() (*maskNode, error) {
	if p.i >= len(p.s) {
		return &maskNode{}, nil
	}
	switch p.s[p.i] {
	case '/':
		p.i++
		name := p.name()
		if name == "" {
			return nil, fmt.Errorf("invalid fields mask %q: empty field name at position %d", p.s, p.i)
		}
		child, err := p.rest()
		if err != nil {
			return nil, err
		}
		return &maskNode{children: map[string]*maskNode{name: child}}, nil
	case '(':
		p.i++
		n, err := p.list()
		if err != nil {
			return nil, err
		}
		if p.i >= len(p.s) || p.s[p.i] != ')' {
			return nil, fmt.Errorf("invalid fields mask %q: missing ')'", p.s)
		}
		p.i++
		return n, nil
	}
	return &maskNode{}, nil
}

// merge combines two selections of the same field. Selecting a whole value
// beats selecting parts of it.
func merge(a, b *maskNode) *maskNode {
	switch {
	case a == nil:
		return b
	case a.children == nil || b.children == nil:
		return &maskNode{}
	}
	for name, child := range b.children {
		a.children[name] = merge(a.children[name], child)
	}
	return a
}

func (n *maskNode) filter(v any) any {
	if n.children == nil {
		return v
	}
	switch t := v.(type) {
	case map[string]any:
		out := map[string]any{}
		if _, all := n.children["*"]; all {
			for k, x := range t {
				out[k] = x
			}
		}
		for name, child := range n.children {
			if name == "*" {
				continue
			}
			if x, ok := t[name]; ok {
				out[name] = child.filter(x)
			}
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i := range t {
			out[i] = n.filter(t[i])
		}
		return out
	}
	return v
}
