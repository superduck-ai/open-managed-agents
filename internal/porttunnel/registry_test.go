package porttunnel

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/go-chi/chi/v5"
	"github.com/gorilla/websocket"
	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/redis/go-redis/v9"
)

func startRedis(t *testing.T) (*miniredis.Miniredis, *redis.Client) {
	t.Helper()
	instance := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: instance.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	return instance, client
}

func startNATS(t *testing.T) *nats.Conn {
	t.Helper()
	srv, err := server.NewServer(&server.Options{Host: "127.0.0.1", Port: -1, NoLog: true, NoSigs: true})
	if err != nil {
		t.Fatal(err)
	}
	go srv.Start()
	if !srv.ReadyForConnections(5 * time.Second) {
		t.Fatal("NATS failed to start")
	}
	t.Cleanup(func() { srv.Shutdown(); srv.WaitForShutdown() })
	connection, err := nats.Connect(srv.ClientURL())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(connection.Close)
	return connection
}

func TestRedisOwnerStoreReleaseKeepsNewerOwner(t *testing.T) {
	instance, client := startRedis(t)
	store := NewRedisOwnerStore(client)
	ctx := context.Background()
	if err := store.Claim(ctx, "cs-1", "instance-a"); err != nil {
		t.Fatal(err)
	}
	if err := store.Claim(ctx, "cs-1", "instance-b"); err != nil {
		t.Fatal(err)
	}
	if err := store.Release(ctx, "cs-1", "instance-a"); err != nil {
		t.Fatal(err)
	}
	if got, _ := instance.Get(ownerKey("cs-1")); got != "instance-b" {
		t.Fatalf("owner after stale release = %q", got)
	}
	if owned, err := store.Refresh(ctx, "cs-1", "instance-a"); err != nil || owned {
		t.Fatalf("stale refresh = (%t, %v), want (false, nil)", owned, err)
	}
	if got, _ := instance.Get(ownerKey("cs-1")); got != "instance-b" {
		t.Fatalf("stale refresh replaced owner: %q", got)
	}
	if err := store.Release(ctx, "cs-1", "instance-b"); err != nil {
		t.Fatal(err)
	}
	if instance.Exists(ownerKey("cs-1")) {
		t.Fatal("owner record survived release")
	}
}

func TestRedisOwnerStoreClaimsAndRefreshesWithTTL(t *testing.T) {
	instance, client := startRedis(t)
	store := NewRedisOwnerStore(client)
	ctx := context.Background()
	if err := store.Claim(ctx, "cs-1", "instance-a"); err != nil {
		t.Fatal(err)
	}
	if ttl := instance.TTL(ownerKey("cs-1")); ttl != ownerTTL {
		t.Fatalf("claim ttl = %s", ttl)
	}
	instance.FastForward(50 * time.Second)
	if owned, err := store.Refresh(ctx, "cs-1", "instance-a"); err != nil || !owned {
		t.Fatalf("refresh = (%t, %v), want (true, nil)", owned, err)
	}
	if ttl := instance.TTL(ownerKey("cs-1")); ttl != ownerTTL {
		t.Fatalf("refreshed ttl = %s", ttl)
	}
	instance.FastForward(2 * ownerTTL)
	if owned, err := store.Refresh(ctx, "cs-1", "instance-a"); err != nil || !owned {
		t.Fatalf("restore refresh = (%t, %v), want (true, nil)", owned, err)
	}
	if got, _ := instance.Get(ownerKey("cs-1")); got != "instance-a" {
		t.Fatalf("expired owner was not restored: %q", got)
	}
}

func TestRegistryWaitOnlineTimesOutWithoutTunnel(t *testing.T) {
	registry := NewRegistry("owner", nil, NewNATSOnlineNotifier(startNATS(t)), slog.New(slog.NewTextHandler(io.Discard, nil)))
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := registry.WaitOnline(ctx, TestCodeSessionUUID); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("WaitOnline = %v", err)
	}
	registry.mu.Lock()
	defer registry.mu.Unlock()
	if len(registry.waiters) != 0 {
		t.Fatalf("waiters leaked: %v", registry.waiters)
	}
}

