package portgateway

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/gorilla/websocket"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/logging"
	"github.com/superduck-ai/open-managed-agents/internal/porttunnel"
	"github.com/superduck-ai/open-managed-agents/internal/runtime/sandboxruntime"
	"github.com/superduck-ai/open-managed-agents/internal/sessionports"
	"golang.org/x/sync/singleflight"
)

const (
	portAccessInterval   = time.Minute
	backgroundOpTimeout  = 10 * time.Second
	wakeCoalesceWindow   = time.Second
	creatingPollInterval = 25 * time.Millisecond
)

type Store interface {
	sandboxruntime.LeaseStore
	FindSessionPortTarget(ctx context.Context, sessionUUID string) (db.SessionPortTarget, error)
	TouchCodeSessionPortAccess(ctx context.Context, organizationUUID, workspaceUUID, codeSessionUUID string, now time.Time, interval time.Duration) error
}

type Deps struct {
	Settings       *sessionports.Settings
	Config         config.SessionPortsConfig
	SandboxTimeout time.Duration
	Store          Store
	Router         porttunnel.Router
	Sandboxes      sandboxruntime.TimeoutExtender
	Logger         *slog.Logger

	CallerWriteTimeout            time.Duration
	FlowControlCallerWriteTimeout time.Duration
}

type Gateway struct {
	settings        *sessionports.Settings
	cfg             config.SessionPortsConfig
	sandboxTimeout  time.Duration
	store           Store
	router          porttunnel.Router
	sandboxes       sandboxruntime.TimeoutExtender
	logger          *slog.Logger
	writeTimeout    time.Duration
	flowTimeout     time.Duration
	wakes           singleflight.Group
	portProtections singleflight.Group
	recentWakes     *throttle
	renewals        *throttle
	touches         *throttle
	upgrader        websocket.Upgrader
	wsPingInterval  time.Duration
	wsPongTimeout   time.Duration
	onRenewAttempt  func()
}

type target struct {
	address sessionports.Address
	session db.SessionPortTarget
}

func New(deps Deps) *Gateway {
	return &Gateway{
		settings:       deps.Settings,
		cfg:            deps.Config,
		sandboxTimeout: deps.SandboxTimeout,
		store:          deps.Store,
		router:         deps.Router,
		sandboxes:      deps.Sandboxes,
		logger:         logging.LoggerOrDefault(deps.Logger),
		writeTimeout:   cmp.Or(deps.CallerWriteTimeout, porttunnel.StallTimeout),
		flowTimeout:    cmp.Or(deps.FlowControlCallerWriteTimeout, porttunnel.FlowControlledWriteTimeout),
		recentWakes:    newThrottle(wakeCoalesceWindow),
		renewals:       newThrottle(deps.SandboxTimeout / 3),
		touches:        newThrottle(portAccessInterval),
		upgrader: websocket.Upgrader{
			HandshakeTimeout: 10 * time.Second,
			CheckOrigin:      func(*http.Request) bool { return true },
		},
	}
}

func (g *Gateway) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if g.settings.MatchesHost(r.Host) {
			g.ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	resolved, failure := g.resolve(r.Context(), r.Host)
	if failure != nil {
		g.fail(w, r, failure)
		return
	}
	tunnel, failure := g.connect(r.Context(), &resolved)
	if failure != nil {
		g.fail(w, r, failure)
		return
	}
	if failure := g.ensurePortProtected(r.Context(), &resolved); failure != nil {
		g.fail(w, r, failure)
		return
	}
	g.keepAlive(&resolved)
	if websocket.IsWebSocketUpgrade(r) {
		g.proxyWebSocket(w, r, resolved, tunnel)
		return
	}
	g.proxyHTTP(w, r, resolved, tunnel)
}

func (g *Gateway) fail(w http.ResponseWriter, r *http.Request, failure *gatewayError) {
	if failure.status >= http.StatusInternalServerError && failure.status != http.StatusServiceUnavailable {
		g.logger.WarnContext(r.Context(), "session port request failed", "status", failure.status, "code", failure.code, "error", failure)
	}
	writeGatewayError(w, failure)
}

