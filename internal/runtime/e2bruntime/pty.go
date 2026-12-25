package e2bruntime

import (
	"context"
	"errors"
	"time"

	"github.com/superduck-ai/e2b-go-sdk/commands"
)

const ptyKillTimeout = 3 * time.Second

type PTYRequest struct {
	Cols    uint32
	Rows    uint32
	Timeout time.Duration
	Envs    map[string]string
	OnData  func([]byte)
}

type PTY interface {
	Write(ctx context.Context, data []byte) error
	Resize(ctx context.Context, cols, rows uint32) error
	Wait() (int, error)
	Close()
}

type e2bPTY struct {
	pty    *commands.Pty
	handle *commands.CommandHandle
}

type ptyOpenResult struct {
	handle *commands.CommandHandle
	err    error
}

func (p *E2BProvider) OpenPTY(ctx context.Context, sandboxID string, request PTYRequest) (_ PTY, err error) {
	ctx, finish := observeProviderCall(ctx, "open_pty", sandboxID)
	defer func() { finish(err) }()
	sandbox, err := p.connect(ctx, sandboxID)
	if err != nil {
		return nil, classifySandboxError(err)
	}
	return openPTY(ctx, sandbox.Pty, request)
}

func openPTY(ctx context.Context, pty *commands.Pty, request PTYRequest) (PTY, error) {
	timeoutMs := int(request.Timeout / time.Millisecond)
	opened := make(chan ptyOpenResult, 1)
	go func() {
		handle, err := pty.Create(context.WithoutCancel(ctx), &commands.PtyCreateOpts{
			Cols:      request.Cols,
			Rows:      request.Rows,
			TimeoutMs: &timeoutMs,
			Envs:      request.Envs,
			OnData:    request.OnData,
		})
		opened <- ptyOpenResult{handle: handle, err: err}
	}()
	select {
	case result := <-opened:
		if result.err != nil {
			return nil, result.err
		}
		return &e2bPTY{pty: pty, handle: result.handle}, nil
	case <-ctx.Done():
		go func() {
			if result := <-opened; result.err == nil {
				(&e2bPTY{pty: pty, handle: result.handle}).Close()
			}
		}()
		return nil, context.Cause(ctx)
	}
}

func (p *e2bPTY) Write(ctx context.Context, data []byte) error {
	return p.pty.SendInput(ctx, p.handle.Pid, data, nil)
}

func (p *e2bPTY) Resize(ctx context.Context, cols, rows uint32) error {
	return p.pty.Resize(ctx, p.handle.Pid, commands.PtySize{Cols: cols, Rows: rows}, nil)
}

func (p *e2bPTY) Wait() (int, error) {
	result, err := p.handle.Wait()
	if result != nil {
		return result.ExitCode, nil
	}
	if exit, ok := errors.AsType[*commands.CommandExitError](err); ok {
		return exit.ExitCode, nil
	}
	return -1, err
}

func (p *e2bPTY) Close() {
	ctx, cancel := context.WithTimeout(context.Background(), ptyKillTimeout)
	defer cancel()
	_, _ = p.pty.Kill(ctx, p.handle.Pid, nil)
}
