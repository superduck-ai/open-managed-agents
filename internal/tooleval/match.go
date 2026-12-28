package tooleval

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
)

type Call struct {
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input,omitempty"`
}

type Rule struct {
	Type            string              `json:"type"`
	Mode            string              `json:"mode"`
	Arguments       string              `json:"arguments,omitempty"`
	Calls           []Call              `json:"calls"`
	Keys            map[string][]string `json:"keys,omitempty"`
	Forbidden       []string            `json:"forbidden,omitempty"`
	MaxCalls        int                 `json:"max_calls,omitempty"`
	RequireRecovery int                 `json:"recovery_within,omitempty"`
	ExpectEmpty     bool                `json:"expect_empty,omitempty"`
	ExpectError     bool                `json:"expect_error,omitempty"`
	EmptyFirst      bool                `json:"empty_first,omitempty"`
	Answer          string              `json:"answer,omitempty"`
}

type fields map[string]json.RawMessage

func object(input json.RawMessage) fields {
	var f fields
	if json.Unmarshal(input, &f) != nil {
		return nil
	}
	return f
}

func lookup(f fields, key string) json.RawMessage {
	parts := strings.Split(key, ".")
	v := f[parts[0]]
	for _, k := range parts[1:] {
		v = object(v)[k]
	}
	return v
}

func includes(a, b fields) bool {
	for k, v := range b {
		if !bytes.Equal(a[k], v) {
			return false
		}
	}
	return true
}

func (r Rule) compatible(c, ref Call) bool {
	if c.Name != ref.Name {
		return false
	}
	a, b := object(c.Input), object(ref.Input)
	if keys := r.Keys[c.Name]; len(keys) > 0 {
		for _, key := range keys {
			v := lookup(a, key)
			if len(v) == 0 || !bytes.Equal(v, lookup(b, key)) {
				return false
			}
		}
		return true
	}
	switch r.Arguments {
	case "ignore":
		return true
	case "subset":
		return includes(b, a)
	case "superset":
		return includes(a, b)
	default:
		return len(a) == len(b) && includes(a, b)
	}
}

func (r Rule) match(actual []Call) bool {
	if r.Mode == "strict" {
		return slices.EqualFunc(actual, r.Calls, r.compatible)
	}
	n, m := len(r.Calls), len(actual)
	if r.Mode == "unordered" && n != m {
		return false
	}
	edge := func(i, j int) bool { return r.compatible(actual[j], r.Calls[i]) }
	if r.Mode == "subset" {
		n, m = m, n
		edge = func(i, j int) bool { return r.compatible(actual[i], r.Calls[j]) }
	}
	if n > m {
		return false
	}
	edges := make([][]int, n)
	for i := range n {
		for j := range m {
			if edge(i, j) {
				edges[i] = append(edges[i], j)
			}
		}
	}
	owners := make([]int, m)
	for i := range n {
		if !assign(edges, owners, make([]bool, m), i) {
			return false
		}
	}
	return true
}

func assign(edges [][]int, owners []int, seen []bool, i int) bool {
	for _, j := range edges[i] {
		if seen[j] {
			continue
		}
		seen[j] = true
		if owners[j] == 0 || assign(edges, owners, seen, owners[j]-1) {
			owners[j] = i + 1
			return true
		}
	}
	return false
}
