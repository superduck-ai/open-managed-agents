package messages

import (
	"encoding/binary"
	"hash/maphash"
	"sync"
	"time"

	"github.com/buger/jsonparser"
	"github.com/hashicorp/golang-lru/v2/simplelru"
)

const (
	maxPromptBytes    = 4 << 20
	maxPromptMessages = 2048
)

type promptScope struct {
	organization, workspace, session, thread, phase string
}

type promptMessage struct {
	wire, content uint64
	role          string
}

type promptSnapshot struct {
	started                        time.Time
	attempt                        string
	model, tools, system, cacheKey uint64
	messages                       []promptMessage
}

type promptHistory struct {
	mu     sync.Mutex
	seed   maphash.Seed
	recent *simplelru.LRU[promptScope, *promptSnapshot]
}

func newPromptHistory() *promptHistory {
	recent, err := simplelru.NewLRU[promptScope, *promptSnapshot](256, nil)
	if err != nil {
		panic(err)
	}
	return &promptHistory{seed: maphash.MakeSeed(), recent: recent}
}

func (h *promptHistory) exchange(key promptScope, next *promptSnapshot, success bool) *promptSnapshot {
	h.mu.Lock()
	defer h.mu.Unlock()
	prev, _ := h.recent.Peek(key)
	if prev != nil && !prev.started.Before(next.started) {
		return nil
	}
	if success {
		h.recent.Add(key, next)
	}
	return prev
}

func (h *promptHistory) snapshot(body []byte, backend, model string) (*promptSnapshot, string) {
	if len(body) > maxPromptBytes {
		return nil, "oversize"
	}
	s := &promptSnapshot{model: maphash.String(h.seed, backend+"\x00"+model)}
	valid := false
	err := jsonparser.ObjectEach(body, func(k, v []byte, kind jsonparser.ValueType, _ int) error {
		switch string(k) {
		case "model":
			s.model = maphash.String(h.seed, backend+"\x00"+model+"\x00"+string(v))
		case "system":
			s.system = maphash.Bytes(h.seed, v)
		case "tools":
			s.tools = maphash.Bytes(h.seed, v)
		case "prompt_cache_key":
			s.cacheKey = maphash.Bytes(h.seed, v)
		case "messages":
			if kind != jsonparser.Array {
				return jsonparser.MalformedArrayError
			}
			valid = true
			_, err := jsonparser.ArrayEach(v, func(raw []byte, t jsonparser.ValueType, _ int, err error) {
				if err != nil || t != jsonparser.Object {
					valid = false
					return
				}
				if len(s.messages) > maxPromptMessages {
					return
				}
				role, _, _, _ := jsonparser.Get(raw, "role")
				s.messages = append(s.messages, promptMessage{wire: maphash.Bytes(h.seed, raw), content: h.contentHash(raw, true), role: promptRole(role)})
			})
			return err
		}
		return nil
	})
	if err != nil || !valid {
		return nil, "unavailable"
	}
	if len(s.messages) > maxPromptMessages {
		return nil, "oversize"
	}
	return s, ""
}

func promptRole(raw []byte) string {
	switch string(raw) {
	case "user":
		return "user"
	case "assistant":
		return "assistant"
	case "system":
		return "system"
	case "developer":
		return "developer"
	case "tool":
		return "tool"
	default:
		return "other"
	}
}

func (h *promptHistory) contentHash(raw []byte, message bool) uint64 {
	var hash maphash.Hash
	hash.SetSeed(h.seed)
	var buf [8]byte
	add := func(value uint64) { binary.LittleEndian.PutUint64(buf[:], value); _, _ = hash.Write(buf[:]) }
	err := jsonparser.ObjectEach(raw, func(k, v []byte, kind jsonparser.ValueType, _ int) error {
		if string(k) == "cache_control" {
			return nil
		}
		add(maphash.Bytes(h.seed, k))
		add(uint64(kind))
		if message && string(k) == "content" && kind == jsonparser.Array {
			count := 0
			_, err := jsonparser.ArrayEach(v, func(block []byte, t jsonparser.ValueType, _ int, _ error) {
				count++
				add(uint64(t))
				if t == jsonparser.Object {
					add(h.contentHash(block, false))
				} else {
					add(maphash.Bytes(h.seed, block))
				}
			})
			add(uint64(count))
			return err
		}
		add(maphash.Bytes(h.seed, v))
		return nil
	})
	if err != nil {
		return maphash.Bytes(h.seed, raw)
	}
	return hash.Sum64()
}

type promptDiff struct {
	change             string
	common, wireCommon int
}

func comparePrompts(prev, next *promptSnapshot) promptDiff {
	switch {
	case prev == nil:
		return promptDiff{change: "no_baseline"}
	case prev.model != next.model:
		return promptDiff{change: "model"}
	case prev.cacheKey != next.cacheKey:
		return promptDiff{change: "cache_key"}
	case prev.tools != next.tools:
		return promptDiff{change: "tools"}
	case prev.system != next.system:
		return promptDiff{change: "system"}
	}
	var d promptDiff
	for i := 0; i < min(len(prev.messages), len(next.messages)); i++ {
		a, b := prev.messages[i], next.messages[i]
		if a.content != b.content {
			d.change = "message"
			return d
		}
		if i == d.wireCommon && a.wire == b.wire {
			d.wireCommon++
		}
		d.common++
	}
	switch {
	case len(prev.messages) < len(next.messages):
		d.change = "append"
	case len(prev.messages) > len(next.messages):
		d.change = "truncate"
	case d.common != d.wireCommon:
		d.change = "metadata"
	default:
		d.change = "same"
	}
	return d
}
