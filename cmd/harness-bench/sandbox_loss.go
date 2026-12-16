package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptrace"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

var sandboxCases = []string{"sandbox-write-crash", "sandbox-bash-crash", "sandbox-write-ack", "sandbox-bash-ack", "sandbox-write-worker", "sandbox-bash-worker"}

func (b *bench) prepareSandbox(ctx context.Context, cfg config.Config) error {
	credentials, err := codesessions.NewSessionCredentials(cfg)
	if err != nil {
		return err
	}
	b.sandboxService = codesessions.NewServiceWithCredentials(b.database, credentials, nil)
	agent, err := b.call(ctx, "/v1/agents", "", map[string]any{"name": "Sandbox", "model": map[string]string{"id": "bench/claude-sonnet-4-6"}, "tools": []any{map[string]any{"type": "agent_toolset_20260401", "default_config": map[string]any{"enabled": true, "permission_policy": map[string]string{"type": "always_allow"}}}}})
	if err != nil {
		return err
	}
	b.agent = agent.ID
	return b.start(ctx, "tool")
}

var errSandboxConflict = errors.New("sandbox result conflict")

type sandboxClient struct {
	failed      bool
	reason      string
	base, token string
	scope       db.SandboxToolCallScope
	call        sandboxClaim
}

func (b *bench) sandboxFixture(ctx context.Context, s db.Session) (sandboxClient, error) {
	var c sandboxClient
	code, err := b.database.GetCodeSessionBySessionExternalID(ctx, s.WorkspaceUUID, s.ExternalID)
	if err != nil {
		return c, fmt.Errorf("code session: %w", err)
	}
	now := time.Now().UTC()
	work, err := b.database.CreateEnvironmentWork(ctx, db.EnvironmentWork{
		UUID:                  uuid.NewString(),
		ExternalID:            "work_claim_" + uuid.NewString(),
		OrganizationUUID:      code.OrganizationUUID,
		WorkspaceUUID:         code.WorkspaceUUID,
		EnvironmentUUID:       code.EnvironmentUUID,
		EnvironmentExternalID: code.EnvironmentExternalID,
		SessionUUID:           code.SessionUUID,
		SessionExternalID:     code.SessionExternalID,
		State:                 "active",
		Metadata:              []byte(`{}`),
		CreatedAt:             now,
		UpdatedAt:             now,
	})
	if err != nil {
		return c, fmt.Errorf("work: %w", err)
	}
	providerID := "bench-" + uuid.NewString()
	sb, err := b.database.CreateEnvironmentSandbox(ctx, db.EnvironmentSandbox{
		UUID:                  uuid.NewString(),
		ExternalID:            "sbx_claim_" + uuid.NewString(),
		OrganizationUUID:      code.OrganizationUUID,
		WorkspaceUUID:         code.WorkspaceUUID,
		EnvironmentUUID:       code.EnvironmentUUID,
		EnvironmentExternalID: code.EnvironmentExternalID,
		WorkUUID:              &work.UUID,
		WorkExternalID:        &work.ExternalID,
		Provider:              "e2b",
		Template:              "test",
		ProviderSandboxID:     &providerID,
		State:                 "running",
		Metadata:              []byte(`{}`),
		CreatedAt:             now,
		UpdatedAt:             now,
	})
	if err != nil {
		return c, fmt.Errorf("sandbox: %w", err)
	}
	c.scope = db.SandboxToolCallScope{OrganizationUUID: s.OrganizationUUID, WorkspaceUUID: s.WorkspaceUUID, CodeSessionID: code.ExternalID, ThreadID: "root", SandboxUUID: sb.UUID}
	c.base = b.base + "/v1/code/sandbox/tool-calls/"
	c.token, err = b.sandboxService.SandboxIngressToken(ctx, s, code.ExternalID, sb.UUID)
	return c, err
}

type sandboxClaim struct {
	ID      string          `json:"call_id"`
	UUID    string          `json:"call_uuid"`
	Tool    string          `json:"tool"`
	State   string          `json:"state"`
	Attempt int             `json:"attempt"`
	Input   json.RawMessage `json:"input"`
}
type sandboxClaims struct {
	Calls []sandboxClaim `json:"calls"`
}

