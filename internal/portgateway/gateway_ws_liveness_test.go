package portgateway

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/superduck-ai/open-managed-agents/internal/porttunnel"
)

type blockingWSStream struct {
	closed    chan struct{}
	closeOnce sync.Once
}

func newBlockingWSStream() *blockingWSStream {
	return &blockingWSStream{closed: make(chan struct{})}
}

func (s *blockingWSStream) Protocol() string { return "" }
func (s *blockingWSStream) Send(context.Context, porttunnel.WebSocketMessage) error {
	return nil
}
func (s *blockingWSStream) Receive(ctx context.Context) (porttunnel.WebSocketMessage, error) {
	select {
	case <-ctx.Done():
		return porttunnel.WebSocketMessage{}, ctx.Err()
	case <-s.closed:
		return porttunnel.WebSocketMessage{}, errors.New("closed")
	}
}
func (s *blockingWSStream) Close(int, string) {
	s.closeOnce.Do(func() { close(s.closed) })
}

func TestWebSocketHandshakeRenewDuringAndPingPongLiveness(t *testing.T) {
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
		h.router.tunnel = &fakeTunnel{
			err: errors.New("upstream handshake timeout"),
			onOpenWS: func() {
				<-openRelease
			},
		}

		srv := httptest.NewServer(h.gateway)
		defer srv.Close()

		dialDone := make(chan error, 1)
		go func() {
			wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws"
			header := http.Header{"Host": []string{h.host}}
			conn, resp, err := websocket.DefaultDialer.Dial(wsURL, header)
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

	t.Run("blackholed_client_closes_after_pong_timeout_and_stops_renewing", func(t *testing.T) {
		h := newHarness(t)
		h.gateway.sandboxTimeout = 60 * time.Millisecond
		h.gateway.renewals = newThrottle(15 * time.Millisecond)
		h.gateway.wsPingInterval = 25 * time.Millisecond
		h.gateway.wsPongTimeout = 90 * time.Millisecond

		var renewAttempts atomic.Int64
		h.gateway.onRenewAttempt = func() { renewAttempts.Add(1) }

		stream := newBlockingWSStream()
		h.router.tunnel = &fakeTunnel{wsStream: stream}

		srv := httptest.NewServer(h.gateway)
		defer srv.Close()

		wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws"
		header := http.Header{"Host": []string{h.host}}
		conn, _, err := websocket.DefaultDialer.Dial(wsURL, header)
		if err != nil {
			t.Fatalf("Dial() error = %v", err)
		}
		defer conn.Close()

		select {
		case <-stream.closed:
		case <-time.After(time.Second):
			t.Fatal("black-holed websocket client was not closed after pong timeout")
		}
		afterClose := renewAttempts.Load()
		time.Sleep(80 * time.Millisecond)
		if got := renewAttempts.Load(); got != afterClose {
			t.Fatalf("renewDuring continued after dead peer close: before=%d after=%d", afterClose, got)
		}
	})

	t.Run("silent_healthy_client_answering_pings_stays_protected", func(t *testing.T) {
		h := newHarness(t)
		h.gateway.sandboxTimeout = 60 * time.Millisecond
		h.gateway.renewals = newThrottle(15 * time.Millisecond)
		h.gateway.wsPingInterval = 25 * time.Millisecond
		h.gateway.wsPongTimeout = 90 * time.Millisecond

		var renewAttempts atomic.Int64
		h.gateway.onRenewAttempt = func() { renewAttempts.Add(1) }

		stream := newBlockingWSStream()
		h.router.tunnel = &fakeTunnel{wsStream: stream}

		srv := httptest.NewServer(h.gateway)
		defer srv.Close()

		wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws"
		header := http.Header{"Host": []string{h.host}}
		conn, _, err := websocket.DefaultDialer.Dial(wsURL, header)
		if err != nil {
			t.Fatalf("Dial() error = %v", err)
		}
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
		if renewAttempts.Load() < 2 {
			t.Fatalf("renewAttempts = %d, want >= 2 while silent healthy client is alive", renewAttempts.Load())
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
