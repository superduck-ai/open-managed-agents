package tokenmeter_test

import (
	"context"
	"errors"
	"testing"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/tokenmeter"
)

const (
	testVisualTokens = int64(100)
	testHandleText   = "Image handle text"
)

func testImageBlock(name string, offloaded bool) harness.UserContentBlock {
	return harness.UserContentBlock{
		Type:             "image",
		MediaType:        "image/png",
		AttachmentSHA256: "sha256-" + name,
		SizeBytes:        2048,
		Width:            800,
		Height:           800,
		Offloaded:        offloaded,
	}
}

func testImageUserMessage(name, text string) harness.UserMessage {
	if text == "" {
		text = "look at this"
	}
	return harness.UserMessage{
		Text: text,
		Blocks: []harness.UserContentBlock{
			{Type: "text", Text: text},
			testImageBlock(name, false),
		},
	}
}

func fixedImagePricing() tokenmeter.ImageRequestPricing {
	return tokenmeter.ImageRequestPricingFunc(func(images []tokenmeter.ImageOccurrence) ([]tokenmeter.ImagePrice, error) {
		out := make([]tokenmeter.ImagePrice, len(images))
		for i := range images {
			out[i] = tokenmeter.ImagePrice{
				VisualTokens: testVisualTokens,
				Text:         testHandleText,
			}
		}
		return out, nil
	})
}

func routedUserMessageTokens(msg harness.UserMessage) int64 {
	var imageFreeBlocks []harness.UserContentBlock
	imageCount := 0
	for _, block := range msg.Blocks {
		if block.Type == "image" {
			imageCount++
			continue
		}
		imageFreeBlocks = append(imageFreeBlocks, block)
	}
	imageFree := tokenmeter.EstimateMessage(harness.UserMessage{Blocks: imageFreeBlocks})
	return imageFree + int64(imageCount)*(testVisualTokens+tokenmeter.EstimateTextBlockTokens(testHandleText))
}

func TestRoutePricingFileBlocksUseProjectedHandleText(t *testing.T) {
	meter := tokenmeter.New(tokenmeter.Options{
		ResolvePricing: func(_ context.Context, _ tokenmeter.RouteTarget) tokenmeter.RoutePricing {
			return tokenmeter.RoutePricing{
				FileText: func(file tokenmeter.FileOccurrence) string {
					return "Attached file available in sandbox at /sandbox/" + file.FileID + " (size 2447000000 bytes, sha256:" + file.AttachmentSHA256 + ")"
				},
			}
		},
	})
	msg := harness.UserMessage{
		Blocks: []harness.UserContentBlock{
			{
				Type:             "file",
				FileID:           "archive.zip",
				AttachmentSHA256: "abababab",
				SizeBytes:        2_447_000_000,
			},
		},
	}
	m, err := meter.Measure(t.Context(), tokenmeter.MeasureRequest{
		Envelope: mockEnvelope("vision"),
		History:  []harness.Message{msg},
	})
	if err != nil {
		t.Fatal(err)
	}
	projectedMsg := harness.UserMessage{
		Blocks: []harness.UserContentBlock{
			{
				Type: "text",
				Text: "Attached file available in sandbox at /sandbox/archive.zip (size 2447000000 bytes, sha256:abababab)",
			},
		},
	}
	if m.Nodes[0].Tokens != tokenmeter.EstimateMessage(projectedMsg) {
		t.Fatalf("file tokens = %d, want projected %d", m.Nodes[0].Tokens, tokenmeter.EstimateMessage(projectedMsg))
	}
	if m.Nodes[0].HeuristicTokens != tokenmeter.EstimateMessage(msg) {
		t.Fatalf("file heuristicTokens = %d, want %d", m.Nodes[0].HeuristicTokens, tokenmeter.EstimateMessage(msg))
	}
}

