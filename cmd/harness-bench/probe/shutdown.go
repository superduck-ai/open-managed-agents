package probe

import (
	"encoding/json"

	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"
)

type Stage struct {
	At   time.Time `json:"at"`
	Name string    `json:"name"`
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

func Mark(name string) {
	if f := stageFile(); f != nil {
		_ = json.NewEncoder(f).Encode(Stage{At: time.Now(), Name: name})
	}
}

func ReadyPath(dir string, pid int) string {
	return filepath.Join(dir, "direct-"+strconv.Itoa(pid))
}
func DirectReady(incarnation string) {
	if dir := os.Getenv("BENCH_READY_DIR"); dir != "" {
		_ = os.WriteFile(ReadyPath(dir, os.Getpid()), []byte(incarnation), 0600)
	}
}
