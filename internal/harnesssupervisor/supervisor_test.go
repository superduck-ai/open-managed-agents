package harnesssupervisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
)

func TestTruncatedAndLateRemoval(t *testing.T) {
	first := receipt{Session: "s", Ref: db.HarnessTurnRef{UUID: "turn"}, Epoch: 1, Hash: "old"}
	second := first
	second.Epoch = 2
	second.Hash = "new"
	var stream strings.Builder
	for _, c := range []change{{Claim: first}, {Claim: second}, {Claim: second}, {Claim: first, Remove: true}, {Claim: receipt{}}} {
		if err := json.NewEncoder(&stream).Encode(c); err != nil {
			t.Fatal(err)
		}
	}
	stream.WriteString("{")
	a := readClaims(strings.NewReader(stream.String()))
	if _, ok := a[second]; !ok || len(a) != 1 {
		t.Fatal("lost surviving claim")
	}
}

func TestIndependentFailures(t *testing.T) {
	a := claims{}
	for i := range 40 {
		a[receipt{Epoch: int64(i + 1)}] = struct{}{}
	}
	var active, peak atomic.Int32
	fail := errors.New("database unavailable")
	n, err := a.release(t.Context(), func(_ context.Context, _ string, l db.HarnessTurnLease, _ string) (bool, error) {
		v := active.Add(1)
		defer active.Add(-1)
		for old := peak.Load(); old < v && !peak.CompareAndSwap(old, v); old = peak.Load() {
		}
		time.Sleep(time.Millisecond)
		if l.Epoch == 1 {
			return false, fail
		}
		return l.Epoch != 2, nil
	})
	if !errors.Is(err, fail) || n != 38 || peak.Load() > 4 {
		t.Fatalf("recovered %d, peak %d, error %v", n, peak.Load(), err)
	}
}

func TestRegistryChild(t *testing.T) {
	if os.Getenv("BENCH_EXIT_CHILD") != "1" {
		return
	}
	r, err := Inherited()
	if err != nil || r == nil {
		t.Fatal("missing registry")
	}
	var group sync.WaitGroup
	for i := range 80 {
		group.Go(func() {
			id := fmt.Sprint(i)
			remove := r.Track(id, db.HarnessTurnLease{Ref: db.HarnessTurnRef{UUID: id}, Epoch: 1}, id)
			if i%2 == 0 {
				remove()
			}
		})
	}
	group.Wait()
	if _, err = os.Stdout.Write([]byte("r")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Second)
}

func TestReap(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL} {
		t.Run(sig.String(), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestRegistryChild$")
			cmd.Env = append(os.Environ(), "BENCH_EXIT_CHILD=1")
			ready, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			child, err := Start(cmd)
			if err != nil {
				t.Fatal(err)
			}
			var signal [1]byte
			if _, err = ready.Read(signal[:]); err != nil || signal[0] != 'r' {
				t.Fatal("missing registration")
			}
			release := func(_ context.Context, id string, l db.HarnessTurnLease, hash string) (bool, error) {
				return id == l.Ref.UUID && id == hash && l.Epoch == 1, nil
			}
			if _, err = child.Reclaim(ctx, release); err == nil {
				t.Fatal("accepted live worker")
			}
			if err = cmd.Process.Signal(sig); err != nil {
				t.Fatal(err)
			}
			<-child.Done()
			n, err := child.Reclaim(ctx, release)
			if sig == syscall.SIGTERM {
				if err == nil || n != 0 {
					t.Fatal("accepted ordinary exit")
				}
			} else if err != nil || n != 40 {
				t.Fatalf("recovered %d: %v", n, err)
			}
			if _, err = child.Reclaim(ctx, release); err == nil {
				t.Fatal("reused evidence")
			}
		})
	}
}
