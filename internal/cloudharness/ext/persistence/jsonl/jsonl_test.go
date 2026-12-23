package jsonl_test

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/persistence"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/persistence/jsonl"
)

func mustStore(t *testing.T, opts jsonl.Options) *jsonl.Store {
	t.Helper()
	store, err := jsonl.New(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func makeSeqEntry(codec persistence.MessageCodec, seq int64, id string, timeMs int64, msg harness.Message) persistence.SequencedEntry {
	if a, ok := msg.(harness.AssistantMessage); ok {
		a.Source = harness.ModelSource("test/model")
		msg = a
	}
	raw, err := codec.EncodeMessage(msg)
	if err != nil {
		panic(err)
	}
	return persistence.SequencedEntry{
		Seq:     seq,
		ID:      id,
		Kind:    harness.EntryKindMessage,
		TimeMs:  timeMs,
		RawData: raw,
		Entry: harness.SequencedEntry{
			Seq:     seq,
			ID:      id,
			Kind:    harness.EntryKindMessage,
			TimeMs:  timeMs,
			Message: msg,
		},
	}
}

func makeEntry(sessionUUID, threadUUID string, texts ...string) *persistence.ThreadEntry {
	codec := persistence.JSONMessageCodec{}
	entries := make([]persistence.SequencedEntry, 0, len(texts))
	for i, text := range texts {
		entries = append(entries, makeSeqEntry(codec, int64(i+1), "m-"+text, 1734000000000+int64(i+1)*1000, harness.NewUserMessage(text, nil)))
	}
	return &persistence.ThreadEntry{
		SessionUUID: sessionUUID,
		ThreadUUID:  threadUUID,
		Entries:     entries,
		TailSeq:     int64(len(entries)),
	}
}

func TestJSONLStoreRejectsUnsupportedVersionCorruptHeaderAndClosedHandle(t *testing.T) {
	root := t.TempDir()
	store := mustStore(t, jsonl.Options{Root: root, Compression: jsonl.CompressionNone})

	if _, err := store.Load("s1", "missing-thread"); !errors.Is(err, persistence.ErrNotFound) {
		t.Fatalf("missing Load err = %v, want ErrNotFound", err)
	}
	if _, err := store.Stat("missing-thread"); !errors.Is(err, persistence.ErrNotFound) {
		t.Fatalf("missing Stat err = %v, want ErrNotFound", err)
	}

	futurePath := store.FilePath("future-thread")
	if err := os.MkdirAll(filepath.Dir(futurePath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(futurePath, []byte(`{"v":99,"session_uuid":"s1","thread_uuid":"future-thread","summary_seq":0}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Load("s1", "future-thread"); !errors.Is(err, persistence.ErrFormatUnsupported) {
		t.Fatalf("future version Load err = %v, want ErrFormatUnsupported", err)
	}
	if _, statErr := os.Stat(futurePath); statErr != nil {
		t.Fatalf("future version file must not be deleted on ErrFormatUnsupported: %v", statErr)
	}
	if _, err := store.Stat("future-thread"); !errors.Is(err, persistence.ErrFormatUnsupported) {
		t.Fatalf("future version Stat err = %v, want ErrFormatUnsupported", err)
	}

	corruptPath := store.FilePath("corrupt-thread")
	if err := os.MkdirAll(filepath.Dir(corruptPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(corruptPath, []byte("{corrupt-header\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Load("s1", "corrupt-thread"); !errors.Is(err, persistence.ErrCorruption) {
		t.Fatalf("corrupt header Load err = %v, want ErrCorruption", err)
	}
	if _, statErr := os.Stat(corruptPath); !os.IsNotExist(statErr) {
		t.Fatalf("corrupt header file should be cleaned up, statErr = %v", statErr)
	}

	mismatchEntry := makeEntry("session-A", "thread-mismatch", "hi")
	if err := store.Rewrite(mismatchEntry); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Load("session-B", "thread-mismatch"); !errors.Is(err, persistence.ErrCorruption) {
		t.Fatalf("mismatched session Load err = %v, want ErrCorruption", err)
	}

	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("idempotent Close err = %v", err)
	}
	if _, err := store.Load("s1", "t1"); !errors.Is(err, persistence.ErrHandleClosed) {
		t.Fatalf("Load on closed store err = %v, want ErrHandleClosed", err)
	}
	if err := store.Rewrite(makeEntry("s1", "t1", "x")); !errors.Is(err, persistence.ErrHandleClosed) {
		t.Fatalf("Rewrite on closed store err = %v, want ErrHandleClosed", err)
	}
}

func TestJSONLStoreEnforcesCrossProcessLockOnUnix(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX flock test")
	}
	root := t.TempDir()
	first, err := jsonl.New(jsonl.Options{Root: root, LockWrites: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := jsonl.New(jsonl.Options{Root: root, LockWrites: true}); !errors.Is(err, persistence.ErrAlreadyOwned) {
		t.Fatalf("second locked store err = %v, want ErrAlreadyOwned", err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := jsonl.New(jsonl.Options{Root: root, LockWrites: true})
	if err != nil {
		t.Fatalf("reopen after Close err = %v", err)
	}
	_ = reopened.Close()
}

func TestJSONLStorePathSafetyRoundTripStatListAndTornTailSelfHeal(t *testing.T) {
	root := t.TempDir()
	store := mustStore(t, jsonl.Options{Root: root, SyncWrites: true, Compression: jsonl.CompressionNone})

	traversalID := "../../../etc/passwd"
	safePath := store.FilePath(traversalID)
	rel, err := filepath.Rel(root, safePath)
	if err != nil || strings.HasPrefix(rel, "..") {
		t.Fatalf("traversal ID escaped root: path=%q rel=%q err=%v", safePath, rel, err)
	}
	decoded, ok := jsonl.DecodeThreadFilename(jsonl.EncodeThreadFilename(traversalID))
	if !ok || decoded != traversalID {
		t.Fatalf("path encoding round-trip failed: got (%q, %t)", decoded, ok)
	}
	entry := makeEntry("s1", traversalID, "one", "two")
	if err := store.Rewrite(entry); err != nil {
		t.Fatal(err)
	}
	loaded, err := store.Load("s1", traversalID)
	if err != nil || len(loaded.Entries) != 2 || loaded.TailSeq != 2 || loaded.Entries[0].TimeMs != 1734000001000 || loaded.Entries[1].TimeMs != 1734000002000 {
		t.Fatalf("loaded traversal entry = (%+v, %v)", loaded, err)
	}

	codec := persistence.JSONMessageCodec{}
	delta := []persistence.SequencedEntry{makeSeqEntry(codec, 3, "m-three", 1734000003000, harness.TextAssistantMessage("three"))}
	entry.Entries = append(entry.Entries, delta...)
	entry.TailSeq = 3
	if err := store.Append(entry, delta); err != nil {
		t.Fatal(err)
	}
	reloaded, err := store.Load("s1", traversalID)
	if err != nil || len(reloaded.Entries) != 3 || reloaded.Entries[2].TimeMs != 1734000003000 {
		t.Fatalf("reloaded after append = (%+v, %v)", reloaded, err)
	}

	snap, err := store.Stat(traversalID)
	if err != nil || snap.ThreadUUID != traversalID || snap.Version != jsonl.SchemaVersion {
		t.Fatalf("Stat = (%+v, %v)", snap, err)
	}
	listed, err := store.List()
	if err != nil || len(listed) != 1 || listed[0].ThreadUUID != traversalID {
		t.Fatalf("List = (%+v, %v)", listed, err)
	}

	f, err := os.OpenFile(safePath, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(`{"seq":4,"id":"torn","time":1734000004000,"raw":{"kind":"user"`)
	_ = f.Close()

	healed, err := store.Load("s1", traversalID)
	if err != nil || len(healed.Entries) != 3 || healed.TailSeq != 3 {
		t.Fatalf("torn-tail self-heal = (%+v, %v), want 3 valid entries", healed, err)
	}
	data, err := os.ReadFile(safePath)
	if err != nil || strings.Contains(string(data), `"torn"`) {
		t.Fatalf("torn tail was not truncated from disk: %s", string(data))
	}

	budgetRoot := t.TempDir()
	budgetStore := mustStore(t, jsonl.Options{Root: budgetRoot, MaxBytes: 600, MaxAge: time.Hour, Compression: jsonl.CompressionNone})
	small1 := makeEntry("s1", "thread-1", "short-1")
	small2 := makeEntry("s1", "thread-2", "short-2")
	small3 := makeEntry("s1", "thread-3", strings.Repeat("long-", 20))
	_ = budgetStore.Rewrite(small1)
	time.Sleep(5 * time.Millisecond)
	_ = budgetStore.Rewrite(small2)
	time.Sleep(5 * time.Millisecond)
	_ = budgetStore.Rewrite(small3)
	_, usedBytes := budgetStore.Usage()
	if usedBytes > 600 {
		t.Fatalf("disk budget exceeded: usedBytes=%d > 600", usedBytes)
	}
}

func TestJSONLStoreInvalidTimestampAndPreviousVersionRejection(t *testing.T) {
	root := t.TempDir()
	store := mustStore(t, jsonl.Options{Root: root, Compression: jsonl.CompressionNone})

	entry := makeEntry("s1", "thread-ts", "one", "two")
	if err := store.Rewrite(entry); err != nil {
		t.Fatal(err)
	}
	path := store.FilePath("thread-ts")
	rawBytes, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	tampered := strings.Replace(string(rawBytes), `"time":1734000002000`, `"time":-1`, 1)
	if tampered == string(rawBytes) {
		t.Fatalf("expected canonical time field in %s", string(rawBytes))
	}
	if err := os.WriteFile(path, []byte(tampered), 0o600); err != nil {
		t.Fatal(err)
	}
	healed, err := store.Load("s1", "thread-ts")
	if err != nil || len(healed.Entries) != 1 || healed.Entries[0].TimeMs != 1734000001000 {
		t.Fatalf("invalid time self-heal = (%+v, %v), want 1 valid entry", healed, err)
	}

	legacyPath := store.FilePath("legacy-v3")
	if err := os.MkdirAll(filepath.Dir(legacyPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacyPath, []byte(`{"v":3,"session_uuid":"s1","thread_uuid":"legacy-v3","summary_seq":0}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var fmtErr *persistence.FormatUnsupportedError
	if _, err := store.Load("s1", "legacy-v3"); !errors.As(err, &fmtErr) || fmtErr.Version != 3 || fmtErr.SupportedVersion != jsonl.SchemaVersion {
		t.Fatalf("legacy v3 Load err = %v, want FormatUnsupportedError(3 -> %d)", err, jsonl.SchemaVersion)
	}
}
