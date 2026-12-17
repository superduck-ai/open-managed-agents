package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"
)

func (b *bench) sampleOutage(ctx context.Context, id string, stats *outageStats) {
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		check, cancel := context.WithTimeout(ctx, 225*time.Millisecond)
		info, err := b.stream.Info(check)
		cancel()
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			stats.SampleGaps++
			b.sim.log.add("backlog", id, err.Error())
			continue
		}
		stats.Samples++
		stats.Peak = max(stats.Peak, int(info.State.Msgs))
		b.sim.log.add("backlog", id, queuePoint{At: time.Now(), Messages: info.State.Msgs})
	}
}

func (s *outageStats) evaluate(p *infraProof, rows []outageRequest, fault string) error {
	if p == nil || p.Down.IsZero() || p.Restored.IsZero() {
		return errors.New("missing fault window")
	}
	s.Total = len(rows)
	var latency []int64
	var ends []time.Time
	var first string
	var last time.Time
	for _, r := range rows {
		if r.Failure == "missed arrival" {
			s.Missed++
			continue
		}
		ok := r.FirstError == "" && !r.Accepted.IsZero()
		if ok {
			s.FirstOK++
		}
		if !r.Start.Before(p.Down) && r.Start.Before(p.RestartRequested) {
			s.During++
			if ok {
				s.DuringOK++
			}
			if !r.Completed.IsZero() && r.Completed.Before(p.RestartRequested) {
				s.DuringCompleted++
			}
		}
		if r.Failure != "" || r.Completed.Before(r.Start) || r.Accepted.IsZero() {
			if first == "" {
				first = r.Failure
			}
			continue
		}
		if r.Start.Before(p.Restored) && r.Completed.After(last) {
			last = r.Completed
		}
		if c := p.Combined; ok && c.bufferedReceipt(r, p.Down) {
			c.Buffered++
		}
		if ok {
			p.countOutageStrategies(r)
		}
		s.Verified++
		latency = append(latency, r.Completed.Sub(r.Start).Milliseconds())
		ends = append(ends, r.Completed)
	}
	if len(latency) > 0 {
		s.P99MS = summarize(latency).P99MS
	}
	s.RecoveryMS = max(0, last.Sub(p.Restored).Milliseconds())
	s.PendingPeak = computePendingPeak(rows, ends)
	if !s.valid(fault) || rows[0].Start.After(p.Down) || !rows[len(rows)-1].Start.After(p.Restored) {
		return fmt.Errorf("insufficient outage coverage or failed inputs: %+v %s", s, first)
	}
	return nil
}

func (p *infraProof) countOutageStrategies(r outageRequest) {
	if p.Quorum != nil {
		p.countQuorum(r)
	}
	if p.StreamFull != nil {
		p.countStreamFull(r)
	}
}

func computePendingPeak(rows []outageRequest, ends []time.Time) int {
	slices.SortFunc(ends, time.Time.Compare)
	slices.SortFunc(rows, func(a, b outageRequest) int { return a.Start.Compare(b.Start) })
	peak := 0
	finished := 0
	for i, r := range rows {
		for finished < len(ends) && !ends[finished].After(r.Start) {
			finished++
		}
		peak = max(peak, i+1-finished)
	}
	return peak
}

func (s *outageStats) valid(fault string) bool {
	return s != nil && s.Rate > 0 && s.Total == s.Rate*outageWindow(fault) && s.Verified == s.Total && s.Missed == 0 && s.During >= s.Rate*5 && s.Samples > 0 && s.FirstOK > 0
}

func (s *suite) checkOutages() error {
	cases := s.fixedCases()
	if len(s.Results) != len(cases) || s.ConvergedAt == nil {
		return errors.New("incomplete outage suite")
	}
	for i, r := range s.Results {
		want := i + 1
		if s.combined() {
			want = 1
		}
		if r.Fault != cases[i] || !r.Infra.valid(r.Fault) || !r.Outage.valid(r.Fault) || r.Outage.Rate != s.Rate || len(r.CanaryMS) != want {
			return fmt.Errorf("invalid outage evidence for %s", r.Fault)
		}
	}
	return nil
}

func (s *suite) outageReport() string {
	if s.Profile != "infra-load" {
		return ""
	}
	out := fmt.Sprintf("\n## Infrastructure under load · %d inputs/s\n\n| Fault | First receipt | While stopped | Finished while stopped | Verified | P99 ms | Pending peak | Stream peak | Sample gaps | Recovery ms |\n|---|---|---|---|---|---|---|---|---|---|\n", s.Rate)
	for _, r := range s.Results {
		if m := r.Outage; m != nil {
			out += fmt.Sprintf("| %s | %d/%d | %d/%d | %d | %d/%d | %d | %d | %d | %d | %d |\n", r.Fault, m.FirstOK, m.Total, m.DuringOK, m.During, m.DuringCompleted, m.Verified, m.Total, m.P99MS, m.PendingPeak, m.Peak, m.SampleGaps, m.RecoveryMS)
		}
	}
	return out + "\nP99 includes client retries. Recovery measures time from service readiness until all earlier inputs complete. Stream peaks exclude unavailable samples.\n"
}
