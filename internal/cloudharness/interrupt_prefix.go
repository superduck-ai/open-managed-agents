package cloudharness

import "strings"

type InterruptedBlock struct {
	Index int    `json:"index"`
	Type  string `json:"type"`
	Text  string `json:"text,omitempty"`
}

type InterruptedPrefix struct {
	Message AssistantMessage
	Public  InterruptedPublic
}

type InterruptedPublic struct {
	Texts           []string
	ThinkingIndexes []int
}

func ProjectInterruptedPrefix(blocks []InterruptedBlock, legacyText string) InterruptedPrefix {
	if len(blocks) == 0 {
		blocks = []InterruptedBlock{{Type: AssistantBlockTypeText, Text: legacyText}}
	}
	var prefix InterruptedPrefix
	seen := make(map[int]InterruptedBlock)
	for _, block := range blocks {
		if block.Type != AssistantBlockTypeText && block.Type != AssistantBlockTypeReasoning || strings.TrimSpace(block.Text) == "" {
			continue
		}
		if block.Index < 0 || block.Index >= 4096 {
			return InterruptedPrefix{}
		}
		if previous, ok := seen[block.Index]; ok {
			if previous != block {
				return InterruptedPrefix{}
			}
			continue
		}
		seen[block.Index] = block
		if block.Type == AssistantBlockTypeReasoning {
			prefix.Public.ThinkingIndexes = append(prefix.Public.ThinkingIndexes, block.Index)
			prefix.Message.Blocks = append(prefix.Message.Blocks, ReasoningAssistantBlock(ReasoningBlock{Text: block.Text}))
		} else {
			prefix.Public.Texts = append(prefix.Public.Texts, block.Text)
			prefix.Message.Blocks = append(prefix.Message.Blocks, TextAssistantBlock(block.Text))
		}
	}
	prefix.Message.Interrupted = len(prefix.Message.Blocks) > 0
	return prefix
}
