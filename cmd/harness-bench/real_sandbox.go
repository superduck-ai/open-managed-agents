package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	e2b "github.com/superduck-ai/e2b-go-sdk"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"go.yaml.in/yaml/v3"
)

const (
	realSandboxProfile            = "real-sandbox"
	realSandboxLifecycleFault     = "real-sandbox-lifecycle"
	realSandboxWorkerCrashFault   = "real-sandbox-worker-crash"
	realSandboxContainerKillFault = "real-sandbox-container-kill"
	realSandboxDefaultURL         = "http://127.0.0.1:43197"
	realSandboxDefaultTemplate    = "registry.gz.cvte.cn/oma/managed-agent-sandbox:latest"
	realSandboxDefaultAPIKey      = "e2b_0000000000000000000000000000000000000000"
)

type realSandboxYAML struct {
	E2B struct {
		APIKey     string `yaml:"api_key"`
		APIURL     string `yaml:"api_url"`
		SandboxURL string `yaml:"sandbox_url"`
		Template   string `yaml:"template"`
	} `yaml:"e2b"`
	EnvironmentRunner struct {
		ManagerArtifact struct {
			Path    string `yaml:"path"`
			URL     string `yaml:"url"`
			SHA256  string `yaml:"sha256"`
			Version string `yaml:"version"`
		} `yaml:"manager_artifact"`
	} `yaml:"environment_runner"`
}

func resolveRealE2BConfig() map[string]any {
	apiURL := realSandboxDefaultURL
	sandboxURL := ""
	template := realSandboxDefaultTemplate
	apiKey := realSandboxDefaultAPIKey
	if data, err := os.ReadFile(".run/generated/config.yaml"); err == nil {
		var parsed realSandboxYAML
		if yaml.Unmarshal(data, &parsed) == nil {
			if parsed.E2B.APIURL != "" {
				apiURL = parsed.E2B.APIURL
			}
			if parsed.E2B.SandboxURL != "" {
				sandboxURL = parsed.E2B.SandboxURL
			}
			if parsed.E2B.Template != "" {
				template = parsed.E2B.Template
			}
			if parsed.E2B.APIKey != "" {
				apiKey = parsed.E2B.APIKey
			}
		}
	}
	if v := os.Getenv("OMA_BENCH_E2B_URL"); v != "" {
		apiURL = v
		sandboxURL = v
	}
	if v := os.Getenv("OMA_BENCH_E2B_TEMPLATE"); v != "" {
		template = v
	}
	if sandboxURL == "" {
		sandboxURL = apiURL
	}
	return map[string]any{
		"api_key":            apiKey,
		"api_url":            apiURL,
		"sandbox_url":        sandboxURL,
		"local_service_host": "127.0.0.1",
		"local_port_lookup":  true,
		"template":           template,
		"sandbox_timeout":    "120s",
	}
}

func resolveRealManagerArtifact() map[string]any {
	var path, artifactURL, sha256, version string
	if data, err := os.ReadFile(".run/generated/config.yaml"); err == nil {
		var parsed realSandboxYAML
		if yaml.Unmarshal(data, &parsed) == nil {
			path = parsed.EnvironmentRunner.ManagerArtifact.Path
			artifactURL = parsed.EnvironmentRunner.ManagerArtifact.URL
			sha256 = parsed.EnvironmentRunner.ManagerArtifact.SHA256
			version = parsed.EnvironmentRunner.ManagerArtifact.Version
		}
	}
	if v := os.Getenv("OMA_BENCH_MANAGER_ARTIFACT_PATH"); v != "" {
		path = v
	}
	if v := os.Getenv("OMA_BENCH_MANAGER_ARTIFACT_URL"); v != "" {
		artifactURL = v
	}
	if v := os.Getenv("OMA_BENCH_MANAGER_ARTIFACT_SHA256"); v != "" {
		sha256 = v
	}
	if v := os.Getenv("OMA_BENCH_MANAGER_ARTIFACT_VERSION"); v != "" {
		version = v
	}
	if path == "" && artifactURL == "" {
		return nil
	}
	out := map[string]any{}
	if path != "" {
		out["path"] = path
	}
	if artifactURL != "" {
		out["url"] = artifactURL
	}
	if sha256 != "" {
		out["sha256"] = sha256
	}
	if version != "" {
		out["version"] = version
	}
	return out
}

type realSandboxProof struct {
	E2BURL                    string
	Template                  string
	LifecycleSandboxID        string
	LifecycleToolCalls        int
	LifecycleSideEffects      int
	LifecycleSandboxReused    bool
	LifecycleArchiveReclaimed bool
	WorkerCrashSandboxID      string
	WorkerCrashDeadPID        int
	WorkerCrashNewPID         int
	WorkerCrashEpoch          int64
	WorkerCrashAttempt        int
	WorkerCrashSideEffects    int
	WorkerCrashRecoveryMS     int64
	ContainerKillDeadID       string
	ContainerKillNewID        string
	ContainerKillTurn1Failed  bool
	ContainerKillDetectMS     int64
	ContainerKillReprovision  bool
	ContainerKillNewContentOK bool
	AfterCanaryMS             int64
	OrphanContainers          int
}

