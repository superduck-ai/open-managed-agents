package e2bruntime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	pathpkg "path"
	"strings"
	"sync/atomic"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/common/collections"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/networkpolicy"
	"github.com/superduck-ai/open-managed-agents/internal/runtime/sandboxruntime"
	"golang.org/x/sync/singleflight"

	e2b "github.com/superduck-ai/e2b-go-sdk"
	e2bapi "github.com/superduck-ai/e2b-go-sdk/api"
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
	cfg                  config.E2BConfig
	packageHosts         []string
	serviceHosts         serviceHostCache
	handles              sandboxHandleCache
	resumes              singleflight.Group
	beforeAcquireConnect func(sandboxID string)
	beforeRemoteConnect  func(sandboxID string)
	now                  func() time.Time
}

const defaultSandboxTimeout = 30 * time.Second

var (
	errStaleSandboxConnect      = errors.New("sandbox connection invalidated by concurrent lifecycle change")
	errUncertainConnectCapacity = errors.New("uncertain sandbox connect tracking capacity exhausted")
	errUnconfirmedTimeout       = errors.New("sandbox timeout update did not receive a confirmed provider response")
)

func durationToPositiveMs(d time.Duration) int {
	if d <= 0 {
		return 0
	}
	ms := int(d / time.Millisecond)
	if ms == 0 {
		return 1
	}
	return ms
}

func NewProvider(cfg config.E2BConfig, packageHosts ...string) *E2BProvider {
	return &E2BProvider{cfg: cfg, packageHosts: append([]string(nil), packageHosts...)}
}

func normalizeAPIURL(apiURL string) string {
	if apiURL == "" {
		apiURL = strings.TrimSpace(os.Getenv("E2B_API_URL"))
	}
	if base := strings.TrimRight(apiURL, "/"); base != "" {
		return base
	}
	return apiURL
}

