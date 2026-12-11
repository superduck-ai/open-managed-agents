package tools

import (
	"slices"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
)

const ExtensionName = "tools"

type ExtensionConfig struct {
	Name        string
	ToolOrder   []string
	Definitions []harness.ToolDefinition
	Pre         []harness.NamedToolPreMiddleware
	Guards      []harness.NamedToolGuard
	Around      []harness.NamedToolExecuteMiddleware
	Post        []harness.NamedToolPostMiddleware
	Observers   []harness.NamedToolObserver
}

type extension struct {
	cfg ExtensionConfig
}

func NewExtension(cfg ExtensionConfig) harness.Extension {
	copied := cfg
	copied.ToolOrder = slices.Clone(cfg.ToolOrder)
	copied.Definitions = slices.Clone(cfg.Definitions)
	copied.Pre = slices.Clone(cfg.Pre)
	copied.Guards = slices.Clone(cfg.Guards)
	copied.Around = slices.Clone(cfg.Around)
	copied.Post = slices.Clone(cfg.Post)
	copied.Observers = slices.Clone(cfg.Observers)
	return extension{cfg: copied}
}

func (e extension) Name() string {
	if e.cfg.Name != "" {
		return e.cfg.Name
	}
	return ExtensionName
}

func (e extension) Register(b *harness.ExtensionBuilder) error {
	if e.cfg.ToolOrder != nil {
		b.SetToolOrder(e.cfg.ToolOrder)
	}
	for _, def := range e.cfg.Definitions {
		b.Tool(def)
	}
	for _, item := range e.cfg.Pre {
		b.UseToolPre(item.Name, item.Priority, item.Middleware)
	}
	for _, item := range e.cfg.Guards {
		b.UseToolGuard(item.Name, item.Guard)
	}
	for _, item := range e.cfg.Around {
		b.UseToolExecute(item.Name, item.Priority, item.Middleware)
	}
	for _, item := range e.cfg.Post {
		b.UseToolPost(item.Name, item.Priority, item.Middleware)
	}
	for _, item := range e.cfg.Observers {
		b.OnToolResult(item.Name, item.Observer)
	}
	return nil
}
