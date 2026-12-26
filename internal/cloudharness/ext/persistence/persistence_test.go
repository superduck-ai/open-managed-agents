package persistence_test

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/persistence"
)

func TestPersistenceCodecAndContiguityRejectInvalidInputs(t *testing.T) {
	codec := persistence.JSONMessageCodec{}
	if _, err := codec.DecodeMessage([]byte(`{"kind":"unknown"}`)); err == nil {
		t.Fatal("expected unknown kind to fail")
	}
	if _, err := codec.DecodeMessage([]byte(`{"kind":"","ignorable":true}`)); err == nil {
		t.Fatal("expected empty ignorable kind to fail")
	}
	if _, err := codec.DecodeMessage([]byte(`{bad json`)); err == nil {
		t.Fatal("expected malformed JSON to fail")
	}

	if persistence.IsContiguousRange([]persistence.SequencedEntry{{Seq: 1}, {Seq: 3}}, 1, 3) {
		t.Fatal("gapped range must not be contiguous")
	}
	if persistence.IsContiguousRange([]persistence.SequencedEntry{{Seq: 2}}, 1, 1) {
		t.Fatal("wrong starting seq must not be contiguous")
	}

	fmtErr := &persistence.FormatUnsupportedError{ThreadID: "t1", Version: 9, SupportedVersion: 2, Path: "/tmp/t1.jsonl"}
	if !errors.Is(fmtErr, persistence.ErrFormatUnsupported) || !strings.Contains(fmtErr.Error(), "newer than supported") {
		t.Fatalf("FormatUnsupportedError = %v", fmtErr)
	}
	cause := errors.New("bad crc")
	corruptErr := &persistence.CorruptionError{ThreadID: "t1", Path: "/tmp/t1.jsonl", Reason: "checksum mismatch", Cause: cause}
	if !errors.Is(corruptErr, persistence.ErrCorruption) || !errors.Is(corruptErr, cause) {
		t.Fatalf("CorruptionError unwrap failed: %v", corruptErr)
	}
}

