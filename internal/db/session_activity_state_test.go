package db

import (
	"encoding/json"
	"math"
	"math/rand"
	"slices"
	"testing"
	"time"
)

type activityInterval struct {
	start time.Time
	end   time.Time
}

func offlineUnionMicros(intervals []activityInterval) int64 {
	if len(intervals) == 0 {
		return 0
	}
	sorted := slices.Clone(intervals)
	slices.SortFunc(sorted, func(a, b activityInterval) int {
		if a.start.Before(b.start) {
			return -1
		}
		if a.start.After(b.start) {
			return 1
		}
		return a.end.Compare(b.end)
	})
	var total int64
	curStart, curEnd := sorted[0].start, sorted[0].end
	for _, iv := range sorted[1:] {
		if !iv.end.After(iv.start) {
			continue
		}
		if iv.start.After(curEnd) {
			if curEnd.After(curStart) {
				total += curEnd.Sub(curStart).Microseconds()
			}
			curStart, curEnd = iv.start, iv.end
			continue
		}
		if iv.end.After(curEnd) {
			curEnd = iv.end
		}
	}
	if curEnd.After(curStart) {
		total += curEnd.Sub(curStart).Microseconds()
	}
	return total
}

func offlineSumMicros(intervals []activityInterval) int64 {
	var total int64
	for _, iv := range intervals {
		if iv.end.After(iv.start) {
			total += iv.end.Sub(iv.start).Microseconds()
		}
	}
	return total
}

func TestSessionActivityStateTransitions(t *testing.T) {
	base := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	var sess SessionActivityState
	var a, b ThreadActivityState

	var clamped bool
	sess, a, clamped = sess.ApplyThreadTransition(a, "idle", "running", base)
	if clamped || sess.ActiveThreads != 1 || sess.UnionMicros != 0 || sess.SumMicros != 0 {
		t.Fatalf("after A start: %+v clamped=%v", sess, clamped)
	}
	sess, a, clamped = sess.ApplyThreadTransition(a, "running", "running", base.Add(time.Second))
	if clamped || sess.ActiveThreads != 1 || !sess.LastAt.Equal(base) {
		t.Fatalf("duplicate running should be no-op: %+v", sess)
	}
	sess, b, clamped = sess.ApplyThreadTransition(b, "idle", "running", base.Add(2*time.Second))
	if clamped || sess.ActiveThreads != 2 || sess.UnionMicros != 2_000_000 || sess.SumMicros != 2_000_000 {
		t.Fatalf("after B start: %+v", sess)
	}
	sess, a, clamped = sess.ApplyThreadTransition(a, "running", "idle", base.Add(5*time.Second))
	if clamped || sess.ActiveThreads != 1 || sess.UnionMicros != 5_000_000 || sess.SumMicros != 8_000_000 {
		t.Fatalf("after A idle: %+v", sess)
	}
	sess, a, clamped = sess.ApplyThreadTransition(a, "idle", "idle", base.Add(6*time.Second))
	if clamped || sess.ActiveThreads != 1 || !sess.LastAt.Equal(base.Add(5*time.Second)) {
		t.Fatalf("duplicate idle should be no-op: %+v", sess)
	}
	sess, b, clamped = sess.ApplyThreadTransition(b, "running", "idle", base.Add(8*time.Second))
	if clamped || sess.ActiveThreads != 0 || sess.UnionMicros != 8_000_000 || sess.SumMicros != 11_000_000 {
		t.Fatalf("after B idle: %+v", sess)
	}
	if got := a.ActiveSeconds(base.Add(20*time.Second), "idle", false); got != 5 {
		t.Fatalf("thread A seconds=%g want 5", got)
	}
	if got := b.ActiveSeconds(base.Add(20*time.Second), "idle", false); got != 6 {
		t.Fatalf("thread B seconds=%g want 6", got)
	}
	if got := sess.UnionSeconds(base.Add(20 * time.Second)); got != 8 {
		t.Fatalf("session union seconds=%g want 8", got)
	}
	if got := sess.SumSeconds(base.Add(20 * time.Second)); got != 11 {
		t.Fatalf("session sum seconds=%g want 11", got)
	}
}

