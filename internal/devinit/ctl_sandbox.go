package devinit

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/harnessworker"
	"github.com/superduck-ai/open-managed-agents/internal/natsclient"
)

type dockerSandboxInspectLine struct {
	ID     string            `json:"id"`
	Name   string            `json:"name"`
	Status string            `json:"status"`
	Labels map[string]string `json:"labels"`
}

type e2bSandboxMetadataLabel struct {
	EnvironmentID string `json:"environment_id"`
	WorkID        string `json:"work_id"`
	WorkspaceID   string `json:"workspace_id"`
	SandboxUUID   string `json:"oma_sandbox_uuid"`
}

func sandboxContainerPrefix(envName string) string {
	return "e2b-envd-" + envName + "-"
}

func inspectEnvironmentSandboxes(ctx context.Context, env controlEnvironment) ([]SandboxStatus, error) {
	if !env.bound {
		return nil, fmt.Errorf("sandbox inspection requires a bound environment")
	}
	if isSandboxdE2BConfig(env.layout.RepoRoot) {
		return inspectEnvironmentSandboxesViaAPI(ctx, env)
	}
	if _, err := exec.LookPath("docker"); err != nil {
		return nil, err
	}
	prefix := sandboxContainerPrefix(env.binding.Name)
	psOut, err := exec.CommandContext(ctx, "docker", "ps", "-aq", "--filter", "name=^/"+prefix).Output()
	if err != nil {
		return nil, fmt.Errorf("list sandbox containers: %w", err)
	}
	ids := strings.Fields(string(psOut))
	if len(ids) == 0 {
		return []SandboxStatus{}, nil
	}
	sandboxes := make([]SandboxStatus, 0, len(ids))
	sandboxUUIDs := make([]string, 0, len(ids))
	for _, id := range ids {
		sbx, sandboxUUID, ok := inspectSingleSandboxContainer(ctx, id, prefix)
		if ok {
			sandboxes = append(sandboxes, sbx)
			sandboxUUIDs = append(sandboxUUIDs, sandboxUUID)
		}
	}
	enrichSandboxSessions(ctx, env, sandboxes, sandboxUUIDs)
	slices.SortFunc(sandboxes, func(a, b SandboxStatus) int {
		return strings.Compare(a.ContainerName, b.ContainerName)
	})
	return sandboxes, nil
}

func inspectSingleSandboxContainer(ctx context.Context, containerID, prefix string) (SandboxStatus, string, bool) {
	format := `{"id":{{json .Id}},"name":{{json .Name}},"status":{{json .State.Status}},"labels":{{json .Config.Labels}}}`
	raw, err := exec.CommandContext(ctx, "docker", "inspect", "-f", format, containerID).Output()
	if err != nil {
		return SandboxStatus{}, "", false
	}
	var inspected dockerSandboxInspectLine
	if err := json.Unmarshal([]byte(strings.TrimSpace(string(raw))), &inspected); err != nil {
		return SandboxStatus{}, "", false
	}
	name := strings.TrimPrefix(inspected.Name, "/")
	if !strings.HasPrefix(name, prefix) {
		return SandboxStatus{}, "", false
	}
	sandboxID := inspected.Labels["e2b.local.sandbox_id"]
	if sandboxID == "" {
		sandboxID = strings.TrimPrefix(name, prefix)
	}
	shortID := inspected.ID
	if len(shortID) > 12 {
		shortID = shortID[:12]
	}
	status := SandboxStatus{
		SandboxID:     sandboxID,
		ContainerID:   shortID,
		ContainerName: name,
		State:         inspected.Status,
	}
	sandboxUUID := ""
	if metaRaw := inspected.Labels["e2b.local.sandbox.metadata"]; metaRaw != "" {
		var meta e2bSandboxMetadataLabel
		if json.Unmarshal([]byte(metaRaw), &meta) == nil {
			status.EnvironmentID = meta.EnvironmentID
			status.WorkID = meta.WorkID
			status.WorkspaceID = meta.WorkspaceID
			sandboxUUID = meta.SandboxUUID
		}
	}
	return status, sandboxUUID, true
}

func openControlDB(ctx context.Context, env controlEnvironment) (config.Config, *db.DB, error) {
	cfg, err := loadConfigAtPath(env.configPath)
	if err != nil {
		return config.Config{}, nil, err
	}
	database, err := db.OpenExisting(ctx, cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		return config.Config{}, nil, err
	}
	return cfg, database, nil
}

