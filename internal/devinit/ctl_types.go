package devinit

import (
	"fmt"
	"io"
	"strings"
	"syscall"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/harnessworker"
)

const (
	WorkerReplicaCount     = 3
	ToolWorkerReplicaCount = 1
	defaultControlTimeout  = 60 * time.Second
	defaultStopTimeout     = 30 * time.Second
)

type ControlOptions struct {
	Worktree       string
	Resource       string
	Action         string
	Instance       int
	PID            int
	Port           int
	SessionID      string
	SandboxID      string
	Service        string
	All            bool
	Signal         string
	SignalExplicit bool
	ReuseBuild     bool
	ContainerOnly  bool
	JSON           bool
	Timeout        time.Duration
	CallID         string
	Count          int
	Slug           string
	BaseURL        string
	Model          string
	APIKey         string
	Backend        string
}

type ServerReplicaStatus struct {
	Instance    int    `json:"instance"`
	Port        int    `json:"port,omitempty"`
	PID         int    `json:"pid,omitempty"`
	LauncherPID int    `json:"launcher_pid,omitempty"`
	HerdrPane   string `json:"herdr_pane,omitempty"`
	State       string `json:"state"`
	Ready       bool   `json:"ready"`
}

type WorkerReplicaStatus struct {
	Instance          int                              `json:"instance"`
	Kind              string                           `json:"kind"`
	PID               int                              `json:"pid,omitempty"`
	LauncherPID       int                              `json:"launcher_pid,omitempty"`
	HerdrPane         string                           `json:"herdr_pane,omitempty"`
	WorkerID          string                           `json:"worker_id,omitempty"`
	MCPWorkerUUID     string                           `json:"mcp_worker_uuid,omitempty"`
	State             string                           `json:"state"`
	Ready             bool                             `json:"ready"`
	ActiveLoops       int                              `json:"active_loops"`
	ActiveMCPCalls    int                              `json:"active_mcp_calls,omitempty"`
	ActiveSessions    []string                         `json:"active_sessions,omitempty"`
	RecentSessions    []string                         `json:"recent_sessions,omitempty"`
	SessionTimestamps map[string]int64                 `json:"session_timestamps,omitempty"`
	HistoryCache      *harnessworker.HistoryCacheStats `json:"history_cache,omitempty"`
	ActiveTurns       []string                         `json:"active_turns,omitempty"`
}

type SandboxStatus struct {
	SandboxID     string `json:"sandbox_id"`
	ContainerID   string `json:"container_id"`
	ContainerName string `json:"container_name"`
	State         string `json:"state"`
	SessionID     string `json:"session_id,omitempty"`
	CodeSessionID string `json:"code_session_id,omitempty"`
	WorkID        string `json:"work_id,omitempty"`
	EnvironmentID string `json:"environment_id,omitempty"`
	WorkspaceID   string `json:"workspace_id,omitempty"`
}

type ControlStatusReport struct {
	Worktree    string                `json:"worktree"`
	Enabled     bool                  `json:"enabled"`
	Name        string                `json:"name,omitempty"`
	EnvID       string                `json:"env_id,omitempty"`
	APIURL      string                `json:"api_url,omitempty"`
	LBPort      int                   `json:"lb_port,omitempty"`
	LBHealthy   bool                  `json:"lb_healthy"`
	WorkerMode  string                `json:"worker_mode"`
	Servers     []ServerReplicaStatus `json:"servers"`
	Workers     []WorkerReplicaStatus `json:"workers"`
	ToolWorkers []WorkerReplicaStatus `json:"tool_workers,omitempty"`
	Sandboxes   []SandboxStatus       `json:"sandboxes"`
}

type ControlTargetResult struct {
	Kind        string `json:"kind"`
	Instance    int    `json:"instance,omitempty"`
	ID          string `json:"id,omitempty"`
	PreviousPID int    `json:"previous_pid,omitempty"`
	CurrentPID  int    `json:"current_pid,omitempty"`
	Port        int    `json:"port,omitempty"`
	State       string `json:"state"`
}

type ControlActionReport struct {
	Worktree  string                `json:"worktree"`
	EnvName   string                `json:"env_name,omitempty"`
	Resource  string                `json:"resource"`
	Action    string                `json:"action"`
	Signal    string                `json:"signal,omitempty"`
	ElapsedMs int64                 `json:"elapsed_ms"`
	Targets   []ControlTargetResult `json:"targets"`
}

func ParseControlSignal(raw string, defaultKill bool) (syscall.Signal, string, error) {
	cleaned := strings.ToUpper(strings.TrimSpace(raw))
	if cleaned == "" {
		if defaultKill {
			return syscall.SIGKILL, "KILL", nil
		}
		return syscall.SIGTERM, "TERM", nil
	}
	cleaned = strings.TrimPrefix(cleaned, "SIG")
	switch cleaned {
	case "KILL", "9":
		return syscall.SIGKILL, "KILL", nil
	case "TERM", "15":
		return syscall.SIGTERM, "TERM", nil
	case "INT", "2":
		return syscall.SIGINT, "INT", nil
	default:
		return 0, "", fmt.Errorf("unsupported signal %q (use KILL or TERM)", raw)
	}
}