func (p *realSandboxProof) valid() bool {
	if p == nil || p.E2BURL == "" || p.Template == "" {
		return false
	}
	if p.LifecycleSandboxID == "" || p.LifecycleToolCalls != 4 || p.LifecycleSideEffects != 1 || !p.LifecycleSandboxReused || !p.LifecycleArchiveReclaimed {
		return false
	}
	if p.WorkerCrashSandboxID == "" || p.WorkerCrashDeadPID <= 0 || p.WorkerCrashNewPID <= 0 || p.WorkerCrashNewPID == p.WorkerCrashDeadPID {
		return false
	}
	if p.WorkerCrashEpoch < 2 || p.WorkerCrashAttempt != 1 || p.WorkerCrashSideEffects != 1 || p.WorkerCrashRecoveryMS <= 0 {
		return false
	}
	if p.ContainerKillDeadID == "" || p.ContainerKillNewID == "" || p.ContainerKillNewID == p.ContainerKillDeadID {
		return false
	}
	if !p.ContainerKillTurn1Failed || p.ContainerKillDetectMS <= 0 || !p.ContainerKillReprovision || !p.ContainerKillNewContentOK {
		return false
	}
	return p.AfterCanaryMS > 0 && p.OrphanContainers == 0
}

type realSandboxState struct {
	mu           sync.Mutex
	killAt       time.Time
	killDetected atomic.Bool
	detectMS     atomic.Int64
	calls        atomic.Int32
}

func (p plan) realSandboxCase() bool {
	return p.Fault == realSandboxLifecycleFault || p.Fault == realSandboxWorkerCrashFault || p.Fault == realSandboxContainerKillFault
}

type realSandboxToolStep struct {
	name string
	args string
}

func realSandboxToolSpec(t *trial, turn, step int) (realSandboxToolStep, bool) {
	switch t.Fault {
	case realSandboxLifecycleFault:
		if turn == 1 {
			switch step {
			case 0:
				return realSandboxToolStep{"Write", fmt.Sprintf(`{"file_path":"/tmp/v372-%s.txt","content":"payload-%s"}`, t.ID, t.ID)}, true
			case 1:
				return realSandboxToolStep{"Bash", fmt.Sprintf(`{"command":"echo line >> /tmp/v372-%s.log && cat /tmp/v372-%s.txt"}`, t.ID, t.ID)}, true
			case 2:
				return realSandboxToolStep{"Read", fmt.Sprintf(`{"file_path":"/tmp/v372-%s.txt"}`, t.ID)}, true
			}
		} else if turn == 2 && step == 0 {
			return realSandboxToolStep{"Bash", fmt.Sprintf(`{"command":"cat /tmp/v372-%s.txt && wc -l < /tmp/v372-%s.log"}`, t.ID, t.ID)}, true
		}
	case realSandboxWorkerCrashFault:
		if turn == 1 && step == 0 {
			return realSandboxToolStep{"Bash", fmt.Sprintf(`{"command":"echo run >> /tmp/v372-crash-%s.log && sleep 6 && echo done-%s"}`, t.ID, t.ID)}, true
		}
	case realSandboxContainerKillFault:
		if turn == 1 && step == 0 {
			return realSandboxToolStep{"Bash", fmt.Sprintf(`{"command":"echo started > /tmp/v372-kill-%s.log && sleep 75"}`, t.ID)}, true
		}
		if turn == 2 {
			switch step {
			case 0:
				return realSandboxToolStep{"Write", fmt.Sprintf(`{"file_path":"/tmp/v372-rec-%s.txt","content":"recovered-%s"}`, t.ID, t.ID)}, true
			case 1:
				return realSandboxToolStep{"Read", fmt.Sprintf(`{"file_path":"/tmp/v372-rec-%s.txt"}`, t.ID)}, true
			}
		}
	}
	return realSandboxToolStep{}, false
}

func extractRealSandboxTurnResults(tID string, messages []message) (int, []modelPart, error) {
	turn := 0
	var results []modelPart
	for _, m := range messages {
		if m.Role == "user" {
			if hit := longCompactUserPattern.FindSubmatch(m.Content); len(hit) > 1 && string(hit[1]) == tID {
				nextTurn, _ := strconv.Atoi(string(hit[2]))
				if nextTurn > turn {
					turn = nextTurn
					results = nil
				}
			}
			if strings.HasPrefix(string(m.Content), "[") {
				var parts []modelPart
				if err := json.Unmarshal(m.Content, &parts); err != nil {
					return 0, nil, err
				}
				for _, part := range parts {
					if part.Type == "tool_result" {
						results = append(results, part)
					}
				}
			}
		}
	}
	return turn, results, nil
}

