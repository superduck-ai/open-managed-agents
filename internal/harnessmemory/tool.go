package harnessmemory

import (
	"encoding/json"
	"path"
	"strings"

	"github.com/superduck-ai/open-managed-agents/internal/sessionresource"
)

type arguments struct {
	File        string `json:"file_path"`
	Path        string `json:"path"`
	Pattern     string `json:"pattern"`
	Mode        string `json:"output_mode"`
	Content     string `json:"content"`
	Replacement string `json:"new_string"`
}

type Operation struct {
	Tool        string
	Stage       string
	Written     string
	ReturnsText bool
}

func Parse(name string, raw json.RawMessage) (Operation, bool) {
	op := Operation{Tool: strings.ToLower(name)}
	switch op.Tool {
	case "read", "write", "edit", "grep", "glob":
	default:
		return Operation{}, false
	}
	var a arguments
	if json.Unmarshal(raw, &a) != nil {
		return Operation{}, false
	}
	target := a.File
	switch op.Tool {
	case "write", "edit":
		op.Stage = "write"
		op.Written = a.Content
		if op.Tool == "edit" {
			op.Written = a.Replacement
		}
	case "read":
		op.Stage = "read"
		op.ReturnsText = true
	case "grep", "glob":
		op.Stage = "search"
		target = a.Path
		if op.Tool == "glob" && target == "" {
			target = a.Pattern
		}
		op.ReturnsText = op.Tool == "grep" && a.Mode == "content"
	}
	target = path.Clean(target)
	const root = sessionresource.MemoryMountRoot
	if target != root && !strings.HasPrefix(target, root+"/") {
		return Operation{}, false
	}
	return op, true
}