func WriteControlStatus(report ControlStatusReport, out io.Writer) error {
	fmt.Fprintf(out, "worktree: %s\n", report.Worktree)
	if report.Enabled {
		fmt.Fprintf(out, "environment: %s (%s)\n", report.Name, report.EnvID)
		fmt.Fprintf(out, "api_url: %s (lb=:%d healthy=%t)\n", report.APIURL, report.LBPort, report.LBHealthy)
	} else {
		fmt.Fprintf(out, "environment: unbound\n")
	}
	fmt.Fprintf(out, "worker_mode: %s\n", report.WorkerMode)
	for _, srv := range report.Servers {
		fmt.Fprintf(out, "server-%d: state=%s ready=%t port=%d pid=%d launcher=%d pane=%s\n",
			srv.Instance, srv.State, srv.Ready, srv.Port, srv.PID, srv.LauncherPID, dashIfEmpty(srv.HerdrPane))
	}
	var latestLoad *harnessworker.HistoryLoadObservation
	latestWorker := 0
	for _, wrk := range report.Workers {
		sessions := "-"
		if len(wrk.ActiveSessions) > 0 {
			sessions = strings.Join(wrk.ActiveSessions, ",")
		}
		cacheSummary := formatWorkerCacheSummary(wrk.HistoryCache)
		fmt.Fprintf(out, "%s-%d: state=%s ready=%t pid=%d launcher=%d loops=%d mcp=%d cache=%s sessions=%s pane=%s\n",
			wrk.Kind, wrk.Instance, wrk.State, wrk.Ready, wrk.PID, wrk.LauncherPID,
			wrk.ActiveLoops, wrk.ActiveMCPCalls, cacheSummary, sessions, dashIfEmpty(wrk.HerdrPane))
		if wrk.HistoryCache != nil && wrk.HistoryCache.LastLoad != nil {
			cand := wrk.HistoryCache.LastLoad
			if latestLoad == nil || cand.ObservedAt.After(latestLoad.ObservedAt) {
				latestLoad = cand
				latestWorker = wrk.Instance
			}
		}
	}
	for _, wrk := range report.ToolWorkers {
		fmt.Fprintf(out, "%s-%d: state=%s ready=%t pid=%d launcher=%d mcp=%d pane=%s\n",
			wrk.Kind, wrk.Instance, wrk.State, wrk.Ready, wrk.PID, wrk.LauncherPID, wrk.ActiveMCPCalls, dashIfEmpty(wrk.HerdrPane))
	}
	if latestLoad != nil {
		fmt.Fprintf(out, "last_resume: worker=%d source=%s sync=%s reused_msgs=%d pg_rows=%d tail_seq=%d elapsed_us=%d thread=%s\n",
			latestWorker, latestLoad.Source, latestLoad.SyncMode, latestLoad.ReusedMsgs,
			latestLoad.PGRowsFetched, latestLoad.TailSeq, latestLoad.ElapsedUs, dashIfEmpty(latestLoad.ThreadUUID))
	}
	for _, sbx := range report.Sandboxes {
		fmt.Fprintf(out, "sandbox %s: state=%s container=%s session=%s work=%s\n",
			sbx.SandboxID, sbx.State, sbx.ContainerName, dashIfEmpty(sbx.SessionID), dashIfEmpty(sbx.WorkID))
	}
	return nil
}

func WriteControlAction(report ControlActionReport, out io.Writer) error {
	header := fmt.Sprintf("%s %s", report.Resource, report.Action)
	if report.Signal != "" {
		header += " (" + report.Signal + ")"
	}
	fmt.Fprintf(out, "%s completed in %dms\n", header, report.ElapsedMs)
	for _, target := range report.Targets {
		label := target.Kind
		if target.Instance > 0 {
			label = fmt.Sprintf("%s-%d", target.Kind, target.Instance)
		} else if target.ID != "" {
			label = fmt.Sprintf("%s %s", target.Kind, target.ID)
		}
		fmt.Fprintf(out, "  %s: state=%s prev_pid=%d pid=%d port=%d\n",
			label, target.State, target.PreviousPID, target.CurrentPID, target.Port)
	}
	return nil
}

func dashIfEmpty(val string) string {
	if val == "" {
		return "-"
	}
	return val
}

func formatWorkerCacheSummary(stats *harnessworker.HistoryCacheStats) string {
	if stats == nil {
		return "-"
	}
	return fmt.Sprintf("L1:%d/L2:%d/Delta:%d/Cold:%d(reused=%d,pg_rows=%d,mem=%s,disk=%s/%df)",
		stats.L1Hits, stats.L2Hydrations, stats.DeltaSyncs, stats.ColdLoads,
		stats.ReusedMessages, stats.PGRowsFetched,
		formatCompactBytes(stats.MemoryBytes), formatCompactBytes(stats.DiskBytes), stats.DiskEntries)
}

func formatCompactBytes(size int64) string {
	switch {
	case size >= 1<<20:
		return fmt.Sprintf("%.1fMiB", float64(size)/float64(1<<20))
	case size >= 1<<10:
		return fmt.Sprintf("%.1fKiB", float64(size)/float64(1<<10))
	default:
		return fmt.Sprintf("%dB", size)
	}
}