func ConnectionOptsFromConfig(cfg config.E2BConfig) e2b.ConnectionOpts {
	requestTimeoutMs := int(cfg.RequestTimeout / time.Millisecond)
	debug := cfg.Debug
	return e2b.ConnectionOpts{
		ApiKey:           cfg.APIKey,
		AccessToken:      cfg.AccessToken,
		Domain:           cfg.Domain,
		ApiUrl:           normalizeAPIURL(cfg.APIURL),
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
	timeout := resolved.Timeout
	if timeout <= 0 {
		timeout = p.sandboxTimeout()
	}
	timeoutMs := durationToPositiveMs(timeout)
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
	startedAt := time.Now()
	sandbox, err := e2b.Create(ctx, resolved.Template, opts)
	if err != nil {
		return Sandbox{}, err
	}
	p.handles.put(sandbox.SandboxID, sandbox, p.handleTTL(time.Duration(timeoutMs)*time.Millisecond), startedAt)
	return Sandbox{ID: sandbox.SandboxID}, nil
}

func (p *E2BProvider) nowTime() time.Time {
	if p.now != nil {
		return p.now()
	}
	return time.Now()
}

func (p *E2BProvider) connectTimeout() time.Duration {
	if p.cfg.RequestTimeout > 0 {
		return p.cfg.RequestTimeout
	}
	return 15 * time.Second
}

func sandboxPath(sandboxID string) string {
	return "/sandboxes/" + url.PathEscape(sandboxID)
}

func drainConnectFlights(ctx context.Context, flights []*connectFlight, cancelFns []context.CancelFunc) (error, error) {
	for _, cancel := range cancelFns {
		cancel()
	}
	var drainErr error
	for _, flight := range flights {
		select {
		case <-flight.done:
			if drainErr == nil && flight.drainErr != nil {
				drainErr = flight.drainErr
			}
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return drainErr, nil
}

func (p *E2BProvider) withControlLifecycle(ctx context.Context, sandboxID string, checkUncertain bool, fn func(*e2bapi.ApiClient, string) error) error {
	if sandboxID == "" {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	flights, cancelFns := p.handles.startLifecycle(sandboxID)
	defer p.handles.finishLifecycle(sandboxID)
	drainErr, ctxErr := drainConnectFlights(ctx, flights, cancelFns)
	if ctxErr != nil {
		return ctxErr
	}
	if checkUncertain {
		if drainErr == nil {
			drainErr = p.handles.uncertainConnectError(sandboxID, p.nowTime())
		}
		if drainErr != nil {
			return drainErr
		}
	}
	client, err := p.controlClient()
	if err != nil {
		return err
	}
	return fn(client, sandboxPath(sandboxID))
}

func (p *E2BProvider) invalidateAndDrain(ctx context.Context, sandboxID string) (uint64, error) {
	for {
		epoch, flights, cancelFns, waitGate := p.handles.evictOrWaitLifecycle(sandboxID)
		if waitGate != nil {
			select {
			case <-waitGate:
				continue
			case <-ctx.Done():
				return 0, ctx.Err()
			}
		}
		if _, ctxErr := drainConnectFlights(ctx, flights, cancelFns); ctxErr != nil {
			return 0, ctxErr
		}
		return epoch, nil
	}
}

func (p *E2BProvider) controlClient() (*e2bapi.ApiClient, error) {
	connOpts := ConnectionOptsFromConfig(p.cfg)
	cfg := e2b.NewConnectionConfig(&connOpts)
	client, err := e2bapi.NewApiClient(&e2bapi.ClientConfig{
		ApiKey:           cfg.ApiKey,
		AccessToken:      cfg.AccessToken,
		Domain:           cfg.Domain,
		ApiUrl:           cfg.ApiUrl,
		RequestTimeoutMs: cfg.RequestTimeoutMs,
		Headers:          cfg.Headers,
		Proxy:            cfg.Proxy,
	}, e2bapi.WithRequireApiKey())
	if err != nil {
		return nil, err
	}
	client.HttpClient.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return client, nil
}

func responseStatusCode(resp *http.Response) int {
	if resp == nil {
		return 0
	}
	return resp.StatusCode
}

func isDirectNotFound(resp *http.Response, err error) bool {
	var notFound *e2bapi.NotFoundError
	return responseStatusCode(resp) == http.StatusNotFound && errors.As(err, &notFound)
}

func wrapDirectControlError(resp *http.Response, err error) error {
	if isDirectNotFound(resp, err) {
		return fmt.Errorf("%w: %w", sandboxruntime.ErrSandboxNotFound, err)
	}
	return classifySandboxError(err)
}

func (p *E2BProvider) Pause(ctx context.Context, sandboxID string) (err error) {
	ctx, finish := observeProviderCall(ctx, "pause", sandboxID)
	defer func() { finish(err) }()
	return p.withControlLifecycle(ctx, sandboxID, true, func(client *e2bapi.ApiClient, basePath string) error {
		resp, err := client.Post(ctx, basePath+"/pause", struct{}{}, nil)
		if err == nil {
			if code := responseStatusCode(resp); code != http.StatusNoContent {
				return fmt.Errorf("pause sandbox %q: unexpected HTTP status %d", sandboxID, code)
			}
			return nil
		}
		var apiErr *e2bapi.ApiError
		if responseStatusCode(resp) != http.StatusConflict || !errors.As(err, &apiErr) {
			return wrapDirectControlError(resp, err)
		}
		var info e2bapi.SandboxResponse
		infoResp, err := client.Get(ctx, basePath, &info)
		if err != nil {
			return wrapDirectControlError(infoResp, err)
		}
		if code := responseStatusCode(infoResp); code != http.StatusOK {
			return fmt.Errorf("pause sandbox conflict: unexpected sandbox info HTTP status %d", code)
		}
		if info.SandboxID != sandboxID || !strings.EqualFold(info.State, "paused") {
			return fmt.Errorf("pause sandbox conflict: sandbox %q state is %q", info.SandboxID, info.State)
		}
		return nil
	})
}

func (p *E2BProvider) Kill(ctx context.Context, sandboxID string) (err error) {
	ctx, finish := observeProviderCall(ctx, "kill", sandboxID)
	defer func() { finish(err) }()
	return p.withControlLifecycle(ctx, sandboxID, false, func(client *e2bapi.ApiClient, basePath string) error {
		resp, err := client.Delete(ctx, basePath, nil)
		if err == nil {
			if code := responseStatusCode(resp); code != http.StatusNoContent {
				return fmt.Errorf("kill sandbox %q: unexpected HTTP status %d", sandboxID, code)
			}
			p.handles.clearUncertain(sandboxID)
			return nil
		}
		if isDirectNotFound(resp, err) {
			p.handles.clearUncertain(sandboxID)
			return nil
		}
		return err
	})
}

func isStaleTimeoutError(err error) bool {
	if errors.Is(err, sandboxruntime.ErrSandboxNotFound) {
		return true
	}
	var apiErr *e2bapi.ApiError
	return errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusConflict
}

func (p *E2BProvider) postSandboxTimeout(ctx context.Context, sandboxID string, timeout time.Duration) error {
	client, err := p.controlClient()
	if err != nil {
		return err
	}
	timeoutSec := int(math.Ceil(float64(durationToPositiveMs(timeout)) / 1000.0))
	var payload map[string]json.RawMessage
	resp, err := client.Post(ctx, sandboxPath(sandboxID)+"/timeout", e2bapi.SetTimeoutRequest{Timeout: timeoutSec}, &payload)
	if err == nil {
		if code := responseStatusCode(resp); code == http.StatusNoContent || (code == http.StatusOK && payload != nil) {
			return nil
		}
		return fmt.Errorf("%w: unexpected HTTP status %d", errUnconfirmedTimeout, responseStatusCode(resp))
	}
	if isDirectNotFound(resp, err) {
		return fmt.Errorf("%w: %w", sandboxruntime.ErrSandboxNotFound, err)
	}
	var apiErr *e2bapi.ApiError
	if responseStatusCode(resp) == http.StatusConflict && errors.As(err, &apiErr) {
		return err
	}
	return fmt.Errorf("%w: %w", errUnconfirmedTimeout, err)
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
	if err := ctx.Err(); err != nil {
		return err
	}
	reqStartedAt := time.Now()
	handle, epoch, cached := p.handles.getWithEpoch(sandboxID, reqStartedAt)
	if cached {
		err := p.postSandboxTimeout(ctx, sandboxID, timeout)
		if err == nil {
			p.handles.refresh(sandboxID, handle, p.handleTTL(timeout), reqStartedAt)
			return nil
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		p.handles.evictHandle(sandboxID, handle)
		if !isStaleTimeoutError(err) {
			return err
		}
	}
	return p.resumeSandbox(ctx, sandboxID, timeout, reqStartedAt, epoch)
}

func (p *E2BProvider) SetRunningTimeout(ctx context.Context, sandboxID string, timeout time.Duration) (err error) {
	ctx, finish := observeProviderCall(ctx, "set_running_timeout", sandboxID)
	defer func() { finish(err) }()
	if strings.TrimSpace(sandboxID) == "" {
		return errors.New("sandbox id is required")
	}
	if timeout <= 0 {
		timeout = p.sandboxTimeout()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	reqStartedAt := time.Now()
	handle, _, cached := p.handles.getWithEpoch(sandboxID, reqStartedAt)
	if err := p.postSandboxTimeout(ctx, sandboxID, timeout); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if cached {
			p.handles.evictHandle(sandboxID, handle)
		}
		return err
	}
	if cached {
		p.handles.refresh(sandboxID, handle, p.handleTTL(timeout), reqStartedAt)
	}
	return nil
}

type resumeFlightResult struct {
	timeout time.Duration
}

func (p *E2BProvider) ResumeSandbox(ctx context.Context, sandboxID string, timeout time.Duration) (err error) {
	ctx, finish := observeProviderCall(ctx, "resume", sandboxID)
	defer func() { finish(err) }()
	if strings.TrimSpace(sandboxID) == "" {
		return errors.New("sandbox id is required")
	}
	if timeout <= 0 {
		timeout = p.sandboxTimeout()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	ch := p.resumes.DoChan(sandboxID, func() (any, error) {
		flightCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), p.connectTimeout())
		defer cancel()
		epoch, err := p.invalidateAndDrain(flightCtx, sandboxID)
		if err != nil {
			return resumeFlightResult{}, err
		}
		if err := p.resumeSandbox(flightCtx, sandboxID, timeout, time.Now(), epoch); err != nil {
			return resumeFlightResult{}, err
		}
		return resumeFlightResult{timeout: timeout}, nil
	})
	var res singleflight.Result
	select {
	case <-ctx.Done():
		return ctx.Err()
	case res = <-ch:
	}
	if res.Err != nil {
		return res.Err
	}
	if res.Shared {
		if result, ok := res.Val.(resumeFlightResult); ok && timeout > result.timeout {
			return p.SetRunningTimeout(ctx, sandboxID, timeout)
		}
	}
	return nil
}

func (p *E2BProvider) needsLeaseRefresh(startedAt time.Time, reqStartedAt time.Time, timeout time.Duration, now time.Time) bool {
	return startedAt.Before(reqStartedAt) || !startedAt.Add(p.handleTTL(timeout)).After(now)
}

func (p *E2BProvider) resumeSandbox(ctx context.Context, sandboxID string, timeout time.Duration, reqStartedAt time.Time, expectedEpoch uint64) error {
	for attempt := range 2 {
		connected, err := p.connectFresh(ctx, sandboxID, expectedEpoch, false)
		if err != nil {
			return classifySandboxError(err)
		}
		needsRefresh := p.needsLeaseRefresh(connected.startedAt, reqStartedAt, timeout, time.Now())
		if timeout == p.sandboxTimeout() && !needsRefresh {
			return nil
		}
		renewStartedAt := time.Now()
		if err := p.postSandboxTimeout(ctx, sandboxID, timeout); err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			p.handles.evictHandle(sandboxID, connected.sandbox)
			if attempt == 0 && needsRefresh && isStaleTimeoutError(err) {
				reqStartedAt = renewStartedAt
				expectedEpoch = connected.epoch
				continue
			}
			return classifySandboxError(err)
		}
		p.handles.refresh(sandboxID, connected.sandbox, p.handleTTL(timeout), renewStartedAt)
		return nil
	}
	return nil
}

func classifySandboxError(err error) error {
	var notFound *e2b.SandboxNotFoundError
	if errors.As(err, &notFound) {
		return fmt.Errorf("%w: %w", sandboxruntime.ErrSandboxNotFound, err)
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

type startAttemptTrace struct {
	getConnCount  atomic.Int32
	touchedServer atomic.Bool
}

func withStartAttemptTrace(ctx context.Context) (context.Context, *startAttemptTrace) {
	tracker := &startAttemptTrace{}
	touch := func() { tracker.touchedServer.Store(true) }
	trace := &httptrace.ClientTrace{
		GetConn: func(string) { tracker.getConnCount.Add(1) },
		ConnectDone: func(_, _ string, err error) {
			if err == nil {
				touch()
			}
		},
		GotConn:      func(httptrace.GotConnInfo) { touch() },
		WroteHeaders: touch,
		WroteRequest: func(httptrace.WroteRequestInfo) { touch() },
	}
	return httptrace.WithClientTrace(ctx, trace), tracker
}

func (t *startAttemptTrace) unaccepted() bool {
	return t != nil && t.getConnCount.Load() == 1 && !t.touchedServer.Load()
}

func isSandboxNotFoundRejection(err error) bool {
	var notFound *e2bapi.NotFoundError
	return isSandboxNotFoundError(err) || errors.As(err, &notFound)
}

func isDefinitiveClientRejection(err error) bool {
	if isSandboxNotFoundRejection(err) {
		return true
	}
	var authErr *e2bapi.AuthenticationError
	var rateErr *e2bapi.RateLimitError
	if errors.As(err, &authErr) || errors.As(err, &rateErr) {
		return true
	}
	var apiErr *e2bapi.ApiError
	return errors.As(err, &apiErr) && apiErr.StatusCode >= http.StatusBadRequest && apiErr.StatusCode < http.StatusInternalServerError && apiErr.StatusCode != http.StatusRequestTimeout
}

func isDialError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return false
	}
	var opErr *net.OpError
	return errors.As(err, &opErr) && opErr.Op == "dial"
}

func definitiveConnectFailure(err error, tracker *startAttemptTrace) bool {
	if tracker == nil {
		return false
	}
	if tracker.getConnCount.Load() == 0 && !tracker.touchedServer.Load() {
		return true
	}
	return (tracker.unaccepted() && isDialError(err)) || isDefinitiveClientRejection(err)
}

func wrapUnacceptedStartError(err error, unaccepted bool) error {
	if unaccepted && isDialError(err) {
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
	sandbox, epoch, fromCache, err := p.connect(ctx, sandboxID)
	if err != nil {
		return zero, classifySandboxError(err)
	}
	res, err := fn(sandbox)
	if err == nil {
		return res, nil
	}
	if ctx.Err() == nil {
		p.handles.evictHandle(sandboxID, sandbox)
	}
	if !fromCache || ctx.Err() != nil || isSandboxNotFoundError(err) || (canRetry != nil && !canRetry(err)) {
		return zero, err
	}
	if retryDelay > 0 {
		select {
		case <-ctx.Done():
			return zero, errors.Join(ctx.Err(), err)
		case <-time.After(retryDelay):
		}
	}
	fresh, reconnectErr := p.connectFresh(ctx, sandboxID, epoch, true)
	if reconnectErr != nil {
		return zero, errors.Join(classifySandboxError(reconnectErr), err)
	}
	res, err = fn(fresh.sandbox)
	if err != nil && ctx.Err() == nil {
		p.handles.evictHandle(sandboxID, fresh.sandbox)
	}
	return res, err
}

func (p *E2BProvider) WriteFile(ctx context.Context, sandboxID string, filePath string, data []byte) (err error) {
	ctx, finish := observeProviderCall(ctx, "write_file", sandboxID)
	defer func() { finish(err) }()
	if strings.TrimSpace(sandboxID) == "" {
		return errors.New("sandbox id is required")
	}
	if strings.TrimSpace(filePath) == "" {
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
	_, err = withSandboxHandle(p, ctx, sandboxID, 0, func(error) bool { return false }, func(sandbox *e2b.Sandbox) (struct{}, error) {
		return struct{}{}, p.writeToSandbox(ctx, sandbox, filePath, reader, &e2b.FilesystemWriteOpts{UseOctetStream: true})
	})
	return err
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
		return executeCommand(commandCtx, request, startE2BCommand(sandbox.Commands, p.cfg.RequestTimeout))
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

type commandWaitOutcome struct {
	result CommandResult
	err    error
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

func commandStartTimeouts(requestTimeout time.Duration, commandTimeout time.Duration) (int, int) {
	timeoutMs := durationToPositiveMs(commandTimeout)
	reqTimeout := commandTimeout
	if requestTimeout > 0 && requestTimeout < reqTimeout {
		reqTimeout = requestTimeout
	}
	return timeoutMs, durationToPositiveMs(reqTimeout)
}

func startE2BCommand(commands *e2b.Commands, requestTimeout time.Duration) commandStarter {
	return func(ctx context.Context, request CommandRequest) (commandProcess, error) {
		opts := &e2b.CommandStartOpts{Background: true}
		if len(request.Stdin) != 0 {
			stdinEnabled := true
			opts.Stdin = &stdinEnabled
		}
		if request.Timeout > 0 {
			timeoutMs, reqTimeoutMs := commandStartTimeouts(requestTimeout, request.Timeout)
			opts.TimeoutMs = &timeoutMs
			opts.RequestTimeoutMs = &reqTimeoutMs
		}
		traceCtx, tracker := withStartAttemptTrace(ctx)
		execution, err := commands.Run(traceCtx, request.Command, opts)
		if err != nil {
			return nil, wrapUnacceptedStartError(err, tracker.unaccepted())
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
		process, err := startE2BCommand(sandbox.Commands, 0)(ctx, CommandRequest{Command: command, Stdin: stdin})
		if err != nil {
			return struct{}{}, fmt.Errorf("start sandbox background command: %w", err)
		}
		defer process.Disconnect()
		if len(stdin) == 0 {
			return struct{}{}, nil
		}
		return struct{}{}, sendCommandStdin(ctx, process, stdin)
	})
	return err
}

type connectedSandbox struct {
	sandbox   *e2b.Sandbox
	startedAt time.Time
	epoch     uint64
}

type connectStatusObserver struct {
	closed     atomic.Bool
	responses  atomic.Int32
	statusCode atomic.Int32
}

func (o *connectStatusObserver) Debug(...any) {}

func (o *connectStatusObserver) Warn(...any) {}

func (o *connectStatusObserver) Error(args ...any) {
	o.Info(args...)
}

func (o *connectStatusObserver) Info(args ...any) {
	if o.closed.Load() || len(args) < 2 {
		return
	}
	if label, ok := args[0].(string); ok && label == "Response:" {
		if code, ok := args[1].(int); ok {
			o.responses.Add(1)
			o.statusCode.Store(int32(code))
		}
	}
}

func validateConnectResponse(sandboxID string, sandbox *e2b.Sandbox, observer *connectStatusObserver) error {
	if count := observer.responses.Load(); count != 1 {
		return fmt.Errorf("sandbox connect observed %d HTTP responses", count)
	}
	if status := int(observer.statusCode.Load()); status != http.StatusOK && status != http.StatusCreated {
		return fmt.Errorf("unexpected sandbox connect HTTP status %d", status)
	}
	if sandbox == nil || sandbox.SandboxID != sandboxID {
		got := ""
		if sandbox != nil {
			got = sandbox.SandboxID
		}
		return fmt.Errorf("sandbox connect returned sandbox ID %q for %q", got, sandboxID)
	}
	return nil
}

func (p *E2BProvider) connect(ctx context.Context, sandboxID string) (*e2b.Sandbox, uint64, bool, error) {
	sandbox, epoch, ok := p.handles.getWithEpoch(sandboxID, time.Now())
	if ok {
		return sandbox, epoch, true, nil
	}
	connected, err := p.connectFresh(ctx, sandboxID, epoch, true)
	if err != nil {
		return nil, 0, false, err
	}
	return connected.sandbox, connected.epoch, false, nil
}

func (p *E2BProvider) connectFresh(ctx context.Context, sandboxID string, expectedEpoch uint64, requireFresh bool) (connectedSandbox, error) {
	for range 2 {
		if err := ctx.Err(); err != nil {
			return connectedSandbox{}, err
		}
		if hook := p.beforeAcquireConnect; hook != nil {
			hook(sandboxID)
		}
		flight, leader, connectCtx, err := p.handles.acquireConnectFlight(sandboxID, expectedEpoch, p.connectTimeout())
		if err != nil {
			return connectedSandbox{}, err
		}
		if leader {
			go p.runConnectFlight(sandboxID, flight, connectCtx)
		}
		select {
		case <-ctx.Done():
			return connectedSandbox{}, ctx.Err()
		case <-flight.invalidated:
			return connectedSandbox{}, errStaleSandboxConnect
		case <-flight.done:
			if flight.err != nil {
				return connectedSandbox{}, flight.err
			}
			resolved, ok, err := p.handles.resolveConnectedHandle(sandboxID, expectedEpoch, flight, time.Now(), requireFresh)
			if err != nil {
				return connectedSandbox{}, err
			}
			if ok {
				return resolved, nil
			}
		}
	}
	return connectedSandbox{}, errStaleSandboxConnect
}

func (p *E2BProvider) runConnectFlight(sandboxID string, flight *connectFlight, connectCtx context.Context) {
	defer close(flight.done)
	defer p.handles.abortConnect(sandboxID, flight)
	defer func() {
		p.handles.completeDispatchedConnect(sandboxID, flight, nil, false, 0, p.nowTime())
	}()
	defer flight.cancel()
	if hook := p.beforeRemoteConnect; hook != nil {
		hook(sandboxID)
	}
	if err := p.handles.markConnectDispatched(sandboxID, flight, p.nowTime()); err != nil {
		flight.err = err
		return
	}
	if connectCtx.Err() != nil {
		flight.err = errStaleSandboxConnect
		return
	}
	traceCtx, tracker := withStartAttemptTrace(connectCtx)
	timeout := p.sandboxTimeout()
	timeoutMs := durationToPositiveMs(timeout)
	startedAt := time.Now()
	connOpts := ConnectionOptsFromConfig(p.cfg)
	statusObserver := &connectStatusObserver{}
	connOpts.Logger = statusObserver
	sandbox, err := e2b.Connect(traceCtx, sandboxID, &e2b.SandboxConnectOpts{
		ConnectionOpts: connOpts,
		TimeoutMs:      &timeoutMs,
	})
	statusObserver.closed.Store(true)
	if err != nil && statusObserver.responses.Load() > 1 {
		err = errors.New("multiple HTTP responses during sandbox connect")
		tracker = nil
	} else if err == nil {
		if invalidErr := validateConnectResponse(sandboxID, sandbox, statusObserver); invalidErr != nil {
			err = invalidErr
			tracker = nil
		}
	}
	if err != nil {
		var drainErr error
		clearUncertain := false
		if !definitiveConnectFailure(err, tracker) {
			drainErr = fmt.Errorf("in-flight sandbox connect ended without definitive provider response: %w", err)
			flight.drainErr = drainErr
		} else {
			clearUncertain = isSandboxNotFoundRejection(err)
		}
		p.handles.completeDispatchedConnect(sandboxID, flight, drainErr, clearUncertain, p.connectTimeout(), p.nowTime())
		select {
		case <-flight.invalidated:
			flight.err = errStaleSandboxConnect
		default:
			flight.err = err
		}
		return
	}
	p.handles.completeDispatchedConnect(sandboxID, flight, nil, true, 0, p.nowTime())
	ttl := p.handleTTL(timeout)
	epoch, ok := p.handles.finishConnect(sandboxID, flight, sandbox, ttl, startedAt)
	if !ok {
		flight.err = errStaleSandboxConnect
		return
	}
	flight.result = connectedSandbox{sandbox: sandbox, startedAt: startedAt, epoch: epoch}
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