func enrichSandboxSessions(ctx context.Context, env controlEnvironment, sandboxes []SandboxStatus, sandboxUUIDs []string) {
	if len(sandboxes) == 0 {
		return
	}
	dbCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	_, database, err := openControlDB(dbCtx, env)
	if err != nil {
		return
	}
	defer database.Close()
	for i := range sandboxes {
		sbx := &sandboxes[i]
		if sbx.WorkspaceID == "" {
			continue
		}
		if sbx.EnvironmentID != "" && sbx.WorkID != "" {
			if work, workErr := database.GetEnvironmentWork(dbCtx, sbx.WorkspaceID, sbx.EnvironmentID, sbx.WorkID); workErr == nil {
				sbx.SessionID = work.SessionExternalID
			}
		}
		if sbx.SessionID == "" && i < len(sandboxUUIDs) && sandboxUUIDs[i] != "" {
			if record, found, sErr := database.GetEnvironmentSandboxByUUID(dbCtx, sbx.WorkspaceID, sandboxUUIDs[i]); sErr == nil && found && record.SessionUUID != nil && *record.SessionUUID != "" {
				if sess, sessFound, sessErr := database.GetSessionByUUID(dbCtx, sbx.WorkspaceID, *record.SessionUUID); sessErr == nil && sessFound {
					sbx.SessionID = sess.ExternalID
				}
			}
		}
		if sbx.SessionID != "" {
			if code, codeErr := database.GetCodeSessionBySessionExternalID(dbCtx, sbx.WorkspaceID, sbx.SessionID); codeErr == nil {
				sbx.CodeSessionID = code.ExternalID
			}
		}
	}
}

func selectTargetSandboxes(sandboxes []SandboxStatus, opts ControlOptions) ([]SandboxStatus, error) {
	if opts.All {
		return sandboxes, nil
	}
	if opts.SandboxID == "" && opts.SessionID == "" {
		return nil, fmt.Errorf("specify --sandbox <id>, --session <session_id>, or --all")
	}
	var matched []SandboxStatus
	for _, sbx := range sandboxes {
		if opts.SandboxID != "" && (sbx.SandboxID == opts.SandboxID || sbx.ContainerName == opts.SandboxID || sbx.ContainerID == opts.SandboxID) {
			matched = append(matched, sbx)
			continue
		}
		if opts.SessionID != "" && sbx.SessionID == opts.SessionID {
			matched = append(matched, sbx)
		}
	}
	if len(matched) == 0 {
		if opts.SessionID != "" {
			return nil, fmt.Errorf("no sandbox container in this environment matches session %s", opts.SessionID)
		}
		return nil, fmt.Errorf("no sandbox container in this environment matches %s", opts.SandboxID)
	}
	return matched, nil
}

func runSandboxControl(ctx context.Context, env controlEnvironment, opts ControlOptions) ([]ControlTargetResult, string, error) {
	if opts.Action == "duplicate-execute" {
		return runSandboxDuplicateExecute(ctx, env, opts)
	}
	sandboxes, err := inspectEnvironmentSandboxes(ctx, env)
	if err != nil {
		return nil, "", err
	}
	targets, err := selectTargetSandboxes(sandboxes, opts)
	if err != nil {
		return nil, "", err
	}
	useAPI := isSandboxdE2BConfig(env.layout.RepoRoot)
	prefix := sandboxContainerPrefix(env.binding.Name)
	var signalName string
	if opts.Action == "kill" {
		_, sigLabel, sigErr := ParseControlSignal(opts.Signal, true)
		if sigErr != nil {
			return nil, "", sigErr
		}
		signalName = sigLabel
	}
	results := make([]ControlTargetResult, 0, len(targets))
	for _, sbx := range targets {
		if !useAPI && !strings.HasPrefix(sbx.ContainerName, prefix) {
			return nil, "", fmt.Errorf("refusing to operate on foreign container %s", sbx.ContainerName)
		}
		var nextState string
		if useAPI {
			nextState, err = executeSandboxActionViaAPI(ctx, env, sbx, opts)
		} else {
			nextState, err = executeSandboxAction(ctx, env, sbx, opts, signalName)
		}
		if err != nil {
			return nil, "", err
		}
		results = append(results, ControlTargetResult{
			Kind:  "sandbox",
			ID:    sbx.SandboxID,
			State: nextState,
		})
	}
	return results, signalName, nil
}

