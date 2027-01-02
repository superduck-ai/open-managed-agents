package portgateway

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestWebSocketHandshakeRenewDuringAndPingPongLiveness(t *testing.T) {
	dialWS := func(srvURL, host string) (*websocket.Conn, *http.Response, error) {
		return websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srvURL, "http")+"/ws", http.Header{"Host": []string{host}})
	}

	t.Run("slow_open_websocket_renews_during_handshake_and_stops_on_error", func(t *testing.T) {
		h := newHarness(t)
		h.gateway.sandboxTimeout = 45 * time.Millisecond
		h.gateway.renewals = newThrottle(10 * time.Millisecond)

		var renewAttempts atomic.Int64
		renewed := make(chan struct{}, 1)
		h.gateway.onRenewAttempt = func() {
			if renewAttempts.Add(1) == 1 {
				select {
				case renewed <- struct{}{}:
				default:
				}
			}
		}

		openRelease := make(chan struct{})
		h.router.tunnel = &fakeTunnel{err: errors.New("upstream handshake timeout"), onOpenWS: func() { <-openRelease }}
		srv := httptest.NewServer(h.gateway)
		defer srv.Close()

		dialDone := make(chan error, 1)
		go func() {
			conn, resp, err := dialWS(srv.URL, h.host)
			if conn != nil {
				_ = conn.Close()
			}
			if resp != nil && resp.Body != nil {
				_ = resp.Body.Close()
			}
			dialDone <- err
		}()

		select {
		case <-renewed:
		case <-time.After(time.Second):
			close(openRelease)
			t.Fatal("renewDuring did not fire during slow OpenWebSocket handshake")
		}
		close(openRelease)
		if err := <-dialDone; err == nil {
			t.Fatal("expected dial failure when OpenWebSocket errors")
		}
		afterFailure := renewAttempts.Load()
		time.Sleep(60 * time.Millisecond)
		if got := renewAttempts.Load(); got != afterFailure {
			t.Fatalf("renewDuring leaked after handshake error: before=%d after=%d", afterFailure, got)
		}
	})

	newLivenessServer := func(t *testing.T) (*harness, *fakeWSStream, *atomic.Int64, *websocket.Conn) {
		t.Helper()
		h := newHarness(t)
		h.gateway.sandboxTimeout = 60 * time.Millisecond
		h.gateway.renewals = newThrottle(15 * time.Millisecond)
		h.gateway.wsPingInterval = 25 * time.Millisecond
		h.gateway.wsPongTimeout = 90 * time.Millisecond
		var attempts atomic.Int64
		h.gateway.onRenewAttempt = func() { attempts.Add(1) }
		stream := newFakeWSStream()
		h.router.tunnel = &fakeTunnel{wsStream: stream}
		srv := httptest.NewServer(h.gateway)
		t.Cleanup(srv.Close)
		conn, _, err := dialWS(srv.URL, h.host)
		if err != nil {
			t.Fatalf("Dial() error = %v", err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		return h, stream, &attempts, conn
	}

	t.Run("blackholed_client_closes_after_pong_timeout_and_stops_renewing", func(t *testing.T) {
		_, stream, attempts, _ := newLivenessServer(t)
		select {
		case <-stream.closed:
		case <-time.After(time.Second):
			t.Fatal("black-holed websocket client was not closed after pong timeout")
		}
		afterClose := attempts.Load()
		time.Sleep(80 * time.Millisecond)
		if got := attempts.Load(); got != afterClose {
			t.Fatalf("renewDuring continued after dead peer close: before=%d after=%d", afterClose, got)
		}
	})

	t.Run("silent_healthy_client_answering_pings_stays_protected", func(t *testing.T) {
		_, stream, attempts, conn := newLivenessServer(t)
		readDone := make(chan struct{})
		go func() {
			defer close(readDone)
			for {
				if _, _, err := conn.ReadMessage(); err != nil {
					return
				}
			}
		}()

		time.Sleep(180 * time.Millisecond)
		select {
		case <-stream.closed:
			t.Fatal("healthy silent client answering pings was prematurely closed")
		default:
		}
		if attempts.Load() < 2 {
			t.Fatalf("renewAttempts = %d, want >= 2", attempts.Load())
		}
		_ = conn.Close()
		<-readDone
		select {
		case <-stream.closed:
		case <-time.After(time.Second):
			t.Fatal("stream did not close after client disconnect")
		}
	})
}
