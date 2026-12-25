package e2bruntime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	pathpkg "path"
	"strings"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/common/collections"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/networkpolicy"
	"github.com/superduck-ai/open-managed-agents/internal/runtime/sandboxruntime"

	e2b "github.com/superduck-ai/e2b-go-sdk"
	"golang.org/x/sync/singleflight"
)

type Resolution struct {
	Template            string
	Metadata            map[string]string
	Envs                map[string]string
	Timeout             time.Duration
	AllowInternetAccess bool
	Network             *e2b.SandboxNetworkOpts
}

type Sandbox struct {
	ID string
}

type CommandRequest struct {
	Command string
	Stdin   []byte
	Timeout time.Duration
}

type CommandResult struct {
	ExitCode int
	Stdout   []byte
	Stderr   []byte
}

type Provider interface {
	SetTimeout(ctx context.Context, sandboxID string, timeout time.Duration) error
	Pause(ctx context.Context, sandboxID string) error
	Create(ctx context.Context, env db.Environment, work *db.EnvironmentWork, resolution Resolution) (Sandbox, error)
	Kill(ctx context.Context, sandboxID string) error
	Resolve(env db.Environment, work *db.EnvironmentWork) (Resolution, error)
	WriteFile(ctx context.Context, sandboxID string, path string, data []byte) error
	WriteFileFrom(ctx context.Context, sandboxID string, path string, reader io.Reader) error
	FileExists(ctx context.Context, sandboxID string, path string) (bool, error)
	RunCommand(ctx context.Context, sandboxID string, request CommandRequest) (CommandResult, error)
	StartBackgroundCommand(ctx context.Context, sandboxID string, command string, stdin []byte) error
}

type E2BProvider struct {
	cfg          config.E2BConfig
	packageHosts []string
	serviceHosts serviceHostCache
	handles      sandboxHandleCache
	connects     singleflight.Group
}

const defaultSandboxTimeout = 20 * time.Second

func NewProvider(cfg config.E2BConfig, packageHosts ...string) *E2BProvider {
	return &E2BProvider{cfg: cfg, packageHosts: append([]string(nil), packageHosts...)}
}

func ConnectionOptsFromConfig(cfg config.E2BConfig) e2b.ConnectionOpts {
	requestTimeoutMs := int(cfg.RequestTimeout / time.Millisecond)
	debug := cfg.Debug
	return e2b.ConnectionOpts{
		ApiKey:           cfg.APIKey,
		AccessToken:      cfg.AccessToken,
		Domain:           cfg.Domain,
		ApiUrl:           cfg.APIURL,
		SandboxUrl:       cfg.SandboxURL,
		Debug:            &debug,
		RequestTimeoutMs: &requestTimeoutMs,
	}
}

func (p *E2BProvider) Resolve(env db.Environment, work *db.EnvironmentWork) (Resolution, error) {
	template := strings.TrimSpace(env.ResolvedTemplate)
	if template == "" {
		template = strings.TrimSpace(p.cfg.Template)
	}
	if template == "" {
		template = config.DefaultE2BTemplate
	}
	resolved := Resolution{
		Template:            template,
		Metadata:            map[string]string{"environment_id": env.ExternalID, "workspace_id": env.WorkspaceUUID},
		Envs:                map[string]string{"ANTHROPIC_ENVIRONMENT_ID": env.ExternalID},
		Timeout:             p.cfg.SandboxTimeout,
		AllowInternetAccess: true,
	}
	if work != nil {
		resolved.Metadata["work_id"] = work.ExternalID
		resolved.Envs["ANTHROPIC_WORK_ID"] = work.ExternalID
	}

	network, allowInternet, err := resolveNetwork(env.Config, work, p.packageHosts)
	if err != nil {
		return Resolution{}, err
	}
	resolved.AllowInternetAccess = allowInternet
	resolved.Network = network
	return resolved, nil
}