func executeSandboxAction(ctx context.Context, env controlEnvironment, sbx SandboxStatus, opts ControlOptions, signalName string) (string, error) {
	switch opts.Action {
	case "kill":
		if opts.ContainerOnly {
			out, err := exec.CommandContext(ctx, "docker", "kill", "--signal", signalName, sbx.ContainerName).CombinedOutput()
			if err != nil {
				return "", fmt.Errorf("docker kill %s: %s: %w", sbx.ContainerName, strings.TrimSpace(string(out)), err)
			}
			return "exited", nil
		}
		deleteSandboxFromLocalGateway(ctx, env, sbx.SandboxID)
		out, err := exec.CommandContext(ctx, "docker", "rm", "-f", sbx.ContainerName).CombinedOutput()
		if err != nil && !strings.Contains(string(out), "No such container") {
			return "", fmt.Errorf("docker rm %s: %s: %w", sbx.ContainerName, strings.TrimSpace(string(out)), err)
		}
		return "removed", nil
	case "pause":
		out, err := exec.CommandContext(ctx, "docker", "pause", sbx.ContainerName).CombinedOutput()
		if err != nil {
			return "", fmt.Errorf("docker pause %s: %s: %w", sbx.ContainerName, strings.TrimSpace(string(out)), err)
		}
		return "paused", nil
	case "unpause":
		out, err := exec.CommandContext(ctx, "docker", "unpause", sbx.ContainerName).CombinedOutput()
		if err != nil {
			return "", fmt.Errorf("docker unpause %s: %s: %w", sbx.ContainerName, strings.TrimSpace(string(out)), err)
		}
		return "running", nil
	default:
		return "", fmt.Errorf("unsupported sandbox action %q", opts.Action)
	}
}

type partialE2BKeyConfig struct {
	E2B struct {
		APIKey string `yaml:"api_key"`
		APIURL string `yaml:"api_url"`
	} `yaml:"e2b"`
}

func resolveControlE2BEndpointAndKey(env controlEnvironment) (string, string) {
	apiKey := "e2b_0000000000000000000000000000000000000000"
	endpoint := ""
	if raw, err := os.ReadFile(env.configPath); err == nil {
		var parsed partialE2BKeyConfig
		if yaml.Unmarshal(raw, &parsed) == nil {
			if parsed.E2B.APIKey != "" {
				apiKey = parsed.E2B.APIKey
			}
			if parsed.E2B.APIURL != "" {
				endpoint = strings.TrimRight(parsed.E2B.APIURL, "/")
			}
		}
	}
	if endpoint == "" && env.state.Runtime != nil && env.state.Runtime.E2BPort > 0 {
		endpoint = fmt.Sprintf("http://127.0.0.1:%d", env.state.Runtime.E2BPort)
	}
	return endpoint, apiKey
}

