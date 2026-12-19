package config

import (
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
)

func TestHarnessTranscriptConfiguration(t *testing.T) {
	original := newYAMLConfig().resolve().HarnessTranscript
	for _, mutate := range []func(*HarnessTranscriptConfig){
		func(c *HarnessTranscriptConfig) { c.TargetSegmentEntries = 0 },
		func(c *HarnessTranscriptConfig) { c.TargetSegmentEntries = 10001 },
		func(c *HarnessTranscriptConfig) { c.TargetSegmentRawBytes = 0 },
		func(c *HarnessTranscriptConfig) { c.TargetSegmentRawBytes = 16777217 },
		func(c *HarnessTranscriptConfig) { c.IdleSealAfter = 0 },
		func(c *HarnessTranscriptConfig) { c.IdleSealAfter = -time.Second },
		func(c *HarnessTranscriptConfig) { c.OwnerTTL = 4 * time.Minute },
		func(c *HarnessTranscriptConfig) { c.MaxSegmentsPerJob = 0 },
		func(c *HarnessTranscriptConfig) { c.MaxSegmentsPerJob = 101 },
		func(c *HarnessTranscriptConfig) { c.PruneMinAge = 23 * time.Hour },
		func(c *HarnessTranscriptConfig) { c.PruneBatchRows = 0 },
		func(c *HarnessTranscriptConfig) { c.PruneBatchRows = 501 },
		func(c *HarnessTranscriptConfig) { c.PruneMaxRowsPerJob = 0 },
		func(c *HarnessTranscriptConfig) { c.PruneMaxRowsPerJob = 50001 },
	} {
		cfg := original
		mutate(&cfg)
		if ValidateHarnessTranscript(cfg) == nil {
			t.Fatalf("unsafe configuration accepted: %+v", cfg)
		}
	}
	if original.Enabled || !original.DryRun || original.PruneEnabled {
		t.Fatalf("unsafe defaults: %+v", original)
	}
	if original.TargetSegmentEntries != 1000 || original.TargetSegmentRawBytes != 4194304 || original.IdleSealAfter != 24*time.Hour || original.OwnerTTL != 10*time.Minute || original.MaxSegmentsPerJob != 20 || original.PruneMinAge != 168*time.Hour || original.PruneBatchRows != 500 || original.PruneMaxRowsPerJob != 50000 {
		t.Fatalf("incorrect defaults: %+v", original)
	}
	input := newYAMLConfig()
	if err := yaml.Unmarshal([]byte("harness_transcript:\n  enabled: true\n  target_segment_entries: 500\n  owner_ttl: 15m\n"), &input); err != nil {
		t.Fatal(err)
	}
	cfg := input.resolve().HarnessTranscript
	if !cfg.Enabled || !cfg.DryRun || cfg.TargetSegmentEntries != 500 || cfg.OwnerTTL != 15*time.Minute {
		t.Fatalf("configuration mapping: %+v", cfg)
	}
	if err := ValidateHarnessTranscript(cfg); err != nil {
		t.Fatal(err)
	}
}
