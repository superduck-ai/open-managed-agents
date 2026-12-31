package eventpayload

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/storage"
)

type readStore struct {
	storage.ObjectStore
	body []byte
	size int64
}

func (s readStore) Open(context.Context, string, *storage.ByteRange) (storage.Object, error) {
	return storage.Object{Body: io.NopCloser(bytes.NewReader(s.body)), Size: s.size}, nil
}
func TestReadBlobIntegrity(t *testing.T) {
	payload := []byte(`{"type":"test"}`)
	hash := sha256.Sum256(payload)
	blob := db.EventPayloadBlob{Size: int64(len(payload)), SHA256: hex.EncodeToString(hash[:])}
	for _, tc := range []struct {
		name string
		body []byte
		size int64
		want error
	}{
		{"truncated", payload[:3], -1, errSizeMismatch},
		{"oversized", append(append([]byte{}, payload...), 'x'), -1, errSizeMismatch},
		{"wrong digest", bytes.Repeat([]byte("x"), len(payload)), -1, errDigestMismatch},
		{"wrong reported size", payload, 1, errSizeMismatch},
		{"valid", payload, int64(len(payload)), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := readBlob(context.Background(), readStore{body: tc.body, size: tc.size}, blob)
			if !errors.Is(err, tc.want) {
				t.Fatalf("error %v, want %v", err, tc.want)
			}
			if err == nil && !bytes.Equal(got, payload) {
				t.Fatal("payload changed")
			}
		})
	}
}
func TestThresholdAndPreview(t *testing.T) {
	for _, size := range []int{Threshold - 1, Threshold, Threshold + 1} {
		if ExceedsThreshold(size) != (size > 32768) {
			t.Fatalf("unexpected decision for %d bytes", size)
		}
	}
	payload := []byte(strings.Repeat("a", 511) + "中tail")
	preview := Preview(payload)
	if len(preview) != 511 || !utf8.ValidString(preview) {
		t.Fatalf("preview split UTF-8: %q", preview)
	}
	summary, toolID, err := Summarize([]byte(`{"type":"x","name":"中文","tool_use_id":"","id":"fallback"}`), "x")
	if err != nil || toolID == nil || *toolID != "" || summary.Name == nil || *summary.Name != "中文" {
		t.Fatalf("metadata: %+v %v %v", summary, toolID, err)
	}
}
func TestInlineReferenceIsNotTrusted(t *testing.T) {
	store := New(nil, nil)
	payload := []byte(`{"blob_ref":{"version":1,"id":"epb_forged"}}`)
	got, err := store.restore(context.Background(), "workspace", payload, nil)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("inline payload changed: %s %v", got, err)
	}
	_, _, err = store.prepare(context.Background(), "org", "workspace", bytes.Repeat([]byte("x"), Threshold+1), Summary{})
	if !errors.Is(err, errStorageUnavailable) {
		t.Fatalf("missing store: %v", err)
	}
	got, ref, err := store.prepare(context.Background(), "org", "workspace", bytes.Repeat([]byte("x"), Threshold), Summary{})
	if err != nil || ref != nil || len(got) != Threshold {
		t.Fatalf("threshold must stay inline: %v", err)
	}
}

func TestOpaqueMetadataDoesNotRejectWorkerPayload(t *testing.T) {
	summary, _, err := Summarize([]byte(`{"type":"custom","name":{"nested":"value"},"id":123}`), "custom")
	if err != nil || summary.Name != nil {
		t.Fatalf("opaque metadata rejected: %+v %v", summary, err)
	}
}

func TestNonStringModelRequestStartIDDoesNotRejectPayload(t *testing.T) {
	summary, _, err := Summarize([]byte(`{"type":"span.model_request_end","model_request_start_id":123}`), "span.model_request_end")
	if err != nil || summary.ModelRequestStartID != "" {
		t.Fatalf("non-string start id must degrade to empty, got %q %v", summary.ModelRequestStartID, err)
	}
}

