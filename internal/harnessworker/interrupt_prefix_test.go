package harnessworker

import (
	"errors"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
)

func TestInterruptSkipsFailedTextDelivery(t *testing.T) {
	failed := errors.New("delivery failed")
	stream := workerModelStream{emit: func(frame codesessions.HarnessModelFrame) error {
		if frame.Text == "late" {
			return failed
		}
		return nil
	}}
	if err := stream.observe(codesessions.HarnessTextDelta, "1", "kept"); err != nil {
		t.Fatal(err)
	}
	if err := stream.observe(codesessions.HarnessTextDelta, "1", "late"); !errors.Is(err, failed) {
		t.Fatal(err)
	}
	got := stream.interruptedPreview()
	if got.text != "kept" || len(got.blocks) != 1 || got.blocks[0].Text != "kept" {
		t.Fatalf("capture = %+v", got)
	}
}

func TestInterruptTextFollowsFirstVisibleDelta(t *testing.T) {
	stream := workerModelStream{}
	for _, item := range []struct{ id, text string }{{"1", ""}, {"2", "first "}, {"1", " second"}} {
		if err := stream.observe(codesessions.HarnessTextDelta, item.id, item.text); err != nil {
			t.Fatal(err)
		}
	}
	got := stream.interruptedPreview()
	if got.text != "first \n second" || len(got.blocks) != 2 || got.blocks[0].Index != 2 || got.blocks[1].Index != 1 {
		t.Fatalf("capture = %+v", got)
	}
}

func TestInterruptStopsAtPublishedTextWithoutTruncatingCompletion(t *testing.T) {
	stopped := false
	stream := workerModelStream{previewStopped: func() bool { return stopped }, emit: func(frame codesessions.HarnessModelFrame) error {
		if frame.Text == " lost" {
			stopped = true
		}
		return nil
	}}
	for _, delta := range []string{"开头", " lost", " tail"} {
		if err := stream.observe(codesessions.HarnessTextDelta, "0", delta); err != nil {
			t.Fatal(err)
		}
	}
	if got := stream.interruptedPreview(); got.text != "开头" || len(got.blocks) != 1 || got.blocks[0].Text != "开头" {
		t.Fatalf("capture = %+v", got)
	}
	if got := stream.prepareFinal(codesessions.HarnessModelFinal{}); len(got.Blocks) != 1 || got.Blocks[0].Text != "开头 lost tail" {
		t.Fatalf("completion = %+v", got)
	}
}
