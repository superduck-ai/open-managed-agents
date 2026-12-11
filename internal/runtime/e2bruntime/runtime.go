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
	"syscall"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/common/collections"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/networkpolicy"
	"github.com/superduck-ai/open-managed-agents/internal/runtime/sandboxruntime"

	"golang.org/x/sync/singleflight"

	e2b "github.com/superduck-ai/e2b-go-sdk"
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
	cfg             config.E2BConfig
	packageHosts    []string
	serviceHosts    serviceHostCache
	sandboxHandles  sandboxHandleCache
	connectGroup    singleflight.Group
	now             func() time.Time
	localReadyCheck func(context.Context, *e2b.Sandbox) (bool, error)
	readySleep      func(context.Context, time.Duration) error
}

const (
	defaultSandboxTimeout      = 30 * time.Second
	localEnvdReadyTimeout      = 5 * time.Second
	localEnvdProbeTimeout      = time.Second
	localEnvdRetryInitialDelay = 50 * time.Millisecond
	localEnvdRetryMaxDelay     = 250 * time.Millisecond
	localEnvdCleanupTimeout    = 10 * time.Second
)

func NewProvider(cfg config.E2BConfig, packageHosts ...string) *E2BProvider {
	return &E2BProvider{cfg: cfg, packageHosts: append([]string(nil), packageHosts...)}
}

func (p *E2BProvider) currentTime() time.Time {
	if p.now != nil {
		return p.now()
	}
	return time.Now()
}

func (p *E2BProvider) connectTimeout() time.Duration {
	if p.cfg.RequestTimeout > 0 {
		return p.cfg.RequestTimeout
	}
	return defaultConnectTimeout
}

func (p *E2BProvider) sandboxAPIOpts() *e2b.SandboxApiOpts {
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
	if work != nil && work.ExternalID != "" {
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
	if p.cfg.LocalPortLookup {
		if err := p.waitForLocalEnvdReady(ctx, sandbox); err != nil {
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), localEnvdCleanupTimeout)
			_, _ = e2b.Kill(cleanupCtx, sandbox.SandboxID, p.sandboxAPIOpts())
			cancel()
			return Sandbox{}, err
		}
	}
	p.sandboxHandles.put(sandbox.SandboxID, sandbox, p.currentTime(), sandboxHandleCacheTTL(time.Duration(timeoutMs)*time.Millisecond))
	return Sandbox{ID: sandbox.SandboxID}, nil
}

