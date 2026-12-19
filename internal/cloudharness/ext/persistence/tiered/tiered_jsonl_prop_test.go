package tiered_test

import (
	"fmt"
	"os"
	"reflect"
	"testing"

	"pgregory.net/rapid"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/persistence"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/persistence/jsonl"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/persistence/tiered"
)

func TestTieredJSONLCrashAndRestartProperty(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		ctx := t.Context()
		root := t.TempDir()
		openCache := func() (*tiered.Cache, *jsonl.Store) {
			disk, err := jsonl.New(jsonl.Options{Root: root})
			if err != nil {
				rt.Fatal(err)
			}
			return tiered.New(tiered.Options{Local: disk}), disk
		}

		cache, disk := openCache()
		defer func() { _ = cache.Close() }()

		remote := &fakeRemoteSource{}
		threadID := harness.ThreadID("thread-crash")
		msgSeq := 0

		steps := rapid.IntRange(10, 35).Draw(rt, "steps")
		for step := range steps {
			action := rapid.IntRange(0, 5).Draw(rt, fmt.Sprintf("action-%d", step))
			switch action {
			case 0, 1:
				msgSeq++
				remote.appendMsg(fmt.Sprintf("m-%d", msgSeq), harness.UserMessage{Text: fmt.Sprintf("u-%d", msgSeq)})
			case 2:
				if len(remote.entries) > 0 {
					through := int64(rapid.IntRange(int(remote.compactedThroughSeq), len(remote.entries)).Draw(rt, fmt.Sprintf("cut-%d", step)))
					remote.appendCheckpoint(through, fmt.Sprintf("summary-%d-%d", step, through))
				}
			case 3:
				_ = cache.Close()
				if rapid.Bool().Draw(rt, fmt.Sprintf("corrupt-%d", step)) {
					path := disk.FilePath(string(threadID))
					if data, err := os.ReadFile(path); err == nil && len(data) > 4 {
						_ = os.WriteFile(path, data[:len(data)-2], 0o600)
					}
				}
				cache, disk = openCache()
			case 4, 5:
				loaded, err := cache.Load(ctx, remote, "s1", threadID, remote.watermark())
				if err != nil {
					rt.Fatalf("load failed: %v", err)
				}
				raw := make([]harness.SequencedEntry, len(remote.entries))
				for i, item := range remote.entries {
					raw[i] = item.Entry
				}
				want, err := harness.FoldSurfaceWithSummaryFormatter(raw, (persistence.JSONMessageCodec{}).SummaryMessage)
				if err != nil {
					rt.Fatalf("fold expected failed: %v", err)
				}
				if !reflect.DeepEqual(loaded.Messages, want.Messages) || !reflect.DeepEqual(loaded.MessageSeqs, want.EntrySeqs) {
					rt.Fatalf("step %d crash-recovery mismatch:\ngot  msgs=%#v seqs=%v\nwant msgs=%#v seqs=%v", step, loaded.Messages, loaded.MessageSeqs, want.Messages, want.EntrySeqs)
				}
			}
		}
	})
}
