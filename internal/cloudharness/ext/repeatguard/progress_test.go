package repeatguard

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	h "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/persistence"
)

func checkLevel(t *testing.T, history []h.Message, want h.RepeatLevel) []h.Message {
	t.Helper()
	got := detect(history)
	if got == nil {
		if want != 0 {
			t.Fatalf("missing level %d after %d messages", want, len(history))
		}
		return history
	}
	if got.level != want || want == 0 {
		t.Fatalf("got %+v, want %d", got, want)
	}
	msg := notice(*got).Message
	codec := persistence.JSONMessageCodec{}
	raw, err := codec.EncodeMessage(msg)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := codec.DecodeMessage([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if restored.(h.UserMessage).Source.RepeatLevel != want {
		t.Fatal("lost repeat level")
	}
	return append(history, restored)
}

func queries(n int) []h.Message {
	history := []h.Message{user()}
	for i := range n {
		history = appendCall(history, fmt.Sprint(i%10), "{}", "old")
	}
	return history[:len(history):len(history)]
}

func TestProgressResetsOnNewEvidence(t *testing.T) {
	history := queries(19)
	a := h.AssistantMessage{}
	for _, id := range []h.ToolCallID{"9", "new"} {
		a.Blocks = append(a.Blocks, h.ToolCallAssistantBlock(h.ToolCall{ID: id, Name: string(id), Arguments: "{}"}))
	}
	mixed := append(history, a, h.ToolResult{CallID: "9", Text: "old"}, h.ToolResult{CallID: "new", Text: "old"})
	for _, last := range [][]h.Message{
		mixed,
		queries(17),
		appendCall(history, "9", "{}", "new"),
		appendCall(history, "9", "{\"x\":1}", "old"),
		appendCall(append(history, user()), "9", "{}", "old"),
		appendCall(append(history, h.UserMessage{Source: &h.UserMessageSource{Kind: h.MessageSourceCompactionCheckpoint}}), "9", "{}", "old"),
	} {
		checkLevel(t, last, 0)
	}
}

func TestIgnoreUncertainProgress(t *testing.T) {
	history := queries(18)
	var buffer [maxResults]observation
	records := recent(history, buffer[:0])
	budget := 1
	if got := windowLevel(records, 1, 0, false, &budget); got != nil {
		t.Fatal("exceeded budget")
	}
	for _, name := range []string{"TaskOutput", "wait_agent"} {
		history := []h.Message{user()}
		for range 12 {
			history = appendCall(history, name, "{}", "running")
		}
		checkLevel(t, history, 0)
	}
}

func TestProgressAcrossDifferentTools(t *testing.T) {
	history := queries(10)
	for i := range 10 {
		history = appendCall(history, fmt.Sprint(i), "{}", "old")
		history = checkLevel(t, history, map[int]h.RepeatLevel{7: h.RepeatReplan, 9: h.RepeatSummarize}[i])
	}
	for i := range 10 {
		history = appendCall(history, fmt.Sprint(i), "{}", "old")
		checkLevel(t, history, 0)
	}
}

func TestProgressiveReminders(t *testing.T) {
	history := []h.Message{user()}
	for i := 1; i <= 15; i++ {
		history = lookup(history)
		history = checkLevel(t, history, map[int]h.RepeatLevel{3: h.RepeatReuse, 5: h.RepeatReplan, 11: h.RepeatSummarize}[i])
	}
}

func TestLegacyReminderCountsAsReuse(t *testing.T) {
	history := lookup(lookup(lookup([]h.Message{user()})))
	msg := notice(*detect(history)).Message
	msg.Source.RepeatLevel = 0
	history = lookup(append(history, msg))
	checkLevel(t, history, 0)
	checkLevel(t, lookup(history), h.RepeatReplan)
}

func BenchmarkProgress(b *testing.B) {
	for _, n := range []int{10, 18, 20} {
		history := queries(n)
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				detect(history)
			}
		})
	}
}

func TestCrossTurnWindow(t *testing.T) {
	history := queries(15)
	history = append(history, user())
	for i := 5; i < 10; i++ {
		history = appendCall(history, fmt.Sprint(i), "{}", "old")
		history = checkLevel(t, history, map[int]h.RepeatLevel{7: h.RepeatReplan, 9: h.RepeatSummarize}[i])
	}
}

func TestRelapse(t *testing.T) {
	history := checkLevel(t, queries(18), h.RepeatReplan)
	for _, name := range []string{"8", "9"} {
		history = appendCall(history, name, "{}", "old")
	}
	history = checkLevel(t, history, h.RepeatSummarize)
	for gap := 1; gap <= 3; gap++ {
		tail := history[:len(history):len(history)]
		for range gap {
			tail = append(tail, user())
		}
		tail = checkLevel(t, appendCall(tail, "0", "{}", "old"), 0)
		tail = checkLevel(t, appendCall(tail, "1", "{}", "old"), 0)
		want := h.RepeatSummarize
		if gap == 3 {
			want = h.RepeatReplan
		}
		before := tail[:len(tail):len(tail)]
		tail = checkLevel(t, appendCall(tail, "2", "{}", "old"), want)
		if gap <= 2 {
			checkLevel(t, appendCall(tail, "3", "{}", "old"), 0)
			checkLevel(t, appendCall(before, "2", "{}", "changed"), 0)
		}
	}
}

func TestShortRelapseWindow(t *testing.T) {
	history := shortRelapseHistory()
	for _, name := range []string{"0", "1", "0"} {
		history = appendCall(history, name, "{}", "old")
	}
	got := detect(history)
	if got == nil || got.level != h.RepeatSummarize || !slices.Equal(got.tools, []string{"0", "1"}) {
		t.Fatalf("unexpected relapse: %+v", got)
	}
	text := reminder(*got)
	if !strings.HasPrefix(text, "Write your final response now, without any further tool calls.") || !strings.HasSuffix(text, "Text only.") {
		t.Fatal(text)
	}
	got.level = h.RepeatReplan
	text = reminder(*got)
	if !strings.Contains(text, `"0" "1"`) || strings.Contains(text, "{}") || strings.Contains(text, "old") || strings.Contains(text, "Retry unchanged") {
		t.Fatal(text)
	}
}

func TestRelapseRequiresConsecutiveKnownBatches(t *testing.T) {
	history := shortRelapseHistory()
	history = appendCall(history, "0", "{}", "old")
	history = appendCall(history, "1", "{}", "changed")
	for i, name := range []string{"2", "0", "1"} {
		history = appendCall(history, name, "{}", "old")
		history = checkLevel(t, history, map[int]h.RepeatLevel{2: h.RepeatSummarize}[i])
	}
}

func shortRelapseHistory() []h.Message {
	history := queries(3)
	id := history[len(history)-1].(h.ToolResult).CallID
	return append(history, notice(repetition{call: h.ToolCall{ID: id}, level: h.RepeatSummarize}).Message, user())
}
