package probe

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/nats-io/nats.go/jetstream"
)

type slotEvent struct {
	At         time.Time `json:"at"`
	PID        int       `json:"pid"`
	ID         int       `json:"delivery_id"`
	Session    string    `json:"session"`
	Turn       string    `json:"turn"`
	Stream     string    `json:"stream"`
	Delivery   uint64    `json:"delivery"`
	Limited    bool      `json:"limited"`
	Suppressed bool      `json:"suppressed"`
	Total      int       `json:"total"`
	Resumes    int       `json:"resumes"`
	Stage      string    `json:"stage"`
}

var quotaLog = sync.OnceValue(func() *os.File {
	dir := os.Getenv("BENCH_READY_DIR")
	if dir == "" {
		panic("missing storm directory")
	}
	f, err := os.OpenFile(filepath.Join(filepath.Dir(dir), "slots.jsonl"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		panic(err)
	}
	return f
})

func TrackSlot(id int, turn, session string, msg jetstream.Msg, limited, suppressed bool, total, resumes chan struct{}) func() {
	row := slotEvent{PID: os.Getpid(), ID: id, Turn: turn, Session: session, Stream: "direct", Limited: limited, Suppressed: suppressed}
	if msg != nil {
		meta, err := msg.Metadata()
		if err != nil {
			panic(err)
		}
		row.Stream, row.Delivery = meta.Stream, meta.NumDelivered
	}
	write := func(stage string) {
		row.At, row.Stage, row.Total, row.Resumes = time.Now(), stage, len(total), len(resumes)
		if err := json.NewEncoder(quotaLog()).Encode(row); err != nil {
			panic(err)
		}
	}
	write("reserved")
	return func() { write("released") }
}
