package config

import (
	"fmt"
	"time"
)

func ValidateHarnessTranscript(cfg HarnessTranscriptConfig) error {
	if cfg.TargetSegmentEntries < 1 || cfg.TargetSegmentEntries > 10000 {
		return fmt.Errorf("harness_transcript requires target_segment_entries in 1..10000")
	}
	if cfg.TargetSegmentRawBytes < 1 || cfg.TargetSegmentRawBytes > 16*1024*1024 {
		return fmt.Errorf("harness_transcript requires target_segment_raw_bytes in 1..16777216")
	}
	if cfg.IdleSealAfter <= 0 {
		return fmt.Errorf("harness_transcript requires positive idle_seal_after")
	}
	if cfg.OwnerTTL < 5*time.Minute {
		return fmt.Errorf("harness_transcript requires owner_ttl >= 5m")
	}
	if cfg.MaxSegmentsPerJob < 1 || cfg.MaxSegmentsPerJob > 100 {
		return fmt.Errorf("harness_transcript requires max_segments_per_job in 1..100")
	}
	return nil
}