func validateRealSandboxToolResult(t *trial, turn, step int, part modelPart) error {
	text := string(part.Content)
	switch t.Fault {
	case realSandboxLifecycleFault:
		if part.Failed {
			return fmt.Errorf("lifecycle turn %d step %d failed: %s", turn, step, text)
		}
		if turn == 1 && step >= 2 && !strings.Contains(text, "payload-"+t.ID) {
			return fmt.Errorf("lifecycle turn 1 step %d missing payload: %s", step, text)
		}
		if turn == 2 && (!strings.Contains(text, "payload-"+t.ID) || !strings.Contains(text, "1")) {
			return fmt.Errorf("lifecycle turn 2 reuse check failed: %s", text)
		}
	case realSandboxWorkerCrashFault:
		if part.Failed || !strings.Contains(text, "done-"+t.ID) {
			return fmt.Errorf("worker crash bash result invalid: failed=%v text=%s", part.Failed, text)
		}
	case realSandboxContainerKillFault:
		if turn == 1 {
			if !part.Failed {
				return fmt.Errorf("container kill turn 1 unexpectedly succeeded: %s", text)
			}
			if st, _ := t.extra.(*realSandboxState); st != nil {
				st.killDetected.Store(true)
				st.mu.Lock()
				if !st.killAt.IsZero() && st.detectMS.Load() == 0 {
					st.detectMS.Store(max(1, time.Since(st.killAt).Milliseconds()))
				}
				st.mu.Unlock()
			}
			return nil
		}
		if part.Failed || (step == 2 && !strings.Contains(text, "recovered-"+t.ID)) {
			return fmt.Errorf("container kill turn 2 step %d invalid: failed=%v text=%s", step, part.Failed, text)
		}
	}
	return nil
}

func (s *simulator) realSandboxModel(w http.ResponseWriter, _ *http.Request, t *trial, messages []message) {
	turn, results, err := extractRealSandboxTurnResults(t.ID, messages)
	if err != nil || turn < 1 || turn > len(t.Expected) {
		s.log.fail(fmt.Errorf("realSandboxModel bad history %s turn=%d err=%v", t.ID, turn, err))
		w.WriteHeader(400)
		return
	}
	step := len(results)
	if step > 0 {
		if err := validateRealSandboxToolResult(t, turn, step, results[step-1]); err != nil {
			s.log.fail(err)
			w.WriteHeader(400)
			return
		}
	}
	if spec, hasTool := realSandboxToolSpec(t, turn, step); hasTool {
		if st, ok := t.extra.(*realSandboxState); ok {
			st.calls.Add(1)
		}
		sendSingleRealSandboxTool(w, t.ID, turn, step, spec)
		return
	}
	sendRealSandboxText(w, t.ID, turn, step, t.Expected[turn-1])
}

func sendSingleRealSandboxTool(w http.ResponseWriter, id string, turn, step int, spec realSandboxToolStep) {
	send := func(kind string, payload map[string]any) {
		payload["type"] = kind
		data, _ := json.Marshal(payload)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", kind, data)
		w.(http.Flusher).Flush()
	}
	w.Header().Set("Content-Type", "text/event-stream")
	send("message_start", map[string]any{"message": map[string]any{"id": fmt.Sprintf("msg_%s_t%d_%d", id, turn, step), "type": "message", "role": "assistant", "model": "claude-sonnet-4-6", "content": []block{}, "usage": map[string]int{"input_tokens": 20, "output_tokens": 0}}})
	toolID := fmt.Sprintf("toolu_%s_t%d_%d", id, turn, step)
	send("content_block_start", map[string]any{"index": 0, "content_block": map[string]any{"type": "tool_use", "id": toolID, "name": spec.name, "input": struct{}{}}})
	send("content_block_delta", map[string]any{"index": 0, "delta": map[string]string{"type": "input_json_delta", "partial_json": spec.args}})
	send("content_block_stop", map[string]any{"index": 0})
	send("message_delta", map[string]any{"delta": map[string]string{"stop_reason": "tool_use"}, "usage": map[string]int{"output_tokens": 10}})
	send("message_stop", map[string]any{})
}

