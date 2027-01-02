//go:build integration

package tests

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestBrainCustomToolsWaitAndResume(t *testing.T) {
	for _, scenario := range []struct {
		name      string
		result    string
		isError   bool
		wantCount int
		wantText  string
	}{
		{"success", `"content":[{"type":"text","text":"{\"ok\":true}"}]`, false, 1, `{"ok":true}`},
		{"empty_success", `"content":[]`, false, 0, ""},
		{"error_default", `"is_error":true`, true, 1, "Custom tool execution failed."},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			app := newPayloadIntegrationApp(t, newFakeStore("brain-custom-tool"))
			worker, epoch := newPayloadIntegrationSessionWithAgent(t, app, `{
				"model": "claude-opus-4-6",
				"name": "custom-tools",
				"tools": [{
					"type": "custom",
					"name": "webhook_propose",
					"description": "Propose a webhook automation.",
					"input_schema": {
						"type": "object",
						"properties": {
							"name": {"type": "string"},
							"subjectFrom": {"type": ["string", "null"]}
						},
						"required": ["name"]
					}
				}]
			}`)
			postCodeSessionWorkerEvents(t, app, worker.ExternalID, internalPayloadRequest(epoch,
				`{"type":"control_request","uuid":"custom-1","request_id":"custom-1","request":{"subtype":"can_use_tool","tool_name":"webhook_propose","tool_use_id":"custom-call-1","input":{"name":"deploy-alert","subjectFrom":null}}}`))
			calls := listSessionEvents(t, app, worker.SessionExternalID, "types[]=agent.custom_tool_use", defaultTestKey)
			if len(calls.Data) != 1 {
				t.Fatalf("custom tool calls = %s", calls.Data)
			}
			call := sessionEventObjectByType(t, calls, "agent.custom_tool_use")
			if call["name"] != "webhook_propose" {
				t.Fatalf("custom tool name = %#v", call["name"])
			}
			if _, ok := call["evaluated_permission"]; ok {
				t.Fatalf("agent.custom_tool_use must not include evaluated_permission: %#v", call)
			}
			if _, ok := call["evaluation"]; ok {
				t.Fatalf("agent.custom_tool_use must not include evaluation: %#v", call)
			}
			callID := call["id"].(string)

			statuses := listSessionEvents(t, app, worker.SessionExternalID, "types[]=session.status_idle", defaultTestKey)
			status := sessionEventObjectByType(t, statuses, "session.status_idle")
			stop := status["stop_reason"].(map[string]any)
			if stop["type"] != "requires_action" || stringArrayField(stop, "event_ids")[0] != callID {
				t.Fatalf("custom tool did not wait for result: %v", status)
			}

			badResp := doSessionRequest(t, app, http.MethodPost, "/v1/sessions/"+worker.SessionExternalID+"/events?beta=true",
				strings.NewReader(`{"events":[{"type":"user.custom_tool_result","custom_tool_use_id":`+quoteJSON(callID)+`,"content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgo="}}]}]}`),
				defaultTestKey, true)
			defer badResp.Body.Close()
			if badResp.StatusCode != http.StatusBadRequest {
				t.Fatalf("non-text custom_tool_result status = %d body = %s", badResp.StatusCode, readAll(t, badResp.Body))
			}

			sent := sendSessionEvents(t, app, worker.SessionExternalID,
				`{"events":[{"type":"user.custom_tool_result","custom_tool_use_id":`+quoteJSON(callID)+`,`+scenario.result+`}]}`,
				defaultTestKey)
			if len(sent.Data) != 1 {
				t.Fatal("custom tool result not accepted")
			}
			_, payload := latestCodeSessionControlResponse(t, app, worker.ExternalID)
			var response struct {
				Response struct {
					RequestID string `json:"request_id"`
					Response  struct {
						Behavior       string `json:"behavior"`
						ExternalResult *struct {
							IsError bool `json:"isError"`
							Content []struct {
								Type string `json:"type"`
								Text string `json:"text"`
							} `json:"content"`
						} `json:"externalResult"`
					} `json:"response"`
				} `json:"response"`
			}
			if err := json.Unmarshal(payload, &response); err != nil {
				t.Fatal(err)
			}
			decision := response.Response.Response
			if response.Response.RequestID != "custom-1" || decision.Behavior != "allow" || decision.ExternalResult == nil {
				t.Fatalf("unexpected custom tool response = %s", payload)
			}
			if decision.ExternalResult.IsError != scenario.isError || len(decision.ExternalResult.Content) != scenario.wantCount {
				t.Fatalf("externalResult = %+v want isError=%t count=%d", decision.ExternalResult, scenario.isError, scenario.wantCount)
			}
			if scenario.wantCount > 0 && decision.ExternalResult.Content[0].Text != scenario.wantText {
				t.Fatalf("externalResult text = %q want %q", decision.ExternalResult.Content[0].Text, scenario.wantText)
			}
		})
	}
}
