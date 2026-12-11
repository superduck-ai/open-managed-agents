package fantasy

import (
	"maps"
	"slices"

	fantasysdk "charm.land/fantasy"
	"charm.land/fantasy/providers/anthropic"
	"charm.land/fantasy/providers/openai"
	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
)

type reasoningEntry struct {
	content fantasysdk.ReasoningContent
	ended   bool
}

type reasoningBlocks struct {
	active  map[string]*reasoningEntry
	ordered []*reasoningEntry
}

func (r *reasoningBlocks) start(id, delta string, metadata fantasysdk.ProviderMetadata) fantasysdk.ReasoningContent {
	if r.active == nil {
		r.active = make(map[string]*reasoningEntry)
	}
	entry := &reasoningEntry{content: fantasysdk.ReasoningContent{Text: delta}}
	mergeReasoningMetadata(&entry.content, metadata, true)
	r.active[id] = entry
	r.ordered = append(r.ordered, entry)
	return entry.content
}

func (r *reasoningBlocks) delta(id, text string, metadata fantasysdk.ProviderMetadata) {
	entry, ok := r.active[id]
	if !ok {
		return
	}
	entry.content.Text += text
	mergeReasoningMetadata(&entry.content, metadata, false)
}

func (r *reasoningBlocks) end(id string, metadata fantasysdk.ProviderMetadata) (fantasysdk.ReasoningContent, bool) {
	entry, ok := r.active[id]
	if !ok {
		return fantasysdk.ReasoningContent{}, false
	}
	delete(r.active, id)
	mergeReasoningMetadata(&entry.content, metadata, true)
	entry.ended = true
	return entry.content, true
}

func (r *reasoningBlocks) blocks() []harness.ReasoningBlock {
	if len(r.ordered) == 0 {
		return nil
	}
	result := make([]harness.ReasoningBlock, 0, len(r.ordered))
	for _, entry := range r.ordered {
		if !entry.ended {
			continue
		}
		result = append(result, reasoningBlockFromContent(entry.content))
	}
	if len(result) == 0 {
		return nil
	}
	return result
}

func mergeReasoningMetadata(target *fantasysdk.ReasoningContent, incoming fantasysdk.ProviderMetadata, replace bool) {
	if len(incoming) == 0 {
		return
	}
	if target.ProviderMetadata == nil {
		target.ProviderMetadata = make(fantasysdk.ProviderMetadata, len(incoming))
	}
	for provider, raw := range incoming {
		switch meta := raw.(type) {
		case *anthropic.ReasoningOptionMetadata:
			if meta == nil {
				continue
			}
			target.ProviderMetadata[provider] = mergeAnthropicReasoningMetadata(target.ProviderMetadata[provider], meta, replace)
		case *openai.ResponsesReasoningMetadata:
			if meta == nil {
				continue
			}
			target.ProviderMetadata[provider] = cloneResponsesReasoningMetadata(meta)
		default:
			target.ProviderMetadata[provider] = raw
		}
	}
}

func mergeAnthropicReasoningMetadata(existing fantasysdk.ProviderOptionsData, incoming *anthropic.ReasoningOptionMetadata, replace bool) *anthropic.ReasoningOptionMetadata {
	prev, _ := existing.(*anthropic.ReasoningOptionMetadata)
	out := &anthropic.ReasoningOptionMetadata{}
	if prev != nil {
		*out = *prev
	}
	if incoming.Signature != "" {
		if replace || out.Signature == "" {
			out.Signature = incoming.Signature
		} else {
			out.Signature += incoming.Signature
		}
	}
	if incoming.RedactedData != "" {
		out.RedactedData = incoming.RedactedData
	}
	return out
}

func cloneResponsesReasoningMetadata(meta *openai.ResponsesReasoningMetadata) *openai.ResponsesReasoningMetadata {
	out := &openai.ResponsesReasoningMetadata{
		ItemID:  meta.ItemID,
		Summary: slices.Clone(meta.Summary),
	}
	if meta.EncryptedContent != nil {
		value := *meta.EncryptedContent
		out.EncryptedContent = &value
	}
	return out
}

func reasoningBlockFromContent(content fantasysdk.ReasoningContent) harness.ReasoningBlock {
	block := harness.ReasoningBlock{Text: content.Text}
	if meta, ok := content.ProviderMetadata[anthropic.Name].(*anthropic.ReasoningOptionMetadata); ok && meta != nil {
		block.Signature = meta.Signature
		block.RedactedData = meta.RedactedData
	}
	if meta, ok := content.ProviderMetadata[openai.Name].(*openai.ResponsesReasoningMetadata); ok && meta != nil {
		data := &harness.ReasoningResponsesData{
			ItemID:  meta.ItemID,
			Summary: slices.Clone(meta.Summary),
		}
		if meta.EncryptedContent != nil {
			value := *meta.EncryptedContent
			data.EncryptedContent = &value
		}
		block.ResponsesData = data
	}
	return block
}

func fantasyReasoningPart(block harness.ReasoningBlock) fantasysdk.ReasoningPart {
	var options fantasysdk.ProviderOptions
	if block.Signature != "" || block.RedactedData != "" {
		options = make(fantasysdk.ProviderOptions)
		options[anthropic.Name] = &anthropic.ReasoningOptionMetadata{
			Signature:    block.Signature,
			RedactedData: block.RedactedData,
		}
	}
	if block.ResponsesData != nil {
		if options == nil {
			options = make(fantasysdk.ProviderOptions)
		}
		data := &openai.ResponsesReasoningMetadata{
			ItemID:  block.ResponsesData.ItemID,
			Summary: slices.Clone(block.ResponsesData.Summary),
		}
		if block.ResponsesData.EncryptedContent != nil {
			value := *block.ResponsesData.EncryptedContent
			data.EncryptedContent = &value
		}
		options[openai.Name] = data
	}
	return fantasysdk.ReasoningPart{
		Text:            block.Text,
		ProviderOptions: options,
	}
}

func cloneHeaders(headers map[string]string) map[string]string {
	if len(headers) == 0 {
		return nil
	}
	return maps.Clone(headers)
}
