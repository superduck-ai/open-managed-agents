package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/pooltrace"
	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/probe"
	"golang.org/x/sync/errgroup"
)

const stormLoadProfile = "storm-load"
const stormSeconds = 8

var stormRates = []int{10, 15, 20, 25, 30, 35, 45, 60}

type stormArrival struct {
	RPS                   int
	Due, Sent, Claim, Ack time.Time
}

type stormWindow struct {
	Pulses         [probe.PressurePulses]pressureEvidence
	Stages         []stageSummary
	Setup          []stageSummary
	HistorySources map[string]int
	Trace          pooltrace.Snapshot
	Publications   publications

	RPS, Planned, Completed, InWindow, MidOutstanding, EndOutstanding int
	Start, End                                                        time.Time
	Lag, Claim, Ack                                                   sample
	QueuePeak                                                         uint64
	QueueSamples                                                      int
	DrainMS                                                           int64
	PoolPeak, BusyPeak, PoolLimit                                     int32
	Waits, Canceled, WaitUS                                           int64
	PoolSamples                                                       int
}

func stormSchedule(rate int, pressure bool) ([]int, int) {
	if rate > 0 {
		if pressure {
			return []int{rate}, probe.PressureSeconds
		}
		return []int{rate}, 60
	}
	return stormRates, stormSeconds
}

func stormLoadCount(rate int, pressure bool) int {
	rates, seconds := stormSchedule(rate, pressure)
	n := 0
	for _, rate := range rates {
		n += rate * seconds
	}
	return n
}

func validStormLoad(rows []stormWindow, rate int, pressure bool) bool {
	rates, seconds := stormSchedule(rate, pressure)
	if len(rows) != len(rates) {
		return false
	}
	for i, w := range rows {
		n := rates[i] * seconds
		if w.RPS != rates[i] || w.Planned != n || w.Completed != n || w.Ack.Count != n || w.Claim.Count != n || w.Lag.Count != n || !w.validSamples(seconds) || !w.validStages(n) || pressure && !w.validPressure() {
			return false
		}
	}
	return true
}

func (w stormWindow) validSamples(seconds int) bool {
	return w.InWindow > 0 && w.InWindow <= w.Planned && w.InWindow+w.EndOutstanding == w.Planned &&
		w.QueueSamples >= seconds && w.PoolSamples >= seconds && w.PoolLimit > 0 &&
		w.PoolPeak <= w.PoolLimit && w.BusyPeak <= w.PoolPeak && w.Waits >= 0 && w.WaitUS >= 0 && w.Canceled >= 0 &&
		w.End.Sub(w.Start) == time.Duration(seconds)*time.Second
}

func (b *bench) loadStorm(ctx context.Context, p *stormProof, old, fresh []*stormTurn) error {
	var err error
	p.PG, err = b.pgActivity(ctx)
	if err != nil {
		return err
	}
	rates, seconds := stormSchedule(p.FixedRPS, p.Pressure)
	for _, rate := range rates {
		n := rate * seconds
		w := stormWindow{RPS: rate, Planned: n}
		err = b.runStormWindow(ctx, &w, fresh[:n], p)
		if err == nil {
			err = b.reportStormStages(&w, fresh[:n])
		}
		p.Load = append(p.Load, w)
		fmt.Println("storm-load", rate, w.Completed, w.InWindow, w.EndOutstanding, w.Ack.P99MS, w.DrainMS)
		if err != nil {
			return errors.Join(fmt.Errorf("%d RPS: %w", rate, err), b.poolEvidence(p))
		}
		if stormHeld(old) != stormLimit {
			return errors.Join(errors.New("recovery pressure lost"), b.poolEvidence(p))
		}
		fresh = fresh[n:]
	}
	return b.poolEvidence(p)
}

func (b *bench) poolEvidence(p *stormProof) error {
	return b.readPool(p.Survivor, p.Load, nil)
}

