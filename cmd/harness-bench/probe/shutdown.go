package probe

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
)

type Stage struct {
	At    time.Time `json:"at"`
	Name  string    `json:"name"`
	Shard int       `json:"shard"`
}

func StagePath(dir string, pid int) string {
	return filepath.Join(dir, "shutdown-"+strconv.Itoa(pid)+".jsonl")
}

var stageFile = sync.OnceValue(func() *os.File {
	dir := os.Getenv("BENCH_SHUTDOWN_DIR")
	if dir == "" {
		return nil
	}
	f, _ := os.OpenFile(StagePath(dir, os.Getpid()), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	return f
})

func Mark(name string, shard int) {
	if f := stageFile(); f != nil {
		_ = json.NewEncoder(f).Encode(Stage{At: time.Now(), Name: name, Shard: shard})
	}
}

func WatchFirst() bool { return os.Getenv("BENCH_STRATEGY") == "watch-first" }

func WatchResult(err error) {
	switch {
	case err == nil:
		return
	case errors.Is(err, nats.ErrBadSubscription):
		Mark("watch_already_closed", -1)
	case errors.Is(err, nats.ErrTimeout), errors.Is(err, context.DeadlineExceeded):
		Mark("watch_stop_timeout", -1)
	default:
		Mark("watch_stop_failed", -1)
	}
}