func TestRegistryPublishesOnlineNotificationAcrossInstances(t *testing.T) {
	connection := startNATS(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	_, redisClient := startRedis(t)
	waiting := NewRegistry("instance-a", nil, NewNATSOnlineNotifier(connection), logger)
	owning := NewRegistry("instance-b", NewRedisOwnerStore(redisClient), NewNATSOnlineNotifier(connection), logger)
	result := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		result <- waiting.WaitOnline(ctx, TestCodeSessionUUID)
	}()
	time.Sleep(100 * time.Millisecond)
	conn := &Conn{identity: Identity{CodeSessionUUID: TestCodeSessionUUID}, closed: make(chan struct{})}
	owning.register(conn)
	if err := <-result; err != nil {
		t.Fatalf("WaitOnline = %v", err)
	}
	owner, err := redisClient.Get(context.Background(), ownerKey(TestCodeSessionUUID)).Result()
	if err != nil || !ownerBelongsTo(owner, "instance-b") {
		t.Fatalf("owner = %q, %v", owner, err)
	}
	if _, err := waiting.Lookup(context.Background(), TestCodeSessionUUID); !errors.Is(err, ErrNoTunnel) {
		t.Fatalf("remote tunnel resolved locally: %v", err)
	}
	owning.unregister(conn)
	if exists, _ := redisClient.Exists(context.Background(), ownerKey(TestCodeSessionUUID)).Result(); exists != 0 {
		t.Fatal("owner survived unregister")
	}
}

func TestRegistryCloseAllAsksClientsToReconnectAndReleasesOwners(t *testing.T) {
	_, redisClient := startRedis(t)
	server := StartTunnelServer(t, TunnelServerOptions{Owner: "10.0.0.1:38090#instance-a", Owners: NewRedisOwnerStore(redisClient)})
	client := server.Connect(t)
	WaitFor(t, func() bool {
		owner, _ := redisClient.Get(context.Background(), ownerKey(TestCodeSessionUUID)).Result()
		return ownerBelongsTo(owner, "10.0.0.1:38090#instance-a")
	})
	server.Registry.CloseAll()
	select {
	case <-client.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("client was not disconnected")
	}
	if code := client.CloseCode.Load(); code != websocket.CloseServiceRestart {
		t.Fatalf("close code = %d", code)
	}
	if exists, _ := redisClient.Exists(context.Background(), ownerKey(TestCodeSessionUUID)).Result(); exists != 0 {
		t.Fatal("owner survived shutdown")
	}
	if _, err := server.Registry.Lookup(context.Background(), TestCodeSessionUUID); !errors.Is(err, ErrNoTunnel) {
		t.Fatalf("lookup after shutdown = %v", err)
	}
}

func TestRegistryRefreshEvictsSupersededOwner(t *testing.T) {
	_, redisClient := startRedis(t)
	owners := NewRedisOwnerStore(redisClient)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	regA := NewRegistry("10.0.0.1:38090#instance-a", owners, nil, logger)
	regB := NewRegistry("10.0.0.2:38090#instance-b", owners, nil, logger)

	connA := &Conn{identity: Identity{CodeSessionUUID: TestCodeSessionUUID, CodeSessionExternalID: TestCodeSessionID}, closed: make(chan struct{})}
	connB := &Conn{identity: Identity{CodeSessionUUID: TestCodeSessionUUID, CodeSessionExternalID: TestCodeSessionID}, closed: make(chan struct{})}
	regA.register(connA)
	regB.register(connB)

	regA.refreshOwners(context.Background())

	select {
	case <-connA.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("refreshOwners did not evict superseded local connection")
	}
	if !errors.Is(connA.Err(), errReplaced) {
		t.Fatalf("connA.Err() = %v, want errReplaced", connA.Err())
	}
	if _, err := regA.Lookup(context.Background(), TestCodeSessionUUID); !errors.Is(err, ErrNoTunnel) {
		t.Fatalf("regA.Lookup after eviction = %v, want ErrNoTunnel", err)
	}
	if owner, err := owners.Get(context.Background(), TestCodeSessionUUID); err != nil || !ownerBelongsTo(owner, regB.Owner()) {
		t.Fatalf("owner after regA eviction = %q, %v", owner, err)
	}
}

type blockingClaimOwnerStore struct {
	OwnerStore
	claimEntered chan struct{}
	claimRelease chan struct{}
}

func (s *blockingClaimOwnerStore) Claim(ctx context.Context, codeSessionUUID, owner string) error {
	close(s.claimEntered)
	<-s.claimRelease
	return s.OwnerStore.Claim(ctx, codeSessionUUID, owner)
}