func (p *E2BProvider) Create(ctx context.Context, env db.Environment, work *db.EnvironmentWork, resolved Resolution) (result Sandbox, err error) {
	ctx, finish := observeProviderCall(ctx, "create", "")
	defer func() { finish(err) }()
	if p.cfg.APIKey == "" && !p.cfg.Debug {
		return Sandbox{}, errors.New("e2b.api_key is required to create a sandbox")
	}
	if strings.TrimSpace(resolved.Template) == "" {
		var err error
		resolved, err = p.Resolve(env, work)
		if err != nil {
			return Sandbox{}, err
		}
	}
	timeoutMs := int(resolved.Timeout / time.Millisecond)
	if timeoutMs <= 0 {
		timeoutMs = int(defaultSandboxTimeout / time.Millisecond)
	}
	allowInternet := resolved.AllowInternetAccess
	opts := &e2b.SandboxOpts{
		ConnectionOpts:      ConnectionOptsFromConfig(p.cfg),
		Metadata:            resolved.Metadata,
		Envs:                resolved.Envs,
		TimeoutMs:           &timeoutMs,
		AllowInternetAccess: &allowInternet,
		Network:             resolved.Network,
		Lifecycle: &e2b.SandboxLifecycle{
			OnTimeout: "pause",
		},
	}
	sandbox, err := e2b.Create(ctx, resolved.Template, opts)
	if err != nil {
		return Sandbox{}, err
	}
	p.handles.put(sandbox.SandboxID, sandbox, p.handleTTL(time.Duration(timeoutMs)*time.Millisecond), time.Now())
	return Sandbox{ID: sandbox.SandboxID}, nil
}

func (p *E2BProvider) apiOpts() *e2b.SandboxApiOpts {
	requestTimeoutMs := int(p.cfg.RequestTimeout / time.Millisecond)
	debug := p.cfg.Debug
	opts := &e2b.SandboxApiOpts{
		ApiKey: p.cfg.APIKey, Domain: p.cfg.Domain, ApiUrl: p.cfg.APIURL, Debug: &debug, RequestTimeoutMs: &requestTimeoutMs,
	}
	if p.cfg.AccessToken != "" {
		opts.Headers = map[string]string{"Authorization": "Bearer " + p.cfg.AccessToken}
	}
	return opts
}

func (p *E2BProvider) Pause(ctx context.Context, sandboxID string) (err error) {
	ctx, finish := observeProviderCall(ctx, "pause", sandboxID)
	defer func() { finish(err) }()
	if sandboxID == "" {
		return nil
	}
	defer func() {
		p.handles.evict(sandboxID)
		p.connects.Forget(sandboxID)
	}()
	_, err = e2b.Pause(ctx, sandboxID, p.apiOpts())
	return classifySandboxError(err)
}

func (p *E2BProvider) Kill(ctx context.Context, sandboxID string) (err error) {
	ctx, finish := observeProviderCall(ctx, "kill", sandboxID)
	defer func() { finish(err) }()
	if sandboxID == "" {
		return nil
	}
	defer func() {
		p.handles.evict(sandboxID)
		p.connects.Forget(sandboxID)
	}()
	_, err = e2b.Kill(ctx, sandboxID, p.apiOpts())
	return err
}

func (p *E2BProvider) SetTimeout(ctx context.Context, sandboxID string, timeout time.Duration) (err error) {
	ctx, finish := observeProviderCall(ctx, "set_timeout", sandboxID)
	defer func() { finish(err) }()
	if strings.TrimSpace(sandboxID) == "" {
		return errors.New("sandbox id is required")
	}
	if timeout <= 0 {
		timeout = p.sandboxTimeout()
	}
	if handle, cached := p.handles.get(sandboxID, time.Now()); cached {
		if err := e2b.SetTimeout(ctx, sandboxID, int(timeout/time.Millisecond), p.apiOpts()); err == nil {
			p.handles.refresh(sandboxID, handle, p.handleTTL(timeout), time.Now())
			return nil
		}
		p.handles.evict(sandboxID)
	}
	return p.resumeSandbox(ctx, sandboxID, timeout)
}

func (p *E2BProvider) ResumeSandbox(ctx context.Context, sandboxID string, timeout time.Duration) (err error) {
	ctx, finish := observeProviderCall(ctx, "resume", sandboxID)
	defer func() { finish(err) }()
	p.handles.evict(sandboxID)
	p.connects.Forget(sandboxID)
	return p.resumeSandbox(ctx, sandboxID, timeout)
}