func TestSummaryCarriesBillingMetadata(t *testing.T) {
	payload := []byte(`{"type":"span.model_request_end","model":"claude","is_error":true,"_model_price":{"rates":{"input":"3","output":"15"}},"billing":{"list_cost":"900","currency":"USD"},"usage":{"input_tokens":10},"model_request_start_id":"sevt_start"}`)
	summary, _, err := Summarize(payload, "span.model_request_end")
	if err != nil {
		t.Fatalf("summarize: %v", err)
	}
	if string(summary.Billing) != `{"list_cost":"900","currency":"USD"}` {
		t.Fatalf("billing not carried: %s", summary.Billing)
	}
	if string(summary.Usage) != `{"input_tokens":10}` || summary.ModelRequestStartID != "sevt_start" {
		t.Fatalf("usage/start link not carried: %s %q", summary.Usage, summary.ModelRequestStartID)
	}
	encoded, err := json.Marshal(summary)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var back map[string]any
	if err := json.Unmarshal(encoded, &back); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	billing, ok := back["billing"].(map[string]any)
	if !ok || billing["list_cost"] != "900" {
		t.Fatalf("summary json missing billing: %s", encoded)
	}
	if back["model"] != "claude" || back["is_error"] != true || back["_model_price"] == nil {
		t.Fatalf("summary lost ledger metadata: %s", encoded)
	}
	if _, has := back["usage"]; !has {
		t.Fatalf("summary json missing usage: %s", encoded)
	}
}

func TestPreparePublicKeepsStatusReasonInline(t *testing.T) {
	payload := []byte(`{"type":"session.status_idle","stop_reason":{"type":"error","detail":"` + strings.Repeat("x", Threshold) + `"}}`)
	store := New(nil, nil)
	for _, kind := range []string{"session.status_idle", "session.thread_status_idle"} {
		events, err := store.PreparePublic(t.Context(), "org", "workspace", []db.SessionEvent{{EventType: kind, Payload: payload}})
		if err != nil {
			t.Fatal(err)
		}
		if events[0].PayloadBlobUUID != nil || !bytes.Equal(events[0].Payload, payload) {
			t.Fatal("status reason must remain readable by the transaction without object storage")
		}
	}
}

func TestPreparePublicAcceptsScalarAssistantContent(t *testing.T) {
	store := New(nil, nil)
	scalar := []byte(`{"type":"agent.message","uuid":"worker-1","model_request_start_id":"sevt_request","content":["hello"]}`)
	text := []byte(`{"type":"agent.message","uuid":"worker-2","model_request_start_id":"sevt_request","content":[{"type":"text","text":"hello"}]}`)
	prepared, err := store.PreparePublic(t.Context(), "org", "workspace", []db.SessionEvent{
		{EventType: "agent.message", Payload: scalar},
		{EventType: "agent.message", Payload: text},
	})
	if err != nil {
		t.Fatalf("prepare assistant events: %v", err)
	}
	if len(prepared) != 2 {
		t.Fatalf("assistant events dropped: %+v", prepared)
	}
	for _, event := range prepared {
		if !bytes.Contains(event.Payload, []byte(`"_echo_key"`)) {
			t.Fatalf("text event lost echo metadata: %s", event.Payload)
		}
	}
	_, _, scalarKey, err := assistantEchoKey(scalar, "agent.message")
	if err != nil {
		t.Fatal(err)
	}
	_, _, textKey, err := assistantEchoKey(text, "agent.message")
	if err != nil || scalarKey == "" || scalarKey != textKey {
		t.Fatalf("scalar echo key = %q, text echo key = %q, error = %v", scalarKey, textKey, err)
	}
}