func TestRegistryDoesNotSelfEvictBeforeInitialClaimCompletes(t *testing.T) {
	_, redisClient := startRedis(t)
	natsConn := startNATS(t)
	baseOwners := NewRedisOwnerStore(redisClient)
	if err := baseOwners.Claim(context.Background(), TestCodeSessionUUID, "10.0.0.1:38090#old-pod@old-conn"); err != nil {
		t.Fatal(err)
	}
	blocking := &blockingClaimOwnerStore{
		OwnerStore:   baseOwners,
		claimEntered: make(chan struct{}),
		claimRelease: make(chan struct{}),
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	notifier := NewNATSOnlineNotifier(natsConn)
	reg := NewRegistry("10.0.0.2:38090#new-pod", blocking, notifier, logger)
	router := NewClusterRouter(reg, baseOwners, NewForwardClient(NewForwardSigner([]byte(strings.Repeat("k", 32)))), logger)

	conn := &Conn{identity: Identity{CodeSessionUUID: TestCodeSessionUUID, CodeSessionExternalID: TestCodeSessionID}, closed: make(chan struct{})}
	done := make(chan struct{})
	go func() {
		reg.register(conn)
		close(done)
	}()

	<-blocking.claimEntered
	if err := notifier.Publish(TestCodeSessionUUID, ""); err != nil {
		t.Fatal(err)
	}
	if tunnel, err := router.Lookup(context.Background(), TestCodeSessionUUID); err != nil || tunnel != conn {
		t.Fatalf("Lookup before initial Claim = (%v, %v), want local conn", tunnel, err)
	}
	reg.refreshOwners(context.Background())
	time.Sleep(50 * time.Millisecond)
	if conn.Err() != nil {
		t.Fatalf("new connection self-evicted before Claim completed: %v", conn.Err())
	}

	close(blocking.claimRelease)
	<-done
	if conn.Err() != nil {
		t.Fatalf("new connection evicted after Claim completed: %v", conn.Err())
	}
	if err := baseOwners.Claim(context.Background(), TestCodeSessionUUID, "10.0.0.3:38090#pod-c"); err != nil {
		t.Fatal(err)
	}
	if err := notifier.Publish(TestCodeSessionUUID, ""); err != nil {
		t.Fatal(err)
	}
	select {
	case <-conn.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("connection was not evicted after legacy pod empty-payload takeover")
	}
}

func TestForwardServerAcceptsLegacyFullOwnerSignatureDuringRollingUpgrade(t *testing.T) {
	_, redisClient := startRedis(t)
	owners := NewRedisOwnerStore(redisClient)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	signer := NewForwardSigner([]byte(strings.Repeat("r", 32)))
	reg := NewRegistry("10.0.0.2:38090#new-pod", owners, nil, logger)
	conn := &Conn{identity: Identity{CodeSessionUUID: TestCodeSessionUUID, CodeSessionExternalID: TestCodeSessionID}, closed: make(chan struct{})}
	reg.register(conn)
	defer reg.unregister(conn)

	fullOwner, err := owners.Get(context.Background(), TestCodeSessionUUID)
	if err != nil || !strings.Contains(fullOwner, "@") {
		t.Fatalf("fullOwner = %q, %v", fullOwner, err)
	}
	srv := NewForwardServer(reg, signer, 1<<20, time.Second, logger)
	path := forwardHTTPPath(TestCodeSessionUUID, 8080)
	encoded, err := encodeForwardRequest(forwardRequest{Method: http.MethodGet, Path: "/"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name      string
		signOwner string
		wantAuth  bool
	}{
		{name: "new pod signs instance owner", signOwner: reg.Owner(), wantAuth: true},
		{name: "old pod signs full redis connOwner", signOwner: fullOwner, wantAuth: true},
		{name: "invalid owner rejected", signOwner: "10.0.0.9:38090#wrong", wantAuth: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "http://forward.local"+path, nil)
			rctx := chi.NewRouteContext()
			rctx.URLParams.Add("code_session_uuid", TestCodeSessionUUID)
			rctx.URLParams.Add("port", "8080")
			req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
			req.Header.Set(forwardRequestHeader, encoded)
			req.Header.Set(forwardSignatureHeader, signer.sign(http.MethodPost, path, tc.signOwner, encoded))
			rec := httptest.NewRecorder()
			target, ok := srv.prepare(rec, req)
			if tc.wantAuth && (!ok || target.tunnel != conn) {
				t.Fatalf("prepare() = (%+v, %v), status=%d body=%s", target, ok, rec.Code, rec.Body.String())
			}
			if !tc.wantAuth && (ok || rec.Code != http.StatusUnauthorized) {
				t.Fatalf("prepare() = (%+v, %v), status=%d, want 401", target, ok, rec.Code)
			}
		})
	}
}