func TestRoutePricingFirstMultimodalEstimate(t *testing.T) {
	meter := tokenmeter.New(tokenmeter.Options{
		ResolvePricing: func(_ context.Context, _ tokenmeter.RouteTarget) tokenmeter.RoutePricing {
			return tokenmeter.RoutePricing{Images: fixedImagePricing()}
		},
	})
	msg := testImageUserMessage("photo", "")
	m, err := meter.Measure(t.Context(), tokenmeter.MeasureRequest{
		Envelope: mockEnvelope("vision"),
		History:  []harness.Message{msg},
	})
	if err != nil {
		t.Fatal(err)
	}
	wantTokens := routedUserMessageTokens(msg)
	if len(m.Nodes) != 1 || m.Nodes[0].Tokens != wantTokens {
		t.Fatalf("node tokens = %+v, want %d", m.Nodes, wantTokens)
	}
	if m.Nodes[0].HeuristicTokens != tokenmeter.EstimateMessage(msg) {
		t.Fatalf("heuristicTokens = %d, want %d", m.Nodes[0].HeuristicTokens, tokenmeter.EstimateMessage(msg))
	}
	if m.Nodes[0].Tokens <= m.Nodes[0].HeuristicTokens {
		t.Fatalf("expected routed tokens %d > heuristic %d", m.Nodes[0].Tokens, m.Nodes[0].HeuristicTokens)
	}
	if m.Baseline.Kind != tokenmeter.BaselineEstimated || m.SurfaceTokens != wantTokens || m.TotalTokens != wantTokens {
		t.Fatalf("measurement = %+v, want estimated/%d", m, wantTokens)
	}
}

func TestRoutePricingPostAnchorImageAddsRoutedDelta(t *testing.T) {
	meter := tokenmeter.New(tokenmeter.Options{
		ResolvePricing: func(_ context.Context, _ tokenmeter.RouteTarget) tokenmeter.RoutePricing {
			return tokenmeter.RoutePricing{Images: fixedImagePricing()}
		},
	})
	env := mockEnvelope("vision")
	ans := harness.AssistantMessage{Text: "answer"}
	if _, err := meter.RecordAnchor(t.Context(), "t-img-anchor", tokenmeter.RecordAnchorInput{
		Envelope:  env,
		Assistant: ans,
		Usage:     &harness.Usage{InputTokens: 5000, OutputTokens: 50},
	}); err != nil {
		t.Fatal(err)
	}
	before, err := meter.Measure(t.Context(), tokenmeter.MeasureRequest{
		ThreadID: "t-img-anchor",
		Envelope: env,
		History:  []harness.Message{ans},
	})
	if err != nil || before.Baseline.Kind != tokenmeter.BaselineUsage || before.Baseline.Tokens != 5050 {
		t.Fatalf("before = (%+v, %v)", before, err)
	}
	fresh := testImageUserMessage("fresh", "")
	after, err := meter.Measure(t.Context(), tokenmeter.MeasureRequest{
		ThreadID: "t-img-anchor",
		Envelope: env,
		History:  []harness.Message{ans, fresh},
	})
	if err != nil {
		t.Fatal(err)
	}
	if after.Baseline.Kind != tokenmeter.BaselineUsage || after.Baseline.Tokens != 5050 {
		t.Fatalf("after baseline = %+v, want usage(5050)", after.Baseline)
	}
	if diff := after.SurfaceDeltaTokens - before.SurfaceDeltaTokens; diff != routedUserMessageTokens(fresh) {
		t.Fatalf("delta diff = %d, want %d", diff, routedUserMessageTokens(fresh))
	}
	if after.TotalTokens != 5050+after.SurfaceDeltaTokens {
		t.Fatalf("after total = %d, want %d", after.TotalTokens, 5050+after.SurfaceDeltaTokens)
	}
}

