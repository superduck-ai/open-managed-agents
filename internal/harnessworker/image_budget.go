package harnessworker

import (
	"slices"
	"strings"

	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/compaction"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/compaction/imageoffload"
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
		size := int64(len(value.Text) + 64)
		for _, r := range value.Reasoning {
			size += int64(len(r.Text) + len(r.Signature) + len(r.RedactedData) + 64)
		}
		for _, call := range value.Calls {
			size += int64(len(call.ID) + len(call.Name) + len(call.Arguments) + 64)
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
	if tokensPerMegapixel <= 0 {
		tokensPerMegapixel = defaultImageTokensPerImage
	}
	if width <= 0 || height <= 0 {
		return tokensPerMegapixel
	}
	pixels := int64(width) * int64(height)
	tokens := (pixels*tokensPerMegapixel + 1_000_000 - 1) / 1_000_000
	if tokens < minEstimatedImageTokens {
		return minEstimatedImageTokens
	}
	return tokens
}

type workerTokenMeter struct {
	tokensPerMegapixel int64
}

func newWorkerTokenMeter() workerTokenMeter {
	return workerTokenMeter{tokensPerMegapixel: defaultImageTokensPerImage}
}

func (m workerTokenMeter) MeasureHistory(prompt cloudharness.AssembledPrompt, history []cloudharness.Message) compaction.HistoryMeasurement {
	msgTokens := make([]int64, len(history))
	total := cloudharness.EstimatePromptTokens(prompt.System, nil, prompt.RuntimeReminder)
	for i, msg := range history {
		tokens := m.EstimateMessage(msg)
		msgTokens[i] = tokens
		total += tokens
	}
	return compaction.HistoryMeasurement{
		TotalTokens:   total,
		MessageTokens: msgTokens,
	}
}

func (m workerTokenMeter) EstimateMessage(msg cloudharness.Message) int64 {
	tokens := cloudharness.EstimateMessageTokens(msg)
	placeholderTokens := int64((len(imageoffload.DefaultPlaceholder) + 3) / 4)
	switch value := msg.(type) {
	case cloudharness.UserMessage:
		for _, block := range value.Blocks {
			if block.Type != "image" {
				continue
			}
			if block.Offloaded {
				tokens += placeholderTokens
			} else {
				tokens += estimateImageTokens(block.Width, block.Height, m.tokensPerMegapixel)
			}
		}
	case cloudharness.ToolResult:
		if value.Failed {
			return tokens
		}
		for _, item := range value.Media {
			if item.Offloaded {
				tokens += placeholderTokens
			} else {
				tokens += estimateImageTokens(item.Width, item.Height, m.tokensPerMegapixel)
			}
		}
	}
	return tokens
}