func TestPersistenceCodecRoundTripsAllMessageTypes(t *testing.T) {
	codec := persistence.JSONMessageCodec{}
	msgs := []harness.Message{
		harness.UserMessage{
			Text:   "hello",
			Blocks: []harness.UserContentBlock{{Type: "image", MediaType: "image/png", Data: "abc", Offloaded: true}},
			Source: &harness.UserMessageSource{Kind: harness.MessageSourceCompactionCheckpoint, CompactionID: "cmp_1"},
		}, harness.NewAssistantMessage([]harness.
			AssistantBlock{harness.
			ReasoningAssistantBlock(harness.ReasoningBlock{Text: "r1",
				Signature: "sig"}), harness.
			TextAssistantBlock("thinking"), harness.
			ToolCallAssistantBlock(harness.ToolCall{ID: "c1",
				Name: "Bash", Arguments: `{"cmd":"ls"}`})}),

		harness.NewAssistantMessage([]harness.AssistantBlock{
			harness.ReasoningAssistantBlock(harness.ReasoningBlock{Text: "Thinking A", Signature: "sig_a"}),
			harness.TextAssistantBlock("Text A"),
			harness.ReasoningAssistantBlock(harness.ReasoningBlock{Text: "Thinking B", Signature: "sig_b"}),
			harness.TextAssistantBlock("Text B"),
			harness.ToolCallAssistantBlock(harness.ToolCall{ID: "c1", Name: "Bash", Arguments: `{"cmd":"ls"}`}),
		}),
		harness.NewInterruptedAssistantMessage([]harness.AssistantBlock{
			harness.ReasoningAssistantBlock(harness.ReasoningBlock{Text: "Partial thought"}),
			harness.TextAssistantBlock("Partial reply"),
		}), harness.NewInterruptedAssistantMessage([]harness.AssistantBlock{harness.ReasoningAssistantBlock(harness.ReasoningBlock{Text: "r2"}), harness.
			TextAssistantBlock("legacy interrupted")}),

		harness.ToolResult{
			CallID: "c1",
			Text:   "output",
			Media:  []harness.ToolMedia{{MediaType: "image/png", AttachmentSHA256: "img", Offloaded: true}},
			Failed: true,
		},
		harness.RequestHeader{
			Reason: harness.RequestHeaderReasonInitial,
			Digest: harness.ComputeRequestHeaderDigest(
				harness.RequestModelConfig{
					Provider:        "anthropic",
					Model:           "anthropic/claude-sonnet-4-6",
					APIBackend:      "messages",
					Effort:          "high",
					MaxOutputTokens: 16384,
					ContextWindow:   200000,
				},
				"system prompt",
				[]harness.ToolSchema{{Name: "Bash", Description: "Run shell", InputSchema: json.RawMessage(`{"type":"object"}`)}},
			),
			Config: harness.RequestModelConfig{
				Provider:        "anthropic",
				Model:           "anthropic/claude-sonnet-4-6",
				APIBackend:      "messages",
				Effort:          "high",
				MaxOutputTokens: 16384,
				ContextWindow:   200000,
			},
			System: "system prompt",
			Tools:  []harness.ToolSchema{{Name: "Bash", Description: "Run shell", InputSchema: json.RawMessage(`{"type":"object"}`)}},
		},
	}
	for i, original := range msgs {
		if a, ok := original.(harness.AssistantMessage); ok {
			a.Source = harness.ModelSource("test/model")
			original = a
		}
		encoded, err := codec.EncodeMessage(original)
		if err != nil {
			t.Fatalf("case %d encode: %v", i, err)
		}
		decoded, err := codec.DecodeMessage([]byte(encoded))
		if err != nil {
			t.Fatalf("case %d decode: %v", i, err)
		}
		if !reflect.DeepEqual(decoded, original) {
			t.Fatalf("case %d round-trip mismatch:\ngot:  %#v\nwant: %#v", i, decoded, original)
		}
	}

	rejectCases := []struct {
		name string
		raw  string
	}{
		{"contradictory assistant fields", `{"kind":"assistant","text":"A","assistant_blocks":[{"type":"text","text":"B"}],"call_id":"call_123"}`},
		{"legacy assistant single call", `{"kind":"assistant","call":{"id":"c0","name":"Read","arguments":"{}"}}`},
		{"legacy assistant scattered fields", `{"kind":"assistant","text":"hi","reasoning":[{"text":"r1","signature":"sig"}],"calls":[{"id":"c1","name":"Bash","arguments":"{}"}],"interrupted":true}`},
		{"user message missing source", `{"kind":"user","text":"hi"}`},
		{"user message retired plugin source", `{"kind":"user","text":"hi","source":{"kind":"plugin"}}`},
		{"user message with call_id", `{"kind":"user","text":"hi","source":{"kind":"user"},"call_id":"c1"}`},
		{"tool_result missing call_id", `{"kind":"tool_result","text":"ok"}`},
		{"tool_result with assistant_blocks", `{"kind":"tool_result","call_id":"c1","assistant_blocks":[{"type":"text","text":"x"}]}`},
		{"assistant block type mismatch", `{"kind":"assistant","assistant_blocks":[{"type":"tool_call","text":"oops"}]}`},
		{"assistant tool_call missing name", `{"kind":"assistant","assistant_blocks":[{"type":"tool_call","call":{"id":"c1"}}]}`},
		{"request_header missing payload", `{"kind":"request_header","ignorable":true}`},
		{"request_header invalid reason", `{"kind":"request_header","ignorable":true,"request_header":{"reason":"unknown"}}`},
		{"trailing json tokens", `{"kind":"user","text":"hi"}{"extra":1}`},
	}
	for _, tc := range rejectCases {
		if _, err := codec.DecodeMessage([]byte(tc.raw)); err == nil {
			t.Fatalf("expected decode failure for %s: %s", tc.name, tc.raw)
		}
	}

	if _, err := codec.EncodeMessage(harness.ToolResult{Text: "missing call id"}); err == nil {
		t.Fatal("expected encode failure for tool_result missing call_id")
	}
	if _, err := persistence.DecodeEntryPayload(codec, harness.EntryKindTurnDiscarded, []byte(`{}`)); err == nil {
		t.Fatal("expected decode failure for empty turn_discarded payload")
	}
	if _, err := persistence.DecodeEntryPayload(codec, harness.EntryKindTurnDiscarded, []byte(`{"turn_uuid":"t1","unexpected":true}`)); err == nil {
		t.Fatal("expected decode failure for turn_discarded with unknown field")
	}
	if _, err := persistence.DecodeEntryPayload(codec, harness.EntryKindCompactionCheckpoint, []byte(`{"compacted_through_seq":1}`)); err == nil {
		t.Fatal("expected decode failure for compaction_checkpoint missing summary")
	}
	if _, err := persistence.DecodeEntryPayload(codec, harness.EntryKindImageOffload, []byte(`{"targets":[]}`)); err == nil {
		t.Fatal("expected decode failure for empty image_offload targets")
	}
	if _, err := persistence.DecodeEntryPayload(codec, harness.EntryKindToolPrune, []byte(`{"targets":[{"entry_seq":1,"head_chars":-1,"tail_chars":1}]}`)); err == nil {
		t.Fatal("expected decode failure for invalid tool_prune target")
	}

	if !persistence.IsContiguousRange([]persistence.SequencedEntry{{Seq: 2}, {Seq: 3}}, 2, 3) {
		t.Fatal("expected [2,3] to be contiguous")
	}
	if !persistence.IsContiguousRange(nil, 5, 4) {
		t.Fatal("expected empty range for wantLast < wantFirst to be contiguous")
	}

	rawHeader, err := codec.EncodeMessage(harness.RequestHeader{
		Reason: harness.RequestHeaderReasonInitial,
		Digest: "d1",
		Config: harness.RequestModelConfig{Model: "m1"},
	})
	if err != nil {
		t.Fatalf("encode request header: %v", err)
	}
	if !strings.Contains(rawHeader, `"header":{"config":`) {
		t.Fatalf("missing header config: %s", rawHeader)
	}

	futureRaw := `{"kind":"future_annotation","ignorable":true,"payload":{"note":"hi"}}`
	decodedFuture, err := codec.DecodeMessage([]byte(futureRaw))
	if err != nil {
		t.Fatalf("decode ignorable unknown kind: %v", err)
	}
	unknown, ok := decodedFuture.(harness.UnknownMessage)
	if !ok || unknown.Kind != "future_annotation" || string(unknown.Raw) != futureRaw {
		t.Fatalf("unexpected decoded unknown message: %#v", decodedFuture)
	}
	reencodedFuture, err := codec.EncodeMessage(unknown)
	if err != nil {
		t.Fatalf("re-encode unknown message: %v", err)
	}
	if reencodedFuture != futureRaw {
		t.Fatalf("re-encoded unknown message = %s, want %s", reencodedFuture, futureRaw)
	}
}

