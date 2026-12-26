package db

import (
	"bytes"
	"encoding/json"
	"time"
)

type SessionActivityState struct {
	ActiveThreads int        `json:"active_threads"`
	UnionMicros   int64      `json:"union_micros"`
	SumMicros     int64      `json:"sum_micros"`
	LastAt        *time.Time `json:"last_at"`
}

type ThreadActivityState struct {
	RunningSince *time.Time
	ClosedMicros int64
}

func activityLastAtLogValue(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func copyTimePtr(t time.Time) *time.Time {
	v := t.UTC().Truncate(time.Microsecond)
	return &v
}

func cloneTimePtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	v := t.UTC().Truncate(time.Microsecond)
	return &v
}

func sessionActivityDelta(lastAt *time.Time, at time.Time) (int64, time.Time, bool) {
	ts := at.UTC().Truncate(time.Microsecond)
	if lastAt == nil {
		return 0, ts, false
	}
	last := lastAt.UTC().Truncate(time.Microsecond)
	if ts.Before(last) {
		return 0, last, true
	}
	return ts.Sub(last).Microseconds(), ts, false
}

func (s SessionActivityState) clone() SessionActivityState {
	return SessionActivityState{
		ActiveThreads: s.ActiveThreads,
		UnionMicros:   s.UnionMicros,
		SumMicros:     s.SumMicros,
		LastAt:        cloneTimePtr(s.LastAt),
	}
}

func (t ThreadActivityState) clone() ThreadActivityState {
	return ThreadActivityState{
		RunningSince: cloneTimePtr(t.RunningSince),
		ClosedMicros: t.ClosedMicros,
	}
}

func (s SessionActivityState) AdvanceTo(at time.Time) (SessionActivityState, bool) {
	next := s.clone()
	if at.IsZero() {
		return next, false
	}
	delta, nextAt, clamped := sessionActivityDelta(next.LastAt, at)
	if next.ActiveThreads > 0 {
		next.UnionMicros += delta
		next.SumMicros += int64(next.ActiveThreads) * delta
	}
	next.LastAt = &nextAt
	return next, clamped
}

func (s SessionActivityState) ApplyThreadTransition(thread ThreadActivityState, prevStatus, nextStatus string, at time.Time) (SessionActivityState, ThreadActivityState, bool) {
	nextSession := s.clone()
	nextThread := thread.clone()
	wasRunning := prevStatus == "running" || nextThread.RunningSince != nil
	nextRunning := nextStatus == "running"
	if wasRunning == nextRunning {
		return nextSession, nextThread, false
	}
	if at.IsZero() {
		return nextSession, nextThread, false
	}
	ts := at.UTC().Truncate(time.Microsecond)
	nextSession, clamped := nextSession.AdvanceTo(ts)
	if nextRunning {
		nextSession.ActiveThreads++
		nextThread.RunningSince = copyTimePtr(ts)
		return nextSession, nextThread, clamped
	}
	if nextThread.RunningSince != nil {
		start := nextThread.RunningSince.UTC().Truncate(time.Microsecond)
		if ts.After(start) {
			nextThread.ClosedMicros += ts.Sub(start).Microseconds()
		}
		nextThread.RunningSince = nil
	}
	if nextSession.ActiveThreads > 0 {
		nextSession.ActiveThreads--
	}
	return nextSession, nextThread, clamped
}

func (s SessionActivityState) CloseAll(at time.Time) (SessionActivityState, bool) {
	next, clamped := s.AdvanceTo(at)
	next.ActiveThreads = 0
	return next, clamped
}

func (s SessionActivityState) UnionMicrosAt(asOf time.Time) int64 {
	total := s.UnionMicros
	if s.ActiveThreads > 0 && s.LastAt != nil && !asOf.IsZero() {
		delta, _, _ := sessionActivityDelta(s.LastAt, asOf)
		total += delta
	}
	return total
}

func (s SessionActivityState) SumMicrosAt(asOf time.Time) int64 {
	total := s.SumMicros
	if s.ActiveThreads > 0 && s.LastAt != nil && !asOf.IsZero() {
		delta, _, _ := sessionActivityDelta(s.LastAt, asOf)
		total += int64(s.ActiveThreads) * delta
	}
	return total
}

func (s SessionActivityState) UnionSeconds(asOf time.Time) float64 {
	return float64(s.UnionMicrosAt(asOf)) / 1_000_000
}

func (s SessionActivityState) SumSeconds(asOf time.Time) float64 {
	return float64(s.SumMicrosAt(asOf)) / 1_000_000
}

func (t ThreadActivityState) MicrosAt(asOf time.Time, status string, deleted bool) int64 {
	total := t.ClosedMicros
	if t.RunningSince != nil && status == "running" && !deleted && !asOf.IsZero() {
		start := t.RunningSince.UTC().Truncate(time.Microsecond)
		end := asOf.UTC().Truncate(time.Microsecond)
		if end.After(start) {
			total += end.Sub(start).Microseconds()
		}
	}
	return total
}

func (t ThreadActivityState) ActiveSeconds(asOf time.Time, status string, deleted bool) float64 {
	return float64(t.MicrosAt(asOf, status, deleted)) / 1_000_000
}

func overlayActiveSecondsJSON(stored []byte, activeSeconds float64) json.RawMessage {
	fields := map[string]json.RawMessage{}
	if len(stored) > 0 {
		_ = json.Unmarshal(stored, &fields)
	}
	encoded, err := json.Marshal(activeSeconds)
	if err != nil {
		return bytes.Clone(stored)
	}
	fields["active_seconds"] = encoded
	out, err := json.Marshal(fields)
	if err != nil {
		return bytes.Clone(stored)
	}
	return out
}

func stripDerivedUsageFields(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return json.RawMessage(`{}`)
	}
	fields := map[string]json.RawMessage{}
	if err := json.Unmarshal(raw, &fields); err != nil {
		return bytes.Clone(raw)
	}
	if _, ok := fields["active_seconds"]; !ok {
		return bytes.Clone(raw)
	}
	delete(fields, "active_seconds")
	out, err := json.Marshal(fields)
	if err != nil {
		return bytes.Clone(raw)
	}
	return out
}