func (b *bench) readPool(pid int, windows []stormWindow, recovery *stormProof) error {
	file, err := os.Open(probe.PoolPath(b.dir, pid))
	if err != nil {
		return err
	}
	defer file.Close()
	scanner := bufio.NewScanner(file)
	scanner.Buffer(nil, 4<<20)
	var holds, fresh []pooltrace.Hold
	var samples workSamples
	var prev probe.PoolPoint
	for scanner.Scan() {
		var point probe.PoolPoint
		if err = json.Unmarshal(scanner.Bytes(), &point); err != nil {
			return err
		}
		if recovery != nil {
			release := windows[1].Start.UnixNano()
			for _, h := range point.Holds {
				if h.StartNS >= release || h.StartNS < recovery.Load[0].Start.UnixNano() {
					continue
				}
				samples.add(h)
				if h.Path == pooltrace.Record {
					fresh = append(fresh, h)
				}
			}
			if !point.At.Before(windows[1].Start) {
				holds = append(holds, point.Holds...)
			}
		}
		if recovery == nil || !prev.At.Before(windows[0].Start) {
			b.sim.log.add("pool", "survivor", point)
		}
		for i := range windows {
			windows[i].pool(prev, point)
		}
		if !point.At.Before(windows[len(windows)-1].End) {
			if recovery != nil {
				w := windows[1]
				if point.Unpaired != 0 || point.OldestNS != 0 && point.OldestNS < w.End.UnixNano() {
					return errors.New("unpaired or unfinished recovery checkout")
				}
				recovery.Work = samples.summarize()
				recovery.Holds, err = summarizeHolds(holds, w.Start.UnixNano(), w.End.UnixNano(), int(w.PoolLimit))
				if err != nil {
					return err
				}
				if err := recovery.NewTransactions.measure(fresh, recovery.Load[0].Start.UnixNano(), w.Start.UnixNano(), recovery.NewAck.Count); err != nil {
					return err
				}
				return recovery.Holds.Transactions.measure(holds, w.Start.UnixNano(), w.End.UnixNano(), stormSize)
			}
			return nil
		}
		prev = point
	}
	return errors.Join(scanner.Err(), errors.New("incomplete Worker pool samples"))
}

func (w *stormWindow) pool(prev, v probe.PoolPoint) {
	if v.At.Before(w.Start) || !v.At.Before(w.End) || prev.At.IsZero() {
		return
	}
	w.pressurePoint(prev, v)
	w.Trace.AddDelta(prev.Trace, v.Trace)
	w.PoolSamples++
	w.PoolPeak = max(w.PoolPeak, v.Total)
	w.BusyPeak = max(w.BusyPeak, v.Busy)
	w.PoolLimit = v.Limit
	w.Waits += v.Waits - prev.Waits
	w.Canceled += v.Canceled - prev.Canceled
	w.WaitUS += v.WaitNS/1000 - prev.WaitNS/1000
}

func (b *bench) watchStormQueue(ctx context.Context, w *stormWindow) error {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		info, err := b.stream.Info(ctx)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			return err
		}
		point := queuePoint{At: time.Now(), Messages: info.State.Msgs}
		w.QueueSamples++
		w.QueuePeak = max(w.QueuePeak, point.Messages)
		b.sim.log.add("backlog", fmt.Sprint(w.RPS), point)
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

func (b *bench) runStormWindow(ctx context.Context, w *stormWindow, turns []*stormTurn, p *stormProof) error {
	w.Start = time.Now()
	if p.Pressure {
		raw, err := w.Start.MarshalText()
		if err != nil {
			return err
		}
		if err = os.WriteFile(probe.PressurePath(b.dir, p.Survivor), raw, 0600); err != nil {
			return err
		}
	}
	w.End = w.Start.Add(time.Duration(w.Planned/w.RPS) * time.Second)
	monitor, stop := context.WithCancel(ctx)
	defer stop()
	done := make(chan error, 1)
	go func() { done <- b.watchStormQueue(monitor, w) }()
	acks := make([]time.Time, len(turns))
	claims := make([]time.Time, len(turns))
	var group errgroup.Group
	for i, r := range turns {
		due := w.due(i)
		select {
		case <-ctx.Done():
		case <-time.After(time.Until(due)):
		}
		if ctx.Err() != nil {
			break
		}
		group.Go(func() error {
			r.sent = time.Now()
			id, err := b.submit(ctx, "/v1/sessions/"+r.session.ExternalID, r.Inputs[0])
			if err != nil {
				return err
			}
			r.id = id
			claim, err := r.wait(ctx, "claim", 20*time.Second)
			if err != nil {
				return err
			}
			claims[i] = claim.At
			ack, err := r.wait(ctx, "global-ack", 10*time.Second)
			if err == nil {
				acks[i] = ack.At
			}
			return err
		})
	}
	err := group.Wait()
	stop()
	err = errors.Join(err, <-done, ctx.Err())
	w.measure(turns, claims, acks)
	for i, r := range turns {
		b.sim.log.add("storm-arrivals", r.ID, stormArrival{w.RPS, w.due(i), r.sent, claims[i], acks[i]})
	}
	if err != nil {
		return err
	}
	return poll(ctx, 5*time.Second, func() (bool, error) {
		info, e := b.stream.Info(ctx)
		if e != nil {
			return false, e
		}
		return info.State.Msgs == 0, nil
	})
}