func TestTranscriptRecordIdentity(t *testing.T) {
	for _, tc := range []struct {
		kind harness.EntryKind
		raw  string
	}{
		{harness.EntryKindMessage, `{"kind":"assistant","assistant_blocks":[{"type":"text","text":"missing source"}]}`},
		{harness.EntryKindMessage, `{"kind":"user","source":{"kind":"compaction-checkpoint","compaction_id":"c"}}`},
		{harness.EntryKindMessage, `{"kind":"tool_result","call_id":"call"}`},
		{harness.EntryKindMessage, `{"kind":"request_header","ignorable":true,"request_header":{"reason":"initial"}}`},
		{harness.EntryKindCompactionCheckpoint, `{"summary":"s","compaction_id":"c","compacted_through_seq":1}`},
		{harness.EntryKindCompactionCheckpoint, `{"id":"record","summary":"s","compaction_id":"c","source":{"kind":"compact-checkpoint","compaction_id":"c"}}`},
		{harness.EntryKindImageOffload, `{"targets":[{"entry_seq":1,"image_indexes":[0]}]}`},
		{harness.EntryKindToolPrune, `{"targets":[{"entry_seq":1,"call_id":"call"}]}`},
		{harness.EntryKindMessage, `{"kind":"user","kind":"user","source":{"kind":"user"}}`},
		{harness.EntryKindMessage, `{"Kind":"user","source":{"kind":"user"}}`},
		{harness.EntryKindMessage, `{"kind":"future","ignorable":true,"id":null}`},
		{harness.EntryKindMessage, `{"kind":"user","id":"wrong","source":{"kind":"user"}}`},
		{harness.EntryKindMessage, `{"kind":"assistant","source":{"kind":"model","provider":"p"}}`},
		{harness.EntryKindMessage, `{"kind":"assistant","source":{"kind":"user","provider":"p","model":"m"}}`},
		{harness.EntryKindMessage, `{"kind":"tool_result","call_id":"a","source":{"kind":"tool","call_id":"b"}}`},
		{harness.EntryKindCompactionCheckpoint, `{"summary":"s","compaction_id":"c","source":{"kind":"compact-checkpoint","compaction_id":"wrong"}}`},
	} {
		if _, err := persistence.DecodeEntryPayload(nil, tc.kind, []byte(tc.raw)); err == nil {
			t.Fatalf("accepted %s", tc.raw)
		}
	}
	assistant := harness.NewInterruptedAssistantMessage([]harness.AssistantBlock{harness.TextAssistantBlock("partial")})
	assistant.Source = harness.ModelSource("default/deepseek/v4")
	for _, entry := range []harness.SequencedEntry{
		{ID: "header", Kind: harness.EntryKindMessage, Message: harness.RequestHeader{Reason: harness.RequestHeaderReasonInitial, System: "prompt"}},
		{ID: "input", Kind: harness.EntryKindMessage, Message: harness.NewUserMessage("hello", nil)},
		{ID: "reply", Kind: harness.EntryKindMessage, Message: assistant},
		{ID: "result", Kind: harness.EntryKindMessage, Message: harness.ToolResult{CallID: "call", Failed: true}},
		{ID: harness.CheckpointMessageID("c"), Kind: harness.EntryKindCompactionCheckpoint, Checkpoint: &harness.CompactionCheckpointPayload{Replacement: harness.Replacement{SurfaceOp: harness.ReplaceOp{Op: "replace", Start: 1, End: 1}, SourceEventSeqs: []int64{2, 3, 1}}, Summary: "summary", CompactionID: "c", CompactedThroughSeq: 2}},
	} {
		raw, err := persistence.EncodeEntryPayload(nil, entry)
		if err != nil || strings.Contains(raw, `"id":`) {
			t.Fatalf("encode %s: %s %v", entry.ID, raw, err)
		}
		if entry.ID == "result" && !strings.Contains(raw, `"source":{"kind":"tool","callId":"call"}`) {
			t.Fatal(raw)
		}
		if entry.Checkpoint != nil && !strings.Contains(raw, `"kind":"compact-checkpoint"`) {
			t.Fatal(raw)
		}
		got, err := persistence.DecodeEntryPayload(nil, entry.Kind, []byte(raw))
		entry.ID = ""
		if err != nil || !reflect.DeepEqual(entry, got) {
			t.Fatalf("roundtrip %s: %#v %v", raw, got, err)
		}
	}
	if _, err := persistence.EncodeEntryPayload(nil, harness.SequencedEntry{Kind: harness.EntryKindMessage, Message: harness.TextAssistantMessage("unattributed")}); err == nil {
		t.Fatal("accepted assistant without source")
	}
}

