package main

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

type trafficWindow struct {
	Scans                                 scanSummary
	Publications                          publications
	MeanMessages                          float64
	Name                                  string
	From, Until                           time.Time
	Started, Succeeded, Missed, Completed int
	CompletedPerSec, SuccessPercent       float64
	P50MS, P95MS, P99MS, MaxMS            int64
	Over30s                               int
	Samples                               int
	PeakMessages                          uint64
}

type trafficReport struct {
	VerifiedGaps           int
	PGConfirmed            int
	RecoveredWriters       int
	Handoffs               int
	Rate, PeakConcurrent   int
	Windows                []trafficWindow
	ReceiptsPerReplacement []int
}

func inside(at, from, until time.Time) bool { return !at.Before(from) && at.Before(until) }

func windowStats(name string, from, until time.Time, rows []arrival, points []queuePoint) trafficWindow {
	w := trafficWindow{Name: name, From: from, Until: until}
	var latency []int64
	for _, a := range rows {
		if a.Missed {
			if inside(a.Due, from, until) {
				w.Missed++
			}
			continue
		}
		if a.Failure == "" && inside(a.End, from, until) {
			w.Completed++
		}
		if !inside(a.Start, from, until) {
			continue
		}
		w.Started++
		w.Publications.add(a.Publications)
		if a.Failure == "" {
			if a.End.Sub(a.Start) > 30*time.Second {
				w.Over30s++
			}
			w.Succeeded++
			latency = append(latency, a.End.Sub(a.Start).Milliseconds())
		}
	}
	if len(latency) > 0 {
		stats := summarize(latency)
		w.P50MS, w.P95MS, w.P99MS, w.MaxMS = stats.P50MS, stats.P95MS, stats.P99MS, stats.MaxMS
	}
	if until.After(from) {
		w.CompletedPerSec = float64(w.Completed) / until.Sub(from).Seconds()
	}
	if w.Started > 0 {
		w.SuccessPercent = 100 * float64(w.Succeeded) / float64(w.Started)
	}
	for _, p := range points {
		if inside(p.At, from, until) {
			w.Samples++
			w.MeanMessages += float64(p.Messages)
			w.PeakMessages = max(w.PeakMessages, p.Messages)
		}
	}
	if w.Samples > 0 {
		w.MeanMessages /= float64(w.Samples)
	}
	return w
}

func peakConcurrent(rows []arrival) int {
	var starts, ends []time.Time
	for _, a := range rows {
		if !a.Missed && a.End.After(a.Start) {
			starts = append(starts, a.Start)
			ends = append(ends, a.End)
		}
	}
	slices.SortFunc(starts, time.Time.Compare)
	slices.SortFunc(ends, time.Time.Compare)
	peak, j := 0, 0
	for i, t := range starts {
		for j < len(ends) && !ends[j].After(t) {
			j++
		}
		peak = max(peak, i+1-j)
	}
	return peak
}

func (l *trafficRun) summarize(s *suite, start, rolling, recovery, end time.Time) *trafficReport {
	r := &trafficReport{Rate: s.Rate, PeakConcurrent: peakConcurrent(l.rows)}
	for _, a := range l.rows {
		r.Handoffs += a.Handoffs
		if a.Writer != nil {
			r.PGConfirmed++
			if a.Writer.Recovered {
				r.RecoveredWriters++
			}
		}
	}
	boundaries := []time.Time{start, rolling, recovery, end}
	for i, name := range []string{"before", "rolling", "after"} {
		r.Windows = append(r.Windows, windowStats(name, boundaries[i], boundaries[i+1], l.rows, l.queues))
	}
	for _, result := range s.Results {
		if result.Withheld != "" && verifiedGap(result, l.rows) {
			r.VerifiedGaps++
		}
		for _, step := range result.Replacements {
			n := 0
			for _, a := range l.rows {
				if inside(a.Submitted, step.Signal, step.Ready) && inside(a.Accepted, step.Signal, step.Ready) {
					n++
				}
			}
			r.ReceiptsPerReplacement = append(r.ReceiptsPerReplacement, n)
		}
	}
	return r
}

func (s *suite) checkLoad() error {
	if s.Profile == "crash" {
		if err := s.Traffic.validateCount(crashReplacements() * s.Rounds); err != nil {
			return err
		}
		if s.Traffic.VerifiedGaps != s.Rounds {
			return errors.New("missing confirmed commit gap")
		}
		return nil
	}
	return s.Traffic.validate(s.Rounds)
}

func (r *trafficReport) validate(rounds int) error { return r.validateCount(3 * rounds) }

func (r *trafficReport) validateCount(count int) error {
	if len(r.Windows) != 3 || r.PeakConcurrent < 2 || len(r.ReceiptsPerReplacement) != count || slices.Contains(r.ReceiptsPerReplacement, 0) {
		return errors.New("missing concurrent load or input receipts during replacement")
	}
	for _, w := range r.Windows {
		if w.Started == 0 || w.Missed != 0 || w.Started != w.Succeeded || w.Samples == 0 {
			return fmt.Errorf("%s traffic incomplete: %d/%d success, %d missed, %d samples", w.Name, w.Succeeded, w.Started, w.Missed, w.Samples)
		}
	}
	return nil
}

func (r *trafficReport) markdown() string {
	var out strings.Builder
	fmt.Fprintf(&out, "\n### Concurrent sessions · %d/s · peak %d in flight\n\n", r.Rate, r.PeakConcurrent)
	if r.PGConfirmed > 0 {
		fmt.Fprintf(&out, "PG epoch matched: %d, including %d without commit notification.\n\n", r.PGConfirmed, r.RecoveredWriters)
	}
	covered := 0
	for _, n := range r.ReceiptsPerReplacement {
		if n > 0 {
			covered++
		}
	}
	fmt.Fprintf(&out, "Replacements with new input receipts: %d/%d. Load session handoffs: %d.\n\n", covered, len(r.ReceiptsPerReplacement), r.Handoffs)
	out.WriteString("| Window | Success / started | Success % | Missed | Completed/s | P50 ms | P95 ms | P99 ms | Max ms | Peak messages | >30s |\n|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|\n")
	for _, w := range r.Windows {
		fmt.Fprintf(&out, "| %s | %d/%d | %.2f | %d | %.2f | %d | %d | %d | %d | %d | %d |\n", w.Name, w.Succeeded, w.Started, w.SuccessPercent, w.Missed, w.CompletedPerSec, w.P50MS, w.P95MS, w.P99MS, w.MaxMS, w.PeakMessages, w.Over30s)
	}
	return out.String()
}