func (w *stormWindow) due(i int) time.Time {
	return w.Start.Add(time.Duration(i) * time.Second / time.Duration(w.RPS))
}

func (w *stormWindow) measure(turns []*stormTurn, claims, acks []time.Time) {
	var lag, wait, latency []int64
	mid := w.Start.Add(w.End.Sub(w.Start) / 2)
	for i, r := range turns {
		due := w.due(i)
		if due.Before(mid) && (acks[i].IsZero() || !acks[i].Before(mid)) {
			w.MidOutstanding++
		}
		if !r.sent.IsZero() {
			lag = append(lag, r.sent.Sub(due).Milliseconds())
		}
		if !claims[i].IsZero() {
			wait = append(wait, claims[i].Sub(r.sent).Milliseconds())
		}
		if acks[i].IsZero() {
			continue
		}
		w.Completed++
		if acks[i].Before(w.End) {
			w.InWindow++
		}
		w.DrainMS = max(w.DrainMS, acks[i].Sub(w.End).Milliseconds())
		latency = append(latency, acks[i].Sub(due).Milliseconds())
	}
	w.EndOutstanding = w.Planned - w.InWindow
	if len(latency) > 0 {
		w.Lag, w.Claim, w.Ack = summarize(lag), summarize(wait), summarize(latency)
	}
}

func (p *stormProof) loadReport() string {
	var out strings.Builder
	_, seconds := stormSchedule(p.FixedRPS, p.Pressure)
	fmt.Fprintf(&out, "\n### Recovery under fixed-rate traffic\n\n%d recovered, %d held. New turns use precreated sessions and %d ms model delay. Each stage lasts %d s. ACK latency starts at scheduled arrival. Growth is the change in outstanding turns per second over the second half of each stage. Pool wait is cumulative across successful acquisitions.\n\n", p.Recovered, p.Held, loadModelDelay.Milliseconds(), seconds)
	out.WriteString("| RPS | ACK / planned | ACK/s in stage | ACK P50/P95/P99 ms | Start lag max ms | Outstanding mid/end | Growth/s | Stream peak | Last ACK after end ms | Pool busy/total peaks/limit | Waits / total ms | Canceled |\n|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|\n")
	for _, w := range p.Load {
		fmt.Fprintf(&out, "| %d | %d/%d | %.2f | %d/%d/%d | %d | %d/%d | %.2f | %d | %d | %d/%d/%d | %d/%.3f | %d |\n", w.RPS, w.Completed, w.Planned, float64(w.InWindow)/float64(seconds), w.Ack.P50MS, w.Ack.P95MS, w.Ack.P99MS, w.Lag.MaxMS, w.MidOutstanding, w.EndOutstanding, float64(w.EndOutstanding-w.MidOutstanding)*2/float64(seconds), w.QueuePeak, w.DrainMS, w.BusyPeak, w.PoolPeak, w.PoolLimit, w.Waits, float64(w.WaitUS)/1000, w.Canceled)
	}
	p.writeScanReport(&out)
	p.writeRecoveryPool(&out)
	p.Holds.write(&out)
	p.Work.write(&out)
	p.NewTransactions.write(&out, "for new turns before release")
	p.Holds.Transactions.write(&out, "during release")
	p.Waits.write(&out)
	p.writeStages(&out)
	if p.Pressure && len(p.Load) == 1 {
		p.Load[0].writePressure(&out)
	}
	return out.String()
}
