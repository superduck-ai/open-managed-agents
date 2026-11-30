package harnessworker

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

func TestPrepareSkillInjectionsLifecycleAndPolicies(t *testing.T) {
	var skillRequests atomic.Int32
	var failCatalog atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		skillRequests.Add(1)
		if failCatalog.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		dir := r.URL.Query().Get("directory")
		docs := []codesessions.HarnessSkillDocument{
			{
				Name:        "pdf",
				Description: "Read PDF documents",
				Path:        "/root/.claude/skills/pdf/SKILL.md",
				Document:    "---\nname: pdf\ndescription: Read PDF documents\n---\n",
			},
			{
				Name:        "manual",
				Description: "Manual only",
				Path:        "/root/.claude/skills/manual/SKILL.md",
				Document:    "---\nname: manual\ndescription: Manual only\ndisable-model-invocation: true\n---\n",
			},
			{
				Name:        "model-only",
				Description: "Model only",
				Path:        "/root/.claude/skills/model-only/SKILL.md",
				Document:    "---\nname: model-only\ndescription: Model only\nuser-invocable: false\n---\n",
			},
		}
		if dir != "" {
			for _, doc := range docs {
				if strings.Contains(doc.Path, "/"+dir+"/") {
					doc.Document += "BODY_FOR_" + strings.ToUpper(dir)
					_ = json.NewEncoder(w).Encode(codesessions.HarnessSkillCatalogResponse{Skills: []codesessions.HarnessSkillDocument{doc}})
					return
				}
			}
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(codesessions.HarnessSkillCatalogResponse{Skills: docs})
	}))
	defer server.Close()

	worker := &Worker{apiURL: server.URL, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	claim := db.HarnessTurnClaim{
		Lease:       db.HarnessTurnLease{Ref: db.HarnessTurnRef{UUID: "turn-1"}},
		CodeSession: db.CodeSession{ExternalID: "cse_1"},
	}

	emptySession := db.Session{AgentSnapshot: json.RawMessage(`{"skills":[]}`)}
	injected, err := worker.prepareSkillInjections(t.Context(), emptySession, claim, "tok", nil, nil, nil)
	if err != nil || len(injected) != 0 || skillRequests.Load() != 0 {
		t.Fatalf("empty skill session triggered discovery: %+v, %v, reqs=%d", injected, err, skillRequests.Load())
	}

	session := db.Session{AgentSnapshot: json.RawMessage(`{"skills":[{"type":"custom","skill_id":"skill_pdf"}]}`)}
	userInput := []cloudharness.StepInput{{
		Message: cloudharness.InputMessage{GroupID: "t", Content: cloudharness.UserMessage{Text: "Run /manual and /model-only and /unknown"}},
		DedupID: "evt_1",
	}}

	failCatalog.Store(true)
	incomplete, err := worker.prepareSkillInjections(t.Context(), session, claim, "tok", nil, nil, userInput)
	if err != nil || len(incomplete) != 1 || incomplete[0].Source == nil || !incomplete[0].Source.Incomplete || incomplete[0].Source.Update {
		t.Fatalf("failed discovery did not publish incomplete catalog: %+v, %v", incomplete, err)
	}

	failCatalog.Store(false)
	historyWithIncomplete := []cloudharness.Message{
		cloudharness.UserMessage{Text: incomplete[0].Text, Source: incomplete[0].Source},
	}
	recovered, err := worker.prepareSkillInjections(t.Context(), session, claim, "tok", historyWithIncomplete, nil, userInput)
	if err != nil || len(recovered) != 2 {
		t.Fatalf("expected updated catalog + manual invocation, got %+v, %v", recovered, err)
	}
	catalogMsg, invokeMsg := recovered[0], recovered[1]
	if catalogMsg.Source.Kind != cloudharness.MessageSourceSkillCatalog || !catalogMsg.Source.Update || catalogMsg.Source.Incomplete {
		t.Fatalf("unexpected recovered catalog source: %+v", catalogMsg.Source)
	}
	if !strings.Contains(catalogMsg.Text, "- `pdf`: Read PDF documents") ||
		!strings.Contains(catalogMsg.Text, "- `model-only`: Model only") ||
		strings.Contains(catalogMsg.Text, "manual") {
		t.Fatalf("unexpected catalog entries:\n%s", catalogMsg.Text)
	}
	if invokeMsg.Source.Kind != cloudharness.MessageSourceSkillInvocation || invokeMsg.Source.Name != "manual" ||
		!strings.Contains(invokeMsg.Text, "BODY_FOR_MANUAL") || strings.Contains(invokeMsg.Text, "BODY_FOR_MODEL-ONLY") {
		t.Fatalf("unexpected explicit skill invocation: %+v", invokeMsg)
	}

	historyWithCatalog := []cloudharness.Message{
		cloudharness.UserMessage{Text: catalogMsg.Text, Source: catalogMsg.Source},
	}
	secondTurnInput := []cloudharness.StepInput{{
		Message: cloudharness.InputMessage{GroupID: "t", Content: cloudharness.UserMessage{Text: "Continue without gestures"}},
		DedupID: "evt_2",
	}}
	deduped, err := worker.prepareSkillInjections(t.Context(), session, claim, "tok", historyWithCatalog, nil, secondTurnInput)
	if err != nil || len(deduped) != 0 {
		t.Fatalf("expected catalog dedup on unchanged history, got %+v, %v", deduped, err)
	}

	summaryUpTo := int64(10)
	afterCompaction, err := worker.prepareSkillInjections(t.Context(), session, claim, "tok", []cloudharness.Message{
		cloudharness.UserMessage{Text: "[Compacted conversation summary]\nsummary"},
	}, &summaryUpTo, secondTurnInput)
	if err != nil || len(afterCompaction) != 1 || !afterCompaction[0].Source.Update {
		t.Fatalf("expected replacement catalog after compaction, got %+v, %v", afterCompaction, err)
	}

	subagentClaim := claim
	subagentClaim.Subagent = &db.SessionThread{AgentSnapshot: json.RawMessage(`{"name":"child","skills":[{"type":"custom","skill_id":"skill_pdf"}]}`)}
	subagentWithParentCatalog := []cloudharness.Message{
		cloudharness.UserMessage{
			Text: "parent catalog",
			Source: &cloudharness.UserMessageSource{
				Kind:    cloudharness.MessageSourceSkillCatalog,
				Entries: []cloudharness.SkillCatalogEntry{{Name: "parent-only", Description: "Parent"}},
			},
		},
	}
	subagentInjected, err := worker.prepareSkillInjections(t.Context(), session, subagentClaim, "tok", subagentWithParentCatalog, nil, userInput)
	if err != nil || len(subagentInjected) != 1 || subagentInjected[0].Source.Kind != cloudharness.MessageSourceSkillCatalog || !subagentInjected[0].Source.Update {
		t.Fatalf("expected replacement catalog without user gesture on subagent, got %+v, %v", subagentInjected, err)
	}
}

