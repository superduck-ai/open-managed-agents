package environments

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/logging"
	"github.com/superduck-ai/open-managed-agents/internal/runtime/e2bruntime"
)

const (
	terminalKillTimeout = 30 * time.Second
	terminalMaxOutput   = 16 << 20
	terminalDefaultCols = 80
	terminalDefaultRows = 24
)

type terminalPTYOpener interface {
	OpenPTY(ctx context.Context, sandboxID string, request e2bruntime.PTYRequest) (e2bruntime.PTY, error)
}

type terminalSlotKey struct {
	owner         string
	workspaceUUID string
	environmentID string
}

type terminalSession struct {
	cancel         func(error)
	done           chan struct{}
	doneOnce       sync.Once
	mode           string
	sandboxID      string
	template       string
	templateSource string
	configDigest   string
	expiresAt      time.Time
}

func (s *terminalSession) handoff() {
	s.doneOnce.Do(func() { close(s.done) })
}

type Terminals struct {
	runner   *Runner
	pty      terminalPTYOpener
	cfg      config.EnvironmentTerminalConfig
	console  string
	logger   *slog.Logger
	upgrader websocket.Upgrader
	mu       sync.Mutex
	active   map[string]int
	sessions map[terminalSlotKey]*terminalSession
	retained map[terminalSlotKey]*terminalRetainedSandbox
	tickets  map[string]terminalTicket
}

func NewTerminals(runner *Runner, pty terminalPTYOpener, cfg config.Config, logger *slog.Logger) *Terminals {
	return &Terminals{
		runner:   runner,
		pty:      pty,
		cfg:      cfg.EnvironmentTerminal,
		console:  cfg.Auth.ConsoleURL,
		logger:   logging.LoggerOrDefault(logger),
		upgrader: websocket.Upgrader{ReadBufferSize: 32 << 10, WriteBufferSize: 32 << 10, CheckOrigin: func(*http.Request) bool { return true }},
		active:   map[string]int{},
		sessions: map[terminalSlotKey]*terminalSession{},
		retained: map[terminalSlotKey]*terminalRetainedSandbox{},
		tickets:  map[string]terminalTicket{},
	}
}

func originOf(raw string) string {
	origin, ok := normalizeOrigin(raw)
	if !ok {
		return ""
	}
	return origin
}

func normalizeOrigin(raw string) (string, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || u.User != nil || u.Host == "" {
		return "", false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", false
	}
	return scheme + "://" + normalizeHost(scheme, u.Host), true
}

func normalizeHost(scheme, host string) string {
	host = strings.ToLower(host)
	if trimmed, ok := strings.CutSuffix(host, map[string]string{"http": ":80", "https": ":443"}[scheme]); ok {
		return trimmed
	}
	return host
}

func requestScheme(r *http.Request) string {
	if r.TLS != nil {
		return "https"
	}
	forwarded, _, _ := strings.Cut(r.Header.Get("X-Forwarded-Proto"), ",")
	if forwarded = strings.ToLower(strings.TrimSpace(forwarded)); forwarded == "http" || forwarded == "https" {
		return forwarded
	}
	return ""
}

func TerminalOriginAllowed(r *http.Request, consoleURL string) bool {
	origin, ok := normalizeOrigin(r.Header.Get("Origin"))
	if !ok {
		return false
	}
	if console := originOf(consoleURL); console != "" && origin == console {
		return true
	}
	scheme, host, _ := strings.Cut(origin, "://")
	if expected := requestScheme(r); expected != "" && expected != scheme {
		return false
	}
	return host == normalizeHost(scheme, r.Host)
}

func IsTerminalHandshake(r *http.Request, consoleURL string) bool {
	path := r.URL.Path
	return strings.HasPrefix(path, "/api/console/organizations/") && strings.Contains(path, "/environments/") &&
		strings.HasSuffix(path, "/terminal") && websocket.IsWebSocketUpgrade(r) && TerminalOriginAllowed(r, consoleURL)
}

func terminalOwner(principal auth.Principal) string {
	for _, id := range []string{principal.UserUUID, principal.AccountUUID, principal.APIKeyUUID} {
		if id != "" {
			return id
		}
	}
	return principal.WorkspaceUUID
}

