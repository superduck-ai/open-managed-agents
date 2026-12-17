package pooltrace

import (
	"runtime"
	"strings"
)

func workOperation() string {
	var pcs [48]uintptr
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs[:])])
	for {
		f, more := frames.Next()
		if name, ok := strings.CutPrefix(f.Function, "github.com/superduck-ai/open-managed-agents/internal/db."); ok && !strings.HasSuffix(f.File, ".gen.go") {
			return name
		}
		if !more {
			return "unknown"
		}
	}
}
