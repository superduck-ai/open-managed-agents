package messages

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/llm"
	llmfantasy "github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/llm/fantasy"
)

func TestDirectFantasyStreamLifecycle(t *testing.T) {
	for _, mode := range []string{"callback", "cancel", "truncated", "complete"} {
		t.Run(mode, func(t *testing.T) {
			ctx, stop := context.WithTimeout(t.Context(), 4*time.Second)
			closed := make(chan struct{})
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(closed)
				w.Header().Set("Content-Type", "text/event-stream")
				emit := func(kind, fields string) {
					fmt.Fprintf(w, "event: %s\ndata: {\"type\":%q,%s}\n\n", kind, kind, fields)
				}
				emit("message_start", `"message":{"id":"msg_1","type":"message","role":"assistant","content":[],"usage":{"input_tokens":7,"output_tokens":0}}`)
				emit("content_block_start", `"index":0,"content_block":{"type":"text","text":""}`)
				emit("content_block_delta", `"index":0,"delta":{"type":"text_delta","text":"ok"}`)
				if mode == "callback" || mode == "cancel" {
					w.(http.Flusher).Flush()
					select {
					case <-r.Context().Done():
					case <-ctx.Done():
					}
					return
				}
				if mode == "truncated" {
					return
				}
				emit("content_block_stop", `"index":0`)
				emit("message_delta", `"delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":3}`)
				emit("message_stop", `"stop_sequence":null`)
			}))
			defer upstream.Close()
			defer stop()
			ledger := &testTokenLedger{}
			client := shadowTestClient(upstream.URL, ledger)
			_, err := llmfantasy.NewClient().Complete(ctx, llm.CallRequest{
				BaseURL: "http://oma.direct.internal", APIKey: "test", APIBackend: llm.APIBackendMessages, ModelID: "test/priced", HTTPClient: client,
				History: []harness.Message{harness.UserMessage{Text: "hi"}},
				Callbacks: llm.StreamCallbacks{OnTextDelta: func(_, _ string) error {
					switch mode {
					case "callback":
						return errors.New("stop reading")
					case "cancel":
						stop()
					}
					return nil
				}},
			})
			if (err == nil) != (mode == "complete") || errors.Is(ctx.Err(), context.DeadlineExceeded) {
				t.Fatalf("completion error %v, context %v", err, ctx.Err())
			}
			if len(ledger.attempts) != 1 || len(ledger.evidence) != 1 {
				t.Fatalf("attempts=%d evidence=%d", len(ledger.attempts), len(ledger.evidence))
			}
			e := ledger.evidence[0]
			if e.Interrupted != (mode != "complete") || e.Usage.InputTokens == nil || *e.Usage.InputTokens != 7 {
				t.Fatalf("unexpected evidence %+v", e)
			}
			if mode == "complete" && (e.Usage.OutputTokens == nil || *e.Usage.OutputTokens != 3) {
				t.Fatal(e)
			}
			select {
			case <-closed:
			case <-time.After(time.Second):
				t.Fatal("upstream response still open")
			}
		})
	}
}

type countedResponse struct {
	io.Reader
	closes atomic.Int32
	err    error
}

func (r *countedResponse) Close() error {
	r.closes.Add(1)
	return r.err
}

func TestDirectStreamConcurrentClose(t *testing.T) {
	r := &countedResponse{Reader: strings.NewReader(""), err: errors.New("close failed")}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var ended atomic.Int32
	body := &directObservedBody{ctx: ctx, ReadCloser: r, state: &DirectCall{}, observation: &responseObservation{streaming: true}, endCall: func() { ended.Add(1) }}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if err := body.Close(); err != r.err {
				t.Errorf("close: %v", err)
			}
		})
	}
	wg.Wait()
	if ended.Load() != 1 || r.closes.Load() != 1 {
		t.Fatalf("ended=%d closed=%d", ended.Load(), r.closes.Load())
	}
}
