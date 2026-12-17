package harnesssupervisor

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
)

func TestQuintCounterexampleSupervisorNoOverwriteAndProcessScopedCompensation(t *testing.T) {
	r1 := receipt{Session: "s1", Ref: db.HarnessTurnRef{UUID: "turn-1"}, Code: "code-1", Epoch: 1, Hash: "h1"}
	r2 := receipt{Session: "s1", Ref: db.HarnessTurnRef{UUID: "turn-2"}, Code: "code-2", Epoch: 1, Hash: "h2"}
	stream := strings.Join([]string{
		`{"claim":{"session":"s1","ref":{"turn_uuid":"turn-1"},"code":"code-1","epoch":1,"hash":"h1"}}`,
		`{"claim":{"session":"s1","ref":{"turn_uuid":"turn-2"},"code":"code-2","epoch":1,"hash":"h2"}}`,
		`{"claim":{"session":"s1","ref":{"turn_uuid":"turn-1"},"code":"code-1","epoch":1,"hash":"h1"},"remove":true}`,
	}, "\n") + "\n"

	active := readClaims(strings.NewReader(stream))
	if _, ok := active[r1]; ok {
		t.Fatal("started/removed claim stayed active for exit compensation")
	}
	if _, ok := active[r2]; !ok || len(active) != 1 {
		t.Fatalf("expected only second claim active without overwrite, got len=%d", len(active))
	}

	if os.Getenv("QUINT_SUPERVISOR_PAIR_CHILD") != "" {
		tag := os.Getenv("QUINT_SUPERVISOR_PAIR_CHILD")
		reg, err := Inherited()
		if err != nil || reg == nil {
			t.Fatal("missing inherited registry")
		}
		_ = reg.Track("sess-"+tag+"-a", db.HarnessTurnLease{Ref: db.HarnessTurnRef{UUID: tag + "-a"}, Epoch: 1}, "hash-"+tag+"-a")
		remB := reg.Track("sess-"+tag+"-b", db.HarnessTurnLease{Ref: db.HarnessTurnRef{UUID: tag + "-b"}, Epoch: 1}, "hash-"+tag+"-b")
		remB()
		_, _ = os.Stdout.Write([]byte(tag[:1]))
		time.Sleep(15 * time.Second)
		return
	}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	startPair := func(tag string) (*exec.Cmd, *Child) {
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestQuintCounterexampleSupervisorNoOverwriteAndProcessScopedCompensation$")
		cmd.Env = append(os.Environ(), "QUINT_SUPERVISOR_PAIR_CHILD="+tag)
		ready, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		child, err := Start(cmd)
		if err != nil {
			t.Fatal(err)
		}
		var b [1]byte
		if _, err := ready.Read(b[:]); err != nil || b[0] != tag[0] {
			t.Fatalf("child %s failed ready signal: %v", tag, err)
		}
		return cmd, child
	}

	cmd1, child1 := startPair("1")
	cmd2, child2 := startPair("2")
	defer func() {
		if cmd2.Process != nil {
			_ = cmd2.Process.Kill()
			<-child2.Done()
		}
	}()

	if err := cmd1.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	<-child1.Done()

	var compensated []string
	n, err := child1.Reclaim(ctx, func(_ context.Context, session string, l db.HarnessTurnLease, _ string) (bool, error) {
		compensated = append(compensated, session+":"+l.Ref.UUID)
		return true, nil
	})
	if err != nil || n != 1 || len(compensated) != 1 || compensated[0] != "sess-1-a:1-a" {
		t.Fatalf("child1 reclaim mismatch: n=%d err=%v compensated=%v", n, err, compensated)
	}
	if _, err := child2.Reclaim(ctx, func(context.Context, string, db.HarnessTurnLease, string) (bool, error) {
		return true, nil
	}); err == nil {
		t.Fatal("crashing child1 must never allow reclaiming live child2")
	}
}