func inspectEnvironmentSandboxesViaAPI(ctx context.Context, env controlEnvironment) ([]SandboxStatus, error) {
	endpoint, apiKey := resolveControlE2BEndpointAndKey(env)
	if endpoint == "" {
		return nil, fmt.Errorf("sandboxd e2b api endpoint is unavailable")
	}
	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint+"/v2/sandboxes", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-API-Key", apiKey)
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		return nil, fmt.Errorf("list sandboxes via e2b api: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("list sandboxes via e2b api returned status %d", resp.StatusCode)
	}
	var items []struct {
		SandboxID string            `json:"sandboxID"`
		State     string            `json:"state"`
		Metadata  map[string]string `json:"metadata"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&items); err != nil {
		return nil, fmt.Errorf("decode e2b sandboxes list: %w", err)
	}
	sandboxes := make([]SandboxStatus, 0, len(items))
	sandboxUUIDs := make([]string, 0, len(items))
	for _, item := range items {
		sandboxes = append(sandboxes, SandboxStatus{
			SandboxID:     item.SandboxID,
			ContainerID:   item.SandboxID,
			ContainerName: item.SandboxID,
			State:         item.State,
			EnvironmentID: item.Metadata["environment_id"],
			WorkID:        item.Metadata["work_id"],
			WorkspaceID:   item.Metadata["workspace_id"],
		})
		sandboxUUIDs = append(sandboxUUIDs, item.Metadata["oma_sandbox_uuid"])
	}
	enrichSandboxSessions(ctx, env, sandboxes, sandboxUUIDs)
	slices.SortFunc(sandboxes, func(a, b SandboxStatus) int {
		return strings.Compare(a.SandboxID, b.SandboxID)
	})
	return sandboxes, nil
}

func executeSandboxActionViaAPI(ctx context.Context, env controlEnvironment, sbx SandboxStatus, opts ControlOptions) (string, error) {
	endpoint, apiKey := resolveControlE2BEndpointAndKey(env)
	targetEndpoint := endpoint
	sendAPIKey := true
	var method, path, nextState string
	switch opts.Action {
	case "kill":
		method, path, nextState = http.MethodDelete, "/sandboxes/"+sbx.SandboxID, "removed"
	case "pause":
		method, path, nextState = http.MethodPost, "/sandboxes/"+sbx.SandboxID+"/pause", "paused"
		if sandboxdEndpoint := resolveSandboxdEndpoint(env.layout.RepoRoot); sandboxdEndpoint != "" {
			targetEndpoint = sandboxdEndpoint
			sendAPIKey = false
		}
	case "unpause":
		method, path, nextState = http.MethodPost, "/sandboxes/"+sbx.SandboxID+"/resume", "running"
		if sandboxdEndpoint := resolveSandboxdEndpoint(env.layout.RepoRoot); sandboxdEndpoint != "" {
			targetEndpoint = sandboxdEndpoint
			sendAPIKey = false
		}
	default:
		return "", fmt.Errorf("unsupported sandbox action %q", opts.Action)
	}
	if targetEndpoint == "" {
		return "", fmt.Errorf("sandboxd e2b api endpoint is unavailable")
	}
	reqCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, method, targetEndpoint+path, nil)
	if err != nil {
		return "", err
	}
	if sendAPIKey {
		req.Header.Set("X-API-Key", apiKey)
	}
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		return "", fmt.Errorf("e2b api %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nextState, nil
	}
	if opts.Action == "kill" && resp.StatusCode == http.StatusNotFound {
		return nextState, nil
	}
	return "", fmt.Errorf("e2b api %s %s returned %d: %s", method, path, resp.StatusCode, strings.TrimSpace(string(body)))
}

func deleteSandboxFromLocalGateway(ctx context.Context, env controlEnvironment, sandboxID string) {
	endpoint, apiKey := resolveControlE2BEndpointAndKey(env)
	if endpoint == "" || sandboxID == "" {
		return
	}
	reqCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodDelete, endpoint+"/sandboxes/"+sandboxID, nil)
	if err != nil {
		return
	}
	req.Header.Set("X-API-Key", apiKey)
	resp, err := (&http.Client{Timeout: 3 * time.Second}).Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
}

func runSandboxDuplicateExecute(ctx context.Context, env controlEnvironment, opts ControlOptions) ([]ControlTargetResult, string, error) {
	if !env.bound {
		return nil, "", fmt.Errorf("duplicate-execute requires a bound environment")
	}
	if opts.SessionID == "" {
		return nil, "", fmt.Errorf("duplicate-execute requires --session <session_id>")
	}
	copies := opts.Count
	if copies <= 0 {
		copies = 2
	}
	opCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cfg, database, err := openControlDB(opCtx, env)
	if err != nil {
		return nil, "", err
	}
	defer database.Close()
	execRecord, err := waitLatestSandboxExecution(opCtx, database, opts.SessionID, opts.CallID)
	if err != nil {
		return nil, "", err
	}
	conn, err := natsclient.Open(opCtx, cfg.NATS, slog.New(slog.DiscardHandler))
	if err != nil {
		return nil, "", err
	}
	defer conn.Close()
	if err := harnessworker.PublishDuplicateToolExecutions(opCtx, conn, execRecord, copies); err != nil {
		return nil, "", err
	}
	return []ControlTargetResult{{
		Kind:  "tool_execute",
		ID:    execRecord.ToolUUID,
		State: fmt.Sprintf("published_%d_duplicates", copies),
	}}, "", nil
}

func waitLatestSandboxExecution(ctx context.Context, database *db.DB, sessionID, callID string) (db.HarnessToolExecution, error) {
	deadline := time.Now().Add(5 * time.Second)
	for {
		execRecord, found, err := database.LatestSandboxToolExecutionBySessionExternalID(ctx, sessionID, callID)
		if err != nil {
			return db.HarnessToolExecution{}, err
		}
		if !found && callID != "" {
			execRecord, found, err = database.LatestSandboxToolExecutionBySessionExternalID(ctx, sessionID, "")
			if err != nil {
				return db.HarnessToolExecution{}, err
			}
		}
		if found {
			return execRecord, nil
		}
		if time.Now().After(deadline) {
			return db.HarnessToolExecution{}, fmt.Errorf("no sandbox tool execution found for session %s", sessionID)
		}
		select {
		case <-ctx.Done():
			return db.HarnessToolExecution{}, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}
