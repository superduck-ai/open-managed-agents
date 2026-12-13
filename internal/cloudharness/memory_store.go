package cloudharness

import "sync"

type MemoryStore struct {
	mu      sync.RWMutex
	threads map[ThreadID]memoryThread
}

type memoryThread struct {
	messages   []MessageWithID
	exists     bool
	parent     *ThreadParentInfo
	closed     bool
	compaction bool
	summaries  []CompactionSummary
	values     memoryState
}

var _ StateStore = (*MemoryStore)(nil)

func NewMemoryStore() *MemoryStore {
	return &MemoryStore{threads: make(map[ThreadID]memoryThread)}
}
