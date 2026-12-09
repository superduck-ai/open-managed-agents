package cloudharness

import (
	"errors"
	"reflect"
	"testing"
)

func TestMemoryConversationHistoryBounds(t *testing.T) {
	ctx := t.Context()
	var store ConversationStore = NewMemoryStore()
	if _, err := store.LoadHistoryUpTo(ctx, "root", new(int64(-1)), nil); !errors.Is(err, ErrInvalidHistoryOrder) {
		t.Fatalf("negative start got %v, want ErrInvalidHistoryOrder", err)
	}
	appendHistory(t, store, "root", "first", "second", "third")
	history, err := store.LoadHistoryUpTo(ctx, "root", new(int64(1)), new(int64(2)))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(history, []Message{UserMessage{Text: "second"}}) {
		t.Fatalf("unexpected history %#v", history)
	}
}

func TestMemoryConversationSpawnedThreadIsIsolated(t *testing.T) {
	ctx := t.Context()
	var store ConversationStore = NewMemoryStore()
	if err := store.EnsureRootThread(ctx, "root"); err != nil {
		t.Fatal(err)
	}
	appendHistory(t, store, "root", "parent-only")
	child, err := store.SpawnThread(ctx, "root", "spawn-child")
	if err != nil {
		t.Fatal(err)
	}
	appendHistory(t, store, child, "child-first", "child-second")
	if err := store.SaveCompactionSummary(ctx, child, "child summary", 1); err != nil {
		t.Fatal(err)
	}
	history, compacted, err := store.LoadHistory(ctx, child)
	if err != nil {
		t.Fatal(err)
	}
	want := []Message{summaryMessage("child summary"), UserMessage{Text: "child-second"}}
	if compacted == nil || *compacted != 1 || !reflect.DeepEqual(history, want) {
		t.Fatalf("history=%#v compacted=%v, want %#v with compacted=1", history, compacted, want)
	}
	ancestors, err := store.GetAncestorChain(ctx, child)
	if err != nil || !reflect.DeepEqual(ancestors, []Ancestor{{ThreadID: "root"}}) {
		t.Fatalf("ancestors=%#v err=%v", ancestors, err)
	}
}

func appendHistory(t *testing.T, store ConversationStore, threadID ThreadID, texts ...string) {
	t.Helper()
	messages := make([]MessageWithID, 0, len(texts))
	for _, text := range texts {
		messages = append(messages, MessageWithID{Message: UserMessage{Text: text}, ID: text})
	}
	if err := store.AppendMessages(t.Context(), threadID, messages); err != nil {
		t.Fatal(err)
	}
}
