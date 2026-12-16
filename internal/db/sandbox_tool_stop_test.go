package db

import (
	"errors"
	"testing"
	"time"
)

func TestSandboxStopGraceResultOrdering(t *testing.T) {
	now := time.Date(2026, time.December, 16, 0, 0, 0, 0, time.UTC)
	success, stop := "success", "stop"
	size := int64(10)
	done := SandboxToolCallReport{Event: "succeeded", Result: []byte(`{"ok":true}`), ResultSHA256: &success, ResultBytes: &size}
	for _, reason := range []string{"user", "deadline"} {
		interrupted := SandboxToolCallReport{Event: "interrupted", Reason: "stop_requested", Result: []byte(`{"ok":false}`), ResultSHA256: &stop, ResultBytes: &size}
		if reason == "deadline" {
			interrupted.Reason = "deadline"
		}
		for _, tc := range []struct {
			name, want    string
			offset        time.Duration
			first, second SandboxToolCallReport
		}{
			{"at-grace", "lost", 0, done, interrupted},
			{"past-grace", "lost", time.Microsecond, interrupted, done},
			{"stop-first", "cancelled", -time.Microsecond, interrupted, done},
			{"success-first", "succeeded", -time.Microsecond, done, interrupted},
		} {
			t.Run(reason+"/"+tc.name, func(t *testing.T) {
				row := sandboxToolCallRow{State: "running", DeadlineAt: now.Add(time.Minute), Attempt: 1}
				if reason == "user" {
					stopSandboxToolCall(&row, reason, now)
				} else {
					row.DeadlineAt = now
					expireSandboxToolCall(&row, now)
				}
				if row.State != "cancel_requested" || row.StopGraceUntil == nil || row.CancelReason == nil || *row.CancelReason != reason {
					t.Fatal(row.State)
				}
				at := row.StopGraceUntil.Add(tc.offset)
				if err := applySandboxToolCallReport(&row, tc.first, at); err != nil {
					t.Fatal(err)
				}
				if err := applySandboxToolCallReport(&row, tc.second, at.Add(time.Second)); !errors.Is(err, ErrToolCallConflict) {
					t.Fatalf("conflict: %v", err)
				}
				if err := applySandboxToolCallReport(&row, tc.first, at.Add(2*time.Second)); err != nil {
					t.Fatal(err)
				}
				if row.State != tc.want || row.FinishedAt == nil || !row.FinishedAt.Equal(at) || row.Attempt != 1 {
					t.Fatalf("unexpected state %+v", row)
				}
				if tc.want == "lost" {
					if len(row.Result) != 0 || string(row.LateResult) != string(tc.first.Result) {
						t.Fatal("late result not audit-only")
					}
				} else if len(row.LateResult) != 0 || string(row.Result) != string(tc.first.Result) {
					t.Fatal("first result changed")
				}
			})
		}
	}
}
