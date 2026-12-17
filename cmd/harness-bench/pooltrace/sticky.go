package pooltrace

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

const (
	StickyTrace = "sticky-trace"
	StickyPG    = "sticky-pg"
	StickyAck   = "sticky-ack"
	StickyDelay = 80 * time.Millisecond
)

type Sticky struct {
	Locked   int64  `json:",omitempty"`
	Backend  uint32 `json:",omitempty"`
	Acquired int64  `json:",omitempty"`
	Released int64  `json:",omitempty"`
	release  *atomic.Int64
	Queued   int64          `json:"Queued,omitempty"`
	Runtime  *RuntimeSample `json:"runtime,omitempty"`
	Turn     string         `json:"Turn"`
	Kind     string         `json:"Kind"`
	PID      int            `json:"PID"`
	Outcome  string         `json:"Outcome"`
	Start    int64          `json:"Start"`
	End      int64          `json:"End"`
	Lookup   int64          `json:"Lookup,omitempty"`
	Request  int64          `json:"Request,omitempty"`
	Deadline int64          `json:"Deadline,omitempty"`
	Reply    int64          `json:"Reply,omitempty"`
	Acquire  int64          `json:"Acquire,omitempty"`
	Tx       int64          `json:"Tx,omitempty"`
	Finish   int64          `json:"Finish,omitempty"`
	Injected bool           `json:"Injected,omitempty"`
	Global   bool           `json:"Global,omitempty"`
}

type stickyKey struct{}

var runtimeOnce sync.Once
var stickySequence atomic.Uint64
var stickyMode = os.Getenv("BENCH_STRATEGY")
var stickyStream = sync.OnceValue(func() chan Sticky {
	ch := make(chan Sticky, 4096)
	go func() {
		f, err := os.OpenFile(filepath.Join(os.Getenv("HOME"), fmt.Sprintf("sticky-%d.jsonl", os.Getpid())), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return
		}
		defer f.Close()
		enc := json.NewEncoder(f)
		for s := range ch {
			if enc.Encode(s) != nil {
				return
			}
		}
	}()
	go func() {
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		for due := range ticker.C {
			now := time.Now()
			if now.Sub(due) > 5*time.Millisecond {
				ch <- Sticky{PID: os.Getpid(), Kind: "lag", Start: due.UnixNano(), End: now.UnixNano()}
			}
		}
	}()
	return ch
})

func (s Sticky) Save() {
	if s.release != nil {
		s.Released = s.release.Load()
	}
	s.PID = os.Getpid()
	if RuntimeMode(stickyMode) && os.Getenv("BENCH_READY_DIR") != "" {
		runtimeOnce.Do(func() { go recordRuntime() })
	}
	select {
	case stickyStream() <- s:
	default:
	}
}

func (s *Sticky) Accept() {
	if (stickyMode == StickyAck || stickyMode == RuntimeQueue) && stickySequence.Add(1)%10 == 0 {
		s.Injected = true
		time.Sleep(StickyDelay)
	}
	s.Reply = time.Now().UnixNano()
}

func (s *Sticky) Claim(ctx context.Context) context.Context {
	return context.WithValue(ctx, stickyKey{}, s)
}

var directLocks atomic.Uint64

func SessionLocked(ctx context.Context) {
	if s, ok := ctx.Value(stickyKey{}).(*Sticky); ok && WireMode(stickyMode) {
		s.Locked = time.Now().UnixNano()
		if LockPressure(stickyMode) && !s.Global && directLocks.Add(1)%18 == 0 {
			go pressureAfterLock(s.Turn)
		}
	}
}

func (s *Sticky) BeforeCommit() {
	if stickyMode == StickyPG {
		s.Injected = true
		time.Sleep(StickyDelay)
	}
	s.Finish = time.Now().UnixNano()
}
