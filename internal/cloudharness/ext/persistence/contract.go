package persistence

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
)

type Watermark struct {
	Exists              bool
	MessageCount        int64
	StateVersion        uint64
	LatestSummaryAt     int64
	LatestSummaryDigest string
	LatestMessageID     string
	HistoryEpoch        uint64
}

type SequencedMessage struct {
	Seq     int64
	ID      string
	TimeMs  int64
	RawData string
	Message harness.Message
}

type ThreadEntry struct {
	SessionUUID   string
	ThreadUUID    string
	SummarySeq    int64
	SummaryText   string
	SummaryDigest string
	HistoryEpoch  uint64
	Messages      []SequencedMessage
	MaxSeq        int64
}

type Snapshot struct {
	SessionUUID string
	ThreadUUID  string
	Version     int
	SummarySeq  int64
	SizeBytes   int64
	Path        string
	ModTime     time.Time
}

type LoadObservation struct {
	SessionUUID       string    `json:"session_uuid,omitempty"`
	ThreadUUID        string    `json:"thread_uuid,omitempty"`
	Source            string    `json:"source"`
	SyncMode          string    `json:"sync_mode"`
	ReusedMsgs        int       `json:"reused_msgs"`
	RemoteRowsFetched int       `json:"remote_rows_fetched"`
	SummarySeq        int64     `json:"summary_seq,omitempty"`
	MaxSeq            int64     `json:"max_seq"`
	ElapsedUs         int64     `json:"elapsed_us"`
	ObservedAt        time.Time `json:"observed_at"`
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
	SummaryDigest(summary string) string
	SummaryMessage(summary string) harness.UserMessage
}

type RemoteHistorySource interface {
	LoadWatermark(ctx context.Context, threadID harness.ThreadID) (Watermark, error)
	LoadLatestCompactionSummaryUpTo(ctx context.Context, threadID harness.ThreadID, upToOrder *int64) (*harness.CompactionSummary, error)
	LoadSequencedHistoryRange(ctx context.Context, threadID harness.ThreadID, startFrom, upTo *int64) ([]SequencedMessage, error)
	HasMessageID(ctx context.Context, threadID harness.ThreadID, messageID string) (bool, error)
}

type LocalLogStore interface {
	Load(sessionUUID, threadUUID string) (*ThreadEntry, error)
	Rewrite(entry *ThreadEntry) error
	Append(entry *ThreadEntry, delta []SequencedMessage) error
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
		if len(value.Blocks) > 0 {
			data = storedMessageData{Kind: "assistant", AssistantBlocks: value.Blocks, Interrupted: value.Interrupted}
		} else {
			data = storedMessageData{Kind: "assistant", Text: value.Text, Reasoning: value.Reasoning, Calls: value.Calls, Interrupted: value.Interrupted}
		}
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
		return harness.AssistantMessage{Text: data.Text, Reasoning: data.Reasoning, Calls: calls, Interrupted: data.Interrupted}, nil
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

func (JSONMessageCodec) SummaryDigest(summary string) string {
	return SummaryDigest(summary)
}

func (JSONMessageCodec) SummaryMessage(summary string) harness.UserMessage {
	return harness.UserMessage{Text: "[Compacted conversation summary]\n" + summary}
}

func SummaryDigest(summary string) string {
	sum := sha256.Sum256([]byte(summary))
	return hex.EncodeToString(sum[:])
}

func EnsureRawEncoded(codec MessageCodec, msg SequencedMessage) SequencedMessage {
	if msg.RawData != "" {
		return msg
	}
	if codec == nil {
		codec = JSONMessageCodec{}
	}
	if encoded, err := codec.EncodeMessage(msg.Message); err == nil {
		msg.RawData = encoded
	}
	return msg
}

func IsContiguousRange(rows []SequencedMessage, wantFirst, wantLast int64) bool {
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