func TestSmallNULPayloadUsesLosslessBlobBoundary(t *testing.T) {
	for _, tc := range []struct {
		name     string
		payload  []byte
		external bool
	}{
		{"text NUL", []byte(`{"type":"agent.mcp_tool_result","content":[{"type":"text","text":"a\u0000b"}]}`), true},
		{"nested NUL", []byte(`{"type":"system","data":{"items":["a","\u0000"]}}`), true},
		{"NUL key", []byte(`{"type":"system","data":{"\u0000":"value"}}`), true},
		{"NUL beyond preview", []byte(`{"type":"system","text":"` + strings.Repeat("a", PreviewBytes) + `\u0000"}`), true},
		{"literal escape", []byte(`{"type":"system","text":"a\\u0000b"}`), false},
		{"Unicode", []byte(`{"type":"system","text":"中🚀"}`), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			summary, _, err := Summarize(tc.payload, "system")
			if err != nil {
				t.Fatal(err)
			}
			got, ref, err := New(nil, nil).prepare(t.Context(), "org", "workspace", tc.payload, summary)
			if tc.external {
				if !errors.Is(err, errStorageUnavailable) {
					t.Fatalf("NUL must require existing lossless blob storage: got %q ref %v err %v", got, ref, err)
				}
			} else if err != nil || ref != nil || !bytes.Equal(got, tc.payload) {
				t.Fatal("normal/literal text changed", err)
			}
			digest := sha256.Sum256(tc.payload)
			restored, err := readBlob(t.Context(), readStore{body: tc.payload, size: int64(len(tc.payload))}, db.EventPayloadBlob{Size: int64(len(tc.payload)), SHA256: hex.EncodeToString(digest[:])})
			if err != nil || !bytes.Equal(restored, tc.payload) {
				t.Fatal("original bytes not restored", err)
			}
		})
	}
}

func TestNULMetadataIsOmittedOnlyFromStorageSummary(t *testing.T) {
	payload := []byte(`{"type":"system","name":"a\u0000b","tool_use_id":"bad\u0000id","id":"valid_fallback"}`)
	original := append([]byte(nil), payload...)
	summary, toolID, err := Summarize(payload, "system")
	if err != nil || summary.Name != nil || toolID == nil || *toolID != "valid_fallback" {
		t.Fatalf("invalid JSONB/text summary metadata retained: %+v %v %v", summary, toolID, err)
	}
	if strings.IndexByte(summary.Preview, 0) >= 0 || !bytes.Equal(payload, original) {
		t.Fatal("preview or original payload corrupted")
	}
}

func TestLargeSummaryPreservesProviderCost(t *testing.T) {
	payload := []byte(`{"type":"span.model_request_end","_provider_cost":{"amount":"7.2","currency":"CNY","exchange_rate":"7.2","usd_cents":100},"billing":{"list_cost":"100","currency":"USD"},"padding":"` + strings.Repeat("x", Threshold) + `"}`)
	if !needsBlobStorage(payload) {
		t.Fatal("未触发外置")
	}
	summary, _, err := Summarize(payload, "span.model_request_end")
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(summary)
	if err != nil {
		t.Fatal(err)
	}
	var record struct {
		ProviderCost *struct {
			Amount string `json:"amount"`
			Cents  int64  `json:"usd_cents"`
		} `json:"_provider_cost"`
	}
	if err := json.Unmarshal(encoded, &record); err != nil {
		t.Fatal(err)
	}
	if record.ProviderCost == nil || record.ProviderCost.Amount != "7.2" || record.ProviderCost.Cents != 100 {
		t.Fatal("外置摘要丢失实际费用")
	}
}

func TestLargeInterruptSummaryPreservesSessionThreadID(t *testing.T) {
	payload := []byte(`{"type":"user.interrupt","session_thread_id":"sthr_child_1","padding":"` + strings.Repeat("x", Threshold) + `"}`)
	if !needsBlobStorage(payload) {
		t.Fatal("expected large interrupt payload to offload")
	}
	summary, _, err := Summarize(payload, "user.interrupt")
	if err != nil {
		t.Fatal(err)
	}
	if summary.SessionThreadID != "sthr_child_1" {
		t.Fatalf("summary.SessionThreadID = %q want sthr_child_1", summary.SessionThreadID)
	}
	encoded, err := json.Marshal(summary)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded["session_thread_id"] != "sthr_child_1" {
		t.Fatalf("encoded summary missing session_thread_id: %s", encoded)
	}

	wideSummary, _, err := Summarize([]byte(`{"type":"user.interrupt","padding":"`+strings.Repeat("x", Threshold)+`"}`), "user.interrupt")
	if err != nil || wideSummary.SessionThreadID != "" {
		t.Fatalf("session-wide interrupt summary SessionThreadID = %q err=%v", wideSummary.SessionThreadID, err)
	}
}
