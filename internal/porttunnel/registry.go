package porttunnel

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/superduck-ai/open-managed-agents/internal/logging"
)

const ownerOperationTimeout = 2 * time.Second

type Tunnel interface {
	RoundTrip(ctx context.Context, request HTTPRequest) (*HTTPResponse, error)
	OpenWebSocket(ctx context.Context, open WebSocketOpen) (WebSocketStream, error)
	FlowControl() bool
}

type Router interface {
	Lookup(ctx context.Context, codeSessionUUID string) (Tunnel, error)
	WaitOnline(ctx context.Context, codeSessionUUID string) error
}

type registryEntry struct {
	conn      *Conn
	owner     string
	claimed   bool
	stopWatch func()
}

type Registry struct {
	owner    string
	owners   OwnerStore
	notifier OnlineNotifier
	logger   *slog.Logger
	mu       sync.Mutex
	conns    map[string]registryEntry
	waiters  map[string][]chan struct{}
}

func NewRegistry(owner string, owners OwnerStore, notifier OnlineNotifier, logger *slog.Logger) *Registry {
	return &Registry{
		owner:    owner,
		owners:   owners,
		notifier: notifier,
		logger:   logging.LoggerOrDefault(logger),
		conns:    make(map[string]registryEntry),
		waiters:  make(map[string][]chan struct{}),
	}
}

func (r *Registry) register(conn *Conn) {
	key := conn.identity.CodeSessionUUID
	connOwner := formatConnOwner(r.owner, uuid.NewString())
	r.mu.Lock()
	previous := r.conns[key]
	r.conns[key] = registryEntry{conn: conn, owner: connOwner, claimed: r.owners == nil}
	waiters := r.waiters[key]
	delete(r.waiters, key)
	r.mu.Unlock()
	if previous.stopWatch != nil {
		previous.stopWatch()
	}
	if previous.conn != nil {
		previous.conn.Close(errReplaced)
	}
	for _, waiter := range waiters {
		close(waiter)
	}
	ctx, cancel := context.WithTimeout(context.Background(), ownerOperationTimeout)
	defer cancel()
	if r.owners != nil {
		var claimedCh chan struct{}
		if r.notifier != nil {
			claimedCh = make(chan struct{})
			r.startTakeoverWatch(key, conn, connOwner, claimedCh)
		}
		if !r.isCurrent(key, conn) {
			return
		}
		if err := r.owners.Claim(ctx, key, connOwner); err != nil {
			r.logger.WarnContext(ctx, "claim session port tunnel owner", "code_session_id", conn.identity.CodeSessionExternalID, "error", err)
		} else if !r.isCurrent(key, conn) {
			if err := r.owners.Release(ctx, key, connOwner); err != nil {
				r.logger.WarnContext(ctx, "release superseded session port tunnel owner", "code_session_id", conn.identity.CodeSessionExternalID, "error", err)
			}
			return
		}
		if !r.markClaimed(key, conn) {
			return
		}
		if claimedCh != nil {
			close(claimedCh)
		}
	}
	if r.notifier != nil && r.isCurrent(key, conn) {
		if err := r.notifier.Publish(key, connOwner); err != nil {
			r.logger.WarnContext(ctx, "publish session port tunnel online", "code_session_id", conn.identity.CodeSessionExternalID, "error", err)
		}
	}
}

func (r *Registry) markClaimed(key string, conn *Conn) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, ok := r.conns[key]
	if !ok || entry.conn != conn || conn.Err() != nil {
		return false
	}
	entry.claimed = true
	r.conns[key] = entry
	return true
}

func (r *Registry) startTakeoverWatch(key string, conn *Conn, connOwner string, claimed <-chan struct{}) {
	updates, unsubscribe, err := r.notifier.Subscribe(key)
	if err != nil {
		r.logger.Warn("subscribe session port tunnel takeover", "code_session_id", conn.identity.CodeSessionExternalID, "error", err)
		return
	}
	stopCh := make(chan struct{})
	var stopOnce sync.Once
	stop := func() {
		stopOnce.Do(func() {
			close(stopCh)
			unsubscribe()
		})
	}
	r.mu.Lock()
	entry, ok := r.conns[key]
	if !ok || entry.conn != conn {
		r.mu.Unlock()
		stop()
		return
	}
	entry.stopWatch = stop
	r.conns[key] = entry
	r.mu.Unlock()

	go func() {
		defer stop()
		select {
		case <-claimed:
		case <-stopCh:
			return
		case <-conn.Done():
			return
		}
		for {
			select {
			case <-stopCh:
				return
			case <-conn.Done():
				return
			case announcedOwner, open := <-updates:
				if !open {
					return
				}
				if announcedOwner != "" && announcedOwner == connOwner {
					continue
				}
				checkCtx, cancel := context.WithTimeout(context.Background(), ownerOperationTimeout)
				currentOwner, getErr := r.owners.Get(checkCtx, key)
				cancel()
				if getErr != nil {
					r.logger.Warn("verify session port tunnel owner on takeover", "code_session_id", conn.identity.CodeSessionExternalID, "error", getErr)
					continue
				}
				if currentOwner != "" && currentOwner != connOwner {
					r.evict(key, conn)
					return
				}
			}
		}
	}()
}

func (r *Registry) evict(key string, conn *Conn) {
	r.mu.Lock()
	entry, ok := r.conns[key]
	var stopWatch func()
	if ok && entry.conn == conn {
		stopWatch = entry.stopWatch
		delete(r.conns, key)
	}
	r.mu.Unlock()
	if stopWatch != nil {
		stopWatch()
	}
	conn.Close(errReplaced)
}

