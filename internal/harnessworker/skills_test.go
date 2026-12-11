package harnessworker

import (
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

	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/skill"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/skill/toolskill"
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
	pipeline, err := worker.stepPipeline()
	if err != nil {
		t.Fatal(err)
	}
	claim := db.HarnessTurnClaim{
		Lease:       db.HarnessTurnLease{Ref: db.HarnessTurnRef{UUID: "turn-1"}},
		CodeSession: db.CodeSession{ExternalID: "cse_1"},
	}

	runSkillPreStep := func(
		session db.Session,
		c db.HarnessTurnClaim,
		history []cloudharness.Message,
		summaryUpTo *int64,
		inputs []cloudharness.StepInput,
	) ([]cloudharness.InjectedMessage, error) {
		scopeCtx := withStepScope(t.Context(), stepScope{
			session:     session,
			claim:       c,
			token:       "tok",
			model:       modelConfig{id: "test", prompt: "Base."},
			summaryUpTo: summaryUpTo,
		})
		prompt, err := pipeline.AssemblePrompt(scopeCtx, cloudharness.PromptAssembleInput{ThreadID: "t", ModelID: "test"})
		if err != nil {
			return nil, err
		}
		decision, err := pipeline.RunPreStep(scopeCtx, cloudharness.PreStepRequest{
			ThreadID: "t",
			Inputs:   inputs,
			History:  history,
			Prompt:   prompt,
		})
		if err != nil {
			return nil, err
		}
		var out []cloudharness.InjectedMessage
		for _, item := range decision.InjectedMessages {
			if item.Message.Source != nil && (item.Message.Source.Kind == cloudharness.MessageSourceSkillCatalog || item.Message.Source.Kind == cloudharness.MessageSourceSkillInvocation) {
				out = append(out, item)
			}
		}
		return out, nil
	}

	emptySession := db.Session{AgentSnapshot: json.RawMessage(`{"skills":[]}`)}
	injected, err := runSkillPreStep(emptySession, claim, nil, nil, nil)
	if err != nil || len(injected) != 0 || skillRequests.Load() != 0 {
		t.Fatalf("empty skill session triggered discovery: %+v, %v, reqs=%d", injected, err, skillRequests.Load())
	}

	session := db.Session{AgentSnapshot: json.RawMessage(`{"skills":[{"type":"custom","skill_id":"skill_pdf"}]}`)}
	userInput := []cloudharness.StepInput{{
		Message: cloudharness.InputMessage{GroupID: "t", Content: cloudharness.UserMessage{Text: "Run /manual and /model-only and /unknown"}},
		DedupID: "evt_1",
	}}

	failCatalog.Store(true)
	incomplete, err := runSkillPreStep(session, claim, nil, nil, userInput)
	if err != nil || len(incomplete) != 1 || incomplete[0].Message.Source == nil || !incomplete[0].Message.Source.Incomplete || incomplete[0].Message.Source.Update || incomplete[0].Message.Source.Form != toolskill.CatalogForm {
		t.Fatalf("failed discovery did not publish incomplete catalog: %+v, %v", incomplete, err)
	}

	failCatalog.Store(false)
	beforeRecoveryReqs := skillRequests.Load()
	historyWithIncomplete := []cloudharness.Message{incomplete[0].Message}
	recovered, err := runSkillPreStep(session, claim, historyWithIncomplete, nil, userInput)
	if err != nil || len(recovered) != 2 {
		t.Fatalf("expected updated catalog + manual invocation, got %+v, %v", recovered, err)
	}
	if reqDelta := skillRequests.Load() - beforeRecoveryReqs; reqDelta != 2 {
		t.Fatalf("expected 2 skill HTTP requests (1 catalog + 1 user-invocable gesture body), got %d", reqDelta)
	}
	catalogMsg, invokeMsg := recovered[0].Message, recovered[1].Message
	if catalogMsg.Source.Kind != cloudharness.MessageSourceSkillCatalog || catalogMsg.Source.Form != toolskill.CatalogForm || !catalogMsg.Source.Update || catalogMsg.Source.Incomplete {
		t.Fatalf("unexpected recovered catalog source: %+v", catalogMsg.Source)
	}
	if !strings.Contains(catalogMsg.Text, "- `pdf`: Read PDF documents") ||
		!strings.Contains(catalogMsg.Text, "- `model-only`: Model only") ||
		strings.Contains(catalogMsg.Text, "manual") {
		t.Fatalf("unexpected catalog entries:\n%s", catalogMsg.Text)
	}
	if invokeMsg.Source.Kind != cloudharness.MessageSourceSkillInvocation || invokeMsg.Source.Form != skill.InvocationForm || invokeMsg.Source.Name != "manual" ||
		!strings.Contains(invokeMsg.Text, "BODY_FOR_MANUAL") || strings.Contains(invokeMsg.Text, "BODY_FOR_MODEL-ONLY") {
		t.Fatalf("unexpected explicit skill invocation: %+v", invokeMsg)
	}

	historyWithCatalog := []cloudharness.Message{catalogMsg}
	multimodalInput := []cloudharness.StepInput{{
		Message: cloudharness.InputMessage{
			GroupID: "t",
			Content: cloudharness.UserMessage{
				Blocks: []cloudharness.UserContentBlock{
					{Type: "image", MediaType: "image/png"},
					{Type: "text", Text: "Please run /manual"},
				},
			},
		},
		DedupID: "evt_mm",
	}}
	beforeMMReqs := skillRequests.Load()
	mmInjected, err := runSkillPreStep(session, claim, historyWithCatalog, nil, multimodalInput)
	if err != nil || len(mmInjected) != 1 || mmInjected[0].Message.Source.Kind != cloudharness.MessageSourceSkillInvocation || mmInjected[0].Message.Source.Name != "manual" {
		t.Fatalf("expected multimodal gesture invocation, got %+v, %v", mmInjected, err)
	}
	if reqDelta := skillRequests.Load() - beforeMMReqs; reqDelta != 1 {
		t.Fatalf("expected 1 skill HTTP request (0 cached catalog + 1 body), got %d", reqDelta)
	}

	secondTurnInput := []cloudharness.StepInput{{
		Message: cloudharness.InputMessage{GroupID: "t", Content: cloudharness.UserMessage{Text: "Continue without gestures"}},
		DedupID: "evt_2",
	}}
	beforeDedupReqs := skillRequests.Load()
	deduped, err := runSkillPreStep(session, claim, historyWithCatalog, nil, secondTurnInput)
	if err != nil || len(deduped) != 0 || skillRequests.Load() != beforeDedupReqs {
		t.Fatalf("expected catalog dedup and cache hit on unchanged history, got %+v, %v, reqDelta=%d", deduped, err, skillRequests.Load()-beforeDedupReqs)
	}

	summaryUpTo := int64(10)
	beforeCompactReqs := skillRequests.Load()
	afterCompaction, err := runSkillPreStep(session, claim, []cloudharness.Message{
		cloudharness.UserMessage{Text: "[Compacted conversation summary]\nsummary"},
	}, &summaryUpTo, secondTurnInput)
	if err != nil || len(afterCompaction) != 1 || !afterCompaction[0].Message.Source.Update || skillRequests.Load() != beforeCompactReqs {
		t.Fatalf("expected replacement catalog from cache after compaction, got %+v, %v, reqDelta=%d", afterCompaction, err, skillRequests.Load()-beforeCompactReqs)
	}

	subagentClaim := claim
	subagentClaim.Subagent = &db.SessionThread{
		ExternalID:    "thr_child",
		AgentSnapshot: json.RawMessage(`{"name":"child","skills":[{"type":"custom","skill_id":"skill_pdf"}]}`),
	}
	subagentWithParentCatalog := []cloudharness.Message{
		cloudharness.UserMessage{
			Text: "parent catalog",
			Source: &cloudharness.UserMessageSource{
				Kind:    cloudharness.MessageSourceSkillCatalog,
				Entries: []cloudharness.SkillCatalogEntry{{Name: "parent-only", Description: "Parent"}},
			},
		},
	}
	beforeSubagentReqs := skillRequests.Load()
	subagentInjected, err := runSkillPreStep(session, subagentClaim, subagentWithParentCatalog, nil, userInput)
	if err != nil || len(subagentInjected) != 1 || subagentInjected[0].Message.Source.Kind != cloudharness.MessageSourceSkillCatalog || !subagentInjected[0].Message.Source.Update {
		t.Fatalf("expected replacement catalog without user gesture on subagent, got %+v, %v", subagentInjected, err)
	}
	if reqDelta := skillRequests.Load() - beforeSubagentReqs; reqDelta != 1 {
		t.Fatalf("expected isolated subagent catalog fetch (1 req), got %d", reqDelta)
	}
	beforeSubagentRepeatReqs := skillRequests.Load()
	subagentRepeat, err := runSkillPreStep(session, subagentClaim, []cloudharness.Message{subagentInjected[0].Message}, nil, secondTurnInput)
	if err != nil || len(subagentRepeat) != 0 || skillRequests.Load() != beforeSubagentRepeatReqs {
		t.Fatalf("expected subagent catalog cache hit on repeat step, got %+v, %v, reqDelta=%d", subagentRepeat, err, skillRequests.Load()-beforeSubagentRepeatReqs)
	}
}