func sendRealSandboxText(w http.ResponseWriter, id string, turn, step int, text string) {
	send := func(kind string, payload map[string]any) {
		payload["type"] = kind
		data, _ := json.Marshal(payload)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", kind, data)
		w.(http.Flusher).Flush()
	}
	w.Header().Set("Content-Type", "text/event-stream")
	send("message_start", map[string]any{"message": map[string]any{"id": fmt.Sprintf("msg_%s_t%d_%d", id, turn, step), "type": "message", "role": "assistant", "model": "claude-sonnet-4-6", "content": []block{}, "usage": map[string]int{"input_tokens": 20, "output_tokens": 0}}})
	send("content_block_start", map[string]any{"index": 0, "content_block": block{Type: "text"}})
	send("content_block_delta", map[string]any{"index": 0, "delta": block{Type: "text_delta", Text: text}})
	send("content_block_stop", map[string]any{"index": 0})
	send("message_delta", map[string]any{"delta": map[string]string{"stop_reason": "end_turn"}, "usage": map[string]int{"output_tokens": 5}})
	send("message_stop", map[string]any{})
}

func checkE2BHealth(ctx context.Context, baseURL string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(baseURL, "/")+"/health", nil)
	if err != nil {
		return err
	}
	res, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		return fmt.Errorf("e2b-local health check failed at %s: %w", baseURL, err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("e2b-local health status %d at %s", res.StatusCode, baseURL)
	}
	return nil
}

func findDockerContainersBySandbox(ctx context.Context, sandboxID string) ([]string, error) {
	if sandboxID == "" {
		return nil, nil
	}
	out, err := exec.CommandContext(ctx, "docker", "ps", "-a", "--filter", "name="+sandboxID, "--format", "{{.Names}}").Output()
	if err != nil {
		return nil, err
	}
	var names []string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			names = append(names, trimmed)
		}
	}
	return names, nil
}

