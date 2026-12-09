package harnessworker

import (
	"reflect"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

func TestHarnessContinuationRequiresDurableToolResults(t *testing.T) {
	tools := []db.HarnessTool{
		{UUID: "tool-1", MessageID: "msg-1", CallIndex: 0, CallID: "call-1", Name: "Read", Result: new("ok")},
		{UUID: "tool-2", MessageID: "msg-1", CallIndex: 1, CallID: "call-2", Name: "Read"},
	}
	if _, err := continuationFromTools("tool-2", tools); err == nil {
		t.Fatal("continued before every tool result in the batch was persisted")
	}
	if _, err := continuationFromTools("tool-1", tools); err == nil {
		t.Fatal("continued with an incomplete sibling tool in the same batch")
	}
}

func TestHarnessContinuationPassesOrderedBatchResultsToNextStep(t *testing.T) {
	tools := []db.HarnessTool{
		{UUID: "tool-0", MessageID: "msg-0", CallIndex: 0, CallID: "call-0", Name: "Glob", Result: new("prior")},
		{UUID: "tool-2", MessageID: "msg-1", CallIndex: 1, CallID: "call-2", Name: "Read", Result: new("second file missing"), Failed: true},
		{UUID: "tool-1", MessageID: "msg-1", CallIndex: 0, CallID: "call-1", Name: "Read", Result: new("first file")},
	}
	continuation, err := continuationFromTools("tool-2", tools)
	if err != nil || continuation.ToolCount != 3 {
		t.Fatalf("continuation = %+v, %v", continuation, err)
	}
	got := continuation.stepInputs("session")
	want := []cloudharness.StepInput{
		{
			Message: cloudharness.InputMessage{GroupID: "session", Content: cloudharness.ToolResult{CallID: "call-1", Text: "first file"}},
			DedupID: "tool-1:result",
		},
		{
			Message: cloudharness.InputMessage{GroupID: "session", Content: cloudharness.ToolResult{CallID: "call-2", Text: "second file missing", Failed: true}},
			DedupID: "tool-2:result",
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("step inputs = %+v, want %+v", got, want)
	}
}

func TestHarnessContinuationPreservesToolMediaAttachmentMetadata(t *testing.T) {
	tools := []db.HarnessTool{
		{
			UUID:      "tool-img",
			MessageID: "msg-img",
			CallIndex: 0,
			CallID:    "call-img",
			Name:      "Read",
			Result:    new("Read image"),
			Media: []sessioncontract.HarnessToolMedia{{
				MediaType:        "image/png",
				AttachmentSHA256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
				SizeBytes:        18000,
				Width:            2000,
				Height:           1692,
			}},
		},
	}
	continuation, err := continuationFromTools("tool-img", tools)
	if err != nil {
		t.Fatal(err)
	}
	got := continuation.stepInputs("session")[0].Message.Content.(cloudharness.ToolResult)
	if len(got.Media) != 1 || got.Media[0].AttachmentSHA256 != tools[0].Media[0].AttachmentSHA256 || got.Media[0].SizeBytes != 18000 || got.Media[0].Width != 2000 || got.Media[0].Height != 1692 {
		t.Fatalf("continuation media lost attachment metadata: %+v", got.Media)
	}
}