func TestCompactionEventContract(t *testing.T) {
	for _, bad := range []string{
		`{"targets":[{"entry_seq":2,"message_id":"r"}]}`,
		`{"shadowedRange":{"start":2,"end":2},"shadowedSeqs":[2]}`,
		`{"shadowedRange":{"start":2,"end":2},"shadowedSeqs":[1],"shadowedTokenCount":3}`,
	} {
		if _, err := persistence.DecodeEntryPayload(nil, harness.EntryKindToolPrune, []byte(bad)); err == nil {
			t.Fatalf("accepted %s", bad)
		}
	}
	original := harness.ToolResult{CallID: "call", Text: strings.Repeat("中文", 100), Media: []harness.ToolMedia{{MediaType: "image/png", AttachmentSHA256: "sha"}}}
	price, replacement, err := harness.ToolPrunePair(harness.ToolPruneTarget{MessageID: "r", EntrySeq: 2, CallID: "call", HeadChars: 3, TailChars: 2, Marker: "...", PrunerVersion: harness.CurrentToolPruneVersion}, original, 123)
	if err != nil {
		t.Fatal(err)
	}
	event := harness.SummaryEvent{CompactionID: "id", SummaryModel: harness.NewSummaryModel("provider", "provider/model", 4096, &harness.Usage{InputTokens: 10, OutputTokens: 20, CachedInputTokens: 40}, []harness.AssistantBlock{{Type: "text", Text: "sum"}}), Summary: []harness.SummaryBlock{{Type: "text", Text: "sum"}}, ShadowPrice: harness.ShadowPrice{Range: harness.ShadowRange{Start: 1, End: 1}, Seqs: []int64{1}, Tokens: 90}}
	if event.Usage.Total != 70 {
		t.Fatalf("usage total = %d", event.Usage.Total)
	}
	group := harness.NewCompactionGroup(3, 1, new(int64(1)), event, "framed", []harness.SequencedEntry{price, replacement})
	if harness.ValidateCompactionGroup(group[:5]) == nil {
		t.Fatal("accepted incomplete group")
	}
	for i, e := range group {
		raw, err := persistence.EncodeEntryPayload(nil, e)
		if err != nil {
			t.Fatal(err)
		}
		decoded, err := persistence.DecodeEntryPayload(nil, e.Kind, []byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		decoded.ID, decoded.Seq = e.ID, e.Seq
		if !reflect.DeepEqual(decoded, e) {
			t.Fatalf("round trip changed %s", e.Kind)
		}
		group[i] = decoded
	}
	if err := harness.ValidateCompactionGroup(group); err != nil {
		t.Fatal(err)
	}
	entries := append([]harness.SequencedEntry{{Seq: 2, ID: "r", Kind: harness.EntryKindMessage, Message: original}}, group...)
	wm := harness.HistoryWatermark{TailSeq: 8, CheckpointSeq: 7, CompactedThroughSeq: 1}
	surface, err := wm.RestoreSurface(entries, nil)
	if err != nil || len(surface.Messages) != 2 || surface.Messages[1].(harness.ToolResult).Text != "中文中...中文" {
		t.Fatalf("restored replacement: %v", err)
	}
	group[4].Checkpoint.SourceEventSeqs[1] = 5
	if _, err := wm.RestoreSurface(entries, nil); err == nil {
		t.Fatal("accepted mismatched summary reference")
	}
}

func TestModelEventRecords(t *testing.T) {
	for _, raw := range []string{
		`{"kind":"user","text":"old","source":{"kind":"user"}}`,
		`{"surfaceOp":"append","role":"user","source":{"kind":"user"},"content":[{"type":"text","text":"x"}],"id":"extra"}`,
		`{"surfaceOp":"append","turn":1,"step":2,"message":{"role":"assistant","source":{"kind":"model","provider":"p","model":"p/m"},"content":[{"type":"text","text":"x"}]}}`,
		`{"surfaceOp":"append","turn":1,"message":{"role":"tool","source":{"kind":"tool","callId":"a"},"toolCallId":"a","isError":false,"content":[{"type":"text","text":"x"}]}}`,
		`{"surfaceOp":"append","turn":1,"step":2,"message":{"role":"developer","source":{"kind":"tool-registry"},"content":[{"type":"tool-addition","toolName":"Read"}]}}`,
	} {
		if _, err := (persistence.JSONMessageCodec{}).DecodeMessage([]byte(raw)); err == nil {
			t.Fatalf("accepted %s", raw)
		}
	}
	first := harness.RequestHeader{System: "prompt", Tools: []harness.ToolSchema{{Name: "Read"}}}
	next := harness.RequestHeader{System: "prompt", Tools: []harness.ToolSchema{{Name: "Bash"}}}
	changes := append(harness.PromptChanges(nil, first, 1), harness.PromptChanges(&first, next, 6)...)
	if len(changes) != 2 || changes[1].HeaderSeq != 6 || len(changes[1].Content) != 2 || changes[1].Content[1].Type != "tool-removal" {
		t.Fatal(changes)
	}
	a := harness.NewAssistantMessage([]harness.AssistantBlock{harness.ReasoningAssistantBlock(harness.ReasoningBlock{Text: "r", Signature: "sig"}), harness.ToolCallAssistantBlock(harness.ToolCall{ID: "a", Name: "Read", Arguments: "{}"})})
	a.Source = harness.ModelSource("p/m")
	u := harness.NewUserMessage("read", []harness.UserContentBlock{{Type: "text", Text: "read"}, {Type: "image", SourceType: "base64", MediaType: "image/png", AttachmentSHA256: "abc", Width: 2, Height: 2, SizeBytes: 10}})
	for kind, msg := range map[harness.EntryKind]harness.Message{"user/message": u, "assistant/message": a, "system/message": changes[0], "developer/message": changes[1], "tool/result": harness.ToolResult{CallID: "a", Text: "ok"}} {
		f := harness.EventFacts{Turn: 2, Step: 1}
		if kind == "assistant/message" {
			f.Stream = []harness.StreamRecord{{Type: "tool-call-chunks", Time: 100, Index: 1, ID: "a", Name: "Read", Args: []string{"{", "}"}, DT: []int64{3}}}
			f.Usage = &harness.SummaryUsage{Input: 5, Output: 1, Total: 6}
		}
		if kind == "tool/result" {
			f.SourceEventSeqs = []int64{4}
		}
		if kind == "user/message" {
			f = harness.EventFacts{}
		}
		raw, err := persistence.EncodeModelMessage(msg, f)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = persistence.DecodeRecord(nil, "message", []byte(raw)); err == nil {
			t.Fatal("accepted generic entry kind")
		}
		got, err := persistence.DecodeRecord(nil, kind, []byte(raw))
		if err != nil || !reflect.DeepEqual(msg, got.Message) || !reflect.DeepEqual(f, got.Facts) {
			t.Fatalf("%s mismatch: %s %v", kind, raw, err)
		}
	}
	callEntry := harness.SequencedEntry{
		Kind: harness.EntryKindToolCall,
		ToolCall: &harness.ToolCallEvent{
			Turn:      2,
			Step:      1,
			CallID:    "a",
			Name:      "Read",
			Arguments: `{"path":"README.md"}`,
		},
	}
	callRaw, err := persistence.EncodeEntryPayload(nil, callEntry)
	if err != nil {
		t.Fatal(err)
	}
	gotCall, err := persistence.DecodeRecord(nil, harness.EntryKindToolCall, []byte(callRaw))
	if err != nil || !reflect.DeepEqual(callEntry, gotCall) {
		t.Fatalf("tool/call mismatch: got=%+v raw=%s err=%v", gotCall, callRaw, err)
	}
	for _, invalid := range []string{
		`{"turn":1,"step":1,"callId":"","name":"Read","arguments":"{}"}`,
		`{"turn":1,"step":1,"callId":"a","name":"","arguments":"{}"}`,
		`{"step":1,"callId":"a","name":"Read","arguments":"{}"}`,
		`{"turn":1,"step":1,"callId":"a","name":"Read","arguments":"{}","extra":true}`,
	} {
		if _, err := persistence.DecodeRecord(nil, harness.EntryKindToolCall, []byte(invalid)); err == nil {
			t.Fatalf("accepted invalid tool/call %s", invalid)
		}
	}
}

func TestSystemHeadAfterCompaction(t *testing.T) {
	prev := harness.RequestHeader{SystemHead: 2, System: "prompt", Reason: harness.RequestHeaderReasonInitial}
	next := harness.RequestHeader{System: "prompt", Reason: harness.RequestHeaderReasonCompaction}
	changes := harness.PromptChanges(&prev, next, 11)
	if len(changes) != 1 || changes[0].Replaces != 2 {
		t.Fatal(changes)
	}
	raw, err := persistence.EncodeModelMessage(changes[0], harness.EventFacts{Turn: 2, Step: 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := persistence.DecodeRecord(nil, "system/message", []byte(strings.Replace(raw, `"sourceEventSeqs":[2]`, `"sourceEventSeqs":[9]`, 1))); err == nil {
		t.Fatal("mismatched reset target")
	}
	got, err := persistence.DecodeRecord(nil, "system/message", []byte(raw))
	if err != nil || !reflect.DeepEqual(changes[0], got.Message) {
		t.Fatalf("%v %s", err, raw)
	}
}