func TestSessionActivityStateRandomMonotonicProperty(t *testing.T) {
	rng := rand.New(rand.NewSource(42))
	base := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)

	for trial := 0; trial < 200; trial++ {
		numThreads := 1 + rng.Intn(6)
		threads := make([]ThreadActivityState, numThreads)
		statuses := make([]string, numThreads)
		openStarts := make([]*time.Time, numThreads)
		var intervals []activityInterval
		for i := range statuses {
			statuses[i] = "idle"
		}
		var sess SessionActivityState
		now := base
		steps := 10 + rng.Intn(40)
		for step := 0; step < steps; step++ {
			now = now.Add(time.Duration(rng.Intn(5_000_000)) * time.Microsecond)
			idx := rng.Intn(numThreads)
			nextStatus := "running"
			if rng.Intn(2) == 0 {
				nextStatus = "idle"
			} else if statuses[idx] == "running" && rng.Intn(3) == 0 {
				nextStatus = "rescheduling"
			}
			prevStatus := statuses[idx]
			var clamped bool
			sess, threads[idx], clamped = sess.ApplyThreadTransition(threads[idx], prevStatus, nextStatus, now)
			if clamped {
				t.Fatalf("trial %d step %d unexpected clamp", trial, step)
			}
			if prevStatus != "running" && nextStatus == "running" {
				ts := now
				openStarts[idx] = &ts
			} else if prevStatus == "running" && nextStatus != "running" {
				intervals = append(intervals, activityInterval{start: *openStarts[idx], end: now})
				openStarts[idx] = nil
			}
			statuses[idx] = nextStatus

			checkAt := now.Add(time.Duration(rng.Intn(2_000_000)) * time.Microsecond)
			liveIntervals := slices.Clone(intervals)
			for i, st := range openStarts {
				if st != nil {
					liveIntervals = append(liveIntervals, activityInterval{start: *st, end: checkAt})
				}
			}
			wantUnion := offlineUnionMicros(liveIntervals)
			wantSum := offlineSumMicros(liveIntervals)
			if got := sess.UnionMicrosAt(checkAt); got != wantUnion {
				t.Fatalf("trial %d step %d union got=%d want=%d", trial, step, got, wantUnion)
			}
			if got := sess.SumMicrosAt(checkAt); got != wantSum {
				t.Fatalf("trial %d step %d sum got=%d want=%d", trial, step, got, wantSum)
			}
		}
		finalAt := now.Add(1234 * time.Microsecond)
		sess, _ = sess.CloseAll(finalAt)
		for i, st := range openStarts {
			if st != nil {
				intervals = append(intervals, activityInterval{start: *st, end: finalAt})
				openStarts[i] = nil
			}
		}
		if got, want := sess.UnionMicros, offlineUnionMicros(intervals); got != want {
			t.Fatalf("trial %d closeAll union got=%d want=%d", trial, got, want)
		}
		if got, want := sess.SumMicros, offlineSumMicros(intervals); got != want {
			t.Fatalf("trial %d closeAll sum got=%d want=%d", trial, got, want)
		}
		if sess.ActiveThreads != 0 {
			t.Fatalf("trial %d closeAll active_threads=%d want 0", trial, sess.ActiveThreads)
		}
	}
}

func TestSessionActivityStateClockRegressionClamp(t *testing.T) {
	base := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	var sess SessionActivityState
	var th ThreadActivityState
	var clamped bool
	sess, th, clamped = sess.ApplyThreadTransition(th, "idle", "running", base.Add(10*time.Second))
	if clamped {
		t.Fatal("unexpected clamp on first transition")
	}
	sess, th, clamped = sess.ApplyThreadTransition(th, "running", "idle", base.Add(8*time.Second))
	if !clamped {
		t.Fatal("expected clamp on regressed timestamp")
	}
	if sess.UnionMicros != 0 || sess.SumMicros != 0 || sess.ActiveThreads != 0 || th.ClosedMicros != 0 {
		t.Fatalf("unexpected negative or nonzero state: sess=%+v th=%+v", sess, th)
	}
	if got := sess.UnionSeconds(base.Add(5 * time.Second)); math.Signbit(got) || got != 0 {
		t.Fatalf("expected 0 on regressed read, got %g", got)
	}
}

func TestStripDerivedUsageFields(t *testing.T) {
	raw := json.RawMessage(`{"input_tokens":10,"active_seconds":12.34,"session_active_milliseconds":12340}`)
	cleaned := stripDerivedUsageFields(raw)
	var decoded map[string]any
	if err := json.Unmarshal(cleaned, &decoded); err != nil {
		t.Fatal(err)
	}
	if _, exists := decoded["active_seconds"]; exists {
		t.Fatalf("expected active_seconds stripped: %s", cleaned)
	}
	if decoded["input_tokens"].(float64) != 10 || decoded["session_active_milliseconds"].(float64) != 12340 {
		t.Fatalf("unexpected remaining fields: %s", cleaned)
	}
}
