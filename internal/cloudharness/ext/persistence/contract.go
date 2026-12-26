package persistence

import (
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"fmt"
	"slices"
	"time"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
)

type Watermark struct {
	Exists              bool
	TailSeq             int64
	CheckpointSeq       int64
	CompactedThroughSeq int64
}

type SequencedEntry struct {
	Seq      int64
	ID       string
	Kind     harness.EntryKind
	TurnUUID string
	TimeMs   int64
	RawData  string
	Entry    harness.SequencedEntry
}

type ThreadEntry struct {
	SessionUUID         string
	ThreadUUID          string
	CheckpointSeq       int64
	CompactedThroughSeq int64
	Entries             []SequencedEntry
	TailSeq             int64
}

type Snapshot struct {
	SessionUUID         string
	ThreadUUID          string
	Version             int
	CheckpointSeq       int64
	CompactedThroughSeq int64
	SizeBytes           int64
	Path                string
	ModTime             time.Time
}

type LoadObservation struct {
	SessionUUID         string    `json:"session_uuid,omitempty"`
	ThreadUUID          string    `json:"thread_uuid,omitempty"`
	Source              string    `json:"source"`
	SyncMode            string    `json:"sync_mode"`
	ReusedMsgs          int       `json:"reused_msgs"`
	RemoteRowsFetched   int       `json:"remote_rows_fetched"`
	CheckpointSeq       int64     `json:"checkpoint_seq,omitempty"`
	CompactedThroughSeq int64     `json:"compacted_through_seq,omitempty"`
	TailSeq             int64     `json:"tail_seq"`
	ElapsedUs           int64     `json:"elapsed_us"`
	ObservedAt          time.Time `json:"observed_at"`
}

type CacheStats struct {
	L1Hits            uint64           `json:"l1_hits"`
	L2Hydrations      uint64           `json:"l2_hydrations"`
	ExactHits         uint64           `json:"exact_hits"`
	DeltaSyncs        uint64           `json:"delta_syncs"`
	CompactionSyncs   uint64           `json:"compaction_syncs"`
	ColdLoads         uint64           `json:"cold_loads"`
	ReusedMessages    uint64           `json:"reused_messages"`
	RemoteRowsFetched uint64           `json:"remote_rows_fetched"`
	MemoryEntries     int              `json:"memory_entries"`
	MemoryBytes       int64            `json:"memory_bytes"`
	DiskEntries       int              `json:"disk_entries"`
	DiskBytes         int64            `json:"disk_bytes"`
	LastLoad          *LoadObservation `json:"last_load,omitempty"`
}

type MessageCodec interface {
	EncodeMessage(msg harness.Message) (string, error)
	DecodeMessage(raw []byte) (harness.Message, error)
	SummaryMessage(summary string) harness.UserMessage
}

type RemoteHistorySource interface {
	LoadWatermark(ctx context.Context, threadID harness.ThreadID) (Watermark, error)
	LoadSequencedEntriesRange(ctx context.Context, threadID harness.ThreadID, afterSeq, upToSeq *int64) ([]SequencedEntry, error)
	HasMessageID(ctx context.Context, threadID harness.ThreadID, messageID string) (bool, error)
}

type LocalLogStore interface {
	Load(sessionUUID, threadUUID string) (*ThreadEntry, error)
	Rewrite(entry *ThreadEntry) error
	Append(entry *ThreadEntry, delta []SequencedEntry) error
	Touch(threadUUID string)
	Delete(threadUUID string)
	Usage() (entries int, bytes int64)
	Stat(threadUUID string) (Snapshot, error)
	List() ([]Snapshot, error)
	Close() error
}

type storedMessageEnvelope struct {
	Header  json.RawMessage `json:"header"`
	Role    string          `json:"role"`
	Message struct {
		Role string `json:"role"`
	} `json:"message"`
	ReservedID json.RawMessage `json:"id"`
	Kind       string          `json:"kind"`
	Ignorable  bool            `json:"ignorable,omitempty"`
}

