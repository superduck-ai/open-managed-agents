package harnessworker

import (
	"slices"
	"strings"

	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/compaction"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/compaction/imageoffload"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/tokenmeter"
	"github.com/superduck-ai/open-managed-agents/internal/llmproviders"
)

const (
	defaultImageMaxImages           = 20
	defaultImageMaxRequestBytes     = 12 << 20
	defaultImageOffloadCountQuantum = 10
	defaultImageOffloadByteQuantum  = 4 << 20
	imageRequestBodyHeadroomBytes   = 128 << 10
	defaultImageTokensPerImage      = 1600
	minEstimatedImageTokens         = 85
	defaultImagePlaceholderOverhead = 128
)

type imageBudget struct {
	maxImages            int
	maxRequestImageBytes int64
	maxRequestBodyBytes  int64
	tokensPerMegapixel   int64
	countQuantum         int
	byteQuantum          int64
}

func modelSupportsImages(cfg modelConfig) bool {
	if cfg.selected == nil {
		return true
	}
	modalities := cfg.selected.Definition().InputModalities
	if len(modalities) == 0 {
		return true
	}
	return slices.Contains(modalities, "image")
}

func resolveImageBudget(cfg modelConfig) imageBudget {
	budget := imageBudget{
		maxImages:            defaultImageMaxImages,
		maxRequestImageBytes: defaultImageMaxRequestBytes,
		maxRequestBodyBytes:  llmproviders.MaxMessagesRequestBodyBytes,
		tokensPerMegapixel:   defaultImageTokensPerImage,
		countQuantum:         defaultImageOffloadCountQuantum,
		byteQuantum:          defaultImageOffloadByteQuantum,
	}
	if cfg.selected != nil {
		if input := cfg.selected.Definition().ImageInput; input != nil {
			if input.MaxImages > 0 {
				budget.maxImages = input.MaxImages
			}
			if input.MaxRequestImageBytes > 0 {
				budget.maxRequestImageBytes = int64(input.MaxRequestImageBytes)
			}
			if input.TokensPerMegapixel > 0 {
				budget.tokensPerMegapixel = int64(input.TokensPerMegapixel)
			}
		}
	}
	if budget.countQuantum > budget.maxImages {
		budget.countQuantum = budget.maxImages
	}
	return budget
}

func checkImageRequestBudget(cfg modelConfig, prompt cloudharness.AssembledPrompt, history []cloudharness.Message) error {
	if !modelSupportsImages(cfg) {
		return nil
	}
	sizes := retainedHistoryImageBase64Sizes(history)
	if len(sizes) == 0 {
		return nil
	}
	budget := resolveImageBudget(cfg)
	nonImageBytes := estimateNonImagePayloadBytes(prompt, history)
	availableBodyBytes := max(int64(0), budget.maxRequestBodyBytes-imageRequestBodyHeadroomBytes-nonImageBytes)
	maxBase64Bytes := min(base64EncodedBytes(budget.maxRequestImageBytes), availableBodyBytes)
	byteQuantum := budget.byteQuantum
	if maxBase64Bytes <= 1<<20 {
		byteQuantum = 1
	} else if byteQuantum > maxBase64Bytes {
		byteQuantum = maxBase64Bytes
	}
	offloadCount := imageoffload.RequiredOffloadCount(sizes, imageoffload.RequestBudget{
		MaxImages:    budget.maxImages,
		MaxBytes:     maxBase64Bytes,
		CountQuantum: budget.countQuantum,
		ByteQuantum:  byteQuantum,
	})
	if offloadCount <= 0 {
		return nil
	}
	return &imageoffload.RequiredError{
		Message:       "request images exceed the model image budget",
		OffloadImages: offloadCount,
	}
}

func offloadImagesToFitBudget(cfg modelConfig, prompt cloudharness.AssembledPrompt, history []cloudharness.Message) []cloudharness.Message {
	if !modelSupportsImages(cfg) {
		return imageoffload.ProjectTextOnlyImages(history, "")
	}
	current := compaction.CloneHistory(history)
	for {
		err := checkImageRequestBudget(cfg, prompt, current)
		if err == nil {
			return current
		}
		var reqErr *imageoffload.RequiredError
		if !isImageOffloadRequired(err, &reqErr) || reqErr.OffloadImages <= 0 {
			return current
		}
		targets := imageoffload.SelectOldestTargets(current, reqErr.OffloadImages, nil)
		if len(targets) == 0 {
			return current
		}
		next, applyErr := imageoffload.ApplyTargets(current, targets)
		if applyErr != nil {
			return current
		}
		current = next
	}
}

func isImageOffloadRequired(err error, target **imageoffload.RequiredError) bool {
	if reqErr, ok := err.(*imageoffload.RequiredError); ok && reqErr != nil {
		*target = reqErr
		return true
	}
	return false
}

func retainedImageWireBase64Size(sizeBytes int64, data string) int64 {
	if sizeBytes > 0 {
		return base64EncodedBytes(sizeBytes)
	}
	return int64(len(data))
}

