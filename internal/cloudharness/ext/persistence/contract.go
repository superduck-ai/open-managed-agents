package persistence

import (
	"context"
	"encoding/json"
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

type storedMessageData struct {
	Kind            string                     `json:"kind"`
	Ignorable       bool                       `json:"ignorable,omitempty"`
	Text            string                     `json:"text,omitempty"`
	Blocks          []harness.UserContentBlock `json:"blocks,omitempty"`
	AssistantBlocks []harness.AssistantBlock   `json:"assistant_blocks,omitempty"`
	Reasoning       []harness.ReasoningBlock   `json:"reasoning,omitempty"`
	Interrupted     bool                       `json:"interrupted,omitempty"`
	Source          *harness.UserMessageSource `json:"source,omitempty"`
	Call            harness.ToolCall           `json:"call,omitzero"`
	Calls           []harness.ToolCall         `json:"calls,omitempty"`
	CallID          harness.ToolCallID         `json:"call_id,omitempty"`
	Media           []harness.ToolMedia        `json:"media,omitempty"`
	Failed          bool                       `json:"failed,omitempty"`
	RequestHeader   *harness.RequestHeader     `json:"request_header,omitempty"`
}

type JSONMessageCodec struct{}

func (JSONMessageCodec) EncodeMessage(msg harness.Message) (string, error) {
	var data storedMessageData
	switch value := msg.(type) {
	case harness.UserMessage:
		data = storedMessageData{Kind: "user", Text: value.Text, Blocks: value.Blocks, Source: value.Source}
	case harness.AssistantMessage:
		data = storedMessageData{Kind: "assistant", AssistantBlocks: value.Blocks, Interrupted: value.Interrupted}
	case harness.ToolResult:
		data = storedMessageData{Kind: "tool_result", CallID: value.CallID, Text: value.Text, Media: value.Media, Failed: value.Failed}
	case harness.RequestHeader:
		copied := value
		data = storedMessageData{Kind: "request_header", Ignorable: true, RequestHeader: &copied}
	case harness.UnknownMessage:
		if len(value.Raw) > 0 {
			return string(value.Raw), nil
		}
		if value.Kind == "" {
			return "", fmt.Errorf("stored harness unknown message missing kind and raw payload")
		}
		data = storedMessageData{Kind: value.Kind, Ignorable: true}
	default:
		return "", fmt.Errorf("unsupported harness conversation message %T", msg)
	}
	raw, err := json.Marshal(data)
	return string(raw), err
}

func (JSONMessageCodec) DecodeMessage(raw []byte) (harness.Message, error) {
	var data storedMessageData
	if err := json.Unmarshal(raw, &data); err != nil {
		return nil, err
	}
	switch data.Kind {
	case "user":
		return harness.UserMessage{Text: data.Text, Blocks: data.Blocks, Source: data.Source}, nil
	case "assistant":
		if len(data.AssistantBlocks) > 0 {
			msg := harness.NewAssistantMessage(data.AssistantBlocks)
			msg.Interrupted = data.Interrupted
			return msg, nil
		}
		calls := data.Calls
		if len(calls) == 0 && data.Call != (harness.ToolCall{}) {
			calls = []harness.ToolCall{data.Call}
		}
		blocks := legacyAssistantBlocks(data.Reasoning, data.Text, calls)
		msg := harness.NewAssistantMessage(blocks)
		msg.Interrupted = data.Interrupted
		return msg, nil
	case "tool_result":
		return harness.ToolResult{CallID: data.CallID, Text: data.Text, Media: data.Media, Failed: data.Failed}, nil
	case "request_header":
		if data.RequestHeader == nil {
			return nil, fmt.Errorf("stored harness request_header message missing payload")
		}
		return *data.RequestHeader, nil
	default:
		if data.Ignorable && data.Kind != "" {
			return harness.UnknownMessage{
				Kind: data.Kind,
				Raw:  slices.Clone(raw),
			}, nil
		}
		return nil, fmt.Errorf("unsupported stored harness message kind %q", data.Kind)
	}
}

func (JSONMessageCodec) SummaryMessage(summary string) harness.UserMessage {
	return harness.SummaryMessage(summary)
}

func legacyAssistantBlocks(reasoning []harness.ReasoningBlock, text string, calls []harness.ToolCall) []harness.AssistantBlock {
	total := len(reasoning) + len(calls)
	if text != "" {
		total++
	}
	if total == 0 {
		return nil
	}
	blocks := make([]harness.AssistantBlock, 0, total)
	for _, block := range reasoning {
		blocks = append(blocks, harness.ReasoningAssistantBlock(block))
	}
	if text != "" {
		blocks = append(blocks, harness.TextAssistantBlock(text))
	}
	for _, call := range calls {
		blocks = append(blocks, harness.ToolCallAssistantBlock(call))
	}
	return blocks
}

func EncodeEntryPayload(codec MessageCodec, entry harness.SequencedEntry) (string, error) {
	if codec == nil {
		codec = JSONMessageCodec{}
	}
	switch entry.Kind {
	case harness.EntryKindMessage, "":
		return codec.EncodeMessage(entry.Message)
	case harness.EntryKindTurnDiscarded:
		if entry.TurnDiscarded == nil || entry.TurnDiscarded.TurnUUID == "" {
			return "", fmt.Errorf("%w: missing turn_discarded payload", harness.ErrInvalidEntryPayload)
		}
		raw, err := json.Marshal(entry.TurnDiscarded)
		return string(raw), err
	case harness.EntryKindCompactionCheckpoint:
		if entry.Checkpoint == nil || entry.Checkpoint.Summary == "" {
			return "", fmt.Errorf("%w: missing compaction_checkpoint payload", harness.ErrInvalidEntryPayload)
		}
		raw, err := json.Marshal(entry.Checkpoint)
		return string(raw), err
	case harness.EntryKindImageOffload:
		if entry.ImageOffload == nil || len(entry.ImageOffload.Targets) == 0 {
			return "", fmt.Errorf("%w: missing image_offload payload", harness.ErrInvalidEntryPayload)
		}
		raw, err := json.Marshal(entry.ImageOffload)
		return string(raw), err
	case harness.EntryKindToolPrune:
		if entry.ToolPrune == nil || len(entry.ToolPrune.Targets) == 0 {
			return "", fmt.Errorf("%w: missing tool_prune payload", harness.ErrInvalidEntryPayload)
		}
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
		if err := json.Unmarshal(raw, &payload); err != nil {
			return harness.SequencedEntry{}, err
		}
		out.TurnDiscarded = &payload
	case harness.EntryKindCompactionCheckpoint:
		var payload harness.CompactionCheckpointPayload
		if err := json.Unmarshal(raw, &payload); err != nil {
			return harness.SequencedEntry{}, err
		}
		out.Checkpoint = &payload
	case harness.EntryKindImageOffload:
		var payload harness.ImageOffloadPayload
		if err := json.Unmarshal(raw, &payload); err != nil {
			return harness.SequencedEntry{}, err
		}
		out.ImageOffload = &payload
	case harness.EntryKindToolPrune:
		var payload harness.ToolPrunePayload
		if err := json.Unmarshal(raw, &payload); err != nil {
			return harness.SequencedEntry{}, err
		}
		out.ToolPrune = &payload
	default:
		return harness.SequencedEntry{}, fmt.Errorf("%w: unsupported entry kind %q", harness.ErrInvalidEntryPayload, kind)
	}
	return out, nil
}

func EnsureRawEncoded(codec MessageCodec, item SequencedEntry) SequencedEntry {
	if item.Kind == "" {
		item.Kind = harness.EntryKindMessage
		item.Entry.Kind = harness.EntryKindMessage
	}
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