type checkpointSource struct {
	Kind         string `json:"kind"`
	CompactionID string `json:"compactionId"`
}
type storedCheckpoint struct {
	harness.Replacement
	Role    string                 `json:"role"`
	Source  checkpointSource       `json:"source"`
	Content []harness.SummaryBlock `json:"content"`
	Cut     int64                  `json:"compacted_through_seq"`
}
type storedUnknownMessageData struct {
	Kind      string `json:"kind"`
	Ignorable bool   `json:"ignorable"`
}

type JSONMessageCodec struct{}

func validateStoredMessage(msg harness.Message) error {
	if a, ok := msg.(harness.AssistantMessage); ok && (a.Source == nil || len(a.Blocks) == 0) {
		return fmt.Errorf("%w: assistant requires source and ordered blocks", harness.ErrInvalidMessage)
	}
	return harness.ValidateMessage(msg)
}

func (JSONMessageCodec) EncodeMessage(msg harness.Message) (string, error) {
	return EncodeModelMessage(msg, harness.EventFacts{})
}
func EncodeModelMessage(msg harness.Message, f harness.EventFacts) (string, error) {
	if err := validateStoredMessage(msg); err != nil {
		return "", err
	}
	if f.Turn < 0 || f.Step < 0 || !validStream(f.Stream) || !validSourceEventSeqs(f.SourceEventSeqs) {
		return "", harness.ErrInvalidMessage
	}
	var payload any
	switch value := msg.(type) {
	case harness.UserMessage:
		payload = storeUser(value)
	case harness.AssistantMessage:
		payload = storeAssistant(value, f)
	case harness.PromptChange:
		p, err := storePrompt(value, f)
		if err != nil {
			return "", err
		}
		payload = p
	case harness.ToolResult:
		t, err := storeTool(value, f)
		if err != nil {
			return "", err
		}
		payload = appendedTool{SurfaceOp: "append", SourceEventSeqs: f.SourceEventSeqs, storedTool: t}
	case harness.RequestHeader:
		payload = storeHeader(value)
	case harness.UnknownMessage:
		switch value.Kind {
		case "user", "assistant", "tool_result", "request_header":
			return "", fmt.Errorf("%w: known message kind cannot use unknown payload", harness.ErrInvalidMessage)
		}
		if len(value.Raw) > 0 {
			if err := validateRawUnknownMessage(value); err != nil {
				return "", err
			}
			return string(value.Raw), nil
		}
		payload = storedUnknownMessageData{Kind: value.Kind, Ignorable: true}
	default:
		return "", fmt.Errorf("unsupported harness conversation message %T", msg)
	}
	raw, err := json.Marshal(payload)
	return string(raw), err
}

func (JSONMessageCodec) DecodeMessage(raw []byte) (harness.Message, error) {
	return decodeMessage(raw, &harness.EventFacts{})
}
func decodeMessage(raw []byte, f *harness.EventFacts) (harness.Message, error) {
	var env storedMessageEnvelope
	if err := decodeEnvelopeJSON(raw, &env); err != nil {
		return nil, err
	}
	var msg harness.Message
	var err error
	switch {
	case env.Role == "user":
		msg, err = readUser(raw)
	case env.Message.Role == "assistant":
		msg, err = readAssistant(raw, f)
	case env.Message.Role == "tool":
		var t appendedTool
		if err = decodeStrictJSON(raw, &t); err != nil {
			return nil, err
		}
		if t.SurfaceOp != "append" || !validSourceEventSeqs(t.SourceEventSeqs) {
			return nil, harness.ErrInvalidMessage
		}
		var result *harness.ToolResult
		result, err = t.result(f)
		if err == nil {
			f.SourceEventSeqs = t.SourceEventSeqs
			msg = *result
		}
	case env.Message.Role == "system" || env.Message.Role == "developer":
		msg, err = readPrompt(raw, f)
	case len(env.Header) > 0:
		msg, err = readHeader(raw)
	default:
		if env.Ignorable && env.Kind != "" && env.Kind != "user" && env.Kind != "assistant" && env.Kind != "tool_result" && env.Kind != "request_header" {
			return harness.UnknownMessage{
				Kind: env.Kind,
				Raw:  slices.Clone(raw),
			}, nil
		}
		return nil, fmt.Errorf("%w: unsupported stored harness message kind %q", harness.ErrInvalidMessage, env.Kind)
	}
	if err != nil {
		return nil, err
	}
	if err := validateStoredMessage(msg); err != nil {
		return nil, err
	}
	return msg, nil
}