func dockerExecShell(ctx context.Context, container, script string) (string, error) {
	out, err := exec.CommandContext(ctx, "docker", "exec", container, "sh", "-c", script).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func e2bSandboxExists(ctx context.Context, e2bURL, apiKey, sandboxID string) (bool, error) {
	if sandboxID == "" || e2bURL == "" {
		return false, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(e2bURL, "/")+"/sandboxes/"+sandboxID, nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("X-API-Key", apiKey)
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return false, nil
	}
	if resp.StatusCode == http.StatusOK {
		return true, nil
	}
	return false, fmt.Errorf("e2b GET /sandboxes/%s status %d", sandboxID, resp.StatusCode)
}

func sandboxExecShell(ctx context.Context, e2bURL, apiKey, sandboxID, containerName, script string) (string, error) {
	if containerName != "" {
		return dockerExecShell(ctx, containerName, script)
	}
	debugFalse := false
	reqTimeoutMs := 30000
	sbx, err := e2b.Connect(ctx, sandboxID, &e2b.SandboxConnectOpts{
		ConnectionOpts: e2b.ConnectionOpts{
			ApiKey:           apiKey,
			ApiUrl:           e2bURL,
			SandboxUrl:       e2bURL,
			Debug:            &debugFalse,
			RequestTimeoutMs: &reqTimeoutMs,
		},
	})
	if err != nil {
		return "", fmt.Errorf("e2b connect %s: %w", sandboxID, err)
	}
	out, err := sbx.Commands.Run(ctx, script, nil)
	if err != nil {
		return "", fmt.Errorf("e2b exec %s: %w", sandboxID, err)
	}
	cr, ok := out.(*e2b.CommandResult)
	if !ok {
		return "", fmt.Errorf("unexpected e2b command result type %T", out)
	}
	combined := strings.TrimSpace(cr.Stdout)
	if cr.ExitCode != 0 {
		if combined == "" {
			combined = strings.TrimSpace(cr.Stderr)
		}
		return combined, fmt.Errorf("exit status %d: %s", cr.ExitCode, strings.TrimSpace(cr.Stderr))
	}
	return combined, nil
}

func killSandboxAbruptly(ctx context.Context, e2bURL, apiKey, sandboxID, containerName string) (string, error) {
	if containerName != "" {
		if out, rmErr := exec.CommandContext(ctx, "docker", "rm", "-f", containerName).CombinedOutput(); rmErr != nil {
			return "", fmt.Errorf("docker rm -f %s: %w: %s", containerName, rmErr, strings.TrimSpace(string(out)))
		}
		return "docker rm -f " + containerName, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, strings.TrimRight(e2bURL, "/")+"/sandboxes/"+sandboxID, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("X-API-Key", apiKey)
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		return "", fmt.Errorf("e2b delete %s: %w", sandboxID, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound || (resp.StatusCode >= 200 && resp.StatusCode < 300) {
		return "e2b DELETE /sandboxes/" + sandboxID, nil
	}
	return "", fmt.Errorf("e2b delete %s status %d", sandboxID, resp.StatusCode)
}

func cleanupE2BSandboxes(e2bURL, apiKey string, sandboxIDs []string) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	client := &http.Client{Timeout: 5 * time.Second}
	for _, sbxID := range sandboxIDs {
		if sbxID == "" {
			continue
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodDelete, strings.TrimRight(e2bURL, "/")+"/sandboxes/"+sbxID, nil)
		if err == nil {
			req.Header.Set("X-API-Key", apiKey)
			if res, doErr := client.Do(req); doErr == nil {
				res.Body.Close()
			}
		}
		if containers, err := findDockerContainersBySandbox(ctx, sbxID); err == nil {
			for _, name := range containers {
				_, _ = exec.CommandContext(ctx, "docker", "rm", "-f", name).CombinedOutput()
			}
		}
	}
}

func (b *bench) prepareRealSandboxAgent(ctx context.Context) error {
	agent, err := b.call(ctx, "/v1/agents", "", map[string]any{
		"name":  "RealSandboxBench",
		"model": map[string]string{"id": "bench/claude-sonnet-4-6"},
		"tools": []any{map[string]any{
			"type": "agent_toolset_20260401",
			"default_config": map[string]any{
				"enabled":           true,
				"permission_policy": map[string]string{"type": "always_allow"},
			},
		}},
	})
	if err != nil {
		return err
	}
	b.agent = agent.ID
	return b.start(ctx, "tool")
}

func (b *bench) pollSessionIdle(ctx context.Context, extID string, limit time.Duration) error {
	return poll(ctx, limit, func() (bool, error) {
		s, found, err := b.database.GetSession(ctx, b.workspace, extID)
		if err != nil || !found {
			return false, err
		}
		return s.Status == "idle", nil
	})
}

func (b *bench) activeSandboxContainer(ctx context.Context, e2bURL, e2bKey string, sess db.Session, excludeID string) (db.EnvironmentSandbox, string, error) {
	code, err := b.database.GetCodeSessionBySessionExternalID(ctx, sess.WorkspaceUUID, sess.ExternalID)
	if err != nil {
		return db.EnvironmentSandbox{}, "", err
	}
	sbx, err := b.database.GetResumableEnvironmentSandboxForCodeSession(ctx, code.ExternalID)
	if err != nil {
		return db.EnvironmentSandbox{}, "", err
	}
	if sbx.ProviderSandboxID == nil || *sbx.ProviderSandboxID == "" || *sbx.ProviderSandboxID == excludeID {
		return db.EnvironmentSandbox{}, "", errors.New("waiting for new provider sandbox")
	}
	if names, dErr := findDockerContainersBySandbox(ctx, *sbx.ProviderSandboxID); dErr == nil && len(names) > 0 {
		return sbx, names[0], nil
	}
	exists, apiErr := e2bSandboxExists(ctx, e2bURL, e2bKey, *sbx.ProviderSandboxID)
	if apiErr != nil {
		return db.EnvironmentSandbox{}, "", apiErr
	}
	if !exists {
		return db.EnvironmentSandbox{}, "", errors.New("sandbox not visible via docker or e2b api")
	}
	return sbx, "", nil
}

func (b *bench) archiveAndWaitReclaim(ctx context.Context, e2bURL, e2bKey string, sess db.Session, sandboxID string) (bool, error) {
	if _, err := b.call(ctx, "/v1/sessions/"+sess.ExternalID+"/archive", "", map[string]any{}); err != nil {
		return false, err
	}
	err := poll(ctx, 30*time.Second, func() (bool, error) {
		if names, e := findDockerContainersBySandbox(ctx, sandboxID); e == nil && len(names) > 0 {
			return false, nil
		}
		exists, e := e2bSandboxExists(ctx, e2bURL, e2bKey, sandboxID)
		return e == nil && !exists, nil
	})
	return err == nil, err
}

func (b *bench) runRealSandboxLifecycle(ctx context.Context, e2bURL, e2bKey, idPrefix string, proof *realSandboxProof, track func(string)) error {
	p := task(idPrefix+"1", realSandboxLifecycleFault, 2)
	sess, err := b.session(ctx, b.agent, "")
	if err != nil {
		return err
	}
	tr := newTrial(p)
	st := &realSandboxState{}
	tr.extra = st
	tr.release()
	b.sim.active.Store(sess.UUID, tr)
	b.sim.active.Store(p.ID, tr)
	defer b.sim.active.Delete(sess.UUID)
	defer b.sim.active.Delete(p.ID)

	id1, err := b.submit(ctx, "/v1/sessions/"+sess.ExternalID, p.Inputs[0])
	if err != nil {
		return err
	}
	if err = b.pollSessionIdle(ctx, sess.ExternalID, 120*time.Second); err != nil {
		return fmt.Errorf("lifecycle turn 1 idle: %w", err)
	}
	sbx1, container1, err := b.activeSandboxContainer(ctx, e2bURL, e2bKey, sess, "")
	if err != nil {
		return fmt.Errorf("lifecycle sandbox lookup: %w", err)
	}
	track(*sbx1.ProviderSandboxID)
	proof.LifecycleSandboxID = *sbx1.ProviderSandboxID

	out, err := sandboxExecShell(ctx, e2bURL, e2bKey, *sbx1.ProviderSandboxID, container1, fmt.Sprintf("wc -l < /tmp/v372-%s.log && cat /tmp/v372-%s.txt", p.ID, p.ID))
	if err != nil || !strings.Contains(out, "1") || !strings.Contains(out, "payload-"+p.ID) {
		return fmt.Errorf("lifecycle container verify failed: out=%q err=%v", out, err)
	}
	proof.LifecycleSideEffects = 1

	id2, err := b.submit(ctx, "/v1/sessions/"+sess.ExternalID, p.Inputs[1])
	if err != nil {
		return err
	}
	if err = b.verify(ctx, tr, sess, []string{id1, id2}); err != nil {
		return err
	}
	sbx2, _, err := b.activeSandboxContainer(ctx, e2bURL, e2bKey, sess, "")
	if err != nil {
		return err
	}
	proof.LifecycleSandboxReused = sbx2.ProviderSandboxID != nil && *sbx2.ProviderSandboxID == *sbx1.ProviderSandboxID
	proof.LifecycleToolCalls = int(st.calls.Load())

	reclaimed, err := b.archiveAndWaitReclaim(ctx, e2bURL, e2bKey, sess, *sbx1.ProviderSandboxID)
	if err != nil {
		return fmt.Errorf("lifecycle archive reclaim: %w", err)
	}
	proof.LifecycleArchiveReclaimed = reclaimed
	return nil
}

func (b *bench) runRealSandboxWorkerCrash(ctx context.Context, e2bURL, e2bKey, idPrefix string, proof *realSandboxProof, track func(string)) error {
	p := task(idPrefix+"2", realSandboxWorkerCrashFault, 1)
	sess, err := b.session(ctx, b.agent, "")
	if err != nil {
		return err
	}
	tr := newTrial(p)
	tr.release()
	b.sim.active.Store(sess.UUID, tr)
	b.sim.active.Store(p.ID, tr)
	defer b.sim.active.Delete(sess.UUID)
	defer b.sim.active.Delete(p.ID)

	id1, err := b.submit(ctx, "/v1/sessions/"+sess.ExternalID, p.Inputs[0])
	if err != nil {
		return err
	}
	owner, err := tr.wait(ctx, "claim", 20*time.Second)
	if err != nil {
		return err
	}
	proc := b.children[owner.PID]
	if proc == nil || !strings.HasPrefix(proc.name, "w") {
		return fmt.Errorf("unexpected owner pid=%d", owner.PID)
	}

	var sbx db.EnvironmentSandbox
	var container string
	if err = poll(ctx, 60*time.Second, func() (bool, error) {
		var lookupErr error
		sbx, container, lookupErr = b.activeSandboxContainer(ctx, e2bURL, e2bKey, sess, "")
		if lookupErr != nil {
			return false, nil
		}
		out, execErr := sandboxExecShell(ctx, e2bURL, e2bKey, *sbx.ProviderSandboxID, container, fmt.Sprintf("cat /tmp/v372-crash-%s.log", p.ID))
		return execErr == nil && strings.Contains(out, "run"), nil
	}); err != nil {
		return fmt.Errorf("worker crash pre-kill container check: %w", err)
	}
	track(*sbx.ProviderSandboxID)
	proof.WorkerCrashSandboxID = *sbx.ProviderSandboxID

	if err = proc.stop(); err != nil {
		return err
	}
	crashAt := time.Now()
	delete(b.children, owner.PID)
	workerName := proc.name
	proof.WorkerCrashDeadPID = owner.PID
	b.sim.log.add("faults", p.ID, fmt.Sprintf("worker crash %s pid=%d mid-sandbox-bash", workerName, owner.PID))

	if err = b.verify(ctx, tr, sess, []string{id1}); err != nil {
		return err
	}
	proof.WorkerCrashRecoveryMS = time.Since(crashAt).Milliseconds()
	proof.WorkerCrashNewPID, proof.WorkerCrashEpoch = b.findReplacementClaim(tr, owner.PID)

	if err = b.start(ctx, workerName); err != nil {
		return err
	}
	if err = b.membership(ctx, 3); err != nil {
		return err
	}
	out, err := sandboxExecShell(ctx, e2bURL, e2bKey, *sbx.ProviderSandboxID, container, fmt.Sprintf("wc -l < /tmp/v372-crash-%s.log", p.ID))
	if err != nil {
		return err
	}
	lines, _ := strconv.Atoi(strings.TrimSpace(out))
	proof.WorkerCrashSideEffects = lines

	tools, err := b.database.ListHarnessTools(ctx, owner.Lease.Ref)
	if err != nil {
		return err
	}
	if len(tools) == 0 {
		return errors.New("worker crash harness tools empty")
	}
	code, err := b.database.GetCodeSessionBySessionExternalID(ctx, sess.WorkspaceUUID, sess.ExternalID)
	if err != nil {
		return err
	}
	call, getErr := b.database.GetSandboxToolCall(ctx, db.SandboxToolCallScope{
		OrganizationUUID: sess.OrganizationUUID,
		WorkspaceUUID:    sess.WorkspaceUUID,
		CodeSessionID:    code.ExternalID,
		ThreadID:         "root",
		CallID:           tools[0].UUID,
		SandboxUUID:      sbx.UUID,
	})
	if getErr != nil {
		return getErr
	}
	proof.WorkerCrashAttempt = call.Attempt
	_, err = b.archiveAndWaitReclaim(ctx, e2bURL, e2bKey, sess, *sbx.ProviderSandboxID)
	return err
}

func (b *bench) findReplacementClaim(tr *trial, deadPID int) (int, int64) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	for _, ev := range tr.eventsSeen {
		if ev.Point == "claim" && ev.PID != deadPID && ev.Lease.Epoch >= 2 {
			return ev.PID, ev.Lease.Epoch
		}
	}
	return 0, 0
}

func (b *bench) runRealSandboxContainerKill(ctx context.Context, e2bURL, e2bKey, idPrefix string, proof *realSandboxProof, track func(string)) error {
	p := task(idPrefix+"3", realSandboxContainerKillFault, 2)
	sess, err := b.session(ctx, b.agent, "")
	if err != nil {
		return err
	}
	tr := newTrial(p)
	st := &realSandboxState{}
	tr.extra = st
	tr.release()
	b.sim.active.Store(sess.UUID, tr)
	b.sim.active.Store(p.ID, tr)
	defer b.sim.active.Delete(sess.UUID)
	defer b.sim.active.Delete(p.ID)

	id1, err := b.submit(ctx, "/v1/sessions/"+sess.ExternalID, p.Inputs[0])
	if err != nil {
		return err
	}
	var sbx1 db.EnvironmentSandbox
	var deadContainer string
	if err = poll(ctx, 60*time.Second, func() (bool, error) {
		var lookupErr error
		sbx1, deadContainer, lookupErr = b.activeSandboxContainer(ctx, e2bURL, e2bKey, sess, "")
		if lookupErr != nil {
			return false, nil
		}
		out, execErr := sandboxExecShell(ctx, e2bURL, e2bKey, *sbx1.ProviderSandboxID, deadContainer, fmt.Sprintf("cat /tmp/v372-kill-%s.log", p.ID))
		return execErr == nil && strings.Contains(out, "started"), nil
	}); err != nil {
		return fmt.Errorf("container kill pre-kill check: %w", err)
	}
	deadID := *sbx1.ProviderSandboxID
	track(deadID)
	proof.ContainerKillDeadID = deadID

	st.mu.Lock()
	st.killAt = time.Now()
	st.mu.Unlock()
	killDesc, killErr := killSandboxAbruptly(ctx, e2bURL, e2bKey, deadID, deadContainer)
	if killErr != nil {
		return killErr
	}
	b.sim.log.add("faults", p.ID, killDesc)

	if err = b.pollSessionIdle(ctx, sess.ExternalID, 150*time.Second); err != nil {
		return fmt.Errorf("container kill turn 1 idle: %w", err)
	}
	proof.ContainerKillTurn1Failed = st.killDetected.Load()
	proof.ContainerKillDetectMS = st.detectMS.Load()

	id2, err := b.submit(ctx, "/v1/sessions/"+sess.ExternalID, p.Inputs[1])
	if err != nil {
		return err
	}
	if err = b.verify(ctx, tr, sess, []string{id1, id2}); err != nil {
		return err
	}
	sbx2, newContainer, err := b.activeSandboxContainer(ctx, e2bURL, e2bKey, sess, deadID)
	if err != nil {
		return fmt.Errorf("container kill reprovision lookup: %w", err)
	}
	newID := *sbx2.ProviderSandboxID
	track(newID)
	proof.ContainerKillNewID = newID
	proof.ContainerKillReprovision = newID != deadID

	out, err := sandboxExecShell(ctx, e2bURL, e2bKey, newID, newContainer, fmt.Sprintf("cat /tmp/v372-rec-%s.txt", p.ID))
	if err != nil || !strings.Contains(out, "recovered-"+p.ID) {
		return fmt.Errorf("container kill recovered file check failed: out=%q err=%v", out, err)
	}
	proof.ContainerKillNewContentOK = true

	_, err = b.archiveAndWaitReclaim(ctx, e2bURL, e2bKey, sess, newID)
	return err
}

func (b *bench) runRealSandbox(ctx context.Context, s *suite) error {
	p := s.Tasks[0]
	e2bCfg := resolveRealE2BConfig()
	e2bURL, _ := e2bCfg["api_url"].(string)
	e2bKey, _ := e2bCfg["api_key"].(string)
	template, _ := e2bCfg["template"].(string)
	proof := &realSandboxProof{
		E2BURL:   e2bURL,
		Template: template,
	}
	if err := checkE2BHealth(ctx, e2bURL); err != nil {
		return err
	}
	if err := b.prepareRealSandboxAgent(ctx); err != nil {
		return err
	}
	var created []string
	var createdMu sync.Mutex
	track := func(sbxID string) {
		if sbxID == "" {
			return
		}
		createdMu.Lock()
		if !slices.Contains(created, sbxID) {
			created = append(created, sbxID)
		}
		createdMu.Unlock()
	}
	defer func() {
		createdMu.Lock()
		ids := slices.Clone(created)
		createdMu.Unlock()
		cleanupE2BSandboxes(e2bURL, e2bKey, ids)
	}()

	prefix := p.ID[:min(12, len(p.ID))]
	start := time.Now()
	runErr := b.runRealSandboxLifecycle(ctx, e2bURL, e2bKey, prefix, proof, track)
	if runErr == nil {
		runErr = b.runRealSandboxWorkerCrash(ctx, e2bURL, e2bKey, prefix, proof, track)
	}
	if runErr == nil {
		runErr = b.runRealSandboxContainerKill(ctx, e2bURL, e2bKey, prefix, proof, track)
	}
	if runErr == nil {
		canaryTrial := newTrial(p)
		if err := b.canary(ctx, canaryTrial, 0); err != nil {
			runErr = fmt.Errorf("after-real-sandbox canary: %w", err)
		} else {
			proof.AfterCanaryMS = canaryTrial.canaries[0]
		}
	}
	drainErr := b.drain(ctx)
	createdMu.Lock()
	ids := slices.Clone(created)
	createdMu.Unlock()
	for _, sbxID := range ids {
		if names, err := findDockerContainersBySandbox(ctx, sbxID); err == nil && len(names) > 0 {
			proof.OrphanContainers += len(names)
			continue
		}
		if exists, err := e2bSandboxExists(ctx, e2bURL, e2bKey, sbxID); err == nil && exists {
			proof.OrphanContainers++
		}
	}
	sampleErr := b.sample(ctx, s, p.ID)
	combinedErr := errors.Join(runErr, drainErr, sampleErr)
	r := outcome{
		ID:          p.ID,
		Fault:       realSandboxProfile,
		RealSandbox: proof,
		CanaryMS:    []int64{proof.AfterCanaryMS},
		Hit:         combinedErr == nil && proof.valid(),
		DurationMS:  time.Since(start).Milliseconds(),
	}
	if combinedErr != nil {
		r.Failure = combinedErr.Error()
	}
	s.Results = append(s.Results, r)
	return combinedErr
}

func (s *suite) checkRealSandbox() error {
	if len(s.Tasks) != 1 || len(s.Results) != 1 {
		return errors.New("incomplete real-sandbox suite")
	}
	r := s.Results[0]
	if r.Fault != realSandboxProfile || !r.RealSandbox.valid() || len(r.CanaryMS) != 1 {
		return errors.New("missing real-sandbox proof")
	}
	return nil
}

func (s *suite) realSandboxReport() string {
	if s.Profile != realSandboxProfile || len(s.Results) == 0 || s.Results[0].RealSandbox == nil {
		return ""
	}
	p := s.Results[0].RealSandbox
	return fmt.Sprintf("\n### Real sandbox lifecycle & tool side effects\n\n- E2B runtime: %s · template=%s\n- Lifecycle: sbx=%s calls=%d side_effects=%d reused=%t archive_reclaimed=%t\n- Worker SIGKILL mid-bash: sbx=%s %d->%d(epoch=%d, %dms) attempt=%d side_effects=%d\n- Container rm -f: dead=%s new=%s detected=%t (%dms) reprovisioned=%t content_ok=%t\n- Orphans=%d · Canary=%d ms\n",
		p.E2BURL, p.Template,
		p.LifecycleSandboxID, p.LifecycleToolCalls, p.LifecycleSideEffects, p.LifecycleSandboxReused, p.LifecycleArchiveReclaimed,
		p.WorkerCrashSandboxID, p.WorkerCrashDeadPID, p.WorkerCrashNewPID, p.WorkerCrashEpoch, p.WorkerCrashRecoveryMS, p.WorkerCrashAttempt, p.WorkerCrashSideEffects,
		p.ContainerKillDeadID, p.ContainerKillNewID, p.ContainerKillTurn1Failed, p.ContainerKillDetectMS, p.ContainerKillReprovision, p.ContainerKillNewContentOK,
		p.OrphanContainers, p.AfterCanaryMS)
}
