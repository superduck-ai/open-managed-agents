package repeatguard

import (
	"fmt"
	"strings"
	"testing"

	h "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/compaction/pruner"
)

func user() h.UserMessage { return h.NewUserMessage("continue", nil) }

func appendCall(history []h.Message, name, args, text string) []h.Message {
	id := h.ToolCallID(fmt.Sprint(len(history)))
	block := h.ToolCallAssistantBlock(h.ToolCall{ID: id, Name: name, Arguments: args})
	return append(history, h.AssistantMessage{Blocks: []h.AssistantBlock{block}}, h.ToolResult{CallID: id, Text: text})
}

func lookup(history []h.Message) []h.Message {
	return appendCall(history, "lookup", `{"id":1,"n":2}`, "unchanged")
}

func TestIgnoreUnreliableOrStaleEvidence(t *testing.T) {
	twice := lookup(lookup([]h.Message{user()}))
	checkpoint := h.UserMessage{Source: &h.UserMessageSource{Kind: h.MessageSourceCompactionCheckpoint}}
	for _, tc := range []struct {
		name    string
		history []h.Message
	}{
		{"no result", twice[:2]},
		{"fresh user", append(lookup(twice), user())},
		{"unrelated last call", appendCall(lookup(twice), "other", "{}", "x")},
		{"different result", appendCall(twice, "lookup", `{"id":1,"n":2}`, "new")},
		{"different input", appendCall(twice, "lookup", `{"id":2,"n":2}`, "unchanged")},
		{"orphan", append(twice, h.ToolResult{CallID: "missing", Text: "unchanged"})},
		{"checkpoint", lookup(append(twice, checkpoint))},
		{"outside turns", lookup(append(twice, user(), user(), user(), user(), user()))},
		{"two turns", lookup(append(twice, user()))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := detect(tc.history); got != nil {
				t.Fatalf("unexpected %+v", got)
			}
		})
	}
}

func TestSkippedOutput(t *testing.T) {
	for _, tc := range []struct{ name, tool, value string }{
		{"pruned", "read", "head" + pruner.Marker + "tail"},
		{"media", "read", "image"},
		{"too large", "read", strings.Repeat("a", 65537)},
		{"poll", "TaskOutput", "running"},
		{"empty", "read", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			history := []h.Message{user()}
			for range 3 {
				history = appendCall(history, tc.tool, "{}", tc.value)
				if tc.name == "media" {
					result := history[len(history)-1].(h.ToolResult)
					result.Media = []h.ToolMedia{{Offloaded: true}}
					history[len(history)-1] = result
				}
			}
			if detect(history) != nil {
				t.Fatal("unsafe match")
			}
		})
	}
}

func TestRepeatedCalls(t *testing.T) {
	history := []h.Message{user()}
	for i := range 13 {
		history = lookup(history)
		want := map[int]h.RepeatLevel{3: h.RepeatReuse, 5: h.RepeatReplan}[i+1]
		history = checkLevel(t, history, want)
		history = append(history, user())
	}
}

func TestSameTurnAndCanonicalArguments(t *testing.T) {
	history := lookup([]h.Message{user()})
	history = appendCall(history, "other", "{}", "x")
	history = appendCall(history, "lookup", `{ "n": 2, "id":1 }`, "unchanged")
	history = append(history, h.UserMessage{Source: &h.UserMessageSource{Kind: h.MessageSourceTimeContext}})
	history = lookup(history)
	if got := detect(history); got == nil || got.turns != 1 {
		t.Fatalf("got %+v", got)
	}
}

func TestBatchEvidence(t *testing.T) {
	history := lookup([]h.Message{user()})
	a := h.AssistantMessage{}
	for _, id := range []h.ToolCallID{"a", "b"} {
		a.Blocks = append(a.Blocks, h.ToolCallAssistantBlock(h.ToolCall{ID: id, Name: "lookup", Arguments: `{"id":1,"n":2}`}))
	}
	history = append(history, a, h.ToolResult{CallID: "b", Text: "unchanged"}, h.ToolResult{CallID: "a", Text: "unchanged"})
	if detect(history) != nil {
		t.Fatal("one parallel batch counted twice")
	}
	if detect(lookup(history[:len(history)-1])) != nil {
		t.Fatal("counted incomplete batch")
	}
	if detect(lookup(history)) == nil {
		t.Fatal("missing third batch")
	}
}