func (t *Terminals) acquireSession(ctx context.Context, key terminalSlotKey, session *terminalSession, mode string, fresh bool) (func(), *terminalRetainedSandbox, error) {
	for {
		t.mu.Lock()
		if prev := t.sessions[key]; prev != nil {
			prev.cancel(errTerminalReplaced)
			done := prev.done
			t.mu.Unlock()
			select {
			case <-done:
				continue
			case <-ctx.Done():
				return nil, nil, context.Cause(ctx)
			}
		}
		if entry := t.retained[key]; entry != nil {
			if entry.timer != nil {
				entry.timer.Stop()
			}
			delete(t.retained, key)
			reusable := !fresh && entry.mode == mode && time.Until(entry.expiresAt) > terminalMinRetainRemaining
			if reusable {
				session.mode = mode
				t.sessions[key] = session
				t.mu.Unlock()
				return t.slotReleaser(key, session), entry, nil
			}
			t.decrementActiveLocked(key.owner)
			t.mu.Unlock()
			t.kill(entry.env, entry.sandboxID)
			continue
		}
		if t.active[key.owner] >= t.cfg.MaxPerUser {
			t.mu.Unlock()
			return nil, nil, errTerminalLimit
		}
		t.active[key.owner]++
		session.mode = mode
		t.sessions[key] = session
		t.mu.Unlock()
		return t.slotReleaser(key, session), nil, nil
	}
}

func (t *Terminals) slotReleaser(key terminalSlotKey, session *terminalSession) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			t.mu.Lock()
			if t.sessions[key] == session {
				delete(t.sessions, key)
				t.decrementActiveLocked(key.owner)
			}
			t.mu.Unlock()
			session.handoff()
		})
	}
}

type terminalSize struct {
	Cols uint32 `json:"cols"`
	Rows uint32 `json:"rows"`
}

func terminalSizeFromQuery(query url.Values) terminalSize {
	parse := func(name string, fallback uint32) uint32 {
		value, err := strconv.ParseUint(query.Get(name), 10, 16)
		if err != nil || value == 0 {
			return fallback
		}
		return uint32(value)
	}
	return terminalSize{Cols: parse("cols", terminalDefaultCols), Rows: parse("rows", terminalDefaultRows)}
}

func (t *Terminals) reject(conn *websocket.Conn, err error) {
	out := newTerminalConnection(conn, terminalSize{Cols: terminalDefaultCols, Rows: terminalDefaultRows}, func(error) {})
	out.fail(err)
	out.exit(-1)
	out.finish()
}

func (t *Terminals) claimSlot(ctx context.Context, spec terminalSessionSpec, end context.CancelCauseFunc, out *terminalConnection) (terminalSlotKey, *terminalSession, *terminalRetainedSandbox, func(), bool) {
	if spec.owner == "" {
		return terminalSlotKey{}, nil, nil, func() {}, true
	}
	key := terminalSlotKey{owner: spec.owner, workspaceUUID: spec.env.WorkspaceUUID, environmentID: spec.env.ExternalID}
	session := &terminalSession{cancel: end, done: make(chan struct{}), mode: spec.mode}
	release, retained, err := t.acquireSession(ctx, key, session, spec.mode, spec.fresh)
	if err == nil {
		return key, session, retained, release, true
	}
	if err == errTerminalLimit {
		out.fail(err)
		out.exit(-1)
	}
	out.finish()
	return terminalSlotKey{}, nil, nil, nil, false
}

func (t *Terminals) prepareSession(ctx context.Context, spec terminalSessionSpec, retained *terminalRetainedSandbox, out *terminalConnection, end context.CancelCauseFunc) (terminalPrepared, error) {
	if retained != nil {
		prepared, err := t.reattach(ctx, spec, retained, out, end)
		if err == nil {
			return prepared, nil
		}
		if ctx.Err() != nil {
			return terminalPrepared{sandboxID: retained.sandboxID}, context.Cause(ctx)
		}
		t.kill(retained.env, retained.sandboxID)
	}
	if spec.mode == terminalModeLive {
		return t.prepareLive(ctx, spec.env, out, end)
	}
	return t.prepare(ctx, spec.env, out, end)
}

