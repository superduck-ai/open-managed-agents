package compaction_test

import (
	"testing"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/compaction"
)

func TestAutoCompactionWorksViaPublicExtensionAPI(t *testing.T) {
	pipeline, err := harness.NewExtensionBuilder().
		Use(compaction.NewAutoCompactionExtension()).
		Build()
	if err != nil {
		t.Fatal(err)
	}

	post, err := pipeline.RunPostModel(t.Context(), harness.PostModelRequest{
		ContextWindow: 100_000,
		Usage:         &harness.Usage{InputTokens: 78_000, OutputTokens: 2_000},
	})
	if err != nil || !post.RequestCompaction || post.PreCompactionTokens != 80_000 {
		t.Fatalf("auto-compaction decision = (%+v, %v)", post, err)
	}
}