func (g *Gateway) resolve(ctx context.Context, host string) (target, *gatewayError) {
	address, err := g.settings.ParseHost(host)
	if err != nil {
		return target{}, notFound(err)
	}
	session, err := g.store.FindSessionPortTarget(ctx, address.SessionUUID)
	if errors.Is(err, db.ErrNotFound) {
		return target{}, notFound(err)
	}
	if err != nil {
		return target{}, internalFailure(err)
	}
	if session.Removed {
		return target{}, notFound(nil)
	}
	if session.CodeSessionUUID == "" || session.ProviderSandboxID == "" ||
		(session.SandboxState != sandboxRunning && session.SandboxState != sandboxPaused && session.SandboxState != sandboxCreating) {
		return target{}, sandboxUnavailable(nil)
	}
	return target{address: address, session: session}, nil
}

func (g *Gateway) keepAlive(resolved *target) {
	now := time.Now()
	codeSessionUUID := resolved.session.CodeSessionUUID
	if g.touches.allow(codeSessionUUID, now) {
		go g.touchPortAccess(resolved.session, now)
	}
	g.renewIfDue(resolved.session, now)
	if resolved.session.SandboxState == sandboxPaused {
		resolved.session.SandboxState = sandboxRunning
	}
}

func (g *Gateway) touchPortAccess(session db.SessionPortTarget, now time.Time) {
	ctx, cancel := context.WithTimeout(context.Background(), backgroundOpTimeout)
	defer cancel()
	if err := g.store.TouchCodeSessionPortAccess(ctx, session.OrganizationUUID, session.WorkspaceUUID, session.CodeSessionUUID, now, portAccessInterval); err != nil {
		g.touches.forget(session.CodeSessionUUID)
		g.logger.WarnContext(ctx, "record session port access", "session_id", session.SessionExternalID, "error", err)
	}
}

func (g *Gateway) canRenewSandbox(ctx context.Context, session db.SessionPortTarget) (db.SessionPortTarget, bool, error) {
	latest, err := g.store.FindSessionPortTarget(ctx, session.SessionUUID)
	if errors.Is(err, db.ErrNotFound) {
		return db.SessionPortTarget{}, false, nil
	}
	if err != nil {
		return db.SessionPortTarget{}, false, err
	}
	ok := !latest.Removed &&
		latest.CodeSessionUUID == session.CodeSessionUUID &&
		latest.ProviderSandboxID != "" &&
		latest.ProviderSandboxID == session.ProviderSandboxID &&
		latest.SandboxUUID == session.SandboxUUID &&
		(latest.SandboxState == sandboxRunning || latest.SandboxState == sandboxPaused)
	return latest, ok, nil
}

func (g *Gateway) renewPortServingLease(ctx context.Context, session db.SessionPortTarget) error {
	_, err := sandboxruntime.RenewLease(ctx, g.store, g.sandboxes, db.EnvironmentSandbox{
		OrganizationUUID: session.OrganizationUUID, WorkspaceUUID: session.WorkspaceUUID, UUID: session.SandboxUUID,
		State: session.SandboxState, ProviderSandboxID: &session.ProviderSandboxID,
	}, g.sandboxTimeout, db.SandboxPhasePortServing)
	return err
}

func (g *Gateway) waitForCreatingTargetReady(ctx context.Context, resolved *target) *gatewayError {
	timeout := cmp.Or(g.cfg.WakeTimeout, backgroundOpTimeout)
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for {
		latest, err := g.store.FindSessionPortTarget(waitCtx, resolved.session.SessionUUID)
		if errors.Is(err, db.ErrNotFound) {
			return notFound(err)
		}
		if err != nil {
			if waitCtx.Err() != nil {
				return waking(waitCtx.Err())
			}
			return internalFailure(err)
		}
		if latest.Removed {
			return notFound(nil)
		}
		if latest.CodeSessionUUID != resolved.session.CodeSessionUUID ||
			latest.SandboxUUID != resolved.session.SandboxUUID ||
			latest.ProviderSandboxID == "" ||
			latest.ProviderSandboxID != resolved.session.ProviderSandboxID {
			return sandboxUnavailable(nil)
		}
		switch latest.SandboxState {
		case sandboxRunning, sandboxPaused:
			resolved.session = latest
			return nil
		case sandboxCreating:
		default:
			return sandboxUnavailable(nil)
		}
		timer := time.NewTimer(creatingPollInterval)
		select {
		case <-waitCtx.Done():
			timer.Stop()
			return waking(waitCtx.Err())
		case <-timer.C:
		}
	}
}