func (t *Terminals) serve(parent context.Context, conn *websocket.Conn, spec terminalSessionSpec, size terminalSize) {
	expiring, cancelExpiry := context.WithTimeoutCause(parent, t.cfg.MaxDuration, errTerminalMaxDuration)
	defer cancelExpiry()
	ctx, end := context.WithCancelCause(expiring)
	defer end(nil)
	out := newTerminalConnection(conn, size, end)
	messages := make(chan terminalMessage, 64)
	go out.readLoop(ctx, messages)
	key, session, retained, release, ok := t.claimSlot(ctx, spec, end, out)
	if !ok {
		return
	}
	defer release()

	started := time.Now()
	prepared, err := t.prepareSession(ctx, spec, retained, out, end)
	if err != nil {
		t.preparationFailed(ctx, spec.env, prepared.sandboxID, err, out)
		t.close(spec.env, prepared.sandboxID, nil, out)
		return
	}
	t.updateSessionMeta(key, session, prepared)
	t.logger.InfoContext(ctx, "environment terminal opened", "environment_id", spec.env.ExternalID, "workspace_id", spec.env.WorkspaceUUID, "sandbox_id", prepared.sandboxID, "mode", spec.mode, "reattached", retained != nil)
	attachCtx, cancelAttach := context.WithDeadlineCause(ctx, prepared.expiresAt, errTerminalMaxDuration)
	reason := t.attach(attachCtx, parent, messages, prepared.pty, out)
	cancelAttach()
	t.logger.InfoContext(ctx, "environment terminal closed", "environment_id", spec.env.ExternalID, "workspace_id", spec.env.WorkspaceUUID, "sandbox_id", prepared.sandboxID, "mode", spec.mode, "reason", reason, "duration_ms", time.Since(started).Milliseconds())
	out.finish()
	if prepared.pty != nil {
		prepared.pty.Close()
	}
	if t.retainOnDisconnect(key, session, spec.env, spec.mode, prepared, reason) {
		return
	}
	if prepared.sandboxID != "" {
		t.kill(spec.env, prepared.sandboxID)
	}
}

func (t *Terminals) preparationFailed(ctx context.Context, env db.Environment, sandboxID string, err error, out *terminalConnection) {
	cause := context.Cause(ctx)
	if cause == errTerminalDisconnected || cause == errTerminalReplaced || cause == errTerminalStopped {
		reason := "disconnected_during_preparation"
		if cause == errTerminalReplaced {
			reason = endTerminal(out, errTerminalReplaced, "replaced")
		} else if cause == errTerminalStopped {
			reason = endTerminal(out, errTerminalStopped, "stopped")
		}
		t.logger.InfoContext(ctx, "environment terminal closed", "environment_id", env.ExternalID, "workspace_id", env.WorkspaceUUID, "sandbox_id", sandboxID, "reason", reason)
		return
	}
	out.fail(err)
	out.exit(-1)
	t.logger.WarnContext(ctx, "environment terminal preparation failed", "environment_id", env.ExternalID, "workspace_id", env.WorkspaceUUID, "sandbox_id", sandboxID, "error", err)
}

func (t *Terminals) close(env db.Environment, sandboxID string, pty e2bruntime.PTY, out *terminalConnection) {
	out.finish()
	if pty != nil {
		pty.Close()
	}
	if sandboxID != "" {
		t.kill(env, sandboxID)
	}
}

func (t *Terminals) attach(ctx, parent context.Context, messages <-chan terminalMessage, pty e2bruntime.PTY, out *terminalConnection) string {
	exited := make(chan int, 1)
	go func() {
		code, _ := pty.Wait()
		exited <- code
	}()
	idle := time.NewTimer(t.cfg.IdleTimeout)
	defer idle.Stop()
	for {
		select {
		case code := <-exited:
			out.exit(code)
			return "exited"
		case message, ok := <-messages:
			if !ok {
				return "disconnected"
			}
			idle.Reset(t.cfg.IdleTimeout)
			if err := relayTerminalMessage(ctx, pty, message); err != nil {
				return "relay_failed"
			}
		case nextSize := <-out.resizes:
			idle.Reset(t.cfg.IdleTimeout)
			_ = pty.Resize(ctx, nextSize.Cols, nextSize.Rows)
		case <-idle.C:
			return endTerminal(out, errTerminalIdle, "idle")
		case <-ctx.Done():
			return terminalEndReason(context.Cause(ctx), parent, out)
		}
	}
}

