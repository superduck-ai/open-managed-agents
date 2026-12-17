package main

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
)

//go:embed baselines.json
var defaultBaselinesJSON []byte

type BaselineCatalog struct {
	Entries []BaselineThreshold `json:"entries"`
}

type BaselineThreshold struct {
	Profile                   string  `json:"profile"`
	Mode                      string  `json:"mode"`
	Lane                      string  `json:"lane"`
	MaxOverSlot               int     `json:"max_over_slot"`
	MaxOverResumeCap          int     `json:"max_over_resume_cap"`
	MinTurnAtCap              int     `json:"min_turn_at_cap"`
	MinUtilization            float64 `json:"min_utilization"`
	MaxTurnZeroWindows        int     `json:"max_turn_zero_windows"`
	MaxTurnGlobalWaitP99Ms    float64 `json:"max_turn_global_wait_p99_ms"`
	MaxShortZeroWindows       int     `json:"max_short_zero_windows"`
	MaxShortGlobalWaitP99Ms   float64 `json:"max_short_global_wait_p99_ms"`
	MinShortDirectHits        int     `json:"min_short_direct_hits"`
	MinRecoveryCompleted      int     `json:"min_recovery_completed"`
	MaxRepeatInterruptions    int     `json:"max_repeat_interruptions"`
	MaxResumeAfterCancelP99Ms float64 `json:"max_resume_after_cancel_p99_ms"`
}

func loadBaselineCatalog(path string) (BaselineCatalog, error) {
	raw := defaultBaselinesJSON
	if path != "" {
		fileRaw, err := os.ReadFile(path)
		if err != nil {
			return BaselineCatalog{}, err
		}
		raw = fileRaw
	}
	var catalog BaselineCatalog
	if err := json.Unmarshal(raw, &catalog); err != nil {
		return BaselineCatalog{}, err
	}
	return catalog, nil
}

func findBaseline(catalog BaselineCatalog, profile, mode, lane string) (BaselineThreshold, bool) {
	for _, e := range catalog.Entries {
		if e.Profile == profile && e.Mode == mode && e.Lane == lane {
			return e, true
		}
	}
	return BaselineThreshold{}, false
}

func CheckBaseline(summary RunSummary, catalog BaselineCatalog) []string {
	t, ok := findBaseline(catalog, summary.Meta.Profile, summary.Meta.Mode, summary.Meta.Lane)
	if !ok {
		return []string{fmt.Sprintf("no baseline configured for profile=%q mode=%q lane=%q", summary.Meta.Profile, summary.Meta.Mode, summary.Meta.Lane)}
	}
	var failures []string
	if summary.Capacity.OverSlotCount > t.MaxOverSlot {
		failures = append(failures, fmt.Sprintf("over_slot_count %d > %d", summary.Capacity.OverSlotCount, t.MaxOverSlot))
	}
	if summary.Capacity.OverResumeCapCount > t.MaxOverResumeCap {
		failures = append(failures, fmt.Sprintf("over_resume_cap_count %d > %d", summary.Capacity.OverResumeCapCount, t.MaxOverResumeCap))
	}
	if summary.Capacity.TurnAtCap < t.MinTurnAtCap {
		failures = append(failures, fmt.Sprintf("turn_at_cap %d < %d", summary.Capacity.TurnAtCap, t.MinTurnAtCap))
	}
	if summary.Util < t.MinUtilization {
		failures = append(failures, fmt.Sprintf("utilization %.2f%% < %.2f%%", summary.Util, t.MinUtilization))
	}
	if summary.Turn.ZeroWindows > t.MaxTurnZeroWindows {
		failures = append(failures, fmt.Sprintf("turn_zero_windows %d > %d", summary.Turn.ZeroWindows, t.MaxTurnZeroWindows))
	}
	if summary.TurnWaitP99Ms > t.MaxTurnGlobalWaitP99Ms {
		failures = append(failures, fmt.Sprintf("turn_global_wait_p99 %.2fms > %.2fms", summary.TurnWaitP99Ms, t.MaxTurnGlobalWaitP99Ms))
	}
	if summary.Resume.ZeroWindows > t.MaxShortZeroWindows {
		failures = append(failures, fmt.Sprintf("resume_zero_windows %d > %d", summary.Resume.ZeroWindows, t.MaxShortZeroWindows))
	}
	if summary.ShortWaitP99Ms > t.MaxShortGlobalWaitP99Ms {
		failures = append(failures, fmt.Sprintf("short_global_wait_p99 %.2fms > %.2fms", summary.ShortWaitP99Ms, t.MaxShortGlobalWaitP99Ms))
	}
	if summary.ShortDirectHits < t.MinShortDirectHits {
		failures = append(failures, fmt.Sprintf("short_direct_hits %d < %d", summary.ShortDirectHits, t.MinShortDirectHits))
	}
	if summary.RecoveryCompleted < t.MinRecoveryCompleted {
		failures = append(failures, fmt.Sprintf("recovery_completed %d < %d", summary.RecoveryCompleted, t.MinRecoveryCompleted))
	}
	if t.MaxRepeatInterruptions >= 0 && summary.Repeat > t.MaxRepeatInterruptions {
		failures = append(failures, fmt.Sprintf("repeat_interruptions %d > %d", summary.Repeat, t.MaxRepeatInterruptions))
	}
	if t.MaxResumeAfterCancelP99Ms > 0 && summary.ResumeAfterCancel.P99 > t.MaxResumeAfterCancelP99Ms {
		failures = append(failures, fmt.Sprintf("resume_after_cancel_p99 %.2fms > %.2fms", summary.ResumeAfterCancel.P99, t.MaxResumeAfterCancelP99Ms))
	}
	return failures
}
