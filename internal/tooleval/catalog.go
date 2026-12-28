package tooleval

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"slices"
	"sync"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/superduck-ai/open-managed-agents/internal/sandboxtools"
)

const Version = "oma.tool.v1"

type Catalog struct {
	Digest  string   `json:"digest"`
	Names   []string `json:"tools"`
	schemas map[string]*jsonschema.Resolved
	public  map[string]string
}

var Load = sync.OnceValues(func() (*Catalog, error) {
	defs, err := sandboxtools.Definitions()
	if err != nil {
		return nil, err
	}
	data, err := json.Marshal(defs)
	if err != nil {
		return nil, err
	}
	c := &Catalog{Digest: fmt.Sprintf("%x", sha256.Sum256(data)), public: make(map[string]string), schemas: make(map[string]*jsonschema.Resolved)}
	for _, d := range defs {
		var schema jsonschema.Schema
		if err := json.Unmarshal(d.InputSchema, &schema); err != nil {
			return nil, err
		}
		if d.Name == "" || d.Description == "" || d.RemoteName == "" || c.schemas[d.Name] != nil || schema.Type != "object" {
			return nil, errors.New("invalid or duplicate sandbox definition")
		}
		for _, key := range schema.Required {
			if schema.Properties[key] == nil {
				return nil, fmt.Errorf("%s missing required property %s", d.Name, key)
			}
		}
		for key, p := range schema.Properties {
			if p.Description == "" {
				return nil, fmt.Errorf("%s.%s missing description", d.Name, key)
			}
		}
		resolved, err := schema.Resolve(nil)
		if err != nil {
			return nil, err
		}
		c.public[d.RemoteName] = d.Name
		c.schemas[d.Name] = resolved
		c.Names = append(c.Names, d.Name)
	}
	return c, nil
})

func Parse(raw json.RawMessage) (Rule, bool, error) {
	var header struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(raw, &header) != nil || header.Type != Version {
		return Rule{}, false, nil
	}
	var r Rule
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&r); err != nil {
		return Rule{}, true, err
	}
	c, err := Load()
	if err != nil {
		return Rule{}, true, err
	}
	return r, true, c.validate(r)
}

func (r Rule) validateOptions() error {
	if !slices.Contains([]string{"strict", "unordered", "superset", "subset"}, r.Mode) || !slices.Contains([]string{"", "ignore", "exact", "superset", "subset"}, r.Arguments) {
		return errors.New("invalid trajectory or argument mode")
	}
	if r.Calls == nil || len(r.Calls) > 64 || r.MaxCalls < 0 || r.RequireRecovery < 0 || len(r.Calls) == 0 && r.Mode == "superset" {
		return errors.New("invalid tool evaluation bounds")
	}
	if r.RequireRecovery > 0 && (len(r.Calls) == 0 || r.ExpectError) || r.EmptyFirst && (r.RequireRecovery == 0 || r.Calls[0].Name != "Glob") {
		return errors.New("invalid recovery rule")
	}
	if (r.ExpectEmpty || r.ExpectError) && (len(r.Calls) == 0 || r.ExpectError && r.ExpectEmpty || r.RequireRecovery > 0) {
		return errors.New("invalid expected result")
	}
	return nil
}
func (c *Catalog) validate(r Rule) error {
	if err := r.validateOptions(); err != nil {
		return err
	}
	for name, keys := range r.Keys {
		if c.schemas[name] == nil || len(keys) == 0 {
			return errors.New("invalid key override")
		}
	}
	for _, name := range r.Forbidden {
		if c.schemas[name] == nil {
			return errors.New("unknown forbidden tool")
		}
	}
	for i := range r.Calls {
		call := &r.Calls[i]
		if c.schemas[call.Name] == nil || slices.Contains(r.Forbidden, call.Name) {
			return errors.New("unknown or forbidden reference tool")
		}
		if r.Arguments == "ignore" && len(r.Keys[call.Name]) == 0 {
			continue
		}
		if !normalize(call) || !r.compatible(*call, *call) {
			return errors.New("invalid reference arguments")
		}
		if (r.Arguments == "" || r.Arguments == "exact") && len(r.Keys[call.Name]) == 0 && !c.valid(*call) {
			return errors.New("reference violates tool contract")
		}
	}
	return nil
}

func normalize(call *Call) bool {
	var input map[string]any
	dec := json.NewDecoder(bytes.NewReader(call.Input))
	dec.UseNumber()
	if dec.Decode(&input) != nil || input == nil {
		return false
	}
	b, err := json.Marshal(input)
	call.Input = b
	return err == nil
}

func (c *Catalog) valid(call Call) bool {
	s := c.schemas[call.Name]
	var value any
	if s == nil || json.Unmarshal(call.Input, &value) != nil || s.Validate(value) != nil {
		return false
	}
	var args struct {
		FilePath string `json:"file_path"`
		Timeout  *int   `json:"timeout"`
		Start    int    `json:"start_line"`
		End      *int   `json:"end_line"`
	}
	if json.Unmarshal(call.Input, &args) != nil {
		return false
	}
	switch call.Name {
	case "Read", "Write", "Edit":
		return path.IsAbs(args.FilePath) && args.Start >= 0 && (args.End == nil || *args.End >= args.Start)
	case "Bash":
		return args.Timeout == nil || *args.Timeout > 0 && *args.Timeout <= 600
	}
	return true
}
