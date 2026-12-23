package db

import (
	"errors"
	"reflect"
	"testing"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

func TestHarnessHistoryToolResultsRequireOneCompleteBatch(t *testing.T) {
	first := harnessToolRow{UUID: "one", CallID: "a", MessageID: "msg", Result: new("one")}
	for _, bad := range [][]harnessToolRow{
		nil,
		{first, {UUID: "two", CallID: "b", MessageID: "msg", CallIndex: 1}},
		{first, {UUID: "two", CallID: "b", MessageID: "other", CallIndex: 1, Result: new("two")}},
		{first, {UUID: "two", CallID: "b", MessageID: "msg", CallIndex: 0, Result: new("two")}},
		{first, {UUID: "two", CallID: "b", MessageID: "msg", CallIndex: 2, Result: new("two")}},
	} {
		if got, err := harnessHistoryToolResults(bad); !errors.Is(err, ErrInvalidState) || len(got) > 0 {
			t.Fatalf("accepted partial or mixed history: %+v", got)
		}
	}
}

func TestHarnessHistoryMatchesEveryCompletionOrder(t *testing.T) {
	media, err := encodeHarnessToolMedia([]sessioncontract.HarnessToolMedia{{MediaType: "image/png", AttachmentSHA256: "digest", SizeBytes: 42}})
	if err != nil {
		t.Fatal(err)
	}
	rows := []harnessToolRow{
		{UUID: "one", CallID: "a", CallIndex: 0, MessageID: "msg", Result: new(""), ResultMedia: media},
		{UUID: "two", CallID: "b", CallIndex: 1, MessageID: "msg", Result: new("denied"), Failed: true},
		{UUID: "three", CallID: "c", CallIndex: 2, MessageID: "msg", Result: new("ok\n")},
	}
	want := []harness.MessageWithID{
		{ID: "one:result", Message: harness.ToolResult{CallID: "a", Media: []harness.ToolMedia{{MediaType: "image/png", AttachmentSHA256: "digest", SizeBytes: 42}}}},
		{ID: "two:result", Message: harness.ToolResult{CallID: "b", Text: "denied", Failed: true}},
		{ID: "three:result", Message: harness.ToolResult{CallID: "c", Text: "ok\n"}},
	}
	for _, order := range [][3]int{{0, 1, 2}, {0, 2, 1}, {1, 0, 2}, {1, 2, 0}, {2, 0, 1}, {2, 1, 0}} {
		batch := []harnessToolRow{rows[order[0]], rows[order[1]], rows[order[2]]}
		got, err := harnessHistoryToolResults(batch)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("order %v results=%+v err=%v", order, got, err)
		}
	}
}