func TestRunModelStreamForwardsInjectedSkillMessages(t *testing.T) {
	facts := codesessions.HarnessModelFacts{EndedAt: time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)}
	rawFacts, err := json.Marshal(facts)
	if err != nil {
		t.Fatal(err)
	}
	frames := make(chan []codesessions.HarnessModelFrame, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/messages", func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get(sessioncontract.HarnessModelStreamHeader)
		w.Header().Set("Content-Type", "text/event-stream")
		for _, event := range []struct {
			name string
			data string
		}{
			{"message_start", `{"type":"message_start","message":{"id":"msg_skill","type":"message","role":"assistant","content":[],"model":"test","usage":{"input_tokens":5,"output_tokens":0}}}`},
			{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_skill","name":"skill","input":{}}}`},
			{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"name\":\"pdf\"}"}}`},
			{"content_block_stop", `{"type":"content_block_stop","index":0}`},
			{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":6}}`},
			{"message_stop", `{"type":"message_stop"}`},
		} {
			_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event.name, event.data)
		}
		_, _ = fmt.Fprintf(w, "\n%s%s %s\n\n", sessioncontract.HarnessModelFactsComment, key, base64.RawURLEncoding.EncodeToString(rawFacts))
	})
	mux.HandleFunc("/v1/code/sessions/test/worker/events", func(w http.ResponseWriter, r *http.Request) {
		decoder := json.NewDecoder(r.Body)
		var received []codesessions.HarnessModelFrame
		for {
			var frame codesessions.HarnessModelFrame
			if err := decoder.Decode(&frame); err != nil {
				if err != io.EOF {
					t.Error(err)
				}
				break
			}
			received = append(received, frame)
		}
		frames <- received
		w.WriteHeader(http.StatusNoContent)
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	worker := Worker{apiURL: server.URL}
	claim := db.HarnessTurnClaim{
		Lease:       db.HarnessTurnLease{Ref: db.HarnessTurnRef{UUID: "turn"}},
		CodeSession: db.CodeSession{ExternalID: "test", Model: "test"},
	}
	cfg := modelConfig{id: "test", prompt: "Work.", maxOutputTokens: 1024, contextWindow: 100_000}
	user := cloudharness.UserMessage{Text: "Load pdf."}
	injected := []codesessions.HarnessInjectedMessage{{
		ID:   "evt_1:skill-catalog:abcd",
		Text: "<system-reminder>\n<available_skills>\n- `pdf`: Read PDF\n</available_skills>\n</system-reminder>",
		Source: &cloudharness.UserMessageSource{
			Kind:    cloudharness.MessageSourceSkillCatalog,
			Entries: []cloudharness.SkillCatalogEntry{{Name: "pdf", Description: "Read PDF"}},
		},
	}}
	history := []cloudharness.Message{
		user,
		cloudharness.UserMessage{Text: injected[0].Text, Source: injected[0].Source},
	}
	input := cloudharness.StepInput{Message: cloudharness.InputMessage{GroupID: "thread", Content: user}}
	if err := worker.runModelStream(t.Context(), claim, "tok", cfg, nil, history, []cloudharness.StepInput{input}, injected); err != nil {
		t.Fatal(err)
	}
	received := <-frames
	final := received[len(received)-1].Result
	if final == nil || final.Next != codesessions.HarnessModelTool || len(final.Calls) != 1 || final.Calls[0].Name != sessioncontract.HarnessSkillTool {
		t.Fatalf("unexpected final result: %+v", final)
	}
	if !reflect.DeepEqual(final.InjectedMessages, injected) {
		t.Fatalf("injected messages = %+v, want %+v", final.InjectedMessages, injected)
	}
}
