package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"time"
)

type heldRead struct {
	cmd    *exec.Cmd
	gate   io.WriteCloser
	output bytes.Buffer
}

func (r *batchRun) holdRead(ctx context.Context) error {
	script := `exec 3<input-1
IFS= read -r -n 1 prefix <&3
printf ready > opened
read -r proceed
printf %s "$prefix"
/bin/cat <&3`
	if r.Fault == batchFailure {
		script = `printf ready > opened
read -r proceed
test ! -e input-1
/bin/cat input-1`
	} else if err := os.WriteFile(r.dir+"/input-1", []byte(r.value(1)), 0600); err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, "/bin/bash", "--noprofile", "--norc", "-ec", script)
	cmd.Dir = r.dir
	cmd.Env = []string{"PATH=/usr/bin:/bin"}
	cmd.Stdout = &r.held.output
	gate, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	if err = cmd.Start(); err != nil {
		gate.Close()
		return err
	}
	r.held.cmd, r.held.gate = cmd, gate
	r.ReaderPID = cmd.Process.Pid
	return poll(ctx, 4*time.Second, func() (bool, error) {
		data, err := os.ReadFile(r.dir + "/opened")
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return string(data) == "ready", err
	})
}

func (h *heldRead) stop() error {
	if h.cmd == nil {
		return nil
	}
	cmd := h.cmd
	h.cmd = nil
	err := cmd.Process.Kill()
	h.gate.Close()
	wait := cmd.Wait()
	if err != nil || wait == nil {
		return errors.Join(err, errors.New("held read was not killed"))
	}
	return nil
}

func (r *batchRun) releaseRead(ctx context.Context) error {
	h := &r.held
	if _, err := io.WriteString(h.gate, "continue\n"); err != nil {
		return err
	}
	h.gate.Close()
	err := h.cmd.Wait()
	h.cmd = nil
	c := r.clients[1]
	if r.Fault == batchFailure {
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 1 {
			return fmt.Errorf("missing file not reproduced: %v", err)
		}
		c.failed = true
	} else if err != nil || h.output.String() != r.value(1) {
		return errors.Join(err, errors.New("incorrect second read"))
	}
	return c.batchResult(ctx, r.value(1))
}
