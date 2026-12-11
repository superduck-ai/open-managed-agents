package natsclient

import (
	"context"
	"io"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"

	server "github.com/nats-io/nats-server/v2/server"
	"github.com/superduck-ai/open-managed-agents/internal/config"
)

func TestOpen(t *testing.T) {
	t.Run("rejects an empty URL", func(t *testing.T) {
		_, err := Open(context.Background(), config.NATSConfig{}, testLogger())
		if err == nil || !strings.Contains(err.Error(), "nats.url is required") {
			t.Fatalf("Open() error = %v, want required URL error", err)
		}
	})

	t.Run("rejects a server without JetStream", func(t *testing.T) {
		serverURL := startNATSTestServer(t, false)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		_, err := Open(ctx, testNATSConfig(serverURL), testLogger())
		if err == nil || !strings.Contains(err.Error(), "verify nats JetStream") {
			t.Fatalf("Open() error = %v, want JetStream verification error", err)
		}
	})

	t.Run("connects when JetStream is ready", func(t *testing.T) {
		serverURL := startNATSTestServer(t, true)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		connection, err := Open(ctx, testNATSConfig(serverURL), testLogger())
		if err != nil {
			t.Fatalf("Open() error = %v", err)
		}
		if !connection.IsConnected() {
			t.Fatal("NATS connection is not connected")
		}
		if connection.Opts.Name != clientName {
			t.Fatalf("NATS client name = %q, want %q", connection.Opts.Name, clientName)
		}
		if connection.Opts.ReconnectBufSize != -1 {
			t.Fatal("NATS reconnect buffering must be disabled for live events")
		}
		if !connection.Opts.IgnoreDiscoveredServers {
			t.Fatal("NATS IgnoreDiscoveredServers must be enabled so container gossip IPs do not stall failover")
		}
		if connection.Opts.MaxReconnect != -1 {
			t.Fatalf("NATS MaxReconnect = %d, want -1", connection.Opts.MaxReconnect)
		}
		if err := connection.Drain(); err != nil {
			t.Fatalf("Drain() error = %v", err)
		}
	})

	t.Run("connects through any available seed URL", func(t *testing.T) {
		serverURL := startNATSTestServer(t, true)
		seedURLs := "nats://127.0.0.1:1," + serverURL
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		connection, err := Open(ctx, testNATSConfig(seedURLs), testLogger())
		if err != nil {
			t.Fatalf("Open() error = %v", err)
		}
		defer connection.Close()
		if !connection.IsConnected() {
			t.Fatal("NATS connection is not connected")
		}
		if len(connection.Servers()) < 2 {
			t.Fatalf("NATS server pool = %v, want both configured seeds", connection.Servers())
		}
	})

	t.Run("reconnects after server restart without closing", func(t *testing.T) {
		srv, port := startNATSTestServerOnPort(t, -1, true)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		connection, err := Open(ctx, testNATSConfig(srv.ClientURL()), testLogger())
		if err != nil {
			t.Fatalf("Open() error = %v", err)
		}
		defer connection.Close()

		srv.Shutdown()

		disconnectDeadline := time.Now().Add(3 * time.Second)
		for connection.IsConnected() {
			if connection.IsClosed() {
				t.Fatal("NATS connection closed while waiting for disconnect")
			}
			if time.Now().After(disconnectDeadline) {
				t.Fatal("NATS connection stayed connected after server shutdown")
			}
			time.Sleep(10 * time.Millisecond)
		}
		if connection.IsClosed() {
			t.Fatal("NATS connection closed after server shutdown")
		}

		restarted, _ := startNATSTestServerOnPort(t, port, true)
		defer restarted.Shutdown()

		reconnectDeadline := time.Now().Add(5 * time.Second)
		for !connection.IsConnected() {
			if connection.IsClosed() {
				t.Fatal("NATS connection closed before server restarted")
			}
			if time.Now().After(reconnectDeadline) {
				t.Fatal("NATS connection did not reconnect after server restart")
			}
			time.Sleep(20 * time.Millisecond)
		}

		if err := connection.FlushTimeout(2 * time.Second); err != nil {
			t.Fatalf("FlushTimeout() after reconnect error = %v", err)
		}
	})
}

func startNATSTestServer(t *testing.T, jetStreamEnabled bool) string {
	t.Helper()
	testServer, _ := startNATSTestServerOnPort(t, -1, jetStreamEnabled)
	return testServer.ClientURL()
}

func startNATSTestServerOnPort(t *testing.T, port int, jetStreamEnabled bool) (*server.Server, int) {
	t.Helper()
	options := &server.Options{
		Host:      "127.0.0.1",
		Port:      port,
		NoSigs:    true,
		JetStream: jetStreamEnabled,
		StoreDir:  t.TempDir(),
	}
	testServer, err := server.NewServer(options)
	if err != nil {
		t.Fatalf("create NATS test server: %v", err)
	}
	testServer.Start()
	if !testServer.ReadyForConnections(5 * time.Second) {
		testServer.Shutdown()
		t.Fatal("NATS test server did not become ready")
	}
	t.Cleanup(testServer.Shutdown)
	addr, ok := testServer.Addr().(*net.TCPAddr)
	if !ok {
		testServer.Shutdown()
		t.Fatalf("unexpected NATS server addr type %T", testServer.Addr())
	}
	return testServer, addr.Port
}

func testNATSConfig(serverURL string) config.NATSConfig {
	return config.NATSConfig{
		URL:            serverURL,
		ConnectTimeout: time.Second,
		DrainTimeout:   time.Second,
	}
}

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}