func (p *E2BProvider) resumeSandbox(ctx context.Context, sandboxID string, timeout time.Duration) error {
	sandbox, err := p.connectFresh(ctx, sandboxID)
	if err != nil {
		return classifySandboxError(err)
	}
	if timeout != p.sandboxTimeout() {
		if err := sandbox.SetTimeout(ctx, int(timeout/time.Millisecond), nil); err != nil {
			p.handles.evict(sandboxID)
			return classifySandboxError(err)
		}
		p.handles.refresh(sandboxID, sandbox, p.handleTTL(timeout), time.Now())
	}
	return nil
}

func classifySandboxError(err error) error {
	var notFound *e2b.SandboxNotFoundError
	if errors.As(err, &notFound) {
		return fmt.Errorf("%w: %v", sandboxruntime.ErrSandboxNotFound, err)
	}
	return err
}

func isSandboxNotFoundError(err error) bool {
	var notFound *e2b.SandboxNotFoundError
	return errors.As(err, &notFound) || errors.Is(err, sandboxruntime.ErrSandboxNotFound)
}

type unacceptedStartError struct {
	err error
}

func (e *unacceptedStartError) Error() string {
	return e.err.Error()
}

func (e *unacceptedStartError) Unwrap() error {
	return e.err
}

func wrapUnacceptedStartError(err error) error {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return err
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Op == "dial" {
		return &unacceptedStartError{err: err}
	}
	return err
}

func isUnacceptedCommandStartError(err error) bool {
	var startErr *unacceptedStartError
	return errors.As(err, &startErr)
}

func withSandboxHandle[T any](
	p *E2BProvider,
	ctx context.Context,
	sandboxID string,
	retryDelay time.Duration,
	canRetry func(error) bool,
	fn func(*e2b.Sandbox) (T, error),
) (T, error) {
	var zero T
	sandbox, fromCache, err := p.connect(ctx, sandboxID)
	if err != nil {
		return zero, err
	}
	res, err := fn(sandbox)
	if err == nil {
		return res, nil
	}
	p.handles.evict(sandboxID)
	if !fromCache || ctx.Err() != nil || isSandboxNotFoundError(err) || (canRetry != nil && !canRetry(err)) {
		return zero, err
	}
	if retryDelay > 0 {
		select {
		case <-ctx.Done():
			return zero, err
		case <-time.After(retryDelay):
		}
	}
	fresh, reconnectErr := p.connectFresh(ctx, sandboxID)
	if reconnectErr != nil {
		return zero, err
	}
	res, err = fn(fresh)
	if err != nil {
		p.handles.evict(sandboxID)
	}
	return res, err
}

func (p *E2BProvider) WriteFile(ctx context.Context, sandboxID string, filePath string, data []byte) (err error) {
	ctx, finish := observeProviderCall(ctx, "write_file", sandboxID)
	defer func() { finish(err) }()
	if sandboxID == "" {
		return errors.New("sandbox id is required")
	}
	if filePath == "" {
		return errors.New("sandbox file path is required")
	}
	_, err = withSandboxHandle(p, ctx, sandboxID, 0, nil, func(sandbox *e2b.Sandbox) (struct{}, error) {
		return struct{}{}, p.writeToSandbox(ctx, sandbox, filePath, bytes.NewReader(data), nil)
	})
	return err
}

func (p *E2BProvider) WriteFileFrom(ctx context.Context, sandboxID string, filePath string, reader io.Reader) (err error) {
	ctx, finish := observeProviderCall(ctx, "write_file", sandboxID)
	defer func() { finish(err) }()
	if strings.TrimSpace(sandboxID) == "" {
		return errors.New("sandbox id is required")
	}
	if strings.TrimSpace(filePath) == "" {
		return errors.New("sandbox file path is required")
	}
	sandbox, _, err := p.connect(ctx, sandboxID)
	if err != nil {
		return err
	}
	if err := p.writeToSandbox(ctx, sandbox, filePath, reader, &e2b.FilesystemWriteOpts{UseOctetStream: true}); err != nil {
		p.handles.evict(sandboxID)
		return err
	}
	return nil
}

func (p *E2BProvider) writeToSandbox(ctx context.Context, sandbox *e2b.Sandbox, filePath string, reader io.Reader, opts *e2b.FilesystemWriteOpts) error {
	if dir := pathpkg.Dir(filePath); needsParentMkdir(dir) {
		if _, err := sandbox.Commands.Run(ctx, "mkdir -p "+shellQuote(dir), nil); err != nil {
			return err
		}
	}
	_, err := sandbox.Files.Write(ctx, filePath, reader, opts)
	return err
}