func (p *E2BProvider) waitForLocalEnvdReady(ctx context.Context, sandbox *e2b.Sandbox) error {
	waitCtx, cancel := context.WithTimeout(ctx, localEnvdReadyTimeout)
	defer cancel()

	delay := localEnvdRetryInitialDelay
	for {
		probeCtx, probeCancel := context.WithTimeout(waitCtx, localEnvdProbeTimeout)
		running, err := p.checkLocalEnvdReady(probeCtx, sandbox)
		probeCancel()
		if err == nil && running {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil && !isRetryableLocalEnvdError(err, waitCtx.Err() == nil) {
			return err
		}
		if waitCtx.Err() != nil {
			if err != nil {
				return fmt.Errorf("local envd readiness check failed (%w): %w", waitCtx.Err(), err)
			}
			return fmt.Errorf("local envd readiness check failed: %w", waitCtx.Err())
		}
		if sleepErr := p.sleepLocalEnvdRetry(waitCtx, delay); sleepErr != nil {
			if err != nil {
				return fmt.Errorf("local envd readiness check failed (%w): %w", sleepErr, err)
			}
			return fmt.Errorf("local envd readiness check failed: %w", sleepErr)
		}
		delay *= 2
		if delay > localEnvdRetryMaxDelay {
			delay = localEnvdRetryMaxDelay
		}
	}
}

func (p *E2BProvider) checkLocalEnvdReady(ctx context.Context, sandbox *e2b.Sandbox) (bool, error) {
	if p.localReadyCheck != nil {
		return p.localReadyCheck(ctx, sandbox)
	}
	return sandbox.IsRunning(ctx, nil)
}

func (p *E2BProvider) sleepLocalEnvdRetry(ctx context.Context, delay time.Duration) error {
	if p.readySleep != nil {
		return p.readySleep(ctx, delay)
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func isRetryableLocalEnvdError(err error, waitAlive bool) bool {
	if errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	if waitAlive && errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "connection refused") || strings.Contains(message, "connection reset by peer")
}

// Kill deletes by ID without Connect: paused sandboxes must not resume merely
// to be reclaimed.
func (p *E2BProvider) Kill(ctx context.Context, sandboxID string) (err error) {
	ctx, finish := observeProviderCall(ctx, "kill", sandboxID)
	defer func() { finish(err) }()
	if sandboxID == "" {
		return nil
	}
	p.sandboxHandles.evict(sandboxID)
	// The SDK maps a provider 404 to (false, nil); an already absent sandbox
	// satisfies the same deletion postcondition as a successful DELETE.
	_, err = e2b.Kill(ctx, sandboxID, p.sandboxAPIOpts())
	return err
}

// SetTimeout renews the provider-side sandbox lifetime from the time of this
// request. The heartbeat caller passes the configured sandbox lifetime rather
// than an absolute expiration timestamp.
func (p *E2BProvider) SetTimeout(ctx context.Context, sandboxID string, timeout time.Duration) (err error) {
	ctx, finish := observeProviderCall(ctx, "set_timeout", sandboxID)
	defer func() { finish(err) }()
	if strings.TrimSpace(sandboxID) == "" {
		return errors.New("sandbox id is required")
	}
	if timeout <= 0 {
		timeout = p.sandboxTimeout()
	}
	if cached, ok := p.sandboxHandles.get(sandboxID, p.currentTime()); ok {
		err = e2b.SetTimeout(ctx, sandboxID, int(timeout/time.Millisecond), p.sandboxAPIOpts())
		if err == nil {
			p.sandboxHandles.extendTTL(sandboxID, p.currentTime(), sandboxHandleCacheTTL(timeout))
			return nil
		}
		if ctx.Err() != nil {
			return classifySandboxError(err)
		}
		p.sandboxHandles.evictIfSame(sandboxID, cached)
	}
	sandbox, _, err := p.getSandbox(ctx, sandboxID)
	if err != nil {
		return classifySandboxError(err)
	}
	if timeout != p.sandboxTimeout() {
		if err = sandbox.SetTimeout(ctx, int(timeout/time.Millisecond), nil); err != nil {
			if isSandboxNotFoundError(err) {
				p.sandboxHandles.evictIfSame(sandboxID, sandbox)
			}
			return classifySandboxError(err)
		}
		p.sandboxHandles.extendTTL(sandboxID, p.currentTime(), sandboxHandleCacheTTL(timeout))
	}
	return nil
}

func classifySandboxError(err error) error {
	if err == nil {
		return nil
	}
	var notFound *e2b.SandboxNotFoundError
	if errors.As(err, &notFound) {
		return fmt.Errorf("%w: %v", sandboxruntime.ErrSandboxNotFound, err)
	}
	return err
}

func (p *E2BProvider) WriteFile(ctx context.Context, sandboxID string, filePath string, data []byte) (err error) {
	ctx, finish := observeProviderCall(ctx, "write_file", sandboxID)
	defer func() { finish(err) }()
	if err := validateSandboxFileInputs(sandboxID, filePath); err != nil {
		return err
	}
	sandbox, fromCache, err := p.getSandbox(ctx, sandboxID)
	if err != nil {
		return err
	}
	err = writeToSandbox(ctx, sandbox, filePath, bytes.NewReader(data), nil)
	if err != nil && fromCache && isStaleSandboxHandleError(err) {
		sandbox, err = p.reconnectSandbox(ctx, sandboxID, sandbox)
		if err != nil {
			return err
		}
		err = writeToSandbox(ctx, sandbox, filePath, bytes.NewReader(data), nil)
	}
	if isSandboxNotFoundError(err) {
		p.sandboxHandles.evictIfSame(sandboxID, sandbox)
	}
	return err
}

func (p *E2BProvider) WriteFileFrom(ctx context.Context, sandboxID string, filePath string, reader io.Reader) (err error) {
	ctx, finish := observeProviderCall(ctx, "write_file", sandboxID)
	defer func() { finish(err) }()
	if err := validateSandboxFileInputs(sandboxID, filePath); err != nil {
		return err
	}
	opts := &e2b.FilesystemWriteOpts{UseOctetStream: true}
	var (
		seeker      io.ReadSeeker
		startOffset int64
		seekable    bool
	)
	if s, ok := reader.(io.ReadSeeker); ok {
		if offset, seekErr := s.Seek(0, io.SeekCurrent); seekErr == nil {
			seeker = s
			startOffset = offset
			seekable = true
		}
	}
	sandbox, fromCache, err := p.getSandbox(ctx, sandboxID)
	if err != nil {
		return err
	}
	if err := ensureSandboxFileDir(ctx, sandbox, filePath); err != nil {
		if fromCache && isStaleSandboxHandleError(err) {
			sandbox, err = p.reconnectSandbox(ctx, sandboxID, sandbox)
			if err != nil {
				return err
			}
			fromCache = false
			err = ensureSandboxFileDir(ctx, sandbox, filePath)
		}
		if err != nil {
			if isSandboxNotFoundError(err) {
				p.sandboxHandles.evictIfSame(sandboxID, sandbox)
			}
			return err
		}
	}
	_, err = sandbox.Files.Write(ctx, filePath, reader, opts)
	if err != nil && fromCache && isStaleSandboxHandleError(err) {
		if seekable {
			if _, seekErr := seeker.Seek(startOffset, io.SeekStart); seekErr == nil {
				sandbox, err = p.reconnectSandbox(ctx, sandboxID, sandbox)
				if err != nil {
					return err
				}
				if err = ensureSandboxFileDir(ctx, sandbox, filePath); err == nil {
					_, err = sandbox.Files.Write(ctx, filePath, reader, opts)
				}
			} else {
				p.sandboxHandles.evictIfSame(sandboxID, sandbox)
			}
		} else {
			p.sandboxHandles.evictIfSame(sandboxID, sandbox)
		}
	}
	if isSandboxNotFoundError(err) {
		p.sandboxHandles.evictIfSame(sandboxID, sandbox)
	}
	return err
}

func validateSandboxFileInputs(sandboxID string, filePath string) error {
	if strings.TrimSpace(sandboxID) == "" {
		return errors.New("sandbox id is required")
	}
	if strings.TrimSpace(filePath) == "" {
		return errors.New("sandbox file path is required")
	}
	return nil
}

func ensureSandboxFileDir(ctx context.Context, sandbox *e2b.Sandbox, filePath string) error {
	if dir := pathpkg.Dir(filePath); dir != "." && dir != "/" && dir != "/tmp" {
		if _, err := sandbox.Commands.Run(ctx, "mkdir -p "+shellQuote(dir), nil); err != nil {
			return err
		}
	}
	return nil
}

func writeToSandbox(ctx context.Context, sandbox *e2b.Sandbox, filePath string, reader io.Reader, opts *e2b.FilesystemWriteOpts) error {
	if err := ensureSandboxFileDir(ctx, sandbox, filePath); err != nil {
		return err
	}
	_, err := sandbox.Files.Write(ctx, filePath, reader, opts)
	return err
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
	timeout := request.Timeout
	if timeout <= 0 {
		timeout = 60 * time.Second
		request.Timeout = timeout
	}
	commandCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	sandbox, fromCache, err := p.getSandbox(commandCtx, sandboxID)
	if err != nil {
		return CommandResult{}, err
	}
	process, err := startE2BCommand(sandbox.Commands)(commandCtx, request)
	if err != nil && fromCache && isStaleSandboxHandleError(err) {
		sandbox, err = p.reconnectSandbox(commandCtx, sandboxID, sandbox)
		if err != nil {
			return CommandResult{}, err
		}
		process, err = startE2BCommand(sandbox.Commands)(commandCtx, request)
	}
	if err != nil {
		if isSandboxNotFoundError(err) {
			p.sandboxHandles.evictIfSame(sandboxID, sandbox)
		}
		return CommandResult{}, fmt.Errorf("start sandbox command: %w", err)
	}
	if process == nil {
		return CommandResult{}, errors.New("start sandbox command: missing process handle")
	}
	res, err := finishStartedCommand(commandCtx, request, process)
	if err != nil && (isStaleSandboxHandleError(err) || isSandboxNotFoundError(err)) {
		p.sandboxHandles.evictIfSame(sandboxID, sandbox)
	}
	return res, err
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
		return CommandResult{}, fmt.Errorf("start sandbox command: %w", err)
	}
	if process == nil {
		return CommandResult{}, errors.New("start sandbox command: missing process handle")
	}
	return finishStartedCommand(commandCtx, request, process)
}

func finishStartedCommand(commandCtx context.Context, request CommandRequest, process commandProcess) (CommandResult, error) {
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
	sandbox, fromCache, err := p.getSandbox(ctx, sandboxID)
	if err != nil {
		return false, err
	}
	exists, err = sandbox.Files.Exists(ctx, filePath, nil)
	if err != nil && fromCache && isStaleSandboxHandleError(err) {
		sandbox, err = p.reconnectSandbox(ctx, sandboxID, sandbox)
		if err != nil {
			return false, err
		}
		exists, err = sandbox.Files.Exists(ctx, filePath, nil)
	}
	if isSandboxNotFoundError(err) {
		p.sandboxHandles.evictIfSame(sandboxID, sandbox)
	}
	return exists, err
}

func shellQuote(value string) string {
	if value == "" {
		return "''"
	}
	return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'"
}

// StartBackgroundCommand 通过 E2B 进程 API 启动后台命令。
// stdin 非空时直接写入进程并关闭 EOF；为空时不启用 stdin 通道。
func (p *E2BProvider) StartBackgroundCommand(ctx context.Context, sandboxID string, command string, stdin []byte) (err error) {
	ctx, finish := observeProviderCall(ctx, "start_background_command", sandboxID)
	defer func() { finish(err) }()
	if strings.TrimSpace(sandboxID) == "" {
		return errors.New("sandbox id is required")
	}
	if strings.TrimSpace(command) == "" {
		return errors.New("sandbox command is required")
	}
	sandbox, fromCache, err := p.getSandbox(ctx, sandboxID)
	if err != nil {
		return err
	}
	opts := &e2b.CommandStartOpts{Background: true}
	if len(stdin) != 0 {
		stdinEnabled := true
		opts.Stdin = &stdinEnabled
	}
	execution, err := sandbox.Commands.Run(ctx, command, opts)
	if err != nil && fromCache && isStaleSandboxHandleError(err) {
		sandbox, err = p.reconnectSandbox(ctx, sandboxID, sandbox)
		if err != nil {
			return err
		}
		execution, err = sandbox.Commands.Run(ctx, command, opts)
	}
	if err != nil {
		if isSandboxNotFoundError(err) {
			p.sandboxHandles.evictIfSame(sandboxID, sandbox)
		}
		return fmt.Errorf("start sandbox background command: %w", err)
	}
	handle, ok := execution.(*e2b.CommandHandle)
	if !ok {
		return fmt.Errorf("sandbox background command execution type = %T, want *e2b.CommandHandle", execution)
	}
	defer handle.Disconnect()
	if handle.Pid == 0 {
		return errors.New("sandbox background command returned an invalid PID")
	}
	if len(stdin) == 0 {
		return nil
	}
	if err := sandbox.Commands.SendStdin(ctx, handle.Pid, stdin, nil); err != nil {
		_, _ = handle.Kill()
		if isStaleSandboxHandleError(err) || isSandboxNotFoundError(err) {
			p.sandboxHandles.evictIfSame(sandboxID, sandbox)
		}
		return fmt.Errorf("send sandbox command stdin: %w", err)
	}
	if err := sandbox.Commands.CloseStdin(ctx, handle.Pid, nil); err != nil {
		_, _ = handle.Kill()
		if isStaleSandboxHandleError(err) || isSandboxNotFoundError(err) {
			p.sandboxHandles.evictIfSame(sandboxID, sandbox)
		}
		return fmt.Errorf("close sandbox command stdin: %w", err)
	}
	return nil
}

func (p *E2BProvider) getSandbox(ctx context.Context, sandboxID string) (*e2b.Sandbox, bool, error) {
	if sandbox, ok := p.sandboxHandles.get(sandboxID, p.currentTime()); ok {
		return sandbox, true, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	ch := p.connectGroup.DoChan(sandboxID, func() (any, error) {
		if sandbox, ok := p.sandboxHandles.get(sandboxID, p.currentTime()); ok {
			return sandbox, nil
		}
		connectCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), p.connectTimeout())
		defer cancel()
		sandbox, err := p.connect(connectCtx, sandboxID)
		if err != nil {
			return nil, err
		}
		p.sandboxHandles.put(sandboxID, sandbox, p.currentTime(), sandboxHandleCacheTTL(p.sandboxTimeout()))
		return sandbox, nil
	})
	select {
	case <-ctx.Done():
		return nil, false, ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			return nil, false, res.Err
		}
		return res.Val.(*e2b.Sandbox), false, nil
	}
}

func (p *E2BProvider) reconnectSandbox(ctx context.Context, sandboxID string, stale *e2b.Sandbox) (*e2b.Sandbox, error) {
	p.sandboxHandles.evictIfSame(sandboxID, stale)
	sandbox, _, err := p.getSandbox(ctx, sandboxID)
	return sandbox, err
}

func (p *E2BProvider) connect(ctx context.Context, sandboxID string) (*e2b.Sandbox, error) {
	timeoutMs := int(p.sandboxTimeout() / time.Millisecond)
	sandbox, err := e2b.Connect(ctx, sandboxID, &e2b.SandboxConnectOpts{
		ConnectionOpts: ConnectionOptsFromConfig(p.cfg),
		TimeoutMs:      &timeoutMs,
	})
	if err != nil {
		return nil, err
	}
	return sandbox, nil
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