func TestRoutePricingTextOnlySubstitutionAndUnpricedFallback(t *testing.T) {
	placeholder := "[image omitted for the text-only route]"
	substitution := tokenmeter.ImageRequestPricingFunc(func(images []tokenmeter.ImageOccurrence) ([]tokenmeter.ImagePrice, error) {
		out := make([]tokenmeter.ImagePrice, len(images))
		for i := range images {
			out[i] = tokenmeter.ImagePrice{VisualTokens: 0, Text: placeholder}
		}
		return out, nil
	})
	meter := tokenmeter.New(tokenmeter.Options{
		ResolvePricing: func(_ context.Context, target tokenmeter.RouteTarget) tokenmeter.RoutePricing {
			switch target.Model {
			case "vision":
				return tokenmeter.RoutePricing{Images: fixedImagePricing()}
			case "text-only":
				return tokenmeter.RoutePricing{Images: substitution}
			default:
				return tokenmeter.RoutePricing{}
			}
		},
	})
	msg := testImageUserMessage("photo", "")
	vision, err := meter.Measure(t.Context(), tokenmeter.MeasureRequest{
		Envelope: mockEnvelope("vision"),
		History:  []harness.Message{msg},
	})
	if err != nil {
		t.Fatal(err)
	}
	textOnly, err := meter.Measure(t.Context(), tokenmeter.MeasureRequest{
		Envelope: mockEnvelope("text-only"),
		History:  []harness.Message{msg},
	})
	if err != nil {
		t.Fatal(err)
	}
	imageFree := tokenmeter.EstimateMessage(harness.UserMessage{
		Blocks: []harness.UserContentBlock{{Type: "text", Text: "look at this"}},
	})
	wantTextOnly := imageFree + tokenmeter.EstimateTextBlockTokens(placeholder)
	if textOnly.Nodes[0].Tokens != wantTextOnly {
		t.Fatalf("textOnly tokens = %d, want %d", textOnly.Nodes[0].Tokens, wantTextOnly)
	}
	if textOnly.TotalTokens >= vision.TotalTokens {
		t.Fatalf("expected textOnly total %d < vision total %d", textOnly.TotalTokens, vision.TotalTokens)
	}

	unpriced, err := meter.Measure(t.Context(), tokenmeter.MeasureRequest{
		Envelope: mockEnvelope("unknown"),
		History:  []harness.Message{msg},
	})
	if err != nil {
		t.Fatal(err)
	}
	if unpriced.Nodes[0].Tokens != tokenmeter.EstimateMessage(msg) {
		t.Fatalf("unpriced tokens = %d, want fixed heuristic %d", unpriced.Nodes[0].Tokens, tokenmeter.EstimateMessage(msg))
	}
}

func TestRoutePricingOffloadRepricesWithoutChangingHeuristicOrAnchor(t *testing.T) {
	placeholder := "[offloaded]"
	markedPricing := tokenmeter.ImageRequestPricingFunc(func(images []tokenmeter.ImageOccurrence) ([]tokenmeter.ImagePrice, error) {
		out := make([]tokenmeter.ImagePrice, len(images))
		for i, img := range images {
			if img.Offloaded {
				out[i] = tokenmeter.ImagePrice{VisualTokens: 0, Text: placeholder}
			} else {
				out[i] = tokenmeter.ImagePrice{VisualTokens: testVisualTokens, Text: testHandleText}
			}
		}
		return out, nil
	})
	meter := tokenmeter.New(tokenmeter.Options{
		ResolvePricing: func(_ context.Context, _ tokenmeter.RouteTarget) tokenmeter.RoutePricing {
			return tokenmeter.RoutePricing{Images: markedPricing}
		},
	})

	env := mockEnvelope("vision")
	twoEqual := harness.UserMessage{
		Blocks: []harness.UserContentBlock{
			testImageBlock("same", false),
			testImageBlock("same", false),
		},
	}
	ans := harness.AssistantMessage{Text: "answer"}
	if _, err := meter.RecordAnchor(t.Context(), "t-offload", tokenmeter.RecordAnchorInput{
		Envelope:            env,
		PreAssistantHistory: []harness.Message{twoEqual},
		Assistant:           ans,
		Usage:               &harness.Usage{InputTokens: 5000, OutputTokens: 10},
	}); err != nil {
		t.Fatal(err)
	}
	before, err := meter.Measure(t.Context(), tokenmeter.MeasureRequest{
		ThreadID: "t-offload",
		Envelope: env,
		History:  []harness.Message{twoEqual, ans},
	})
	if err != nil {
		t.Fatal(err)
	}

	oneOffloaded := harness.UserMessage{
		Blocks: []harness.UserContentBlock{
			testImageBlock("same", true),
			testImageBlock("same", false),
		},
	}
	after, err := meter.Measure(t.Context(), tokenmeter.MeasureRequest{
		ThreadID: "t-offload",
		Envelope: env,
		History:  []harness.Message{oneOffloaded, ans},
	})
	if err != nil {
		t.Fatal(err)
	}
	saving := testVisualTokens + tokenmeter.EstimateTextBlockTokens(testHandleText) - tokenmeter.EstimateTextBlockTokens(placeholder)
	if after.Baseline.Kind != before.Baseline.Kind || after.Baseline.Tokens != before.Baseline.Tokens {
		t.Fatalf("offload rewrote baseline: before=%+v after=%+v", before.Baseline, after.Baseline)
	}
	if after.SurfaceDeltaTokens-before.SurfaceDeltaTokens != -saving {
		t.Fatalf("delta change = %d, want %d", after.SurfaceDeltaTokens-before.SurfaceDeltaTokens, -saving)
	}
	if after.TotalTokens != before.TotalTokens-saving {
		t.Fatalf("total = %d, want %d", after.TotalTokens, before.TotalTokens-saving)
	}
	if after.Nodes[0].HeuristicTokens != before.Nodes[0].HeuristicTokens {
		t.Fatalf("heuristicTokens changed across offload: before=%d after=%d", before.Nodes[0].HeuristicTokens, after.Nodes[0].HeuristicTokens)
	}
}

