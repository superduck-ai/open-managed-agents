package main

import (
	"bufio"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
)

type Quantiles struct {
	N   int     `json:"n"`
	P50 float64 `json:"p50"`
	P95 float64 `json:"p95"`
	P99 float64 `json:"p99"`
	Max float64 `json:"max"`
}

type LaneRate struct {
	MinPerSec   int     `json:"min"`
	MaxGapMs    float64 `json:"maxGap"`
	ZeroWindows int     `json:"zero"`
}

type GroupMetrics struct {
	Kind        string    `json:"kind"`
	Ms          int64     `json:"ms"`
	N           int       `json:"n"`
	SlotPercent float64   `json:"slotPercent"`
	Wait        Quantiles `json:"wait"`
	Start       Quantiles `json:"start"`
	Direct      Quantiles `json:"direct"`
	Elapsed     Quantiles `json:"elapsed"`
	Handoffs    int       `json:"handoffs"`
}

type WorkerCapacity struct {
	Peak            int   `json:"peak"`
	ResumePeak      int   `json:"resumePeak"`
	AtCapMicros     int64 `json:"atCap"`
	TurnStartsAtCap int   `json:"turnStartsAtCap"`
}

type CapacitySummary struct {
	Workers            map[string]WorkerCapacity `json:"workers"`
	CapPercent         float64                   `json:"capPercent"`
	TurnAtCap          int                       `json:"turnAtCap"`
	MaxWorkerPeak      int                       `json:"maxWorkerPeak"`
	MaxWorkerResume    int                       `json:"maxWorkerResumePeak"`
	OverSlotCount      int                       `json:"overSlotCount"`
	OverResumeCapCount int                       `json:"overResumeCapCount"`
}

type RestartSummary struct {
	Old       string  `json:"old"`
	Drained   int     `json:"drained"`
	Cancelled int     `json:"cancelled"`
	ExitSec   float64 `json:"exitMs"`
	FirstSec  float64 `json:"firstMs"`
}

type CancelRecord struct {
	ID     string `json:"id"`
	Kind   string `json:"kind"`
	Ms     int64  `json:"ms"`
	Old    string `json:"old"`
	New    string `json:"new"`
	Signal int64  `json:"signal"`
	Cancel int64  `json:"cancel"`
	Next   int64  `json:"next"`
	Wasted int64  `json:"wasted"`
	Done   int64  `json:"done"`
}

type RunMeta struct {
	Workers    int    `json:"workers"`
	Slots      int    `json:"slots"`
	ResumesCap int    `json:"resumesCap"`
	ShortMs    int64  `json:"shortMs"`
	MediumMs   int64  `json:"mediumMs"`
	LongMs     int64  `json:"longMs"`
	Profile    string `json:"profile"`
	Mode       string `json:"mode"`
	Lane       string `json:"lane"`
	Sources    int    `json:"sources"`
	Share      int    `json:"share"`
	WarmupMs   int64  `json:"warmupMs"`
	DurationMs int64  `json:"durationMs"`
}

type RunSummary struct {
	Meta               RunMeta          `json:"meta"`
	Total              int              `json:"total"`
	Measured           int              `json:"n"`
	Util               float64          `json:"util"`
	PerSec             float64          `json:"perSec"`
	Capacity           CapacitySummary  `json:"capacity"`
	Direct             int              `json:"direct"`
	Eligible           int              `json:"eligible"`
	Turn               LaneRate         `json:"turn"`
	Resume             LaneRate         `json:"resume"`
	Groups             []GroupMetrics   `json:"groups"`
	TurnWaitP99Ms      float64          `json:"turnWaitP99Ms"`
	ShortWaitP99Ms     float64          `json:"shortWaitP99Ms"`
	ShortDirectHits    int              `json:"shortDirectHits"`
	RecoveryCompleted  int              `json:"recoveryCompleted"`
	Cancels            []CancelRecord   `json:"cancels"`
	Repeat             int              `json:"repeat"`
	MaxAttempts        int              `json:"maxAttempts"`
	BeforeStart        int              `json:"beforeStart"`
	Restarts           []RestartSummary `json:"restarts"`
	ResumeAfterCancel  Quantiles        `json:"resumeAfterCancel"`
	ResumeAfterSignal  Quantiles        `json:"resumeAfterSignal"`
	InterruptedSec     float64          `json:"interruptedTime"`
	AffectedCompletion Quantiles        `json:"affectedCompletion"`
	AffectedIDs        int              `json:"affectedIDs"`
}

