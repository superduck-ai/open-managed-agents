package porttunnel_test

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/portgateway"
	"github.com/superduck-ai/open-managed-agents/internal/porttunnel"
	"github.com/superduck-ai/open-managed-agents/internal/sessionports"
)

func TestClusterReplacementRetiresActiveOwner(t *testing.T) {
	c := startCluster(t, porttunnel.Limits{})

	clientA := c.a.public.Connect(t)
	porttunnel.WaitFor(t, func() bool {
		owner := c.owner(t)
		return owner == c.a.owner || strings.HasPrefix(owner, c.a.owner+"@")
	})

	wsConn, wsResp, err := c.dialer(c.a).Dial("ws://"+c.host+"/ws", nil)
	if err != nil {
		t.Fatalf("dial ws via node a: %v", err)
	}
	if wsResp != nil && wsResp.Body != nil {
		wsResp.Body.Close()
	}
	defer wsConn.Close()

	if err := wsConn.WriteMessage(websocket.TextMessage, []byte("ping-a")); err != nil {
		t.Fatalf("write ws ping-a: %v", err)
	}
	_, msg, err := wsConn.ReadMessage()
	if err != nil || string(msg) != "echo:ping-a" {
		t.Fatalf("ws echo via node a = %q, %v", msg, err)
	}

	wsClosed := make(chan error, 1)
	go func() {
		_, _, readErr := wsConn.ReadMessage()
		wsClosed <- readErr
	}()

	holdDone := make(chan error, 1)
	go func() {
		resp, reqErr := c.request(t, context.Background(), c.a, http.MethodGet, "/hold", nil)
		if reqErr != nil {
			holdDone <- reqErr
			return
		}
		_, readErr := io.ReadAll(resp.Body)
		resp.Body.Close()
		holdDone <- readErr
	}()
	time.Sleep(100 * time.Millisecond)

	clientB := c.b.public.Connect(t)
	defer clientB.Close()
	porttunnel.WaitFor(t, func() bool {
		owner := c.owner(t)
		return owner == c.b.owner || strings.HasPrefix(owner, c.b.owner+"@")
	})

	select {
	case <-clientA.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("stale tunnel client A was not evicted after cross-node takeover by B")
	}

	select {
	case readErr := <-wsClosed:
		if readErr == nil {
			t.Fatal("stale preview websocket on node A did not close after takeover")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("stale preview websocket on node A remained open after cross-node takeover")
	}

	select {
	case <-holdDone:
	case <-time.After(3 * time.Second):
		t.Fatal("in-flight HTTP request on stale node A did not terminate after takeover")
	}

	beforeHitsB := c.b.hits.Load()
	resp, err := c.request(t, context.Background(), c.a, http.MethodGet, "/headers", nil)
	if err != nil {
		t.Fatalf("post-takeover request to node A: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated || string(body) != "GET:" {
		t.Fatalf("post-takeover response = %d %q", resp.StatusCode, body)
	}
	if c.b.hits.Load() <= beforeHitsB {
		t.Fatalf("post-takeover request to node A was not forwarded to new owner B (hitsB=%d)", c.b.hits.Load())
	}
}

func TestClusterTakeoverWithoutNotificationEvictsOnLookup(t *testing.T) {
	redisClient := porttunnel.StartTestRedis(t)
	codec, err := sessionports.NewLabelCodec([]byte("01234567890123456789012345678901"))
	if err != nil {
		t.Fatal(err)
	}
	ports := config.SessionPortsConfig{
		HostPattern: "*.preview.localhost", URLScheme: "http", WakeTimeout: 2 * time.Second,
		ResponseIdleTimeout: 5 * time.Second, MaxRequestBodyBytes: 1 << 20, StripCookieNames: []string{"sessionKey"},
	}
	settings := sessionports.NewWithCodec(ports, 0, codec)
	app := startClusterApp(t)
	address, err := settings.URL(gatewaySessionUUID, porttunnel.LocalPort(t, app.server))
	if err != nil {
		t.Fatal(err)
	}
	host := strings.TrimSuffix(strings.TrimPrefix(address, "http://"), "/")

	startNoNotifyInstance := func(name string) *clusterInstance {
		logger := slog.New(slog.NewTextHandler(io.Discard, nil))
		instance := &clusterInstance{name: name, sandbox: &gatewaySandboxes{}, settings: settings}
		instance.forward = httptest.NewUnstartedServer(http.NotFoundHandler())
		t.Cleanup(instance.forward.Close)
		instance.owner = instance.forward.Listener.Addr().String() + "#" + name
		owners := porttunnel.NewRedisOwnerStore(redisClient)
		signer := porttunnel.NewForwardSigner(settings.ForwardKey())
		var gateway *portgateway.Gateway
		instance.public = porttunnel.StartTunnelServer(t, porttunnel.TunnelServerOptions{
			Owner:    instance.owner,
			Owners:   owners,
			Notifier: nil,
			Fallback: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gateway.Middleware(http.NotFoundHandler()).ServeHTTP(w, r)
			}),
		})
		forwardServer := porttunnel.NewForwardServer(instance.public.Registry, signer, ports.MaxRequestBodyBytes, ports.ResponseIdleTimeout, logger)
		instance.forward.Config = forwardServer.HTTPServer()
		forwardHandler := instance.forward.Config.Handler
		instance.forward.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			instance.hits.Add(1)
			forwardHandler.ServeHTTP(w, r)
		})
		instance.forward.Start()
		instance.router = porttunnel.NewClusterRouter(instance.public.Registry, owners, porttunnel.NewForwardClient(signer), logger)
		gateway = portgateway.New(portgateway.Deps{
			Settings: settings, Config: ports, SandboxTimeout: 30 * time.Second,
			Store: &gatewayStore{}, Router: instance.router, Sandboxes: instance.sandbox, Logger: logger,
		})
		return instance
	}

	c := &cluster{redis: redisClient, app: app, host: host}
	c.a = startNoNotifyInstance("a")
	c.b = startNoNotifyInstance("b")

	clientA := c.a.public.Connect(t)
	wsConn, wsResp, err := c.dialer(c.a).Dial("ws://"+c.host+"/ws", nil)
	if err != nil {
		t.Fatalf("dial ws via node a: %v", err)
	}
	if wsResp != nil && wsResp.Body != nil {
		wsResp.Body.Close()
	}
	defer wsConn.Close()
	wsClosed := make(chan error, 1)
	go func() {
		_, _, readErr := wsConn.ReadMessage()
		wsClosed <- readErr
	}()

	clientB := c.b.public.Connect(t)
	defer clientB.Close()
	porttunnel.WaitFor(t, func() bool {
		owner := c.owner(t)
		return owner == c.b.owner || strings.HasPrefix(owner, c.b.owner+"@")
	})

	beforeHitsB := c.b.hits.Load()
	resp, err := c.request(t, context.Background(), c.a, http.MethodGet, "/headers", nil)
	if err != nil {
		t.Fatalf("lookup after dropped notification: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated || string(body) != "GET:" {
		t.Fatalf("response = %d %q", resp.StatusCode, body)
	}
	if c.b.hits.Load() <= beforeHitsB {
		t.Fatalf("node A served stale local tunnel instead of forwarding to B (hitsB=%d)", c.b.hits.Load())
	}

	select {
	case <-clientA.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("node A did not evict stale tunnel on ownership mismatch during lookup")
	}
	select {
	case readErr := <-wsClosed:
		if readErr == nil {
			t.Fatal("stale ws on node A did not close")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("stale ws on node A remained open after lookup detected takeover")
	}
}