func TestRunModelStreamForwardsInjectedSkillMessages(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/messages", func(w http.ResponseWriter, _ *http.Request) {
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
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	worker, starter := newDirectTestWorker(server.URL)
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
			Form:    toolskill.CatalogForm,
			Entries: []cloudharness.SkillCatalogEntry{{Name: "pdf", Description: "Read PDF"}},
		},
	}}
	history := []cloudharness.Message{
		user,
		cloudharness.UserMessage{Text: injected[0].Text, Source: injected[0].Source},
	}
	input := cloudharness.StepInput{Message: cloudharness.InputMessage{GroupID: "thread", Content: user}}
	if err := worker.runModelStream(t.Context(), claim, cfg, nil, history, []cloudharness.StepInput{input}, injected); err != nil {
		t.Fatal(err)
	}
	received := starter.latestFrames()
	final := received[len(received)-1].Result
	if final == nil || final.Next != codesessions.HarnessModelTool || len(final.Calls) != 1 || final.Calls[0].Name != sessioncontract.HarnessSkillTool {
		t.Fatalf("unexpected final result: %+v", final)
	}
	if !reflect.DeepEqual(final.InjectedMessages, injected) {
		t.Fatalf("injected messages = %+v, want %+v", final.InjectedMessages, injected)
	}
}
