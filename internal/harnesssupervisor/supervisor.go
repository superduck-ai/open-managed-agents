package harnesssupervisor

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"golang.org/x/sync/errgroup"
)

type receipt struct {
	Session string            `json:"session"`
	Ref     db.HarnessTurnRef `json:"ref"`
	Code    string            `json:"code"`
	Epoch   int64             `json:"epoch"`
	Hash    string            `json:"hash"`
}

func (r receipt) lease() db.HarnessTurnLease {
	return db.HarnessTurnLease{Ref: r.Ref, CodeSessionUUID: r.Code, Epoch: r.Epoch}
}

type change struct {
	Claim  receipt `json:"claim"`
	Remove bool    `json:"remove"`
}

type Registry struct {
	mu   sync.Mutex
	pipe *os.File
}

const marker = "OMA_HARNESS_SUPERVISOR_PIPE"

func Inherited() (*Registry, error) {
	if os.Getenv(marker) != "3" {
		return nil, nil
	}
	if err := os.Unsetenv(marker); err != nil {
		return nil, err
	}
	syscall.CloseOnExec(3)
	if err := syscall.SetNonblock(3, true); err != nil {
		return nil, err
	}
	return &Registry{pipe: os.NewFile(3, "worker-claims")}, nil
}

func (r *Registry) send(c change) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.pipe == nil {
		return
	}
	if r.pipe.SetWriteDeadline(time.Now().Add(50*time.Millisecond)) != nil || json.NewEncoder(r.pipe).Encode(c) != nil {
		r.pipe.Close()
		r.pipe = nil
	}
}

func (r *Registry) Track(session string, l db.HarnessTurnLease, hash string) func() {
	c := change{Claim: receipt{session, l.Ref, l.CodeSessionUUID, l.Epoch, hash}}
	r.send(c)
	return func() { r.send(change{Claim: c.Claim, Remove: true}) }
}

type claims map[receipt]struct{}

func readClaims(reader io.Reader) claims {
	active := claims{}
	dec := json.NewDecoder(reader)
	for {
		var c change
		if dec.Decode(&c) != nil {
			return active
		}
		r := c.Claim
		if r.Session == "" || r.Ref.UUID == "" || r.Epoch <= 0 || r.Hash == "" {
			continue
		}
		if c.Remove {
			delete(active, r)
		} else {
			active[r] = struct{}{}
		}
	}
}

type Child struct {
	cmd     *exec.Cmd
	pending chan claims
	done    chan struct{}
	used    atomic.Bool
}

func Start(cmd *exec.Cmd) (*Child, error) {
	if len(cmd.ExtraFiles) != 0 {
		return nil, errors.New("worker descriptor occupied")
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer writer.Close()
	cmd.ExtraFiles = []*os.File{writer}
	cmd.Env = append(cmd.Environ(), marker+"=3")
	if err = cmd.Start(); err != nil {
		reader.Close()
		return nil, err
	}
	c := &Child{cmd: cmd, pending: make(chan claims, 1), done: make(chan struct{})}
	go func() {
		defer reader.Close()
		c.pending <- readClaims(reader)
	}()
	go func() {
		_ = cmd.Wait()
		_ = reader.SetReadDeadline(time.Now().Add(time.Second))
		close(c.done)
	}()
	return c, nil
}

func (c *Child) Done() <-chan struct{} { return c.done }

func (c *Child) Killed() bool {
	select {
	case <-c.done:
	default:
		return false
	}
	state := c.cmd.ProcessState
	if state == nil {
		return false
	}
	s, ok := state.Sys().(syscall.WaitStatus)
	return ok && s.Signaled() && s.Signal() == syscall.SIGKILL
}

type Release func(context.Context, string, db.HarnessTurnLease, string) (bool, error)

func (c *Child) Reclaim(ctx context.Context, release Release) (int, error) {
	if !c.Killed() || !c.used.CompareAndSwap(false, true) {
		return 0, errors.New("missing or consumed worker exit")
	}
	select {
	case <-ctx.Done():
		return 0, ctx.Err()
	case active := <-c.pending:
		return active.release(ctx, release)
	}
}

func (a claims) release(ctx context.Context, release Release) (int, error) {
	var group errgroup.Group
	group.SetLimit(4)
	var count atomic.Int64
	for r := range a {
		group.Go(func() error {
			if err := ctx.Err(); err != nil {
				return err
			}
			ok, err := release(ctx, r.Session, r.lease(), r.Hash)
			if ok && err == nil {
				count.Add(1)
			}
			return err
		})
	}
	err := group.Wait()
	return int(count.Load()), err
}
