package probe

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/nats-io/nats.go/jetstream"
)

type deliveryStage struct {
	At       time.Time `json:"at"`
	PID      int       `json:"pid"`
	Turn     string    `json:"turn"`
	Sequence uint64    `json:"sequence"`
	Delivery uint64    `json:"delivery"`
	Stage    string    `json:"stage"`
	Failure  string    `json:"failure,omitempty"`
	DelayMS  int64     `json:"delay_ms,omitempty"`
}

type deliveryTrace struct {
	jetstream.Msg
	base    deliveryStage
	out     *os.File
	blocked bool
}

var deliveryFile = sync.OnceValue(func() *os.File {
	dir := os.Getenv("BENCH_SHUTDOWN_DIR")
	if dir == "" {
		return nil
	}
	f, err := os.OpenFile(filepath.Join(filepath.Dir(dir), "deliveries.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		panic(err)
	}
	return f
})

func Fetched(msg jetstream.Msg, turn string, start, received time.Time) jetstream.Msg {
	out := deliveryFile()
	if out == nil {
		return msg
	}
	meta, err := msg.Metadata()
	if err != nil {
		return msg
	}
	m := &deliveryTrace{Msg: msg, out: out, base: deliveryStage{PID: os.Getpid(), Turn: turn, Sequence: meta.Sequence.Stream, Delivery: meta.NumDelivered}}
	m.write("fetch", start, nil, 0)
	m.write("received", received, nil, 0)
	return m
}

func Trace(msg jetstream.Msg, stage string, err error) {
	if m, ok := msg.(*stormMessage); ok {
		switch stage {
		case "reserved":
			m.times.Reserved = time.Now()
		case "claim_start":
			m.times.ClaimStart = time.Now()
		case "claim_end":
			m.times.ClaimEnd = time.Now()
		}
		msg = m.Msg
	}
	if m, ok := msg.(*deliveryTrace); ok {
		m.write(stage, time.Now(), err, 0)
	}
}

func (m *deliveryTrace) write(stage string, at time.Time, err error, delay time.Duration) {
	row := m.base
	row.At, row.Stage, row.DelayMS = at, stage, delay.Milliseconds()
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		row.Failure = "deadline"
	case errors.Is(err, context.Canceled):
		row.Failure = "canceled"
	case err != nil:
		row.Failure = "other"
	}
	if err := json.NewEncoder(m.out).Encode(row); err != nil {
		panic(err)
	}
}

func (m *deliveryTrace) Nak() error {
	err := m.Msg.Nak()
	m.write("nak", time.Now(), err, 0)
	return err
}

func (m *deliveryTrace) NakWithDelay(delay time.Duration) error {
	err := m.Msg.NakWithDelay(delay)
	m.write("nak", time.Now(), err, delay)
	return err
}
