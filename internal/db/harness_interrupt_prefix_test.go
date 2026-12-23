package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	maevents "github.com/superduck-ai/open-managed-agents/internal/managedagentsevents"
)

type interruptEventLookup struct {
	SessionEventMapper
	events map[string]sessionEventRow
}

func (m interruptEventLookup) FindByExternalID(_ context.Context, _, _, id string) (sessionEventRow, error) {
	row, found := m.events[id]
	if !found {
		return sessionEventRow{}, sql.ErrNoRows
	}
	return row, nil
}

func TestInterruptedRequestRequiresOpenStart(t *testing.T) {
	row := harnessTurnRow{State: "running", UUID: "turn", WorkerEpoch: 4}
	code := CodeSession{UUID: "code", ExternalID: "cse"}
	start := maevents.HarnessModelRequestID("cse", "turn", 4)
	lookup := interruptEventLookup{events: map[string]sessionEventRow{}}
	for _, state := range []string{"missing", "ended", "open"} {
		switch state {
		case "ended":
			lookup.events[start] = sessionEventRow{Payload: []byte(`{"model":"model"}`)}
			lookup.events[start+"_end"] = sessionEventRow{}
		case "open":
			delete(lookup.events, start+"_end")
		}
		got, err := openInterruptedRequest(t.Context(), lookup, Session{}, code, row)
		if err != nil || (got.startID == start) != (state == "open") {
			t.Fatalf("%s request = %+v, %v", state, got, err)
		}
	}
}

func TestInterruptedPrefixRequiresOwner(t *testing.T) {
	row := harnessTurnRow{State: "running", UUID: "turn", ThreadUUID: "thread", WorkerEpoch: 1}
	for _, preview := range []HarnessInterruptedPreview{
		{Text: "unbound"},
		{TurnUUID: "turn", ThreadUUID: "other", WorkerEpoch: 1, Text: "wrong thread"},
		{TurnUUID: "turn", ThreadUUID: "thread", Text: "no epoch"},
	} {
		if got := matchedInterruptedPrefix(&preview, row); got.Message.Interrupted {
			t.Fatalf("unexpected prefix: %+v", got)
		}
	}
}

func TestInterruptedPublicEventsMatchModelPrefix(t *testing.T) {
	prefix := harness.ProjectInterruptedPrefix([]HarnessInterruptedBlock{
		{Index: 2, Type: "reasoning", Text: "private"},
		{Index: 8, Type: "text", Text: "one "},
		{Index: 1, Type: "text", Text: "two"},
	}, "")
	request := interruptedRequest{startID: "start", model: "model"}
	blockID := maevents.StableAssistantEventID("code", "start", 2, "agent.thinking")
	thinking := maevents.StablePublicEventID("code", "start:thinking:"+blockID)
	message := maevents.StablePublicEventID("code", "start:message")
	for _, published := range []bool{false, true} {
		lookup := interruptEventLookup{events: map[string]sessionEventRow{}}
		count := 3
		if published {
			lookup.events[thinking] = sessionEventRow{}
			count--
		}
		events, err := request.events(t.Context(), lookup, Session{}, "code", "owner", false, prefix.Public, time.Now())
		if err != nil || len(events) != count {
			t.Fatalf("events: %+v %v", events, err)
		}
		for _, event := range events {
			if event.ThreadExternalID == nil || *event.ThreadExternalID != "owner" || strings.Contains(string(event.Payload), "private") {
				t.Fatalf("invalid event: %+v", event)
			}
		}
		if !published && events[0].ExternalID != thinking {
			t.Fatal("lost thinking identity")
		}
		var msg struct {
			Content []harnessThreadText `json:"content"`
		}
		if err := json.Unmarshal(events[count-2].Payload, &msg); err != nil || events[count-2].ExternalID != message || len(msg.Content) != 2 || msg.Content[0].Text+"\n"+msg.Content[1].Text != prefix.Message.TextContent("\n") {
			t.Fatalf("message: %+v", msg)
		}
		var end struct {
			EventIDs []string `json:"event_ids"`
		}
		if err := json.Unmarshal(events[count-1].Payload, &end); err != nil || !slices.Equal(end.EventIDs, []string{thinking, message}) {
			t.Fatalf("end: %+v", end)
		}
	}
}
