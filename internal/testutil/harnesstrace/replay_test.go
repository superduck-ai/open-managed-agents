package harnesstrace

import (
	"crypto/sha256"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

type snapshot struct {
	Phase string `json:"phase"`
}

func TestReplay(t *testing.T) {
	source := []byte("model")
	data := fmt.Sprintf(`{"schema":1,"model":"sandbox","quint":"0.35.0","name":"gap","seed":"42","sha256":"%x","steps":[
 {"op":"init","args":[],"expect":{"phase":"queued"}},
 {"op":"bindRow","args":[],"expect":{"phase":"running"}},
 {"op":"crash","args":[],"expect":{"phase":"running"}}]}`, sha256.Sum256(source))
	count := 0
	apply := func(Command) error { count++; return nil }
	observe := func() (snapshot, error) { return snapshot{"queued"}, nil }
	for _, bad := range []string{
		strings.Replace(data, "0.35.0", "0.36.0", 1),
		strings.Replace(data, "sha256", "hash", 1),
		strings.Replace(data, "bindRow", "unknown", 1),
		strings.Replace(data, `"args":[]`, `"args":["1"]`, 1),
		data + "{}",
	} {
		if err := Replay("sandbox", source, []byte(bad), apply, observe); err == nil || count != 0 {
			t.Fatalf("invalid input executed: count=%d err=%v", count, err)
		}
	}
	if err := Replay("sandbox", nil, []byte(data), apply, observe); err == nil || count != 0 {
		t.Fatal("stale model accepted")
	}
	err := Replay("sandbox", source, []byte(data), apply, observe)
	if err == nil || !strings.Contains(err.Error(), "sandbox/gap seed=42 step=1 bindRow") || count != 2 {
		t.Fatalf("first divergence: count=%d err=%v", count, err)
	}
	count = 0
	observe = func() (snapshot, error) {
		if count == 1 {
			return snapshot{"queued"}, nil
		}
		return snapshot{"running"}, nil
	}
	if err := Replay("sandbox", source, []byte(data), apply, observe); err != nil || count != 3 {
		t.Fatalf("valid trace: count=%d err=%v", count, err)
	}
}

func TestNestedProjectionIdentity(t *testing.T) {
	decode := func(raw string) any {
		t.Helper()
		v, err := decodeProjection([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	actual := decode(`{"pubs":{"1":{"stage":"sending","gen":9007199254740993}}}`)
	if reflect.DeepEqual(actual, decode(`{"pubs":{"1":{"stage":"sending","gen":9007199254740992}}}`)) {
		t.Fatal("collapsed distinct generation numbers")
	}
	if !reflect.DeepEqual(actual, decode(`{"pubs":{"1":{"gen":9007199254740993,"stage":"sending"}}}`)) {
		t.Fatal("nested key order changed the observation")
	}
}

func TestReplayInitialPrefix(t *testing.T) {
	source := []byte("model")
	data := fmt.Appendf(nil, `{"schema":1,"model":"budgetHarness","name":"init","seed":"42","sha256":"%x","quint":"0.35.0","steps":[{"op":"init","args":[],"expect":{"phase":"running"}}]}`, sha256.Sum256(source))
	count := 0
	apply := func(Command) error { count++; return nil }
	observe := func() (snapshot, error) { return snapshot{"running"}, nil }
	if err := Replay("budgetHarness", source, data, apply, observe); err == nil || count != 0 {
		t.Fatal("accepted incomplete trace")
	}
	if err := ReplayPrefix("budgetHarness", []byte("stale"), data, apply, observe); err == nil || count != 0 {
		t.Fatal("accepted stale prefix")
	}
	if err := ReplayPrefix("budgetHarness", source, data, apply, observe); err != nil || count != 1 {
		t.Fatalf("init count=%d: %v", count, err)
	}
}
