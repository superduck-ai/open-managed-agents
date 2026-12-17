package probe

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/pooltrace"
)

const PressureSeconds = 600
const PressurePulses = 6

func PressurePulse(elapsed time.Duration) int {
	if elapsed < time.Minute {
		return 0
	}
	t := elapsed - time.Minute
	pulse := int(t/(90*time.Second)) + 1
	if pulse > PressurePulses || t%(90*time.Second) >= 10*time.Second {
		return 0
	}
	return pulse
}

func PressurePath(dir string, pid int) string {
	return filepath.Join(dir, "pressure-"+strconv.Itoa(pid))
}

type pressureState struct {
	path  string
	start time.Time
	held  []*pgxpool.Conn
	pulse int
}

func (p *pressureState) release() {
	pooltrace.DelayQueries(false)
	for _, conn := range p.held {
		conn.Release()
	}
	p.held = nil
}

func (p *pressureState) tick(ctx context.Context, pool *pgxpool.Pool) {
	if p.start.IsZero() {
		raw, err := os.ReadFile(p.path)
		if err != nil || p.start.UnmarshalText(raw) != nil {
			return
		}
	}
	pulse := PressurePulse(time.Since(p.start))
	if pulse == p.pulse {
		return
	}
	p.release()
	p.pulse = pulse
	if pulse == 0 {
		return
	}
	if pulse%2 == 1 {
		pooltrace.DelayQueries(true)
		return
	}
	acquire, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	for len(p.held) < 29 {
		conn, err := pool.Acquire(acquire)
		if err != nil {
			return
		}
		p.held = append(p.held, conn)
	}
}