func (c sandboxClient) request(ctx context.Context, path, body string, want int, out any) error {
	method := http.MethodPost
	if strings.HasSuffix(path, "/result") {
		method = http.MethodPut
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, strings.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")
	if method == http.MethodPut {
		req.Header.Set("Oma-Tool-Call-Attempt", strconv.Itoa(c.call.Attempt))
		req.Header.Set("Oma-Result-Status", "succeeded")
		if c.failed {
			req.Header.Set("Oma-Result-Status", "failed")
		}
		if c.reason != "" {
			req.Header.Set("Oma-Result-Status", "interrupted")
			req.Header.Set("Oma-Result-Reason", c.reason)
		}
		if httptrace.ContextClientTrace(ctx) != nil {
			req.Header.Set("Expect", "100-continue")
		}
		req.Header.Set("Oma-Result-Sha256", fmt.Sprintf("%x", sha256.Sum256([]byte(body))))
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != want {
		if res.StatusCode == 409 {
			return errSandboxConflict
		}
		return fmt.Errorf("%s status %d want %d", path, res.StatusCode, want)
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(res.Body).Decode(out)
}

func (c *sandboxClient) start(ctx context.Context, p plan) error {
	var claims sandboxClaims
	if err := c.request(ctx, "claims?max=2&block_ms=20000", "", 200, &claims); err != nil {
		return err
	}
	if len(claims.Calls) != 1 {
		return fmt.Errorf("got %d sandbox calls", len(claims.Calls))
	}
	call := claims.Calls[0]
	name, args := p.sandboxInput()
	var input, expected map[string]string
	if call.ID == "" || call.UUID == "" || call.Attempt != 1 || call.State != "dispatched" || call.Tool != strings.ToLower(name) || json.Unmarshal(call.Input, &input) != nil || json.Unmarshal(args, &expected) != nil || !maps.Equal(input, expected) {
		return fmt.Errorf("unexpected claim %+v", call)
	}
	c.scope.CallID = call.ID
	c.call = call
	if p.Fault == cancelBeforeStart {
		return nil
	}
	return c.started(ctx)
}

func (c sandboxClient) started(ctx context.Context) error {
	var state sandboxClaim
	if err := c.request(ctx, c.call.UUID+"/events", `{"attempt":1,"event":"started"}`, 200, &state); err != nil {
		return err
	}
	if state.State != "running" {
		return fmt.Errorf("unexpected start %s", state.State)
	}
	return nil
}

func (p plan) sandboxInput() (string, []byte) {
	if p.compactCase() || p.batchCase() || strings.Contains(p.Fault, "-write-") {
		return "Write", []byte(fmt.Sprintf(`{"file_path":"/work/output","content":"%s"}`, p.ID))
	}
	return "Bash", []byte(fmt.Sprintf(`{"command":"echo %s >> /work/output"}`, p.ID))
}

func (p plan) sandboxLost() bool {
	return p.Fault == "sandbox-write-crash" || p.Fault == "sandbox-bash-crash"
}

func (s *simulator) sandboxModel(w http.ResponseWriter, t *trial, messages []message) {
	if t.batchCase() {
		s.batchModel(w, t, messages)
		return
	}
	n := 0
	for _, m := range messages {
		if m.Role != "user" || !strings.HasPrefix(string(m.Content), "[") {
			continue
		}
		var parts []modelPart
		if err := json.Unmarshal(m.Content, &parts); err != nil {
			s.log.fail(err)
			w.WriteHeader(400)
			return
		}
		for _, part := range parts {
			if part.Type != "tool_result" {
				continue
			}
			n++
			if n > 1 || part.Failed != t.sandboxFailed() || !t.matchesSandboxResult(string(part.Content)) {
				s.log.fail(fmt.Errorf("unexpected sandbox model result %s failed=%v %s", part.ToolID, part.Failed, part.Content))
				w.WriteHeader(400)
				return
			}
		}
	}
	sendToolReply(w, t, n)
}

func (p plan) matchesSandboxResult(content string) bool {
	if p.expectedTurn() == db.HarnessInterrupted {
		return content == "Tool execution was interrupted before completion. Please retry."
	}
	if p.Fault == deadlineStop {
		return strings.Contains(content, "Tool call interrupted.") && !strings.Contains(content, "applied-")
	}
	if p.sandboxLost() {
		return strings.Contains(content, "outcome is unknown") && !strings.Contains(content, "applied-"+p.ID)
	}
	return strings.Contains(content, "applied-"+p.ID)
}

func checkSandboxEvents(p plan, events []event) error {
	id := ""
	n := 0
	for _, e := range events {
		switch e.Type {
		case "agent.tool_use":
			if id != "" || e.ID == "" {
				return errors.New("invalid sandbox use")
			}
			id = e.ID
		case "agent.tool_result":
			n++
			if id == "" || id != e.ToolUse || e.Failed != p.sandboxFailed() || len(e.Content) != 1 || !p.matchesSandboxResult(e.Content[0].Text) {
				return fmt.Errorf("invalid sandbox result %+v", e)
			}
		}
	}
	if n != 1 {
		return fmt.Errorf("sandbox results %d", n)
	}
	return nil
}
