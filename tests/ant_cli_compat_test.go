//go:build integration || e2e || e2b_integration

package tests

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/storage"
)

type antResult struct {
	Stdout   string
	Stderr   string
	ExitCode int
}

func runAnt(t *testing.T, workDir, baseURL, apiKey string, extraEnv []string, args ...string) antResult {
	t.Helper()
	if _, err := exec.LookPath("ant"); err != nil {
		t.Skip("ant CLI not installed")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ant", args...)
	cmd.Dir = workDir
	configDir := filepath.Join(workDir, ".ant-config")
	_ = os.MkdirAll(configDir, 0o700)
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + workDir,
		"ANTHROPIC_CONFIG_DIR=" + configDir,
		"ANTHROPIC_BASE_URL=" + baseURL,
		"ANTHROPIC_API_KEY=" + apiKey,
	}
	env = append(env, extraEnv...)
	cmd.Env = env
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	exitCode := 0
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			exitCode = exitErr.ExitCode()
		} else {
			t.Fatalf("exec ant %v failed: %v (stderr=%s)", args, err, stderr.String())
		}
	}
	return antResult{
		Stdout:   stdout.String(),
		Stderr:   stderr.String(),
		ExitCode: exitCode,
	}
}

func mustAnt(t *testing.T, workDir, baseURL, apiKey string, args ...string) antResult {
	t.Helper()
	res := runAnt(t, workDir, baseURL, apiKey, nil, args...)
	if res.ExitCode != 0 {
		t.Fatalf("ant %v exited %d\nstdout:\n%s\nstderr:\n%s", args, res.ExitCode, res.Stdout, res.Stderr)
	}
	return res
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestAntCLICompatibilityOracle(t *testing.T) {
	if _, err := exec.LookPath("ant"); err != nil {
		t.Skip("ant CLI not installed")
	}

	t.Run("A_auth_and_models", func(t *testing.T) {
		app := newPayloadIntegrationApp(t, newFakeStore("ant-oracle-a"))
		workDir := t.TempDir()

		modelsRes := mustAnt(t, workDir, app.baseURL, defaultTestKey, "models", "list", "--format", "json")
		if !strings.Contains(modelsRes.Stdout, "default/kimi-k2.5") {
			t.Errorf("ant models list missing expected model; stdout=%s", modelsRes.Stdout)
		}

		retrieveRes := mustAnt(t, workDir, app.baseURL, defaultTestKey, "models", "retrieve", "--model-id", "default/kimi-k2.5", "--format", "json")
		if !strings.Contains(retrieveRes.Stdout, `"default/kimi-k2.5"`) {
			t.Errorf("ant models retrieve unexpected output; stdout=%s", retrieveRes.Stdout)
		}

		badKey := runAnt(t, workDir, app.baseURL, "sk-ant-invalid-key", nil, "models", "list", "--format-error", "json")
		if badKey.ExitCode == 0 || !strings.Contains(badKey.Stderr+badKey.Stdout, "authentication_error") {
			t.Errorf("expected 401 authentication_error for invalid key; rc=%d stdout=%s stderr=%s", badKey.ExitCode, badKey.Stdout, badKey.Stderr)
		}

		missingAgent := runAnt(t, workDir, app.baseURL, defaultTestKey, nil, "beta:agents", "retrieve", "--agent-id", "agent_missing_oracle", "--format-error", "json")
		if missingAgent.ExitCode == 0 || !strings.Contains(missingAgent.Stderr+missingAgent.Stdout, "not_found_error") {
			t.Errorf("expected 404 not_found_error for missing agent; rc=%d stdout=%s stderr=%s", missingAgent.ExitCode, missingAgent.Stdout, missingAgent.Stderr)
		}

		created := mustAnt(t, workDir, app.baseURL, defaultTestKey, "beta:agents", "create", "--name", "ConflictAgent", "--model", "{id: default/kimi-k2.5}", "--transform", "id", "-r")
		agentID := strings.TrimSpace(created.Stdout)
		mustAnt(t, workDir, app.baseURL, defaultTestKey, "beta:agents", "update", "--agent-id", agentID, "--version", "1", "--name", "ConflictAgentV2")
		conflict := runAnt(t, workDir, app.baseURL, defaultTestKey, nil, "beta:agents", "update", "--agent-id", agentID, "--version", "1", "--name", "ConflictAgentStale", "--format-error", "json")
		if conflict.ExitCode == 0 || !strings.Contains(conflict.Stderr+conflict.Stdout, "409") {
			t.Errorf("expected 409 conflict on stale agent version; rc=%d stdout=%s stderr=%s", conflict.ExitCode, conflict.Stdout, conflict.Stderr)
		}

		wrongWS := runAnt(t, workDir, app.baseURL, defaultTestKey, nil, "--workspace-id", "wrkspc_mismatched_oracle", "beta:agents", "list", "--format-error", "json")
		if wrongWS.ExitCode == 0 || !strings.Contains(wrongWS.Stderr+wrongWS.Stdout, "invalid_request_error") {
			t.Errorf("COUNTEREXAMPLE: ant --workspace-id wrkspc_mismatched_oracle was not rejected with invalid_request_error (rc=%d stdout=%s stderr=%s)", wrongWS.ExitCode, wrongWS.Stdout, wrongWS.Stderr)
		}

		req, err := http.NewRequest(http.MethodGet, app.baseURL+"/v1/models?limit=1", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("x-api-key", defaultTestKey)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		orgHeader := resp.Header.Get("anthropic-organization-id")
		wsHeader := resp.Header.Get("anthropic-workspace-id")
		if orgHeader == "" || wsHeader == "" {
			t.Errorf("COUNTEREXAMPLE: missing anthropic-organization-id (%q) or anthropic-workspace-id (%q) response headers", orgHeader, wsHeader)
		}
		goodWS := mustAnt(t, workDir, app.baseURL, defaultTestKey, "--workspace-id", wsHeader, "beta:agents", "list", "--format", "json")
		if !strings.Contains(goodWS.Stdout, agentID) {
			t.Errorf("matching --workspace-id %s did not return agent %s: %s", wsHeader, agentID, goodWS.Stdout)
		}
	})

	t.Run("B_declarative_apply_lifecycle", func(t *testing.T) {
		app := newPayloadIntegrationApp(t, newFakeStore("ant-oracle-b"))
		workDir := t.TempDir()

		writeFile(t, filepath.Join(workDir, "environments/dev.yaml"), strings.Join([]string{
			"name: oracle-dev-env",
			"description: Oracle test environment",
			"config:",
			"  type: cloud",
			"  networking:",
			"    type: limited",
			"    allowed_hosts: []",
			"    allow_mcp_servers: false",
			"    allow_package_managers: true",
		}, "\n")+"\n")

		writeFile(t, filepath.Join(workDir, "skills/demo-skill/SKILL.md"), strings.Join([]string{
			"---",
			"name: demo-skill",
			"description: Oracle demo skill for ant apply verification",
			"---",
			"",
			"# Demo Skill",
			"",
			"Follow the demo checklist.",
		}, "\n")+"\n")

		writeFile(t, filepath.Join(workDir, "memory_stores/notes.yaml"), strings.Join([]string{
			"name: oracle-notes",
			"description: Oracle persistent memory",
		}, "\n")+"\n")

		writeFile(t, filepath.Join(workDir, "vaults/team.yaml"), strings.Join([]string{
			"display_name: oracle-team-vault",
		}, "\n")+"\n")

		writeFile(t, filepath.Join(workDir, "agents/researcher.md"), strings.Join([]string{
			"---",
			"name: Oracle Researcher",
			"description: Research agent managed by ant apply",
			"model: default/kimi-k2.5",
			"tools:",
			"  - type: agent_toolset_20260401",
			"    default_config:",
			"      permission_policy:",
			"        type: auto",
			"    configs:",
			"      - name: web_search",
			"        enabled: false",
			"      - name: web_fetch",
			"        enabled: false",
			"skills:",
			"  - ../skills/demo-skill",
			"---",
			"",
			"You are a concise research assistant.",
		}, "\n")+"\n")

		writeFile(t, filepath.Join(workDir, "deployments/nightly.md"), strings.Join([]string{
			"---",
			"name: oracle-nightly",
			"agent: ../agents/researcher.md",
			"environment_id: ../environments/dev.yaml",
			"schedule:",
			"  type: cron",
			"  expression: \"0 9 * * *\"",
			"  timezone: UTC",
			"---",
			"",
			"Run the nightly oracle summary.",
		}, "\n")+"\n")

		targets := []string{
			"environments/dev.yaml",
			"skills/demo-skill",
			"memory_stores/notes.yaml",
			"vaults/team.yaml",
			"agents/researcher.md",
			"deployments/nightly.md",
		}

		dryRun1 := runAnt(t, workDir, app.baseURL, defaultTestKey, nil, append([]string{"apply", "--dry-run", "-v"}, targets...)...)
		t.Logf("apply --dry-run (initial) rc=%d\nstdout:\n%s\nstderr:\n%s", dryRun1.ExitCode, dryRun1.Stdout, dryRun1.Stderr)
		if dryRun1.ExitCode != 0 {
			t.Fatalf("COUNTEREXAMPLE: initial ant apply --dry-run failed: rc=%d stderr=%s", dryRun1.ExitCode, dryRun1.Stderr)
		}
		if strings.Contains(dryRun1.Stdout, "(could not be determined)") {
			t.Errorf("COUNTEREXAMPLE: ant apply --dry-run could not determine organization/workspace:\n%s", dryRun1.Stdout)
		}

		apply1 := runAnt(t, workDir, app.baseURL, defaultTestKey, nil, append([]string{"apply", "--yes", "-v"}, targets...)...)
		t.Logf("apply --yes (initial) rc=%d\nstdout:\n%s\nstderr:\n%s", apply1.ExitCode, apply1.Stdout, apply1.Stderr)
		if apply1.ExitCode != 0 {
			t.Fatalf("COUNTEREXAMPLE: initial ant apply --yes failed: rc=%d stderr=%s", apply1.ExitCode, apply1.Stderr)
		}

		lockBytes, err := os.ReadFile(filepath.Join(workDir, "claude-lock.json"))
		if err != nil {
			t.Fatalf("COUNTEREXAMPLE: claude-lock.json not written: %v", err)
		}
		t.Logf("claude-lock.json:\n%s", string(lockBytes))
		if !strings.Contains(string(lockBytes), `"organization_id"`) || !strings.Contains(string(lockBytes), `"workspace_id"`) {
			t.Errorf("COUNTEREXAMPLE: claude-lock.json missing origin organization_id/workspace_id:\n%s", string(lockBytes))
		}

		var lockDoc struct {
			Resources map[string]struct {
				ID      string `json:"id"`
				Version string `json:"version"`
			} `json:"resources"`
		}
		if err := json.Unmarshal(lockBytes, &lockDoc); err != nil {
			t.Fatalf("parse claude-lock.json: %v", err)
		}
		v1AgentID := lockDoc.Resources["./agents/researcher.md"].ID
		v1EnvID := lockDoc.Resources["./environments/dev.yaml"].ID
		v1SessionID := strings.TrimSpace(mustAnt(t, workDir, app.baseURL, defaultTestKey, "beta:sessions", "create", "--agent", v1AgentID, "--environment-id", v1EnvID, "--transform", "id", "-r").Stdout)

		recheck := runAnt(t, workDir, app.baseURL, defaultTestKey, nil, "apply", "--dry-run", "-v")
		t.Logf("apply --dry-run (recheck immediately after apply) rc=%d\nstdout:\n%s\nstderr:\n%s", recheck.ExitCode, recheck.Stdout, recheck.Stderr)
		if recheck.ExitCode != 0 {
			t.Errorf("COUNTEREXAMPLE: immediate recheck ant apply --dry-run failed: rc=%d stderr=%s", recheck.ExitCode, recheck.Stderr)
		}
		lowerRecheck := strings.ToLower(recheck.Stdout + "\n" + recheck.Stderr)
		if strings.Contains(lowerRecheck, "update") || strings.Contains(lowerRecheck, "create") || strings.Contains(lowerRecheck, "replace") {
			t.Errorf("COUNTEREXAMPLE: false drift detected on immediate ant apply --dry-run:\nstdout:\n%s\nstderr:\n%s", recheck.Stdout, recheck.Stderr)
		}

		writeFile(t, filepath.Join(workDir, "skills/demo-skill/SKILL.md"), strings.Join([]string{
			"---",
			"name: demo-skill",
			"description: Oracle demo skill v2 for ant apply verification",
			"---",
			"",
			"# Demo Skill v2",
			"",
			"Follow the updated demo checklist.",
		}, "\n")+"\n")

		writeFile(t, filepath.Join(workDir, "agents/researcher.md"), strings.Join([]string{
			"---",
			"name: Oracle Researcher",
			"description: Research agent updated via ant apply",
			"model: default/kimi-k2.5",
			"tools:",
			"  - type: agent_toolset_20260401",
			"    default_config:",
			"      permission_policy:",
			"        type: auto",
			"    configs:",
			"      - name: web_search",
			"        enabled: false",
			"      - name: web_fetch",
			"        enabled: false",
			"skills:",
			"  - ../skills/demo-skill",
			"---",
			"",
			"You are a concise research assistant v2.",
		}, "\n")+"\n")

		apply2 := runAnt(t, workDir, app.baseURL, defaultTestKey, nil, "apply", "--yes", "-v")
		t.Logf("apply --yes (update) rc=%d\nstdout:\n%s\nstderr:\n%s", apply2.ExitCode, apply2.Stdout, apply2.Stderr)
		if apply2.ExitCode != 0 {
			t.Errorf("COUNTEREXAMPLE: update ant apply --yes failed: rc=%d stderr=%s", apply2.ExitCode, apply2.Stderr)
		}

		v1SessionAfter := mustAnt(t, workDir, app.baseURL, defaultTestKey, "beta:sessions", "retrieve", "--session-id", v1SessionID, "--transform", "agent.version", "-r")
		if strings.TrimSpace(v1SessionAfter.Stdout) != "1" {
			t.Errorf("COUNTEREXAMPLE: existing session lost agent v1 snapshot after agent v2 apply: got=%q", v1SessionAfter.Stdout)
		}

		recheck2 := runAnt(t, workDir, app.baseURL, defaultTestKey, nil, "apply", "--dry-run", "-v")
		t.Logf("apply --dry-run (post-update) rc=%d\nstdout:\n%s\nstderr:\n%s", recheck2.ExitCode, recheck2.Stdout, recheck2.Stderr)
		lowerRecheck2 := strings.ToLower(recheck2.Stdout + "\n" + recheck2.Stderr)
		if recheck2.ExitCode != 0 || strings.Contains(lowerRecheck2, "update") || strings.Contains(lowerRecheck2, "create") {
			t.Errorf("COUNTEREXAMPLE: false drift after update apply:\nstdout:\n%s\nstderr:\n%s", recheck2.Stdout, recheck2.Stderr)
		}

		_ = os.Remove(filepath.Join(workDir, "deployments/nightly.md"))
		pruneRes := runAnt(t, workDir, app.baseURL, defaultTestKey, nil, "apply", "--yes", "--prune", "-v")
		t.Logf("apply --prune rc=%d\nstdout:\n%s\nstderr:\n%s", pruneRes.ExitCode, pruneRes.Stdout, pruneRes.Stderr)
		if pruneRes.ExitCode != 0 {
			t.Errorf("COUNTEREXAMPLE: ant apply --prune failed: rc=%d stderr=%s", pruneRes.ExitCode, pruneRes.Stderr)
		}
	})

	t.Run("C_sessions_stream_events_and_connect", func(t *testing.T) {
		app := newPayloadIntegrationApp(t, newFakeStore("ant-oracle-c"))
		workDir := t.TempDir()

		agentID := strings.TrimSpace(mustAnt(t, workDir, app.baseURL, defaultTestKey, "beta:agents", "create", "--name", "ChatAgent", "--model", "{id: default/kimi-k2.5}", "--transform", "id", "-r").Stdout)
		envID := strings.TrimSpace(mustAnt(t, workDir, app.baseURL, defaultTestKey, "beta:environments", "create", "--name", "ChatEnv", "--config", "{type: cloud}", "--transform", "id", "-r").Stdout)
		sessionID := strings.TrimSpace(mustAnt(t, workDir, app.baseURL, defaultTestKey, "beta:sessions", "create", "--agent", agentID, "--environment-id", envID, "--title", "OracleChat", "--transform", "id", "-r").Stdout)

		codeID := launchLocalCodeSession(t, app, sessionID)
		epoch := registerCodeSessionWorker(t, app, codeID)

		streamCtx, cancelStream := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancelStream()
		streamCmd := exec.CommandContext(streamCtx, "ant", "beta:sessions:events", "stream", "--session-id", sessionID, "--event-delta", "agent.message", "--event-delta", "agent.thinking", "--format", "yaml")
		streamCmd.Dir = workDir
		streamCmd.Env = []string{
			"PATH=" + os.Getenv("PATH"),
			"HOME=" + workDir,
			"ANTHROPIC_CONFIG_DIR=" + filepath.Join(workDir, ".ant-config"),
			"ANTHROPIC_BASE_URL=" + app.baseURL,
			"ANTHROPIC_API_KEY=" + defaultTestKey,
		}
		var streamOut, streamErr bytes.Buffer
		streamCmd.Stdout = &streamOut
		streamCmd.Stderr = &streamErr
		if err := streamCmd.Start(); err != nil {
			t.Fatalf("start ant stream: %v", err)
		}
		time.Sleep(300 * time.Millisecond)

		mustAnt(t, workDir, app.baseURL, defaultTestKey, "beta:sessions:events", "send", "--session-id", sessionID, "--event", `{type: user.message, content: [{type: text, text: "hello oracle"}]}`)

		postCodeSessionWorkerEvents(t, app, codeID, internalPayloadRequest(
			epoch,
			`{"type":"event_start","uuid":"ev-start-1","event":{"type":"agent.message","id":"sevt_preview_1"}}`,
			`{"type":"event_delta","uuid":"ev-delta-1","event_id":"sevt_preview_1","delta":{"type":"content_delta","index":0,"delta":{"type":"text_delta","text":"hi "}}}`,
			`{"type":"assistant","uuid":"ev-msg-1","message":{"content":[{"type":"text","text":"hi from oracle"}]}}`,
			`{"type":"result","uuid":"ev-res-1","is_error":false}`,
		))

		time.Sleep(800 * time.Millisecond)
		_ = streamCmd.Process.Kill()
		_ = streamCmd.Wait()
		t.Logf("ant stream yaml stdout:\n%s\nstderr:\n%s", streamOut.String(), streamErr.String())
		if !strings.Contains(streamOut.String(), "hi from oracle") {
			t.Errorf("COUNTEREXAMPLE: ant beta:sessions:events stream did not receive agent.message; stdout=%s stderr=%s", streamOut.String(), streamErr.String())
		}
		if !strings.Contains(streamOut.String(), "event_delta") {
			t.Errorf("COUNTEREXAMPLE: ant beta:sessions:events stream --event-delta did not receive event_delta; stdout=%s stderr=%s", streamOut.String(), streamErr.String())
		}
		if strings.Contains(streamOut.String(), "cse_") {
			t.Errorf("COUNTEREXAMPLE: stream preview events leaked internal code session id (cse_*): %s", streamOut.String())
		}

		listRes := mustAnt(t, workDir, app.baseURL, defaultTestKey, "beta:sessions:events", "list", "--session-id", sessionID, "--format", "jsonl")
		if !strings.Contains(listRes.Stdout, "hello oracle") || !strings.Contains(listRes.Stdout, "hi from oracle") {
			t.Errorf("COUNTEREXAMPLE: events list missing messages; stdout=%s", listRes.Stdout)
		}

		var firstEventID string
		for _, line := range strings.Split(strings.TrimSpace(listRes.Stdout), "\n") {
			var ev struct {
				ID   string `json:"id"`
				Type string `json:"type"`
			}
			if json.Unmarshal([]byte(line), &ev) == nil && ev.Type == "user.message" && ev.ID != "" {
				firstEventID = ev.ID
				break
			}
		}
		if firstEventID == "" {
			t.Fatalf("could not find user.message id in events list")
		}
		resumeCtx, cancelResume := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancelResume()
		resumeReq, err := http.NewRequestWithContext(resumeCtx, http.MethodGet, app.baseURL+"/v1/sessions/"+sessionID+"/events/stream", nil)
		if err != nil {
			t.Fatal(err)
		}
		resumeReq.Header.Set("x-api-key", defaultTestKey)
		resumeReq.Header.Set("anthropic-beta", "managed-agents-2026-04-01")
		resumeReq.Header.Set("Last-Event-ID", firstEventID)
		resumeResp, err := http.DefaultClient.Do(resumeReq)
		if err != nil {
			t.Fatalf("Last-Event-ID stream request failed: %v", err)
		}
		var resumeLines strings.Builder
		scanner := bufio.NewScanner(resumeResp.Body)
		for scanner.Scan() {
			line := scanner.Text()
			resumeLines.WriteString(line)
			resumeLines.WriteByte('\n')
			if strings.Contains(line, "hi from oracle") {
				break
			}
		}
		resumeResp.Body.Close()
		if !strings.Contains(resumeLines.String(), "hi from oracle") {
			t.Errorf("COUNTEREXAMPLE: Last-Event-ID=%s replay did not deliver subsequent agent.message; got=%q", firstEventID, resumeLines.String())
		}

		confirmAgentID := strings.TrimSpace(mustAnt(t, workDir, app.baseURL, defaultTestKey, "beta:agents", "create", "--name", "ConfirmAgent", "--model", "{id: default/kimi-k2.5}", "--tool", `{type: agent_toolset_20260401, default_config: {permission_policy: {type: always_ask}}}`, "--transform", "id", "-r").Stdout)
		confirmSessionID := strings.TrimSpace(mustAnt(t, workDir, app.baseURL, defaultTestKey, "beta:sessions", "create", "--agent", confirmAgentID, "--environment-id", envID, "--transform", "id", "-r").Stdout)
		confirmCodeID := launchLocalCodeSession(t, app, confirmSessionID)
		confirmEpoch := registerCodeSessionWorker(t, app, confirmCodeID)
		postCodeSessionWorkerEvents(t, app, confirmCodeID, internalPayloadRequest(
			confirmEpoch,
			`{"type":"control_request","uuid":"req-allow-1","request_id":"req-allow-1","request":{"subtype":"can_use_tool","tool_name":"Bash","tool_use_id":"toolu_allow_1","input":{"command":"echo ok"}}}`,
		))
		confirmEvents := mustAnt(t, workDir, app.baseURL, defaultTestKey, "beta:sessions:events", "list", "--session-id", confirmSessionID, "--format", "jsonl")
		var toolEventID string
		for _, line := range strings.Split(strings.TrimSpace(confirmEvents.Stdout), "\n") {
			var ev struct {
				ID   string `json:"id"`
				Type string `json:"type"`
			}
			if json.Unmarshal([]byte(line), &ev) == nil && ev.Type == "agent.tool_use" && ev.ID != "" {
				toolEventID = ev.ID
				break
			}
		}
		if toolEventID == "" {
			t.Errorf("COUNTEREXAMPLE: always_ask control_request did not publish agent.tool_use; events=%s", confirmEvents.Stdout)
		} else {
			denyRes := runAnt(t, workDir, app.baseURL, defaultTestKey, nil, "beta:sessions:events", "send", "--session-id", confirmSessionID, "--event", fmt.Sprintf(`{type: user.tool_confirmation, tool_use_id: %q, result: deny, deny_message: "blocked by policy"}`, toolEventID))
			if denyRes.ExitCode != 0 {
				t.Errorf("COUNTEREXAMPLE: ant beta:sessions:events send user.tool_confirmation (deny) failed: rc=%d stderr=%s", denyRes.ExitCode, denyRes.Stderr)
			}
		}

		threadsRes := runAnt(t, workDir, app.baseURL, defaultTestKey, nil, "beta:sessions:threads", "list", "--session-id", sessionID, "--format", "json")
		t.Logf("ant threads list rc=%d stdout=%s stderr=%s", threadsRes.ExitCode, threadsRes.Stdout, threadsRes.Stderr)
		if threadsRes.ExitCode != 0 {
			t.Errorf("COUNTEREXAMPLE: ant beta:sessions:threads list failed: rc=%d stderr=%s", threadsRes.ExitCode, threadsRes.Stderr)
		}

		ptyScript := `
import fcntl, os, pty, select, struct, subprocess, sys, termios, time
master, slave = pty.openpty()
fcntl.ioctl(slave, termios.TIOCSWINSZ, struct.pack("HHHH", 30, 100, 0, 0))
env = dict(os.environ)
proc = subprocess.Popen(
    ["ant", "beta:sessions", "connect", sys.argv[1]],
    stdin=slave, stdout=slave, stderr=slave, env=env, close_fds=True
)
os.close(slave)
buf = b""
deadline = time.time() + 5.0
sent = False
while time.time() < deadline and proc.poll() is None:
    r, _, _ = select.select([master], [], [], 0.2)
    if r:
        try:
            chunk = os.read(master, 4096)
            if not chunk:
                break
            buf += chunk
        except OSError:
            break
    if not sent and (b"hi from oracle" in buf or time.time() > deadline - 2.5):
        os.write(master, b"ping from pty\r")
        sent = True
    if sent and b"ping from pty" in buf:
        time.sleep(0.4)
        os.write(master, b"\x1b")
        time.sleep(0.4)
        os.write(master, b"\x03")
        break
if proc.poll() is None:
    os.write(master, b"\x03")
    time.sleep(0.3)
if proc.poll() is None:
    proc.terminate()
    try:
        proc.wait(timeout=1)
    except subprocess.TimeoutExpired:
        proc.kill()
        proc.wait(timeout=1)
os.close(master)
sys.stdout.write(buf.decode("utf-8", "replace"))
`
		ptyCtx, cancelPTY := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancelPTY()
		ptyCmd := exec.CommandContext(ptyCtx, "python3", "-c", ptyScript, sessionID)
		ptyCmd.Dir = workDir
		ptyCmd.Env = append(streamCmd.Env, "TERM=xterm-256color")
		var ptyOut, ptyErr bytes.Buffer
		ptyCmd.Stdout = &ptyOut
		ptyCmd.Stderr = &ptyErr
		_ = ptyCmd.Run()
		t.Logf("ant connect PTY len=%d err=%s", len(ptyOut.String()), ptyErr.String())
		if !strings.Contains(ptyOut.String(), "hi from oracle") {
			t.Errorf("COUNTEREXAMPLE: ant beta:sessions connect PTY did not render transcript; out=%q stderr=%s", ptyOut.String(), ptyErr.String())
		}
		afterPTY := mustAnt(t, workDir, app.baseURL, defaultTestKey, "beta:sessions:events", "list", "--session-id", sessionID, "--format", "jsonl")
		if !strings.Contains(afterPTY.Stdout, "ping from pty") {
			t.Errorf("COUNTEREXAMPLE: message typed into ant beta:sessions connect PTY was not delivered to session; events=%s", afterPTY.Stdout)
		}

		webCtx, cancelWeb := context.WithTimeout(context.Background(), 6*time.Second)
		defer cancelWeb()
		webCmd := exec.CommandContext(webCtx, "ant", "beta:sessions", "connect", sessionID, "--web", "--no-browser")
		webCmd.Dir = workDir
		webCmd.Env = streamCmd.Env
		var webOut, webErr bytes.Buffer
		webCmd.Stdout = &webOut
		webCmd.Stderr = &webErr
		if err := webCmd.Start(); err != nil {
			t.Fatalf("start ant connect --web: %v", err)
		}
		urlRe := regexp.MustCompile(`http://127\.0\.0\.1:\d+/\?boot=[A-Za-z0-9_-]+`)
		var viewerURL string
		for deadline := time.Now().Add(4 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
			if m := urlRe.FindString(webOut.String() + "\n" + webErr.String()); m != "" {
				viewerURL = m
				break
			}
		}
		if viewerURL == "" {
			t.Errorf("COUNTEREXAMPLE: ant beta:sessions connect --web failed to print viewer URL; stdout=%s stderr=%s", webOut.String(), webErr.String())
		} else {
			vResp, vErr := http.Get(viewerURL)
			if vErr != nil || vResp.StatusCode != http.StatusOK {
				t.Errorf("COUNTEREXAMPLE: ant connect --web viewer URL GET failed: err=%v resp=%v", vErr, vResp)
			} else {
				vResp.Body.Close()
			}
		}
		_ = webCmd.Process.Kill()
		_ = webCmd.Wait()
	})

	t.Run("D_files_vaults_and_deployments", func(t *testing.T) {
		app := newPayloadIntegrationApp(t, newFakeStore("ant-oracle-d"))
		workDir := t.TempDir()

		inputPath := filepath.Join(workDir, "input.txt")
		writeFile(t, inputPath, "hello input file")
		upRes := mustAnt(t, workDir, app.baseURL, defaultTestKey, "files", "upload", "--file", inputPath, "--format", "json")
		var uploaded map[string]any
		if err := json.Unmarshal([]byte(upRes.Stdout), &uploaded); err != nil {
			t.Fatalf("parse upload json: %v (stdout=%s)", err, upRes.Stdout)
		}
		fileID, _ := uploaded["id"].(string)
		dlInput := runAnt(t, workDir, app.baseURL, defaultTestKey, nil, "files", "download", "--file-id", fileID, "--output", filepath.Join(workDir, "in.out"))
		if dlInput.ExitCode == 0 {
			t.Errorf("expected uploaded input file download to fail with 400")
		}

		agentID := strings.TrimSpace(mustAnt(t, workDir, app.baseURL, defaultTestKey, "beta:agents", "create", "--name", "FileAgent", "--model", "{id: default/kimi-k2.5}", "--transform", "id", "-r").Stdout)
		envID := strings.TrimSpace(mustAnt(t, workDir, app.baseURL, defaultTestKey, "beta:environments", "create", "--name", "FileEnv", "--config", "{type: cloud}", "--transform", "id", "-r").Stdout)
		sessionID := strings.TrimSpace(mustAnt(t, workDir, app.baseURL, defaultTestKey, "beta:sessions", "create", "--agent", agentID, "--environment-id", envID, "--transform", "id", "-r").Stdout)

		_ = launchLocalCodeSession(t, app, sessionID)
		sessionRec := mustSessionRecord(t, app, sessionID)
		filesystem, err := app.db.GetFilestoreFilesystemBySession(context.Background(), sessionRec.WorkspaceUUID, sessionRec.ExternalID)
		if err != nil {
			t.Fatalf("load session filesystem: %v", err)
		}
		wantBytes := []byte("generated artifact bytes 12345")
		outputKey := "oracle-output/" + sessionRec.ExternalID
		if _, err := app.store.Upload(context.Background(), outputKey, bytes.NewReader(wantBytes), storage.UploadOptions{Size: int64(len(wantBytes)), ContentType: "text/plain"}); err != nil {
			t.Fatalf("upload fake output: %v", err)
		}
		if _, err := app.db.PutFilestoreFile(context.Background(), db.PutFilestoreFileInput{
			WorkspaceUUID:  sessionRec.WorkspaceUUID,
			FilesystemUUID: filesystem.UUID,
			Path:           "/outputs/report.txt",
			Blob: db.FilestoreFileBlob{
				SizeBytes:    int64(len(wantBytes)),
				MediaType:    "text/plain",
				Downloadable: true,
				MD5:          "00000000000000000000000000000000",
				SHA256:       strings.Repeat("b", 64),
				S3Bucket:     app.store.Name(),
				S3Key:        outputKey,
			},
		}); err != nil {
			t.Fatalf("put filestore file: %v", err)
		}

		scopedRes := runAnt(t, workDir, app.baseURL, defaultTestKey, nil, "beta:files", "list", "--scope-id", sessionID, "--beta", "managed-agents-2026-04-01", "--transform", "id", "-r")
		t.Logf("ant beta:files list --scope-id rc=%d stdout=%s stderr=%s", scopedRes.ExitCode, scopedRes.Stdout, scopedRes.Stderr)
		outID := strings.TrimSpace(scopedRes.Stdout)
		if scopedRes.ExitCode != 0 || outID == "" {
			t.Errorf("COUNTEREXAMPLE: ant beta:files list --scope-id failed: rc=%d stdout=%s stderr=%s", scopedRes.ExitCode, scopedRes.Stdout, scopedRes.Stderr)
		} else {
			outPath := filepath.Join(workDir, "downloaded-report.txt")
			dlOut := runAnt(t, workDir, app.baseURL, defaultTestKey, nil, "files", "download", "--file-id", outID, "--output", outPath)
			t.Logf("ant files download artifact rc=%d stdout=%s stderr=%s", dlOut.ExitCode, dlOut.Stdout, dlOut.Stderr)
			if dlOut.ExitCode != 0 {
				t.Errorf("COUNTEREXAMPLE: ant files download artifact failed: rc=%d stderr=%s", dlOut.ExitCode, dlOut.Stderr)
			} else if got, err := os.ReadFile(outPath); err != nil || !bytes.Equal(got, wantBytes) {
				t.Errorf("COUNTEREXAMPLE: downloaded artifact mismatch: got=%q want=%q err=%v", string(got), string(wantBytes), err)
			}
		}

		vaultID := strings.TrimSpace(mustAnt(t, workDir, app.baseURL, defaultTestKey, "beta:vaults", "create", "--display-name", "OracleVault", "--transform", "id", "-r").Stdout)
		credRes := runAnt(t, workDir, app.baseURL, defaultTestKey, nil, "beta:vaults:credentials", "create", "--vault-id", vaultID, "--display-name", "BearerCred", "--auth", `{type: static_bearer, mcp_server_url: "https://mcp.example.test", token: "tok_secret_123"}`, "--format", "json")
		t.Logf("ant vault cred create rc=%d stdout=%s stderr=%s", credRes.ExitCode, credRes.Stdout, credRes.Stderr)
		if credRes.ExitCode != 0 {
			t.Errorf("COUNTEREXAMPLE: ant beta:vaults:credentials create failed: rc=%d stderr=%s", credRes.ExitCode, credRes.Stderr)
		}

		depID := strings.TrimSpace(mustAnt(t, workDir, app.baseURL, defaultTestKey, "beta:deployments", "create", "--name", "OracleDep", "--agent", agentID, "--environment-id", envID, "--schedule", `{type: cron, expression: "0 9 * * *", timezone: UTC}`, "--initial-event", `{type: user.message, content: [{type: text, text: "go"}]}`, "--transform", "id", "-r").Stdout)
		runRes := runAnt(t, workDir, app.baseURL, defaultTestKey, nil, "beta:deployments", "run", "--deployment-id", depID, "--format", "json")
		t.Logf("ant deployments run rc=%d stdout=%s stderr=%s", runRes.ExitCode, runRes.Stdout, runRes.Stderr)
		if runRes.ExitCode != 0 {
			t.Errorf("COUNTEREXAMPLE: ant beta:deployments run failed: rc=%d stderr=%s", runRes.ExitCode, runRes.Stderr)
		}
		runsList := runAnt(t, workDir, app.baseURL, defaultTestKey, nil, "beta:deployment-runs", "list", "--deployment-id", depID, "--format", "json")
		t.Logf("ant deployment-runs list rc=%d stdout=%s stderr=%s", runsList.ExitCode, runsList.Stdout, runsList.Stderr)
		if runsList.ExitCode != 0 {
			t.Errorf("COUNTEREXAMPLE: ant beta:deployment-runs list failed: rc=%d stderr=%s", runsList.ExitCode, runsList.Stderr)
		}
	})

	t.Run("E_self_hosted_environment_work", func(t *testing.T) {
		app := newPayloadIntegrationApp(t, newFakeStore("ant-oracle-e"))
		workDir := t.TempDir()

		agentID := strings.TrimSpace(mustAnt(t, workDir, app.baseURL, defaultTestKey, "beta:agents", "create", "--name", "SelfHostedAgent", "--model", "{id: default/kimi-k2.5}", "--transform", "id", "-r").Stdout)
		envCreate := runAnt(t, workDir, app.baseURL, defaultTestKey, nil, "beta:environments", "create", "--name", "SelfHostedEnv", "--config", "{type: self_hosted}", "--format", "json")
		t.Logf("self_hosted env create rc=%d stdout=%s stderr=%s", envCreate.ExitCode, envCreate.Stdout, envCreate.Stderr)
		if envCreate.ExitCode != 0 {
			t.Fatalf("COUNTEREXAMPLE: create self_hosted env failed: rc=%d stderr=%s", envCreate.ExitCode, envCreate.Stderr)
		}
		var envObj map[string]any
		_ = json.Unmarshal([]byte(envCreate.Stdout), &envObj)
		envID, _ := envObj["id"].(string)

		statsRes := runAnt(t, workDir, app.baseURL, defaultTestKey, nil, "beta:environments:work", "stats", "--environment-id", envID, "--format", "json")
		t.Logf("work stats rc=%d stdout=%s stderr=%s", statsRes.ExitCode, statsRes.Stdout, statsRes.Stderr)
		if statsRes.ExitCode != 0 {
			t.Errorf("COUNTEREXAMPLE: ant beta:environments:work stats failed: rc=%d stderr=%s", statsRes.ExitCode, statsRes.Stderr)
		}

		sessionID := strings.TrimSpace(mustAnt(t, workDir, app.baseURL, defaultTestKey, "beta:sessions", "create", "--agent", agentID, "--environment-id", envID, "--transform", "id", "-r").Stdout)
		_ = sessionID

		pollRes := runAnt(t, workDir, app.baseURL, defaultTestKey, nil, "beta:environments:work", "poll", "--environment-id", envID, "--block-ms", "500", "--format", "json")
		t.Logf("work poll rc=%d stdout=%s stderr=%s", pollRes.ExitCode, pollRes.Stdout, pollRes.Stderr)
		if pollRes.ExitCode != 0 {
			t.Errorf("COUNTEREXAMPLE: ant beta:environments:work poll failed: rc=%d stderr=%s", pollRes.ExitCode, pollRes.Stderr)
			return
		}
		var workObj map[string]any
		if err := json.Unmarshal([]byte(pollRes.Stdout), &workObj); err != nil || workObj["id"] == nil {
			t.Errorf("COUNTEREXAMPLE: work poll returned unexpected payload: %s", pollRes.Stdout)
			return
		}
		workID := fmt.Sprint(workObj["id"])
		workSecret, _ := workObj["secret"].(string)
		if strings.TrimSpace(workSecret) == "" {
			t.Errorf("COUNTEREXAMPLE: self_hosted work poll returned empty secret; work=%s", pollRes.Stdout)
		}
		ackRes := runAnt(t, workDir, app.baseURL, defaultTestKey, nil, "beta:environments:work", "ack", "--environment-id", envID, "--work-id", workID, "--format", "json")
		t.Logf("work ack rc=%d stdout=%s stderr=%s", ackRes.ExitCode, ackRes.Stdout, ackRes.Stderr)
		if ackRes.ExitCode != 0 {
			t.Errorf("COUNTEREXAMPLE: work ack failed: rc=%d stderr=%s", ackRes.ExitCode, ackRes.Stderr)
		}
		if workSecret != "" {
			secretPath := filepath.Join(workDir, "work.secret")
			if err := os.WriteFile(secretPath, []byte(workSecret), 0o600); err != nil {
				t.Fatal(err)
			}
			workerCtx, cancelWorker := context.WithTimeout(context.Background(), 6*time.Second)
			defer cancelWorker()
			workerCmd := exec.CommandContext(workerCtx, "ant", "beta:worker", "run", "--session-id", sessionID, "--environment-id", envID, "--work-id", workID, "--work-secret-file", secretPath, "--base-url", app.baseURL, "--workdir", workDir, "--max-idle", "2s")
			workerCmd.Dir = workDir
			workerCmd.Env = []string{
				"PATH=" + os.Getenv("PATH"),
				"HOME=" + workDir,
				"ANTHROPIC_CONFIG_DIR=" + filepath.Join(workDir, ".ant-config"),
			}
			var workerOut, workerErr bytes.Buffer
			workerCmd.Stdout = &workerOut
			workerCmd.Stderr = &workerErr
			if err := workerCmd.Start(); err != nil {
				t.Fatalf("start ant beta:worker run: %v", err)
			}
			becameActive := false
			for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(150 * time.Millisecond) {
				retrieved := runAnt(t, workDir, app.baseURL, defaultTestKey, nil, "beta:environments:work", "retrieve", "--environment-id", envID, "--work-id", workID, "--transform", "state", "-r")
				if strings.TrimSpace(retrieved.Stdout) == "active" {
					becameActive = true
					break
				}
			}
			stopRes := runAnt(t, workDir, app.baseURL, defaultTestKey, nil, "beta:environments:work", "stop", "--environment-id", envID, "--work-id", workID, "--format", "json")
			if stopRes.ExitCode != 0 {
				t.Errorf("COUNTEREXAMPLE: work stop failed: rc=%d stderr=%s", stopRes.ExitCode, stopRes.Stderr)
			}
			_ = workerCmd.Wait()
			t.Logf("ant beta:worker run stdout:\n%s\nstderr:\n%s", workerOut.String(), workerErr.String())
			combinedWorker := workerOut.String() + "\n" + workerErr.String()
			if !becameActive {
				t.Errorf("COUNTEREXAMPLE: ant beta:worker run did not transition work to active via work-secret-file;\noutput:\n%s", combinedWorker)
			}
			if strings.Contains(combinedWorker, "lease lost") || strings.Contains(combinedWorker, "401") || strings.Contains(combinedWorker, "403") || strings.Contains(combinedWorker, "412") || strings.Contains(combinedWorker, "authentication_error") || strings.Contains(combinedWorker, "permission_error") {
				t.Errorf("COUNTEREXAMPLE: ant beta:worker run with work-secret-file failed:\n%s", combinedWorker)
			}
		} else {
			stopRes := runAnt(t, workDir, app.baseURL, defaultTestKey, nil, "beta:environments:work", "stop", "--environment-id", envID, "--work-id", workID, "--format", "json")
			if stopRes.ExitCode != 0 {
				t.Errorf("COUNTEREXAMPLE: work stop failed: rc=%d stderr=%s", stopRes.ExitCode, stopRes.Stderr)
			}
		}
	})

	t.Run("F_go_python_and_ts_official_sdks", func(t *testing.T) {
		app := newPayloadIntegrationApp(t, newFakeStore("ant-oracle-f"))

		goClient := anthropic.NewClient(option.WithBaseURL(app.baseURL), option.WithAPIKey(defaultTestKey))
		goModels, err := goClient.Models.List(context.Background(), anthropic.ModelListParams{})
		if err != nil || len(goModels.Data) == 0 {
			t.Errorf("COUNTEREXAMPLE: Go SDK models.list failed: err=%v data=%d", err, len(goModels.Data))
		}
		goAgent, err := goClient.Beta.Agents.New(context.Background(), anthropic.BetaAgentNewParams{
			Name:  "GoSDKAgent",
			Model: anthropic.BetaManagedAgentsModelConfigParams{ID: "default/kimi-k2.5"},
		})
		if err != nil || goAgent.ID == "" {
			t.Errorf("COUNTEREXAMPLE: Go SDK agents.new failed: err=%v", err)
		}
		goEnv, err := goClient.Beta.Environments.New(context.Background(), anthropic.BetaEnvironmentNewParams{
			Name: "GoSDKEnv",
		})
		if err != nil || goEnv.ID == "" {
			t.Errorf("COUNTEREXAMPLE: Go SDK environments.new failed: err=%v", err)
		}
		if goAgent != nil && goEnv != nil {
			goSess, err := goClient.Beta.Sessions.New(context.Background(), anthropic.BetaSessionNewParams{
				Agent:         anthropic.BetaSessionNewParamsAgentUnion{OfString: anthropic.String(goAgent.ID)},
				EnvironmentID: goEnv.ID,
			})
			if err != nil || goSess.ID == "" {
				t.Errorf("COUNTEREXAMPLE: Go SDK sessions.new failed: err=%v", err)
			}
		}
		pyScript := `
import os, sys, anthropic
c = anthropic.Anthropic(api_key=os.environ["ANTHROPIC_API_KEY"], base_url=os.environ["ANTHROPIC_BASE_URL"])
models = list(c.models.list())
assert any(m.id == "default/kimi-k2.5" for m in models), f"missing model in {models}"
m = c.models.retrieve("default/kimi-k2.5")
assert m.id == "default/kimi-k2.5"
agent = c.beta.agents.create(name="PySDKAgent", model="default/kimi-k2.5", system="be brief")
assert agent.id.startswith("agent_") and agent.version == 1
updated = c.beta.agents.update(agent.id, name="PySDKAgentV2", version=1)
assert updated.version == 2
env = c.beta.environments.create(name="PySDKEnv", config={"type": "cloud", "networking": {"type": "limited", "allowed_hosts": []}})
assert env.id.startswith("env_")
vault = c.beta.vaults.create(display_name="PySDKVault")
cred = c.beta.vaults.credentials.create(vault_id=vault.id, display_name="PyCred", auth={"type": "static_bearer", "mcp_server_url": "https://mcp.py.test", "token": "tok_py"})
assert cred.id.startswith("vcrd_")
ms = c.beta.memory_stores.create(name="PySDKMem")
assert ms.id.startswith("memstore_")
dep = c.beta.deployments.create(
    name="PySDKDep",
    agent=agent.id,
    environment_id=env.id,
    schedule={"type": "cron", "expression": "0 9 * * *", "timezone": "UTC"},
    initial_events=[{"type": "user.message", "content": [{"type": "text", "text": "hello"}]}],
)
assert dep.id.startswith("depl_")
run = c.beta.deployments.run(dep.id)
assert run.id.startswith("drun_")
sess = c.beta.sessions.create(agent=agent.id, environment_id=env.id, vault_ids=[vault.id], title="PySession")
sent = c.beta.sessions.events.send(sess.id, events=[{"type": "user.message", "content": [{"type": "text", "text": "ping"}]}])
assert len(sent.data) >= 1
print("PY_SDK_OK")
`
		pyCmd := exec.Command("python3", "-c", pyScript)
		pyCmd.Env = []string{
			"PATH=" + os.Getenv("PATH"),
			"ANTHROPIC_BASE_URL=" + app.baseURL,
			"ANTHROPIC_API_KEY=" + defaultTestKey,
		}
		pyOut, pyErr := pyCmd.CombinedOutput()
		t.Logf("python sdk output: %s", string(pyOut))
		if pyErr != nil || !strings.Contains(string(pyOut), "PY_SDK_OK") {
			t.Errorf("COUNTEREXAMPLE: Python SDK compat failed: err=%v out=%s", pyErr, string(pyOut))
		}

		tsScript := `
const Anthropic = require("./js-test/node_modules/@anthropic-ai/sdk").default;
(async () => {
  const c = new Anthropic({ apiKey: process.env.ANTHROPIC_API_KEY, baseURL: process.env.ANTHROPIC_BASE_URL });
  const models = await c.models.list();
  if (!models.data.some((m) => m.id === "default/kimi-k2.5")) throw new Error("missing model");
  const agent = await c.beta.agents.create({ name: "TSSDKAgent", model: "default/kimi-k2.5", system: "be brief" });
  const updated = await c.beta.agents.update(agent.id, { name: "TSSDKAgentV2", version: 1 });
  if (updated.version !== 2) throw new Error("expected version 2");
  const env = await c.beta.environments.create({ name: "TSSDKEnv", config: { type: "cloud", networking: { type: "limited", allowed_hosts: [] } } });
  const vault = await c.beta.vaults.create({ display_name: "TSSDKVault" });
  await c.beta.vaults.credentials.create(vault.id, { display_name: "TSCred", auth: { type: "static_bearer", mcp_server_url: "https://mcp.ts.test", token: "tok_ts" } });
  await c.beta.memoryStores.create({ name: "TSSDKMem" });
  const dep = await c.beta.deployments.create({
    name: "TSSDKDep",
    agent: agent.id,
    environment_id: env.id,
    schedule: { type: "cron", expression: "0 9 * * *", timezone: "UTC" },
    initial_events: [{ type: "user.message", content: [{ type: "text", text: "hello" }] }],
  });
  await c.beta.deployments.run(dep.id);
  const sess = await c.beta.sessions.create({ agent: agent.id, environment_id: env.id, vault_ids: [vault.id], title: "TSSession" });
  await c.beta.sessions.events.send(sess.id, { events: [{ type: "user.message", content: [{ type: "text", text: "ping" }] }] });
  console.log("TS_SDK_OK");
})().catch((e) => { console.error(e); process.exit(1); });
`
		tsCmd := exec.Command("node", "-e", tsScript)
		tsCmd.Env = []string{
			"PATH=" + os.Getenv("PATH"),
			"ANTHROPIC_BASE_URL=" + app.baseURL,
			"ANTHROPIC_API_KEY=" + defaultTestKey,
		}
		tsOut, tsErr := tsCmd.CombinedOutput()
		t.Logf("ts sdk output: %s", string(tsOut))
		if tsErr != nil || !strings.Contains(string(tsOut), "TS_SDK_OK") {
			t.Errorf("COUNTEREXAMPLE: TypeScript SDK compat failed: err=%v out=%s", tsErr, string(tsOut))
		}
	})
}
