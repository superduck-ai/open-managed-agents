package cloudharness

import (
	"reflect"
	"testing"
)

func TestInterruptedPrefixRejectsInvalidBlocks(t *testing.T) {
	for _, blocks := range [][]InterruptedBlock{
		{{Index: -1, Type: "text", Text: "bad"}},
		{{Index: 4096, Type: "text", Text: "bad"}},
		{{Index: 2, Type: "text", Text: "first"}, {Index: 2, Type: "text", Text: "different"}},
		{{Index: 2, Type: "reasoning", Text: "private"}, {Index: 2, Type: "text", Text: "private"}},
		{{Type: "tool_call", Text: "tool"}, {Type: "text", Text: " \t "}},
	} {
		if got := ProjectInterruptedPrefix(blocks, "do not use"); !reflect.DeepEqual(got, InterruptedPrefix{}) {
			t.Fatalf("invalid prefix accepted: %+v", got)
		}
	}
}

func TestInterruptedPrefixPreservesVisibilityAndOrder(t *testing.T) {
	first := InterruptedBlock{Index: 9, Type: "text", Text: " first\n"}
	private := InterruptedBlock{Index: 3, Type: "reasoning", Text: "private"}
	blocks := []InterruptedBlock{first, private, private, first, {Index: 7, Type: "tool_call", Text: "ignored"}, {Index: 1, Type: "text", Text: "second "}}
	got := ProjectInterruptedPrefix(blocks, "ignored")
	want := InterruptedPrefix{
		Public:  InterruptedPublic{Texts: []string{" first\n", "second "}, ThinkingIndexes: []int{3}},
		Message: NewInterruptedAssistantMessage([]AssistantBlock{TextAssistantBlock(first.Text), ReasoningAssistantBlock(ReasoningBlock{Text: private.Text}), TextAssistantBlock("second ")}),
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("prefix = %+v", got)
	}
}