type csvAttempt struct {
	start    int64
	queued   int64
	delivery int64
	worker   string
	finish   int64
	kind     string
	ms       int64
	overlap  int64
}

type csvItem struct {
	id       string
	sent     int64
	kind     string
	allowed  bool
	direct   bool
	source   int
	ms       int64
	done     int64
	worker   string
	attempts []csvAttempt
	cancels  map[string]int64
}

type parsedCSV struct {
	meta  RunMeta
	begin int64
	end   int64
	stops map[string]int64
	exits map[string]int64
	items map[string]*csvItem
	order []string
}

func defaultRunMeta() RunMeta {
	return RunMeta{
		Workers:    4,
		Slots:      64,
		ResumesCap: 51,
		ShortMs:    250,
		MediumMs:   5000,
		LongMs:     30000,
	}
}

func durationForHexID(id string, meta RunMeta) int64 {
	clean := strings.ReplaceAll(id, "-", "")
	if len(clean) >= 2 {
		if raw, err := hex.DecodeString(clean[:2]); err == nil && len(raw) == 1 {
			switch raw[0] {
			case 0:
				return meta.LongMs
			case 1:
				return meta.MediumMs
			}
		}
	}
	return meta.ShortMs
}

func parseCSVFile(path string) (*parsedCSV, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	parsed := &parsedCSV{
		meta:  defaultRunMeta(),
		stops: make(map[string]int64),
		exits: make(map[string]int64),
		items: make(map[string]*csvItem),
	}

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		if err := applyCSVLine(parsed, line); err != nil {
			return nil, err
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if parsed.begin == 0 || parsed.end <= parsed.begin {
		return nil, fmt.Errorf("invalid csv measurement window [%d, %d)", parsed.begin, parsed.end)
	}
	return parsed, nil
}

func applyCSVLine(p *parsedCSV, line string) error {
	parts := strings.Split(line, ",")
	if len(parts) < 3 {
		return fmt.Errorf("malformed csv line %q", line)
	}
	switch parts[0] {
	case "meta":
		return applyMetaLine(&p.meta, parts)
	case "window":
		b, err := strconv.ParseInt(parts[1], 10, 64)
		if err != nil {
			return err
		}
		e, err := strconv.ParseInt(parts[2], 10, 64)
		if err != nil {
			return err
		}
		p.begin = b
		p.end = e
		return nil
	case "stop":
		ts, err := strconv.ParseInt(parts[2], 10, 64)
		if err != nil {
			return err
		}
		p.stops[parts[1]] = ts
		return nil
	case "exit":
		ts, err := strconv.ParseInt(parts[2], 10, 64)
		if err != nil {
			return err
		}
		p.exits[parts[1]] = ts
		return nil
	case "launch":
		return nil
	default:
		return applyItemLine(p, parts)
	}
}

func applyMetaLine(m *RunMeta, parts []string) error {
	if len(parts) < 14 {
		return fmt.Errorf("malformed meta line: %v", parts)
	}
	var err error
	if m.Workers, err = strconv.Atoi(parts[1]); err != nil {
		return err
	}
	if m.Slots, err = strconv.Atoi(parts[2]); err != nil {
		return err
	}
	if m.ResumesCap, err = strconv.Atoi(parts[3]); err != nil {
		return err
	}
	if m.ShortMs, err = strconv.ParseInt(parts[4], 10, 64); err != nil {
		return err
	}
	if m.MediumMs, err = strconv.ParseInt(parts[5], 10, 64); err != nil {
		return err
	}
	if m.LongMs, err = strconv.ParseInt(parts[6], 10, 64); err != nil {
		return err
	}
	m.Profile = parts[7]
	m.Mode = parts[8]
	m.Lane = parts[9]
	if m.Sources, err = strconv.Atoi(parts[10]); err != nil {
		return err
	}
	if m.Share, err = strconv.Atoi(parts[11]); err != nil {
		return err
	}
	if m.WarmupMs, err = strconv.ParseInt(parts[12], 10, 64); err != nil {
		return err
	}
	if m.DurationMs, err = strconv.ParseInt(parts[13], 10, 64); err != nil {
		return err
	}
	return nil
}

func applyItemLine(p *parsedCSV, parts []string) error {
	id := parts[1]
	item, ok := p.items[id]
	if !ok {
		item = &csvItem{id: id, cancels: make(map[string]int64)}
		p.items[id] = item
		p.order = append(p.order, id)
	}
	switch parts[0] {
	case "send":
		if len(parts) < 7 || item.sent != 0 {
			return fmt.Errorf("invalid send line %v", parts)
		}
		ts, err := strconv.ParseInt(parts[2], 10, 64)
		if err != nil {
			return err
		}
		src, err := strconv.Atoi(parts[6])
		if err != nil {
			return err
		}
		item.sent = ts
		item.kind = parts[3]
		item.allowed = parts[4] == "true"
		item.direct = parts[5] == "true"
		item.source = src
		item.ms = durationForHexID(id, p.meta)
	case "start":
		if len(parts) < 6 {
			return fmt.Errorf("invalid start line %v", parts)
		}
		start, err := strconv.ParseInt(parts[2], 10, 64)
		if err != nil {
			return err
		}
		queued, err := strconv.ParseInt(parts[3], 10, 64)
		if err != nil {
			return err
		}
		delivery, err := strconv.ParseInt(parts[4], 10, 64)
		if err != nil {
			return err
		}
		item.attempts = append(item.attempts, csvAttempt{
			start:    start,
			queued:   queued,
			delivery: delivery,
			worker:   parts[5],
		})
	case "cancel":
		if len(parts) < 4 {
			return fmt.Errorf("invalid cancel line %v", parts)
		}
		ts, err := strconv.ParseInt(parts[2], 10, 64)
		if err != nil {
			return err
		}
		worker := parts[3]
		if _, exists := item.cancels[worker]; exists {
			return fmt.Errorf("duplicate cancel for %s on %s", id, worker)
		}
		item.cancels[worker] = ts
	case "done":
		if len(parts) < 4 || item.done != 0 {
			return fmt.Errorf("invalid done line %v", parts)
		}
		ts, err := strconv.ParseInt(parts[2], 10, 64)
		if err != nil {
			return err
		}
		item.done = ts
		item.worker = parts[3]
	default:
		return fmt.Errorf("unknown csv event %q", parts[0])
	}
	return nil
}

func AnalyzeCSV(path string) (RunSummary, error) {
	p, err := parseCSVFile(path)
	if err != nil {
		return RunSummary{}, err
	}
	attempts, cancels, busy, measured, err := buildAttemptsAndValidate(p)
	if err != nil {
		return RunSummary{}, err
	}
	capSummary := computeCapacity(attempts, p.begin, p.end, p.meta)
	windowMicros := float64(p.end - p.begin)
	size := float64(p.meta.Workers*p.meta.Slots) * windowMicros
	summary := buildRunSummary(p, attempts, cancels, measured, busy, size, windowMicros, capSummary)
	return summary, nil
}

func buildAttemptsAndValidate(p *parsedCSV) ([]csvAttempt, []CancelRecord, int64, []*csvItem, error) {
	var attempts []csvAttempt
	var cancels []CancelRecord
	var busy int64
	var measured []*csvItem
	for _, id := range p.order {
		item := p.items[id]
		slices.SortFunc(item.attempts, func(a, b csvAttempt) int {
			if a.start < b.start {
				return -1
			}
			if a.start > b.start {
				return 1
			}
			return 0
		})
		if err := validateItem(item); err != nil {
			return nil, nil, 0, nil, err
		}
		for i := range item.attempts {
			att := &item.attempts[i]
			var finish int64
			if i+1 < len(item.attempts) {
				var ok bool
				finish, ok = item.cancels[att.worker]
				if !ok {
					return nil, nil, 0, nil, fmt.Errorf("missing cancel timestamp for %s on %s", item.id, att.worker)
				}
			} else {
				finish = item.done
			}
			if finish < att.start || att.start < att.queued {
				return nil, nil, 0, nil, fmt.Errorf("invalid attempt timestamps for %s on %s", item.id, att.worker)
			}
			att.finish = finish
			att.kind = item.kind
			att.ms = item.ms
			overlap := max(int64(0), min(p.end, finish)-max(p.begin, att.start))
			att.overlap = overlap
			busy += overlap
			attempts = append(attempts, *att)
			if i+1 < len(item.attempts) {
				next := item.attempts[i+1]
				stopAt := p.stops[att.worker]
				if item.direct || next.delivery <= att.delivery || next.worker == att.worker || next.start < finish || finish < stopAt {
					return nil, nil, 0, nil, fmt.Errorf("invalid handoff invariant for %s (%s -> %s)", item.id, att.worker, next.worker)
				}
				cancels = append(cancels, CancelRecord{
					ID:     item.id,
					Kind:   item.kind,
					Ms:     item.ms,
					Old:    att.worker,
					New:    next.worker,
					Signal: stopAt,
					Cancel: finish,
					Next:   next.start,
					Wasted: finish - att.start,
					Done:   item.done,
				})
			}
		}
		if item.sent >= p.begin && item.sent < p.end {
			measured = append(measured, item)
		}
	}
	return attempts, cancels, busy, measured, nil
}

func validateItem(item *csvItem) error {
	if len(item.attempts) == 0 || item.sent == 0 || item.done == 0 || item.done < item.sent {
		return fmt.Errorf("incomplete item %s", item.id)
	}
	first := item.attempts[0]
	last := item.attempts[len(item.attempts)-1]
	if item.direct != (first.delivery == 0) {
		return fmt.Errorf("direct mismatch on %s", item.id)
	}
	if item.worker != last.worker {
		return fmt.Errorf("worker mismatch on %s", item.id)
	}
	if len(item.attempts) != 1+len(item.cancels) {
		return fmt.Errorf("attempt/cancel count mismatch on %s", item.id)
	}
	if item.done-last.start < item.ms*1000-1000 {
		return fmt.Errorf("short service duration on %s: got %dus want >= %dus", item.id, item.done-last.start, item.ms*1000-1000)
	}
	return nil
}

func buildRunSummary(
	p *parsedCSV,
	attempts []csvAttempt,
	cancels []CancelRecord,
	measured []*csvItem,
	busy int64,
	size float64,
	windowMicros float64,
	capSummary CapacitySummary,
) RunSummary {
	summary := RunSummary{
		Meta:     p.meta,
		Total:    len(p.order),
		Measured: len(measured),
		Util:     100 * float64(busy) / size,
		Capacity: capSummary,
		Cancels:  cancels,
	}
	var doneInWindow int
	var allItems []*csvItem
	for _, id := range p.order {
		item := p.items[id]
		allItems = append(allItems, item)
		if item.done >= p.begin && item.done < p.end {
			doneInWindow++
		}
		if len(item.attempts) > 2 {
			summary.Repeat++
		}
		if len(item.attempts) > summary.MaxAttempts {
			summary.MaxAttempts = len(item.attempts)
		}
		if item.attempts[0].delivery > 1 {
			summary.BeforeStart++
		}
	}
	summary.PerSec = float64(doneInWindow) / (windowMicros / 1e6)
	for _, m := range measured {
		if m.direct {
			summary.Direct++
		}
		if m.allowed {
			summary.Eligible++
		}
	}

	summary.Turn = computeLaneRate("turn", attempts, p.begin, p.end)
	summary.Resume = computeLaneRate("resume", attempts, p.begin, p.end)
	summary.Groups = computeGroupMetrics(p.meta, attempts, measured, cancels, size)
	for _, g := range summary.Groups {
		if g.Kind == "turn" && g.Ms == p.meta.ShortMs {
			summary.TurnWaitP99Ms = g.Wait.P99
		}
		if g.Kind == "resume" && g.Ms == p.meta.ShortMs {
			summary.ShortWaitP99Ms = g.Wait.P99
			summary.ShortDirectHits = g.Direct.N
		}
		if g.Kind == "resume" && (g.Ms == p.meta.MediumMs || g.Ms == p.meta.LongMs) {
			summary.RecoveryCompleted += g.N
		}
	}
	summary.Restarts = computeRestarts(p, allItems, attempts, cancels)
	fillCancelMetrics(&summary, cancels)
	return summary
}

func computeLaneRate(kind string, attempts []csvAttempt, begin, end int64) LaneRate {
	var starts []int64
	for _, a := range attempts {
		if a.kind == kind && a.delivery > 0 && a.start >= begin && a.start < end {
			starts = append(starts, a.start)
		}
	}
	slices.Sort(starts)
	binCount := max(1, int((end-begin)/1e6))
	bins := make([]int, binCount)
	for _, t := range starts {
		idx := min(binCount-1, int((t-begin)/1e6))
		bins[idx]++
	}
	times := make([]int64, 0, len(starts)+2)
	times = append(times, begin)
	times = append(times, starts...)
	times = append(times, end)
	gaps := make([]int64, 0, len(times)-1)
	for i := 1; i < len(times); i++ {
		gaps = append(gaps, times[i]-times[i-1])
	}
	minRate := bins[0]
	zeros := 0
	for _, b := range bins {
		if b < minRate {
			minRate = b
		}
		if b == 0 {
			zeros++
		}
	}
	return LaneRate{
		MinPerSec:   minRate,
		MaxGapMs:    computeQuantiles(gaps).Max,
		ZeroWindows: zeros,
	}
}

func computeGroupMetrics(meta RunMeta, attempts []csvAttempt, measured []*csvItem, cancels []CancelRecord, size float64) []GroupMetrics {
	durations := []int64{meta.ShortMs, meta.MediumMs, meta.LongMs}
	var groups []GroupMetrics
	for _, kind := range []string{"turn", "resume"} {
		for _, ms := range durations {
			var rows []*csvItem
			for _, m := range measured {
				if m.kind == kind && m.ms == ms {
					rows = append(rows, m)
				}
			}
			if len(rows) == 0 {
				continue
			}
			var globalWaits, starts, directStarts, elapsed []int64
			for _, m := range rows {
				first := m.attempts[0]
				if !m.direct {
					globalWaits = append(globalWaits, first.start-first.queued)
				} else {
					directStarts = append(directStarts, first.start-m.sent)
				}
				starts = append(starts, first.start-m.sent)
				elapsed = append(elapsed, m.done-m.sent)
			}
			var overlapSum int64
			for _, a := range attempts {
				if a.kind == kind && a.ms == ms {
					overlapSum += a.overlap
				}
			}
			handoffs := 0
			for _, c := range cancels {
				if c.Kind == kind && c.Ms == ms {
					handoffs++
				}
			}
			groups = append(groups, GroupMetrics{
				Kind:        kind,
				Ms:          ms,
				N:           len(rows),
				SlotPercent: 100 * float64(overlapSum) / size,
				Wait:        computeQuantiles(globalWaits),
				Start:       computeQuantiles(starts),
				Direct:      computeQuantiles(directStarts),
				Elapsed:     computeQuantiles(elapsed),
				Handoffs:    handoffs,
			})
		}
	}
	return groups
}

type capEvent struct {
	t     int64
	delta int
	kind  string
}

func computeCapacity(attempts []csvAttempt, begin, end int64, meta RunMeta) CapacitySummary {
	workerSet := make(map[string]struct{})
	for _, a := range attempts {
		workerSet[a.worker] = struct{}{}
	}
	workers := make(map[string]WorkerCapacity, len(workerSet))
	var totalAtCap int64
	var summary CapacitySummary
	for worker := range workerSet {
		var events []capEvent
		for _, a := range attempts {
			if a.worker == worker {
				events = append(events, capEvent{t: a.start, delta: 1, kind: a.kind}, capEvent{t: a.finish, delta: -1, kind: a.kind})
			}
		}
		slices.SortFunc(events, func(a, b capEvent) int {
			if a.t != b.t {
				if a.t < b.t {
					return -1
				}
				return 1
			}
			if a.delta < b.delta {
				return -1
			}
			if a.delta > b.delta {
				return 1
			}
			return 0
		})
		wc := sweepWorkerCapacity(events, begin, end, meta.ResumesCap)
		workers[worker] = wc
		totalAtCap += wc.AtCapMicros
		summary.TurnAtCap += wc.TurnStartsAtCap
		if wc.Peak > summary.MaxWorkerPeak {
			summary.MaxWorkerPeak = wc.Peak
		}
		if wc.ResumePeak > summary.MaxWorkerResume {
			summary.MaxWorkerResume = wc.ResumePeak
		}
		if wc.Peak > meta.Slots {
			summary.OverSlotCount++
		}
		if wc.ResumePeak > meta.ResumesCap {
			summary.OverResumeCapCount++
		}
	}
	summary.Workers = workers
	denom := float64(meta.Workers) * float64(end-begin)
	if denom > 0 {
		summary.CapPercent = 100 * float64(totalAtCap) / denom
	}
	return summary
}

func sweepWorkerCapacity(events []capEvent, begin, end int64, resumesCap int) WorkerCapacity {
	var total, resume, peak, resumePeak, turnAtCap int
	var atCap int64
	prev := begin
	for _, ev := range events {
		if resume == resumesCap {
			atCap += max(int64(0), min(ev.t, end)-max(prev, begin))
		}
		if ev.t >= begin && ev.t < end && ev.delta > 0 && resume == resumesCap && ev.kind == "turn" {
			turnAtCap++
		}
		total += ev.delta
		if ev.kind == "resume" {
			resume += ev.delta
		}
		if total > peak {
			peak = total
		}
		if resume > resumePeak {
			resumePeak = resume
		}
		prev = ev.t
	}
	return WorkerCapacity{
		Peak:            peak,
		ResumePeak:      resumePeak,
		AtCapMicros:     atCap,
		TurnStartsAtCap: turnAtCap,
	}
}

func nextGenerationWorker(old string) string {
	idx := strings.LastIndex(old, "g")
	if idx < 0 {
		return old
	}
	gen, err := strconv.Atoi(old[idx+1:])
	if err != nil {
		return old
	}
	return fmt.Sprintf("%sg%d", old[:idx], gen+1)
}

func computeRestarts(p *parsedCSV, all []*csvItem, attempts []csvAttempt, cancels []CancelRecord) []RestartSummary {
	var restarts []RestartSummary
	for old, stopAt := range p.stops {
		if stopAt >= p.end {
			continue
		}
		nextName := nextGenerationWorker(old)
		cancelled := 0
		for _, c := range cancels {
			if c.Old == old {
				cancelled++
			}
		}
		drained := 0
		for _, item := range all {
			last := item.attempts[len(item.attempts)-1]
			if item.worker == old && last.start < stopAt && item.done > stopAt {
				drained++
			}
		}
		firstNew := int64(math.MaxInt64)
		for _, a := range attempts {
			if a.worker == nextName && a.start < firstNew {
				firstNew = a.start
			}
		}
		var firstSec float64
		if firstNew != math.MaxInt64 {
			firstSec = float64(firstNew-stopAt) / 1e6
		}
		restarts = append(restarts, RestartSummary{
			Old:       old,
			Drained:   drained,
			Cancelled: cancelled,
			ExitSec:   float64(p.exits[old]-stopAt) / 1e6,
			FirstSec:  firstSec,
		})
	}
	slices.SortFunc(restarts, func(a, b RestartSummary) int {
		return strings.Compare(a.Old, b.Old)
	})
	return restarts
}

func fillCancelMetrics(summary *RunSummary, cancels []CancelRecord) {
	afterCancel := make([]int64, 0, len(cancels))
	afterSignal := make([]int64, 0, len(cancels))
	comp := make([]int64, 0, len(cancels))
	ids := make(map[string]struct{}, len(cancels))
	var wasted int64
	for _, c := range cancels {
		afterCancel = append(afterCancel, c.Next-c.Cancel)
		afterSignal = append(afterSignal, c.Next-c.Signal)
		comp = append(comp, c.Done-c.Signal)
		wasted += c.Wasted
		ids[c.ID] = struct{}{}
	}
	summary.ResumeAfterCancel = computeQuantiles(afterCancel)
	summary.ResumeAfterSignal = computeQuantiles(afterSignal)
	summary.AffectedCompletion = computeQuantiles(comp)
	summary.InterruptedSec = float64(wasted) / 1e6
	summary.AffectedIDs = len(ids)
}

func computeQuantiles(values []int64) Quantiles {
	if len(values) == 0 {
		return Quantiles{}
	}
	sorted := slices.Clone(values)
	slices.Sort(sorted)
	q := func(p float64) float64 {
		idx := max(0, min(len(sorted)-1, int(math.Ceil(float64(len(sorted))*p))-1))
		return math.Round(float64(sorted[idx])) / 1000.0
	}
	return Quantiles{
		N:   len(sorted),
		P50: q(0.50),
		P95: q(0.95),
		P99: q(0.99),
		Max: q(1.00),
	}
}

func validateBaselineCheckable(summary RunSummary) error {
	if summary.Capacity.OverSlotCount > 0 || summary.Capacity.OverResumeCapCount > 0 {
		return errors.New("capacity limit exceeded")
	}
	return nil
}