func (r *Registry) isCurrent(key string, conn *Conn) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.conns[key].conn == conn && conn.Err() == nil
}

func (r *Registry) unregister(conn *Conn) {
	key := conn.identity.CodeSessionUUID
	r.mu.Lock()
	entry, ok := r.conns[key]
	current := ok && entry.conn == conn
	if current {
		delete(r.conns, key)
	}
	r.mu.Unlock()
	if current && entry.stopWatch != nil {
		entry.stopWatch()
	}
	if !current || r.owners == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), ownerOperationTimeout)
	defer cancel()
	if err := r.owners.Release(ctx, key, entry.owner); err != nil {
		r.logger.WarnContext(ctx, "release session port tunnel owner", "code_session_id", conn.identity.CodeSessionExternalID, "error", err)
	}
}

func (r *Registry) Run(ctx context.Context) {
	if r.owners == nil {
		return
	}
	ticker := time.NewTicker(ownerRefreshPeriod)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			r.refreshOwners(ctx)
		}
	}
}

func (r *Registry) refreshOwners(ctx context.Context) {
	type ownedConn struct {
		key   string
		conn  *Conn
		owner string
	}
	r.mu.Lock()
	snapshot := make([]ownedConn, 0, len(r.conns))
	for key, entry := range r.conns {
		if !entry.claimed {
			continue
		}
		snapshot = append(snapshot, ownedConn{key: key, conn: entry.conn, owner: entry.owner})
	}
	r.mu.Unlock()
	for _, item := range snapshot {
		refreshCtx, cancel := context.WithTimeout(ctx, ownerOperationTimeout)
		owned, err := r.owners.Refresh(refreshCtx, item.key, item.owner)
		cancel()
		if err != nil {
			r.logger.WarnContext(ctx, "refresh session port tunnel owner", "code_session_uuid", item.key, "error", err)
			continue
		}
		if !owned {
			r.evict(item.key, item.conn)
			continue
		}
		if !r.isCurrent(item.key, item.conn) {
			releaseCtx, releaseCancel := context.WithTimeout(context.Background(), ownerOperationTimeout)
			_ = r.owners.Release(releaseCtx, item.key, item.owner)
			releaseCancel()
		}
	}
}

func (r *Registry) lookupLocal(codeSessionUUID string) (*Conn, string, bool, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, ok := r.conns[codeSessionUUID]
	if !ok || entry.conn == nil || entry.conn.Err() != nil {
		return nil, "", false, false
	}
	return entry.conn, entry.owner, entry.claimed, true
}

func (r *Registry) Lookup(_ context.Context, codeSessionUUID string) (Tunnel, error) {
	conn, _, _, ok := r.lookupLocal(codeSessionUUID)
	if !ok {
		return nil, ErrNoTunnel
	}
	return conn, nil
}

func (r *Registry) Owner() string {
	return r.owner
}

func (r *Registry) CloseAll() {
	r.mu.Lock()
	conns := make([]*Conn, 0, len(r.conns))
	for _, entry := range r.conns {
		conns = append(conns, entry.conn)
	}
	r.mu.Unlock()
	for _, conn := range conns {
		conn.Close(errShutdown)
		r.unregister(conn)
	}
}

func (r *Registry) WaitOnline(ctx context.Context, codeSessionUUID string) error {
	return r.waitOnline(ctx, codeSessionUUID, nil)
}

func (r *Registry) waitOnline(ctx context.Context, codeSessionUUID string, onlineElsewhere func(context.Context) bool) error {
	local := make(chan struct{})
	r.mu.Lock()
	if entry, ok := r.conns[codeSessionUUID]; ok && entry.conn != nil && entry.conn.Err() == nil {
		r.mu.Unlock()
		return nil
	}
	r.waiters[codeSessionUUID] = append(r.waiters[codeSessionUUID], local)
	r.mu.Unlock()
	defer r.dropWaiter(codeSessionUUID, local)
	signals := []<-chan struct{}{local}
	if r.notifier != nil {
		remoteUpdates, unsubscribe, err := r.notifier.Subscribe(codeSessionUUID)
		if err != nil {
			r.logger.WarnContext(ctx, "subscribe session port tunnel online", "code_session_uuid", codeSessionUUID, "error", err)
		} else {
			defer unsubscribe()
			remote := make(chan struct{}, 1)
			stopBridge := make(chan struct{})
			defer close(stopBridge)
			go func() {
				select {
				case _, ok := <-remoteUpdates:
					if ok {
						close(remote)
					}
				case <-stopBridge:
				}
			}()
			signals = append(signals, remote)
		}
	}
	if onlineElsewhere != nil && onlineElsewhere(ctx) {
		return nil
	}
	return waitSignal(ctx, signals...)
}

func (r *Registry) dropWaiter(codeSessionUUID string, waiter chan struct{}) {
	r.mu.Lock()
	defer r.mu.Unlock()
	waiters := r.waiters[codeSessionUUID]
	for index, candidate := range waiters {
		if candidate == waiter {
			r.waiters[codeSessionUUID] = append(waiters[:index], waiters[index+1:]...)
			break
		}
	}
	if len(r.waiters[codeSessionUUID]) == 0 {
		delete(r.waiters, codeSessionUUID)
	}
}