func terminalEndReason(cause error, parent context.Context, out *terminalConnection) string {
	switch {
	case cause == errTerminalMaxDuration:
		return endTerminal(out, errTerminalMaxDuration, "expired")
	case cause == errTerminalOutputLimit:
		return endTerminal(out, errTerminalOutputLimit, "output_limit")
	case parent.Err() != nil:
		return endTerminal(out, errTerminalShutdown, "shutdown")
	case cause == errTerminalReplaced:
		return endTerminal(out, errTerminalReplaced, "replaced")
	case cause == errTerminalStopped:
		return endTerminal(out, errTerminalStopped, "stopped")
	case cause == errTerminalConnectionLost:
		return "connection_lost"
	default:
		return "disconnected"
	}
}

func endTerminal(out *terminalConnection, notice error, reason string) string {
	out.notice(notice)
	out.exit(-1)
	return reason
}

func (t *Terminals) prepare(ctx context.Context, env db.Environment, out *terminalConnection, end context.CancelCauseFunc) (terminalPrepared, error) {
	r := t.runner
	resolution, choice, err := r.resolveEnvironmentSandbox(env, nil)
	if err != nil {
		return terminalPrepared{}, fmt.Errorf("resolve sandbox: %w", err)
	}
	resolution.Timeout = t.cfg.MaxDuration
	resolution.KillOnTimeout = true
	resolution.Metadata["oma_purpose"] = "terminal"
	source := string(choice.source)
	out.status(terminalModeTemplate, "creating", resolution.Template, source, "")
	sandbox, err := r.provider.Create(ctx, env, nil, resolution)
	if err != nil {
		return terminalPrepared{}, fmt.Errorf("create sandbox: %w", err)
	}
	prepared := terminalPrepared{
		sandboxID:      sandbox.ID,
		template:       resolution.Template,
		templateSource: source,
		envs:           resolution.Envs,
		configDigest:   terminalConfigDigest(env.Config),
		expiresAt:      time.Now().Add(t.cfg.MaxDuration),
	}
	if err := t.provision(ctx, env, sandbox.ID, resolution.Template, choice, out); err != nil {
		return prepared, err
	}
	t.printEnvironmentSummary(ctx, sandbox.ID, env, out)
	out.status(terminalModeTemplate, "opening", resolution.Template, source, sandbox.ID)
	size := out.currentSize()
	pty, err := t.pty.OpenPTY(ctx, sandbox.ID, e2bruntime.PTYRequest{
		Cols:    size.Cols,
		Rows:    size.Rows,
		Timeout: t.cfg.MaxDuration,
		Envs:    resolution.Envs,
		OnData:  terminalOutput(out, end),
	})
	if err != nil {
		return prepared, fmt.Errorf("open shell: %w", err)
	}
	out.setAttached()
	if latest := out.currentSize(); latest != size {
		_ = pty.Resize(ctx, latest.Cols, latest.Rows)
	}
	out.status(terminalModeTemplate, "ready", resolution.Template, source, sandbox.ID)
	prepared.pty = pty
	return prepared, nil
}

func terminalOutput(out *terminalConnection, end context.CancelCauseFunc) func([]byte) {
	var total atomic.Int64
	return func(data []byte) {
		if total.Add(int64(len(data))) > terminalMaxOutput {
			end(errTerminalOutputLimit)
			return
		}
		out.send(websocket.BinaryMessage, data)
	}
}

func (t *Terminals) provision(ctx context.Context, env db.Environment, sandboxID, template string, choice templateChoice, out *terminalConnection) error {
	r := t.runner
	source := string(choice.source)
	out.status(terminalModeTemplate, "configuring", template, source, sandboxID)
	r.persistPackageSources(ctx, sandboxID)
	manifest, provision, err := buildPackageManifest(env.Config)
	if err != nil {
		return fmt.Errorf("read packages: %w", err)
	}
	if !provision || choice.source != templateSourceDefault {
		return nil
	}
	out.status(terminalModeTemplate, "installing", template, source, sandboxID)
	if err := r.installEnvironmentManager(ctx, sandboxID); err != nil {
		return fmt.Errorf("install environment manager: %w", err)
	}
	return r.provisionPackages(ctx, sandboxID, manifest)
}

func (t *Terminals) kill(env db.Environment, sandboxID string) {
	ctx, cancel := context.WithTimeout(context.Background(), terminalKillTimeout)
	defer cancel()
	if err := t.runner.provider.Kill(ctx, sandboxID); err != nil {
		t.logger.WarnContext(ctx, "environment terminal sandbox kill failed", "environment_id", env.ExternalID, "workspace_id", env.WorkspaceUUID, "sandbox_id", sandboxID, "error", err)
	}
}