func needsParentMkdir(dir string) bool {
	switch dir {
	case "", ".", "/", "/tmp", "/var/tmp", "/run":
		return false
	default:
		return true
	}
}

func (p *E2BProvider) RunCommand(ctx context.Context, sandboxID string, request CommandRequest) (result CommandResult, err error) {
	ctx, finish := observeProviderCall(ctx, "run_command", sandboxID)
	defer func() { finish(err) }()
	if strings.TrimSpace(sandboxID) == "" {
		return CommandResult{}, errors.New("sandbox id is required")
	}
	if strings.TrimSpace(request.Command) == "" {
		return CommandResult{}, errors.New("sandbox command is required")
	}
	if request.Timeout <= 0 {
		request.Timeout = p.cfg.RequestTimeout
	}
	if request.Timeout <= 0 {
		request.Timeout = 60 * time.Second
	}
	commandCtx, cancel := context.WithTimeout(ctx, request.Timeout)
	defer cancel()
	return withSandboxHandle(p, commandCtx, sandboxID, 20*time.Millisecond, isUnacceptedCommandStartError, func(sandbox *e2b.Sandbox) (CommandResult, error) {
		return runConnectedCommand(commandCtx, request, func(context.Context) (commandStarter, error) {
			return startE2BCommand(sandbox.Commands), nil
		})
	})
}

type commandProcess interface {
	SendStdin(context.Context, []byte) error
	CloseStdin(context.Context) error
	Wait() (CommandResult, error)
	Kill(context.Context) error
	Disconnect()
}

type commandStarter func(context.Context, CommandRequest) (commandProcess, error)

type commandConnector func(context.Context) (commandStarter, error)

type commandWaitOutcome struct {
	result CommandResult
	err    error
}

func runConnectedCommand(ctx context.Context, request CommandRequest, connect commandConnector) (CommandResult, error) {
	timeout := request.Timeout
	if timeout <= 0 {
		timeout = 60 * time.Second
		request.Timeout = timeout
	}
	commandCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	start, err := connect(commandCtx)
	if err != nil {
		return CommandResult{}, err
	}
	return executeCommand(commandCtx, request, start)
}

func executeCommand(ctx context.Context, request CommandRequest, start commandStarter) (CommandResult, error) {
	timeout := request.Timeout
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	commandCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	process, err := start(commandCtx, request)
	if err != nil {
		return CommandResult{}, fmt.Errorf("start sandbox command: %w", wrapUnacceptedStartError(err))
	}
	if process == nil {
		return CommandResult{}, errors.New("start sandbox command: missing process handle")
	}
	defer process.Disconnect()
	if len(request.Stdin) != 0 {
		if err := sendCommandStdin(commandCtx, process, request.Stdin); err != nil {
			return CommandResult{}, err
		}
	}

	waited := make(chan commandWaitOutcome, 1)
	go func() {
		result, err := process.Wait()
		waited <- commandWaitOutcome{result: result, err: err}
	}()

	select {
	case outcome := <-waited:
		if outcome.err != nil {
			return CommandResult{}, errors.Join(
				fmt.Errorf("wait for sandbox command: %w", outcome.err),
				killCommandProcess(process),
			)
		}
		return outcome.result, nil
	case <-commandCtx.Done():
		return CommandResult{}, errors.Join(
			fmt.Errorf("sandbox command: %w", commandCtx.Err()),
			killCommandProcess(process),
		)
	}
}

func killCommandProcess(process commandProcess) error {
	killCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := process.Kill(killCtx); err != nil {
		return fmt.Errorf("kill sandbox command: %w", err)
	}
	return nil
}

func sendCommandStdin(ctx context.Context, process commandProcess, stdin []byte) error {
	if err := process.SendStdin(ctx, stdin); err != nil {
		return errors.Join(fmt.Errorf("send sandbox command stdin: %w", err), killCommandProcess(process))
	}
	if err := process.CloseStdin(ctx); err != nil {
		return errors.Join(fmt.Errorf("close sandbox command stdin: %w", err), killCommandProcess(process))
	}
	return nil
}

type e2bCommandProcess struct {
	commands *e2b.Commands
	handle   *e2b.CommandHandle
}

