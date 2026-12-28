package porttunnel

import (
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/telemetry/telemetrytest"
)

func TestJitteredRevalidationStaysWithinTwentyPercent(t *testing.T) {
	seen := map[time.Duration]bool{}
	for range 1000 {
		got := jittered(30 * time.Second)
		if got < 24*time.Second || got > 36*time.Second {
			t.Fatalf("jittered interval %s outside ±20%%", got)
		}
		seen[got] = true
	}
	if len(seen) < 10 {
		t.Fatalf("jitter produced only %d distinct intervals", len(seen))
	}
	if defaultRevalidateEvery != 30*time.Second {
		t.Fatalf("default revalidation interval = %s", defaultRevalidateEvery)
	}
}

func TestTunnelHandlerTelemetryRecordsConnectAndDisconnect(t *testing.T) {
	reader := telemetrytest.MetricReader(t)
	server := StartTunnelServer(t, TunnelServerOptions{})
	client := server.Connect(t)
	WaitFor(t, func() bool {
		data := telemetrytest.Collect(t, reader)
		return data["oma.session_port.tunnels.active"] != nil
	})
	connectedData := telemetrytest.Collect(t, reader)
	telemetrytest.AssertSingle(t, connectedData, "oma.session_port.tunnels.active", 1, map[string]string{})
	client.Close()
	WaitFor(t, func() bool {
		data := telemetrytest.Collect(t, reader)
		return data["oma.session_port.tunnel.events"] != nil && len(telemetrytest.Points(t, data, "oma.session_port.tunnel.events")) == 2
	})
	disconnectedData := telemetrytest.Collect(t, reader)
	telemetrytest.AssertSingle(t, disconnectedData, "oma.session_port.tunnels.active", 0, map[string]string{})
}