func TestRoutePricingFailsLoudOnMismatchedOccurrenceCount(t *testing.T) {
	meter := tokenmeter.New(tokenmeter.Options{
		ResolvePricing: func(_ context.Context, _ tokenmeter.RouteTarget) tokenmeter.RoutePricing {
			return tokenmeter.RoutePricing{
				Images: tokenmeter.ImageRequestPricingFunc(func([]tokenmeter.ImageOccurrence) ([]tokenmeter.ImagePrice, error) {
					return nil, nil
				}),
			}
		},
	})
	_, err := meter.Measure(t.Context(), tokenmeter.MeasureRequest{
		Envelope: mockEnvelope("vision"),
		History:  []harness.Message{testImageUserMessage("photo", "")},
	})
	if !errors.Is(err, tokenmeter.ErrImagePricingMismatch) {
		t.Fatalf("err = %v, want ErrImagePricingMismatch", err)
	}
}

func TestRoutePricingToolResultImagesAndFailedSuppression(t *testing.T) {
	meter := tokenmeter.New(tokenmeter.Options{
		ResolvePricing: func(_ context.Context, _ tokenmeter.RouteTarget) tokenmeter.RoutePricing {
			return tokenmeter.RoutePricing{Images: fixedImagePricing()}
		},
	})
	result := harness.ToolResult{
		CallID: "call-1",
		Text:   "screenshot below",
		Media: []harness.ToolMedia{{
			MediaType:        "image/png",
			AttachmentSHA256: "sha256-nested",
			SizeBytes:        2048,
			Width:            800,
			Height:           800,
		}},
	}
	m, err := meter.Measure(t.Context(), tokenmeter.MeasureRequest{
		Envelope: mockEnvelope("vision"),
		History:  []harness.Message{result},
	})
	if err != nil {
		t.Fatal(err)
	}
	imageFree := tokenmeter.EstimateMessage(harness.ToolResult{CallID: "call-1", Text: "screenshot below"})
	want := imageFree + testVisualTokens + tokenmeter.EstimateTextBlockTokens(testHandleText)
	if m.Nodes[0].Tokens != want {
		t.Fatalf("tool result image tokens = %d, want %d", m.Nodes[0].Tokens, want)
	}

	failedResult := result
	failedResult.Failed = true
	failedM, err := meter.Measure(t.Context(), tokenmeter.MeasureRequest{
		Envelope: mockEnvelope("vision"),
		History:  []harness.Message{failedResult},
	})
	if err != nil {
		t.Fatal(err)
	}
	if failedM.Nodes[0].Tokens != imageFree {
		t.Fatalf("failed tool result should ignore media: got %d, want %d", failedM.Nodes[0].Tokens, imageFree)
	}
}