func startE2BCommand(commands *e2b.Commands) commandStarter {
	return func(ctx context.Context, request CommandRequest) (commandProcess, error) {
		opts := &e2b.CommandStartOpts{Background: true}
		if len(request.Stdin) != 0 {
			stdinEnabled := true
			opts.Stdin = &stdinEnabled
		}
		if request.Timeout > 0 {
			timeoutMs := int(request.Timeout / time.Millisecond)
			opts.TimeoutMs = &timeoutMs
			reqTimeoutMs := timeoutMs
			if reqTimeoutMs > 5000 {
				reqTimeoutMs = 5000
			}
			opts.RequestTimeoutMs = &reqTimeoutMs
		}
		execution, err := commands.Run(ctx, request.Command, opts)
		if err != nil {
			return nil, err
		}
		handle, ok := execution.(*e2b.CommandHandle)
		if !ok {
			return nil, fmt.Errorf("sandbox command execution type = %T, want *e2b.CommandHandle", execution)
		}
		if handle.Pid == 0 {
			handle.Disconnect()
			return nil, errors.New("sandbox background command returned an invalid PID")
		}
		return &e2bCommandProcess{commands: commands, handle: handle}, nil
	}
}

func (p *e2bCommandProcess) SendStdin(ctx context.Context, stdin []byte) error {
	return p.commands.SendStdin(ctx, p.handle.Pid, stdin, nil)
}

func (p *e2bCommandProcess) CloseStdin(ctx context.Context) error {
	return p.commands.CloseStdin(ctx, p.handle.Pid, nil)
}

func (p *e2bCommandProcess) Wait() (CommandResult, error) {
	result, err := p.handle.Wait()
	if err != nil {
		var exitErr *e2b.CommandExitError
		if !errors.As(err, &exitErr) {
			return CommandResult{}, err
		}
		result = &exitErr.CommandResult
	}
	return CommandResult{
		ExitCode: result.ExitCode,
		Stdout:   []byte(result.Stdout),
		Stderr:   []byte(result.Stderr),
	}, nil
}

func (p *e2bCommandProcess) Kill(ctx context.Context) error {
	_, err := p.commands.Kill(ctx, p.handle.Pid, nil)
	return err
}

func (p *e2bCommandProcess) Disconnect() {
	p.handle.Disconnect()
}

func (p *E2BProvider) FileExists(ctx context.Context, sandboxID string, filePath string) (exists bool, err error) {
	ctx, finish := observeProviderCall(ctx, "file_exists", sandboxID)
	defer func() { finish(err) }()
	if strings.TrimSpace(sandboxID) == "" {
		return false, errors.New("sandbox id is required")
	}
	if strings.TrimSpace(filePath) == "" {
		return false, errors.New("sandbox file path is required")
	}
	return withSandboxHandle(p, ctx, sandboxID, 0, nil, func(sandbox *e2b.Sandbox) (bool, error) {
		return sandbox.Files.Exists(ctx, filePath, nil)
	})
}

func shellQuote(value string) string {
	if value == "" {
		return "''"
	}
	return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'"
}

func (p *E2BProvider) StartBackgroundCommand(ctx context.Context, sandboxID string, command string, stdin []byte) (err error) {
	ctx, finish := observeProviderCall(ctx, "start_background_command", sandboxID)
	defer func() { finish(err) }()
	if strings.TrimSpace(sandboxID) == "" {
		return errors.New("sandbox id is required")
	}
	if strings.TrimSpace(command) == "" {
		return errors.New("sandbox command is required")
	}
	_, err = withSandboxHandle(p, ctx, sandboxID, 20*time.Millisecond, isUnacceptedCommandStartError, func(sandbox *e2b.Sandbox) (struct{}, error) {
		opts := &e2b.CommandStartOpts{Background: true}
		if len(stdin) != 0 {
			stdinEnabled := true
			opts.Stdin = &stdinEnabled
		}
		execution, err := sandbox.Commands.Run(ctx, command, opts)
		if err != nil {
			return struct{}{}, fmt.Errorf("start sandbox background command: %w", wrapUnacceptedStartError(err))
		}
		handle, ok := execution.(*e2b.CommandHandle)
		if !ok {
			return struct{}{}, fmt.Errorf("sandbox background command execution type = %T, want *e2b.CommandHandle", execution)
		}
		defer handle.Disconnect()
		if handle.Pid == 0 {
			return struct{}{}, errors.New("sandbox background command returned an invalid PID")
		}
		if len(stdin) == 0 {
			return struct{}{}, nil
		}
		if err := sandbox.Commands.SendStdin(ctx, handle.Pid, stdin, nil); err != nil {
			_, _ = handle.Kill()
			return struct{}{}, fmt.Errorf("send sandbox command stdin: %w", err)
		}
		if err := sandbox.Commands.CloseStdin(ctx, handle.Pid, nil); err != nil {
			_, _ = handle.Kill()
			return struct{}{}, fmt.Errorf("close sandbox command stdin: %w", err)
		}
		return struct{}{}, nil
	})
	return err
}