func TestFailedAndSuccessfulResultsDiffer(t *testing.T) {
	history := lookup(lookup(lookup([]h.Message{user()})))
	result := history[6].(h.ToolResult)
	result.Failed = true
	history[6] = result
	if detect(history) != nil {
		t.Fatal("mixed failure and success")
	}
}

func TestRetainedSuffixAndInjection(t *testing.T) {
	plan, err := h.NewExtensionBuilder().Use(New()).Build()
	if err != nil {
		t.Fatal(err)
	}
	checkpoint := h.UserMessage{Source: &h.UserMessageSource{Kind: h.MessageSourceCompactionCheckpoint}}
	history := lookup(lookup(lookup([]h.Message{checkpoint, user()})))
	req := h.PreStepRequest{History: history, Inputs: []h.StepInput{{Message: h.InputMessage{Content: history[len(history)-1].(h.ToolResult)}, DedupID: "stable"}}}
	for range 2 {
		d, err := plan.RunPreStep(t.Context(), req)
		if err != nil || d.Reject || len(d.InjectedMessages) != 1 {
			t.Fatalf("decision %+v, err %v", d, err)
		}
		msg := d.InjectedMessages[0]
		if msg.ID != "repeat-guard:stable" || msg.Message.IsTurnPrompt() || strings.Contains(msg.Message.Text, "unchanged") || strings.Contains(msg.Message.Text, `"id"`) {
			t.Fatal(msg)
		}
	}
}

func TestSparseLoopAfterNotice(t *testing.T) {
	history := lookup([]h.Message{user()})
	for range 2 {
		history = lookup(append(history, user(), user()))
	}
	got := detect(history)
	if got == nil {
		t.Fatal("expected notice")
	}
	history = append(history, notice(*got).Message, user(), user())
	if detect(lookup(history)) != nil {
		t.Fatal("repeated notice")
	}
}

func BenchmarkDetect(b *testing.B) {
	twice := lookup(lookup([]h.Message{user()}))
	long := []h.Message{user()}
	for i := range 256 {
		long = appendCall(long, "read", fmt.Sprintf(`{"i":%d}`, i), "output")
	}
	for _, v := range []struct {
		name    string
		history []h.Message
	}{
		{"fresh", []h.Message{user()}},
		{"below", twice},
		{"match", lookup(twice)},
		{"reordered", appendCall(twice, "lookup", `{"n":2,"id":1}`, "unchanged")},
		{"bounded", long},
	} {
		b.Run(v.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				detect(v.history)
			}
		})
	}
}

func TestDetectIgnoresWallTimeFooter(t *testing.T) {
	history := []h.Message{h.NewUserMessage("poll", nil)}
	history = appendCall(history, "Bash", `{"command":"python run.py"}`, "still waiting\n[wall_time: 35.1s]")
	history = appendCall(history, "Bash", `{"command":"python run.py"}`, "still waiting\n[wall_time: 35.4s]")
	history = appendCall(history, "Bash", `{"command":"python run.py"}`, "still waiting\n[wall_time: 35.2s]")
	match := detect(history)
	if match == nil || match.level != h.RepeatReuse {
		t.Fatalf("expected RepeatReuse ignoring wall_time footer, got %+v", match)
	}
	if stripWallTimeFooter("[wall_time: 30.0s]") != "" {
		t.Fatal("expected standalone wall_time footer stripped to empty")
	}
	if stripWallTimeFooter("ok\n[wall_time: 1.0s]\nmore") != "ok\n[wall_time: 1.0s]\nmore" {
		t.Fatal("expected non-trailing wall_time text preserved")
	}
}
