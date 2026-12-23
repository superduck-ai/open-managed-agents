package managedagentsevents

const ThreadContextCompacted = "agent.thread_context_compacted"

type CompactionNotice struct {
	ID                  string `json:"id"`
	Type                string `json:"type"`
	PreCompactionTokens int64  `json:"pre_compaction_tokens,omitempty"`
}

func NewCompactionNotice(eventID string, tokens int64) CompactionNotice {
	return CompactionNotice{ID: eventID, Type: ThreadContextCompacted, PreCompactionTokens: tokens}
}