func (g *Gateway) ensurePortProtected(ctx context.Context, resolved *target) *gatewayError {
	if resolved.session.SandboxState == sandboxCreating {
		if failure := g.waitForCreatingTargetReady(ctx, resolved); failure != nil {
			return failure
		}
	}
	state := resolved.session.SandboxState
	if state != sandboxRunning && state != sandboxPaused {
		return sandboxUnavailable(nil)
	}
	providerSandboxID := resolved.session.ProviderSandboxID
	if state == sandboxRunning && g.renewals.fresh(providerSandboxID, time.Now()) {
		return nil
	}
	if state == sandboxPaused {
		g.renewals.forget(providerSandboxID)
	}
	err := g.renewPortServingOnce(ctx, resolved.session)
	if err != nil {
		if errors.Is(err, sandboxruntime.ErrSandboxNotFound) {
			return sandboxUnavailable(err)
		}
		g.logger.WarnContext(ctx, "protect session port sandbox", "session_id", resolved.session.SessionExternalID, "error", err)
		return waking(err)
	}
	if resolved.session.SandboxState == sandboxPaused {
		resolved.session.SandboxState = sandboxRunning
	}
	return nil
}

func (g *Gateway) renewPortServingOnce(ctx context.Context, session db.SessionPortTarget) error {
	if g.onRenewAttempt != nil {
		g.onRenewAttempt()
	}
	providerSandboxID := session.ProviderSandboxID
	ch := g.portProtections.DoChan(providerSandboxID, func() (any, error) {
		opCtx, cancel := context.WithTimeout(context.Background(), backgroundOpTimeout)
		defer cancel()
		latest, ok, err := g.canRenewSandbox(opCtx, session)
		if err != nil {
			return nil, err
		}
		if !ok {
			g.renewals.forget(providerSandboxID)
			return nil, sandboxruntime.ErrSandboxNotFound
		}
		if err := g.renewPortServingLease(opCtx, latest); err != nil {
			g.renewals.forget(latest.ProviderSandboxID)
			return nil, err
		}
		g.renewals.mark(latest.ProviderSandboxID, time.Now())
		return nil, nil
	})
	select {
	case <-ctx.Done():
		return ctx.Err()
	case res := <-ch:
		return res.Err
	}
}

func (g *Gateway) needsRenewal(session db.SessionPortTarget, now time.Time) bool {
	if session.SandboxState != sandboxRunning && session.SandboxState != sandboxPaused {
		return false
	}
	if session.SandboxState == sandboxPaused {
		g.renewals.forget(session.ProviderSandboxID)
	}
	return !g.renewals.fresh(session.ProviderSandboxID, now)
}

func (g *Gateway) renewForStream(ctx context.Context, session db.SessionPortTarget, now time.Time) {
	if !g.needsRenewal(session, now) {
		return
	}
	if err := g.renewPortServingOnce(ctx, session); err != nil && !errors.Is(err, sandboxruntime.ErrSandboxNotFound) && ctx.Err() == nil {
		g.logger.WarnContext(ctx, "renew session port sandbox", "session_id", session.SessionExternalID, "error", err)
	}
}

func (g *Gateway) renewIfDue(session db.SessionPortTarget, now time.Time) {
	if !g.needsRenewal(session, now) {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), backgroundOpTimeout)
		defer cancel()
		g.renewForStream(ctx, session, now)
	}()
}

func (g *Gateway) startRenewDuring(parent context.Context, resolved target) func() {
	renewCtx, stopRenew := context.WithCancel(parent)
	renewDone := make(chan struct{})
	go func() {
		defer close(renewDone)
		g.renewDuring(renewCtx, resolved)
	}()
	return func() {
		stopRenew()
		<-renewDone
	}
}

func (g *Gateway) callerWriteTimeout(tunnel porttunnel.Tunnel) time.Duration {
	if tunnel.FlowControl() {
		return g.flowTimeout
	}
	return g.writeTimeout
}
