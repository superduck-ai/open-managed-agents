package llmproviders

import (
	"fmt"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/db"
)

func BenchmarkRuntimeModels(b *testing.B) {
	for _, size := range []struct{ providers, models int }{{1, 72}, {10, 100}, {40, 100}} {
		b.Run(fmt.Sprintf("%dx%d", size.providers, size.models), func(b *testing.B) {
			providers := make([]db.LLMProvider, size.providers)
			for i := range providers {
				models := make(db.LLMModels, size.models)
				for j := range models {
					models[j] = db.LLMModel{ID: fmt.Sprintf("vendor/model-%d-%d", i, j)}
				}
				providers[i] = db.LLMProvider{Slug: fmt.Sprintf("provider-%d", i), APIBackend: Messages, Models: models}
			}
			catalog := NewCatalog(providers)
			b.ReportAllocs()
			for b.Loop() {
				models, err := catalog.RuntimeModels(nil)
				if err != nil || len(models) != 2*size.providers*size.models || models["provider-0/vendor/model-0-0"].ID != "vendor/model-0-0" {
					b.Fatalf("模型索引有误：%d，%v", len(models), err)
				}
			}
		})
	}
}