func (p *E2BProvider) connect(ctx context.Context, sandboxID string) (*e2b.Sandbox, bool, error) {
	if sandbox, ok := p.handles.get(sandboxID, time.Now()); ok {
		return sandbox, true, nil
	}
	sandbox, err := p.connectFresh(ctx, sandboxID)
	return sandbox, false, err
}

func (p *E2BProvider) connectFresh(ctx context.Context, sandboxID string) (*e2b.Sandbox, error) {
	resultCh := p.connects.DoChan(sandboxID, func() (any, error) {
		token := p.handles.beginConnect(sandboxID)
		defer p.handles.cancelConnect(sandboxID, token)
		connectTimeout := p.cfg.RequestTimeout
		if connectTimeout <= 0 {
			connectTimeout = 15 * time.Second
		}
		connectCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), connectTimeout)
		defer cancel()
		timeout := p.sandboxTimeout()
		timeoutMs := int(timeout / time.Millisecond)
		sandbox, err := e2b.Connect(connectCtx, sandboxID, &e2b.SandboxConnectOpts{
			ConnectionOpts: ConnectionOptsFromConfig(p.cfg),
			TimeoutMs:      &timeoutMs,
		})
		if err != nil {
			return nil, err
		}
		p.handles.finishConnect(sandboxID, token, sandbox, p.handleTTL(timeout), time.Now())
		return sandbox, nil
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case res := <-resultCh:
		if res.Err != nil {
			return nil, res.Err
		}
		sandbox, _ := res.Val.(*e2b.Sandbox)
		return sandbox, nil
	}
}

func (p *E2BProvider) handleTTL(timeout time.Duration) time.Duration {
	if timeout <= 0 {
		timeout = p.sandboxTimeout()
	}
	return min(max(timeout-2*time.Second, timeout/2, time.Second), 28*time.Second)
}

func (p *E2BProvider) sandboxTimeout() time.Duration {
	if p.cfg.SandboxTimeout > 0 {
		return p.cfg.SandboxTimeout
	}
	return defaultSandboxTimeout
}

func resolveNetwork(raw json.RawMessage, work *db.EnvironmentWork, packageHosts []string) (*e2b.SandboxNetworkOpts, bool, error) {
	if len(raw) == 0 {
		return nil, true, nil
	}
	config, err := networkpolicy.ParseConfig(raw)
	if err != nil {
		if errors.Is(err, networkpolicy.ErrMalformedConfig) {
			return nil, false, err
		}
		// 未知 networking 类型 fail closed，与既有行为一致。
		return nil, false, nil
	}
	if config.Type == networkpolicy.TypeUnrestricted {
		return nil, true, nil
	}
	hosts := config.AllowedHostPatterns()
	if config.AllowPackageManagers {
		hosts = append(hosts, networkpolicy.PackageManagerHosts()...)
		hosts = append(hosts, packageHosts...)
	}
	if config.AllowMCPServers {
		mcpAllowedHosts, err := mcpAllowedHostsFromWork(work)
		if err != nil {
			return nil, false, err
		}
		hosts = append(hosts, mcpAllowedHosts...)
	}
	return &e2b.SandboxNetworkOpts{AllowOut: collections.UniqueTrimmedStrings(hosts)}, false, nil
}

func mcpAllowedHostsFromWork(work *db.EnvironmentWork) ([]string, error) {
	if work == nil {
		return nil, nil
	}
	return networkpolicy.ParseWorkMetadataMCPAllowedHosts(work.Metadata)
}