func (JSONMessageCodec) SummaryMessage(summary string) harness.UserMessage {
	return harness.SummaryMessage(summary)
}

func validateRawUnknownMessage(value harness.UnknownMessage) error {
	raw := value.Raw
	var env storedMessageEnvelope
	if err := decodeEnvelopeJSON(raw, &env); err != nil {
		return fmt.Errorf("%w: invalid unknown message json: %v", harness.ErrInvalidMessage, err)
	}
	if !env.Ignorable || env.Kind == "" || env.Kind != value.Kind {
		return fmt.Errorf("%w: unknown message raw payload must carry kind and ignorable=true", harness.ErrInvalidMessage)
	}
	return nil
}

func decodeEnvelopeJSON(raw []byte, dst *storedMessageEnvelope) error {
	if err := jsonv2.Unmarshal(raw, dst); err != nil {
		return err
	}
	if len(dst.ReservedID) != 0 {
		return fmt.Errorf("%w: id belongs to the entry envelope", harness.ErrInvalidMessage)
	}
	return nil
}

func decodeStrictJSON(raw []byte, dst any) error {
	return jsonv2.Unmarshal(raw, dst, jsonv2.RejectUnknownMembers(true))
}

func validSourceEventSeqs(seqs []int64) bool {
	for _, seq := range seqs {
		if seq <= 0 {
			return false
		}
	}
	return true
}

func EncodeEntryPayload(codec MessageCodec, entry harness.SequencedEntry) (string, error) {
	if codec == nil {
		codec = JSONMessageCodec{}
	}
	if err := harness.ValidateEntryPayload(entry); err != nil {
		return "", err
	}
	switch entry.Kind {
	case harness.EntryKindMessage:
		if entry.Facts.Turn != 0 || entry.Facts.Step != 0 || len(entry.Facts.SourceEventSeqs) > 0 || entry.Facts.Stream != nil || entry.Facts.Usage != nil || entry.Facts.Error != nil || entry.Facts.Meta != nil {
			return EncodeModelMessage(entry.Message, entry.Facts)
		}
		return codec.EncodeMessage(entry.Message)
	case harness.EntryKindToolCall:
		raw, err := json.Marshal(entry.ToolCall)
		return string(raw), err
	case harness.EntryKindTurnDiscarded:
		raw, err := json.Marshal(entry.TurnDiscarded)
		return string(raw), err
	case harness.EntryKindCompactionCheckpoint:
		cp := entry.Checkpoint
		stored := storedCheckpoint{Replacement: cp.Replacement, Role: "user", Source: checkpointSource{harness.MessageSourceCompactionCheckpoint, cp.CompactionID}, Content: []harness.SummaryBlock{{Type: "text", Text: cp.Summary}}, Cut: cp.CompactedThroughSeq}
		raw, err := json.Marshal(stored)
		return string(raw), err
	case harness.EntryKindImageOffload:
		raw, err := json.Marshal(entry.ImageOffload)
		return string(raw), err
	case harness.EntryKindCompactionStart, harness.EntryKindCompactionEnd:
		raw, err := json.Marshal(entry.Boundary)
		return string(raw), err
	case harness.EntryKindCompactionSummary:
		raw, err := json.Marshal(entry.SummaryEvent)
		return string(raw), err
	case harness.EntryKindToolReplacement:
		return encodeToolReplacement(entry.ToolReplacement)
	case harness.EntryKindToolPrune:
		raw, err := json.Marshal(entry.ToolPrune)
		return string(raw), err
	default:
		return "", fmt.Errorf("%w: unsupported entry kind %q", harness.ErrInvalidEntryPayload, entry.Kind)
	}
}

