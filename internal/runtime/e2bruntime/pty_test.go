package e2bruntime

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	e2b "github.com/superduck-ai/e2b-go-sdk"
	"github.com/superduck-ai/e2b-go-sdk/commands"
	"github.com/superduck-ai/e2b-go-sdk/envd"
)

type fakeEnvd struct {
	server   *httptest.Server
	started  chan struct{}
	release  chan struct{}
	signaled chan struct{}
	once     sync.Once
}

func newFakeEnvd(t *testing.T, sendStart bool) *fakeEnvd {
	t.Helper()
	fake := &fakeEnvd{started: make(chan struct{}), release: make(chan struct{}), signaled: make(chan struct{})}
	mux := http.NewServeMux()
	mux.HandleFunc("/process.Process/Start", func(w http.ResponseWriter, r *http.Request) {
		close(fake.started)
		w.Header().Set("Content-Type", "application/connect+json")
		flusher := w.(http.Flusher)
		write := func(flags byte, payload any) {
			data, _ := json.Marshal(payload)
			envelope := envd.EncodeConnectEnvelope(data)
			envelope[0] = flags
			_, _ = w.Write(envelope)
			flusher.Flush()
		}
		if !sendStart {
			select {
			case <-fake.release:
			case <-r.Context().Done():
			}
			return
		}
		write(0, map[string]any{"event": map[string]any{"start": map[string]any{"pid": 7}}})
		write(0, map[string]any{"event": map[string]any{"data": map[string]any{"pty": []byte("ready\r\n")}}})
		select {
		case <-fake.signaled:
		case <-r.Context().Done():
			return
		}
		write(0, map[string]any{"event": map[string]any{"end": map[string]any{"exitCode": 137, "exited": true, "status": "signal: killed"}}})
		write(2, map[string]any{})
	})
	mux.HandleFunc("/process.Process/SendSignal", func(w http.ResponseWriter, _ *http.Request) {
		fake.once.Do(func() { close(fake.signaled) })
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("{}"))
	})
	fake.server = httptest.NewServer(mux)
	t.Cleanup(func() {
		fake.once.Do(func() { close(fake.signaled) })
		select {
		case <-fake.release:
		default:
			close(fake.release)
		}
		fake.server.Close()
	})
	return fake
}

func (f *fakeEnvd) pty() *commands.Pty {
	return commands.NewPty(e2b.ConnectionOpts{SandboxUrl: f.server.URL}, "0.5.13")
}

func TestPTYCloseEndsTheStreamSoWaitReturns(t *testing.T) {
	fake := newFakeEnvd(t, true)
	output := make(chan []byte, 4)
	pty, err := openPTY(t.Context(), fake.pty(), PTYRequest{Cols: 80, Rows: 24, Timeout: time.Hour, OnData: func(data []byte) { output <- data }})
	if err != nil {
		t.Fatal(err)
	}
	if got := string(<-output); got != "ready\r\n" {
		t.Fatalf("output %q", got)
	}
	waited := make(chan int, 1)
	go func() {
		code, _ := pty.Wait()
		waited <- code
	}()
	pty.Close()
	select {
	case code := <-waited:
		if code != 137 {
			t.Fatalf("exit code %d", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Wait did not return after Close; the PTY stream goroutine and its output buffer would leak")
	}
}

func TestPTYOpenReturnsWhenTheCallerCancels(t *testing.T) {
	fake := newFakeEnvd(t, false)
	ctx, cancel := context.WithCancelCause(t.Context())
	failure := errors.New("browser disconnected")
	opened := make(chan error, 1)
	go func() {
		_, err := openPTY(ctx, fake.pty(), PTYRequest{Cols: 80, Rows: 24, Timeout: time.Hour, OnData: func([]byte) {}})
		opened <- err
	}()
	<-fake.started
	cancel(failure)
	select {
	case err := <-opened:
		if !errors.Is(err, failure) {
			t.Fatalf("open error %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("OpenPTY ignored the caller cancellation")
	}
}