func retainedHistoryImageBase64Sizes(history []cloudharness.Message) []int64 {
	var sizes []int64
	for _, msg := range history {
		switch value := msg.(type) {
		case cloudharness.UserMessage:
			for _, block := range value.Blocks {
				if block.Type == "image" && !block.Offloaded {
					sizes = append(sizes, retainedImageWireBase64Size(block.SizeBytes, block.Data))
				}
			}
		case cloudharness.ToolResult:
			if value.Failed {
				continue
			}
			for _, item := range value.Media {
				if !item.Offloaded {
					sizes = append(sizes, retainedImageWireBase64Size(item.SizeBytes, item.Data))
				}
			}
		}
	}
	return sizes
}

func countRetainedHistoryImages(history []cloudharness.Message) int {
	return len(retainedHistoryImageBase64Sizes(history))
}

func base64EncodedBytes(rawBytes int64) int64 {
	if rawBytes <= 0 {
		return 0
	}
	return 4 * ((rawBytes + 2) / 3)
}

func estimateNonImagePayloadBytes(prompt cloudharness.AssembledPrompt, history []cloudharness.Message) int64 {
	total := int64(len(prompt.System) + len(prompt.RuntimeReminder) + 512)
	for _, msg := range history {
		total += estimateMessageNonImageBytes(msg)
	}
	return total
}

func estimateMessageNonImageBytes(msg cloudharness.Message) int64 {
	switch value := msg.(type) {
	case cloudharness.UserMessage:
		size := int64(len(value.Text) + 64)
		for _, block := range value.Blocks {
			switch block.Type {
			case "text":
				size += int64(len(block.Text) + 32)
			case "image":
				if block.Offloaded {
					size += defaultImagePlaceholderOverhead
				} else {
					size += int64(len(block.MediaType) + 64)
				}
			}
		}
		return size
	case cloudharness.AssistantMessage:
		size := int64(64)
		for _, block := range value.ContentBlocks() {
			switch block.Type {
			case cloudharness.AssistantBlockTypeText:
				size += int64(len(block.Text))
			case cloudharness.AssistantBlockTypeReasoning:
				if block.Reasoning != nil {
					size += int64(len(block.Reasoning.Text) + len(block.Reasoning.Signature) + len(block.Reasoning.RedactedData) + 64)
				}
			case cloudharness.AssistantBlockTypeToolCall:
				if block.Call != nil {
					size += int64(len(block.Call.ID) + len(block.Call.Name) + len(block.Call.Arguments) + 64)
				}
			}
		}
		return size
	case cloudharness.ToolResult:
		size := int64(len(value.CallID) + len(value.Text) + 64)
		for _, item := range value.Media {
			if item.Offloaded {
				size += defaultImagePlaceholderOverhead
			} else {
				size += int64(len(item.MediaType) + 64)
			}
		}
		return size
	default:
		return 64
	}
}

func isRequestBodyTooLargeError(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(strings.ToLower(err.Error()), "request body exceeds maximum size")
}

func estimateImageTokens(width, height int, tokensPerMegapixel int64) int64 {
	if width <= 0 || height <= 0 {
		return defaultImageTokensPerImage
	}
	if tokensPerMegapixel <= 0 {
		tokensPerMegapixel = defaultImageTokensPerImage
	}
	pixels := int64(width) * int64(height)
	tokens := (pixels*tokensPerMegapixel + 1_000_000 - 1) / 1_000_000
	if tokens < minEstimatedImageTokens {
		return minEstimatedImageTokens
	}
	return tokens
}

func imageRequestPricingForModel(cfg modelConfig) tokenmeter.ImageRequestPricing {
	if !modelSupportsImages(cfg) {
		return tokenmeter.ImageRequestPricingFunc(func(images []tokenmeter.ImageOccurrence) ([]tokenmeter.ImagePrice, error) {
			prices := make([]tokenmeter.ImagePrice, len(images))
			for i, img := range images {
				placeholder := imageoffload.DefaultTextOnlyPlaceholder
				if img.Offloaded {
					placeholder = imageoffload.DefaultPlaceholder
				}
				prices[i] = tokenmeter.ImagePrice{
					VisualTokens: 0,
					Text:         placeholder,
				}
			}
			return prices, nil
		})
	}
	tokensPerMegapixel := resolveImageBudget(cfg).tokensPerMegapixel
	return tokenmeter.ImageRequestPricingFunc(func(images []tokenmeter.ImageOccurrence) ([]tokenmeter.ImagePrice, error) {
		prices := make([]tokenmeter.ImagePrice, len(images))
		for i, img := range images {
			if img.Offloaded {
				prices[i] = tokenmeter.ImagePrice{
					VisualTokens: 0,
					Text:         imageoffload.DefaultPlaceholder,
				}
				continue
			}
			prices[i] = tokenmeter.ImagePrice{
				VisualTokens: estimateImageTokens(img.Width, img.Height, tokensPerMegapixel),
				Text:         "",
			}
		}
		return prices, nil
	})
}
