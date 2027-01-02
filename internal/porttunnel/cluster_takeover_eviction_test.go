package porttunnel_test

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/superduck-ai/open-managed-agents/internal/porttunnel"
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
	c := startClusterWithOptions(t, porttunnel.Limits{}, false)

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