func DecodeEntryPayload(codec MessageCodec, kind harness.EntryKind, raw []byte) (harness.SequencedEntry, error) {
	if codec == nil {
		codec = JSONMessageCodec{}
	}
	out := harness.SequencedEntry{Kind: kind}
	switch kind {
	case harness.EntryKindMessage:
		msg, err := codec.DecodeMessage(raw)
		if err != nil {
			return harness.SequencedEntry{}, err
		}
		out.Message = msg
	case harness.EntryKindTurnDiscarded:
		var payload harness.TurnDiscardedPayload
		if err := decodeStrictJSON(raw, &payload); err != nil {
			return harness.SequencedEntry{}, fmt.Errorf("%w: %v", harness.ErrInvalidEntryPayload, err)
		}
		out.TurnDiscarded = &payload
	case harness.EntryKindCompactionCheckpoint:
		var payload storedCheckpoint
		if err := decodeStrictJSON(raw, &payload); err != nil {
			return harness.SequencedEntry{}, fmt.Errorf("%w: %v", harness.ErrInvalidEntryPayload, err)
		}
		if payload.Source.Kind != harness.MessageSourceCompactionCheckpoint || payload.Role != "user" || len(payload.Content) != 1 || payload.Content[0].Type != "text" {
			return out, harness.ErrInvalidEntryPayload
		}
		out.Checkpoint = &harness.CompactionCheckpointPayload{Replacement: payload.Replacement, CompactedThroughSeq: payload.Cut, CompactionID: payload.Source.CompactionID, Summary: payload.Content[0].Text}
	case harness.EntryKindCompactionStart, harness.EntryKindCompactionEnd:
		out.Boundary = new(harness.CompactionBoundary)
		if err := decodeStrictJSON(raw, out.Boundary); err != nil {
			return out, fmt.Errorf("%w: %v", harness.ErrInvalidEntryPayload, err)
		}
	case harness.EntryKindCompactionSummary:
		out.SummaryEvent = &harness.SummaryEvent{ShadowPrice: harness.ShadowPrice{Tokens: -1}}
		if err := decodeStrictJSON(raw, out.SummaryEvent); err != nil {
			return out, fmt.Errorf("%w: %v", harness.ErrInvalidEntryPayload, err)
		}
	case harness.EntryKindToolReplacement:
		r, err := decodeToolReplacement(raw)
		if err != nil {
			return out, err
		}
		out.ToolReplacement = r
	case harness.EntryKindImageOffload:
		var payload harness.ImageOffloadPayload
		if err := decodeStrictJSON(raw, &payload); err != nil {
			return harness.SequencedEntry{}, fmt.Errorf("%w: %v", harness.ErrInvalidEntryPayload, err)
		}
		out.ImageOffload = &payload
	case harness.EntryKindToolCall:
		payload := harness.ToolCallEvent{Turn: -1, Step: -1}
		if err := decodeStrictJSON(raw, &payload); err != nil {
			return harness.SequencedEntry{}, fmt.Errorf("%w: %v", harness.ErrInvalidEntryPayload, err)
		}
		out.ToolCall = &payload
	case harness.EntryKindToolPrune:
		payload := harness.ShadowPrice{Tokens: -1}
		if err := decodeStrictJSON(raw, &payload); err != nil {
			return harness.SequencedEntry{}, fmt.Errorf("%w: %v", harness.ErrInvalidEntryPayload, err)
		}
		out.ToolPrune = &payload
	default:
		return harness.SequencedEntry{}, fmt.Errorf("%w: unsupported entry kind %q", harness.ErrInvalidEntryPayload, kind)
	}
	if err := harness.ValidateEntryPayload(out); err != nil {
		return harness.SequencedEntry{}, err
	}
	return out, nil
}

func EnsureRawEncoded(codec MessageCodec, item SequencedEntry) SequencedEntry {
	if item.RawData != "" {
		return item
	}
	if encoded, err := EncodeEntryPayload(codec, item.Entry); err == nil {
		item.RawData = encoded
	}
	return item
}

func IsContiguousRange(rows []SequencedEntry, wantFirst, wantLast int64) bool {
	if wantLast < wantFirst {
		return len(rows) == 0
	}
	if int64(len(rows)) != wantLast-wantFirst+1 {
		return false
	}
	expected := wantFirst
	for _, row := range rows {
		if row.Seq != expected {
			return false
		}
		expected++
	}
	return true
}
