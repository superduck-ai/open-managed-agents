package harnessworker

import (
	"fmt"
	"slices"

	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
)

type cachedModelPrefix struct {
	system string
	tools  []cloudharness.ToolSchema
}

type threadPrefixCache = lru.Cache[cloudharness.ThreadID, cachedModelPrefix]

func newThreadPrefixCache(limit int) *threadPrefixCache {
	cache, err := lru.New[cloudharness.ThreadID, cachedModelPrefix](limit)
	if err != nil {
		panic(fmt.Sprintf("create thread prefix cache: %v", err))
	}
	return cache
}

func (p cachedModelPrefix) clone() cachedModelPrefix {
	p.tools = slices.Clone(p.tools)
	for i := range p.tools {
		p.tools[i].InputSchema = slices.Clone(p.tools[i].InputSchema)
	}
	return p
}

func (w *Worker) recordThreadPrefix(threadID cloudharness.ThreadID, system string, tools []cloudharness.ToolSchema) {
	if w == nil || w.threadPrefixes == nil || threadID == "" {
		return
	}
	w.threadPrefixes.Add(threadID, cachedModelPrefix{system: system, tools: tools}.clone())
}

func (w *Worker) threadPrefix(threadID cloudharness.ThreadID) cachedModelPrefix {
	if w == nil || w.threadPrefixes == nil || threadID == "" {
		return cachedModelPrefix{}
	}
	prefix, _ := w.threadPrefixes.Get(threadID)
	return prefix.clone()
}

func (w *Worker) resolveCompactionPrefix(threadID cloudharness.ThreadID, history []cloudharness.Message) cachedModelPrefix {
	prefix := w.threadPrefix(threadID)
	if prefix.system != "" && len(prefix.tools) > 0 {
		return prefix
	}
	if header, ok := cloudharness.LatestRequestHeader(history); ok && header != nil {
		if prefix.system == "" {
			prefix.system = header.System
		}
		if len(prefix.tools) == 0 && len(header.Tools) > 0 {
			prefix.tools = header.Tools
		}
	}
	return prefix.clone()
}
