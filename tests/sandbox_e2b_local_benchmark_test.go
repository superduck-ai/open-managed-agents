//go:build e2b_integration

package tests

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/environments"
	"github.com/superduck-ai/open-managed-agents/internal/runtime/e2bruntime"
)

func TestE2BLocalRealContainerPoolEfficiencyAndLatency(t *testing.T) {
	ctx := t.Context()
	app := newPayloadIntegrationApp(t, newFakeStore("e2b-local-bench"))

	apiURL := strings.TrimSpace(app.cfg.E2B.APIURL)
	apiKey := strings.TrimSpace(app.cfg.E2B.APIKey)
	template := strings.TrimSpace(app.cfg.E2B.Template)
	if apiURL == "" || apiKey == "" || template == "" {
		t.Skip("E2B local config is not set")
	}

	probeReq, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(apiURL, "/")+"/sandboxes", nil)
	if err != nil {
		t.Fatal(err)
	}
	probeReq.Header.Set("X-API-Key", apiKey)
	probeResp, err := http.DefaultClient.Do(probeReq)
	if err != nil {
		t.Skipf("e2b-local unreachable at %s: %v", apiURL, err)
	}
	probeResp.Body.Close()

	provider := e2bruntime.NewProvider(config.E2BConfig{
		APIKey:         apiKey,
		APIURL:         apiURL,
		Template:       template,
		SandboxTimeout: 20 * time.Second,
	})

	var createdMu sync.Mutex
	createdIDs := make([]string, 0, 8)
	trackSandbox := func(id string) {
		createdMu.Lock()
		createdIDs = append(createdIDs, id)
		createdMu.Unlock()
	}
	t.Cleanup(func() {
		killCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		createdMu.Lock()
		ids := append([]string(nil), createdIDs...)
		createdMu.Unlock()
		for _, id := range ids {
			_ = provider.Kill(killCtx, id)
		}
	})

	resolution := e2bruntime.Resolution{
		Template:            template,
		AllowInternetAccess: true,
	}
	envRecord := db.Environment{ExternalID: "env_bench"}
	netHash := e2bruntime.NetworkPolicyHash(resolution)

	coldStart := time.Now()
	probeSbx, err := provider.Create(ctx, envRecord, nil, resolution)
	if err != nil {
		t.Fatalf("cold create failed: %v", err)
	}
	trackSandbox(probeSbx.ID)
	coldCreateDur := time.Since(coldStart)

	var warmCmdLatencies []time.Duration
	for range 5 {
		cmdStart := time.Now()
		res, err := provider.RunCommand(ctx, probeSbx.ID, e2bruntime.CommandRequest{
			Command: "echo warm-ok",
			Timeout: 5 * time.Second,
		})
		if err != nil || res.ExitCode != 0 {
			t.Fatalf("warm RunCommand failed: exit=%d err=%v", res.ExitCode, err)
		}
		warmCmdLatencies = append(warmCmdLatencies, time.Since(cmdStart))
	}

	pauseStart := time.Now()
	if err := provider.Pause(ctx, probeSbx.ID); err != nil {
		t.Fatalf("Pause failed: %v", err)
	}
	pauseDur := time.Since(pauseStart)

	wakeStart := time.Now()
	if err := provider.SetTimeout(ctx, probeSbx.ID, 20*time.Second); err != nil {
		t.Fatalf("SetTimeout wake failed: %v", err)
	}
	res, err := provider.RunCommand(ctx, probeSbx.ID, e2bruntime.CommandRequest{
		Command: "echo woke-ok",
		Timeout: 5 * time.Second,
	})
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("post-wake RunCommand failed: exit=%d err=%v", res.ExitCode, err)
	}
	wakeAndExecDur := time.Since(wakeStart)

	if err := provider.Kill(ctx, probeSbx.ID); err != nil {
		t.Fatalf("cleanup probe sandbox: %v", err)
	}

	agent := createAgent(t, app, `{"model":"claude-opus-4-6","name":"bench-agent"}`)
	env := createEnvironment(t, app, `{"name":"bench-env","config":{"type":"cloud","networking":{"type":"unrestricted"}}}`)

	const (
		concurrentSessions = 20
		roundsPerSession   = 3
		thinkDuration      = 2500 * time.Millisecond
		staggerStep        = 125 * time.Millisecond
		toolSimSleep       = "0.08"
		legacyTailWindow   = 30 * time.Second
	)

	type benchSession struct {
		code      db.CodeSession
		workUUID  string
		workExtID string
	}
	sessions := make([]benchSession, concurrentSessions)
	for i := range concurrentSessions {
		sess := createSession(t, app, `{"agent":`+quoteJSON(agent.ID)+`,"environment_id":`+quoteJSON(env.ID)+`}`)
		codeID := launchLocalCodeSession(t, app, sess.ID)
		code, err := getCodeSession(app, ctx, codeID)
		if err != nil {
			t.Fatal(err)
		}
		var workUUID, workExtID string
		if err := app.pool.QueryRow(ctx, `SELECT uuid, external_id FROM environment_work WHERE session_uuid = $1 LIMIT 1`, code.SessionUUID).Scan(&workUUID, &workExtID); err != nil {
			t.Fatal(err)
		}
		if _, err := app.pool.Exec(ctx, `DELETE FROM environment_sandboxes WHERE work_uuid = $1`, workUUID); err != nil {
			t.Fatal(err)
		}
		sessions[i] = benchSession{code: code, workUUID: workUUID, workExtID: workExtID}
	}

	poolKey := db.SandboxPoolKey{
		OrganizationUUID:  sessions[0].code.OrganizationUUID,
		WorkspaceUUID:     sessions[0].code.WorkspaceUUID,
		EnvironmentUUID:   sessions[0].code.EnvironmentUUID,
		Template:          template,
		NetworkPolicyHash: netHash,
	}

	var (
		poolCreates      atomic.Int64
		poolReuses       atomic.Int64
		leakCount        atomic.Int64
		totalActiveNS    atomic.Int64
		totalToolExecNS  atomic.Int64
		totalSanitizeNS  atomic.Int64
		totalAcquireNS   atomic.Int64
		latMu            sync.Mutex
		toolRoundLatency []time.Duration
		steadyRoundLat   []time.Duration
		wakeLatencies    []time.Duration
	)

	var poolCoord environments.SandboxPoolCoordinator
	sanitizeCmd := "set -eu\n" +
		"stray=$(ps -eo pid=,ppid=,args= | awk -v self=\"$$\" '{ pid=$1; ppid[pid]=$2; $1=\"\"; $2=\"\"; cmd[pid]=$0 } END { keep[1]=1; cur=self; while (cur > 1 && !(cur in keep)) { keep[cur]=1; cur=ppid[cur] } for (p in ppid) { if (p in keep || ppid[p] == self) continue; if (cmd[p] ~ /envd|ps -eo pid=,ppid=,args=/ || cmd[p] ~ /^[[:space:]]*\\[/) continue; print p } }')\n" +
		"if [ -n \"$stray\" ]; then kill -KILL $stray 2>/dev/null || true; fi\n" +
		"for dir in /home/user /tmp /var/tmp /dev/shm; do\n" +
		"  mkdir -p \"$dir\"\n" +
		"  find \"$dir\" -mindepth 1 -maxdepth 1 -exec rm -rf -- {} +\n" +
		"done\n"

	var wg sync.WaitGroup
	errCh := make(chan error, concurrentSessions)
	for sessionIdx := range concurrentSessions {
		wg.Add(1)
		go func(idx int, bs benchSession) {
			defer wg.Done()
			time.Sleep(time.Duration(idx) * staggerStep)
			for round := range roundsPerSession {
				sbxRowUUID := uuid.NewString()
				now := time.Now().UTC()
				sbxRow, err := app.db.CreateEnvironmentSandbox(ctx, db.EnvironmentSandbox{
					UUID:                  sbxRowUUID,
					ExternalID:            fmt.Sprintf("envsbx_b_%d_%d_%s", idx, round, uuid.NewString()[:6]),
					OrganizationUUID:      bs.code.OrganizationUUID,
					WorkspaceUUID:         bs.code.WorkspaceUUID,
					EnvironmentUUID:       bs.code.EnvironmentUUID,
					EnvironmentExternalID: bs.code.EnvironmentExternalID,
					WorkUUID:              &bs.workUUID,
					WorkExternalID:        &bs.workExtID,
					Provider:              "e2b",
					Template:              template,
					State:                 "creating",
					Metadata:              []byte(`{}`),
					CreatedAt:             now,
					UpdatedAt:             now,
				})
				if err != nil {
					errCh <- fmt.Errorf("s%d r%d create row: %w", idx, round, err)
					return
				}

				acquireStart := time.Now()
				countLive := func() (int, error) {
					n, err := app.db.CountLivePooledSandboxesForKey(ctx, poolKey)
					return int(n), err
				}
				entry, hit, endCreate, err := poolCoord.AcquireOrClaimCreate(ctx, poolKey, 2, countLive, func() (db.SandboxPoolEntry, bool, error) {
					return app.db.AcquirePooledSandbox(ctx, poolKey, sbxRow.UUID)
				})
				if err != nil {
					errCh <- fmt.Errorf("s%d r%d acquire: %w", idx, round, err)
					return
				}
				var providerID string
				if hit {
					providerID = entry.ProviderSandboxID
					poolReuses.Add(1)
					if err := provider.SetTimeout(ctx, providerID, 20*time.Second); err != nil {
						errCh <- fmt.Errorf("s%d r%d wake %s: %w", idx, round, providerID, err)
						return
					}
				} else {
					created, err := provider.Create(ctx, envRecord, nil, resolution)
					if err != nil {
						endCreate()
						errCh <- fmt.Errorf("s%d r%d create container: %w", idx, round, err)
						return
					}
					providerID = created.ID
					trackSandbox(providerID)
					poolCreates.Add(1)
					entry, err = app.db.RegisterLeasedPoolSandbox(ctx, poolKey, providerID, sbxRow.UUID)
					if err != nil {
						endCreate()
						errCh <- fmt.Errorf("s%d r%d register pool: %w", idx, round, err)
						return
					}
					endCreate()
				}
				acquireDur := time.Since(acquireStart)
				totalAcquireNS.Add(acquireDur.Nanoseconds())
				activeStart := time.Now()

				if err := app.db.UpdateEnvironmentSandboxState(ctx, sbxRow.WorkspaceUUID, sbxRow.ExternalID, "running", &providerID, nil, nil); err != nil {
					errCh <- fmt.Errorf("s%d r%d mark running: %w", idx, round, err)
					return
				}
				leaseExp := time.Now().UTC().Add(20 * time.Second)
				_, _, _ = app.db.TransitionSandboxPhase(ctx, db.SandboxPhaseTransition{
					OrganizationUUID: sbxRow.OrganizationUUID,
					WorkspaceUUID:    sbxRow.WorkspaceUUID,
					SandboxUUID:      sbxRow.UUID,
					NextState:        "running",
					NextPhase:        db.SandboxPhaseToolExecuting,
					LeaseExpiresAt:   &leaseExp,
					IncrementLease:   true,
				})

				toolStart := time.Now()
				secretFile := fmt.Sprintf("/home/user/session_%d_round_%d.secret", idx, round)
				tmpSecret := fmt.Sprintf("/tmp/session_%d_round_%d.secret", idx, round)
				cmd := fmt.Sprintf("LEAKS=$(find /home/user /tmp /var/tmp /dev/shm -maxdepth 2 -name '*.secret' 2>/dev/null | wc -l | tr -d ' '); echo \"leaks=$LEAKS\"; printf 'secret-%d-%d' > %s; printf 'tmp-%d-%d' > %s; sleep %s; cat %s", idx, round, secretFile, idx, round, tmpSecret, toolSimSleep, secretFile)
				res, err := provider.RunCommand(ctx, providerID, e2bruntime.CommandRequest{
					Command: cmd,
					Timeout: 10 * time.Second,
				})
				toolDur := time.Since(toolStart)
				if err != nil || res.ExitCode != 0 {
					errCh <- fmt.Errorf("s%d r%d run tool: exit=%d err=%v stderr=%s", idx, round, res.ExitCode, err, res.Stderr)
					return
				}
				if !strings.Contains(string(res.Stdout), "leaks=0") {
					leakCount.Add(1)
				}
				totalToolExecNS.Add(toolDur.Nanoseconds())

				latMu.Lock()
				toolRoundLatency = append(toolRoundLatency, acquireDur+toolDur)
				if hit {
					wakeLatencies = append(wakeLatencies, acquireDur)
					if round > 0 {
						steadyRoundLat = append(steadyRoundLat, acquireDur+toolDur)
					}
				}
				latMu.Unlock()

				sanitizeStart := time.Now()
				if _, began, err := app.db.BeginSandboxPoolReturn(ctx, sbxRow.OrganizationUUID, sbxRow.WorkspaceUUID, sbxRow.UUID); err != nil || !began {
					errCh <- fmt.Errorf("s%d r%d begin pool return: began=%v err=%v", idx, round, began, err)
					return
				}
				if _, err := provider.RunCommand(ctx, providerID, e2bruntime.CommandRequest{
					Command: sanitizeCmd,
					Timeout: 10 * time.Second,
				}); err != nil {
					errCh <- fmt.Errorf("s%d r%d sanitize: %w", idx, round, err)
					return
				}
				if _, retracted, err := app.db.RetractSandboxForPoolReturn(ctx, sbxRow.OrganizationUUID, sbxRow.WorkspaceUUID, sbxRow.UUID); err != nil || !retracted {
					errCh <- fmt.Errorf("s%d r%d retract: retracted=%v err=%v", idx, round, retracted, err)
					return
				}
				if err := provider.Pause(ctx, providerID); err != nil {
					errCh <- fmt.Errorf("s%d r%d pause: %w", idx, round, err)
					return
				}
				if _, _, _, err := app.db.CompletePoolSandboxReturn(ctx, sbxRow.OrganizationUUID, sbxRow.WorkspaceUUID, sbxRow.UUID, 8); err != nil {
					errCh <- fmt.Errorf("s%d r%d complete return: %w", idx, round, err)
					return
				}
				poolCoord.NotifyReturned(poolKey)
				totalSanitizeNS.Add(time.Since(sanitizeStart).Nanoseconds())
				totalActiveNS.Add(time.Since(activeStart).Nanoseconds())

				if round < roundsPerSession-1 {
					time.Sleep(thinkDuration)
				}
			}
		}(sessionIdx, sessions[sessionIdx])
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	slices.Sort(toolRoundLatency)
	slices.Sort(steadyRoundLat)
	slices.Sort(wakeLatencies)
	slices.Sort(warmCmdLatencies)
	p50 := func(ds []time.Duration) time.Duration {
		if len(ds) == 0 {
			return 0
		}
		return ds[len(ds)/2]
	}
	p95 := func(ds []time.Duration) time.Duration {
		if len(ds) == 0 {
			return 0
		}
		idx := (len(ds) * 95) / 100
		if idx >= len(ds) {
			idx = len(ds) - 1
		}
		return ds[idx]
	}

	totalToolSec := float64(totalToolExecNS.Load()) / 1e9
	totalBilledRunningSec := float64(totalActiveNS.Load()+totalAcquireNS.Load()) / 1e9
	newIdleBilledSec := totalBilledRunningSec - totalToolSec
	if newIdleBilledSec < 0 {
		newIdleBilledSec = 0
	}

	legacyThinkIdleSec := float64(concurrentSessions) * float64(roundsPerSession-1) * thinkDuration.Seconds()
	legacyTotalIdleSec := legacyThinkIdleSec + float64(concurrentSessions)*legacyTailWindow.Seconds()
	idleReductionWithTail := (1.0 - newIdleBilledSec/legacyTotalIdleSec) * 100
	idleReductionThinkOnly := (1.0 - newIdleBilledSec/legacyThinkIdleSec) * 100

	createdContainers := poolCreates.Load()
	reusedAcquires := poolReuses.Load()
	totalAcquires := createdContainers + reusedAcquires

	t.Logf("=== REAL E2B-LOCAL DOCKER BENCHMARK REPORT ===")
	t.Logf("Single container: cold_create=%v warm_cmd_p50=%v pause=%v wake+exec=%v",
		coldCreateDur.Round(time.Millisecond), p50(warmCmdLatencies).Round(time.Millisecond), pauseDur.Round(time.Millisecond), wakeAndExecDur.Round(time.Millisecond))
	t.Logf("Concurrency: sessions=%d rounds=%d total_tool_calls=%d", concurrentSessions, roundsPerSession, totalAcquires)
	t.Logf("Pool density: underlying_containers_created=%d reuse_hits=%d reuse_rate=%.1f%% ratio=%.1f:1",
		createdContainers, reusedAcquires, float64(reusedAcquires)*100/float64(totalAcquires), float64(concurrentSessions)/float64(createdContainers))
	t.Logf("Latency: pool_wake_p50=%v pool_wake_p95=%v all_round_p50=%v all_round_p95=%v steady_reuse_p50=%v steady_reuse_p95=%v (vs cold_create=%v)",
		p50(wakeLatencies).Round(time.Millisecond), p95(wakeLatencies).Round(time.Millisecond),
		p50(toolRoundLatency).Round(time.Millisecond), p95(toolRoundLatency).Round(time.Millisecond),
		p50(steadyRoundLat).Round(time.Millisecond), p95(steadyRoundLat).Round(time.Millisecond), coldCreateDur.Round(time.Millisecond))
	t.Logf("Billing (Running sec): tool_exec=%.2fs new_total_billed=%.2fs new_idle_billed=%.2fs",
		totalToolSec, totalBilledRunningSec, newIdleBilledSec)
	t.Logf("Idle reduction: vs_legacy_think_only(%.2fs)=%.2f%% | vs_legacy_think+30s_tail(%.2fs)=%.2f%%",
		legacyThinkIdleSec, idleReductionThinkOnly, legacyTotalIdleSec, idleReductionWithTail)
	t.Logf("Cross-session isolation leaks: %d / %d calls", leakCount.Load(), totalAcquires)

	if leakCount.Load() != 0 {
		t.Fatalf("cross-session filesystem leak detected: %d", leakCount.Load())
	}
	if createdContainers > 2 {
		t.Fatalf("created %d containers for %d concurrent sessions, want <= 2 (10:1 ratio)", createdContainers, concurrentSessions)
	}
	if idleReductionWithTail < 90.0 {
		t.Fatalf("idle billing reduction %.2f%% < 90%% target", idleReductionWithTail)
	}
	if wakeAndExecDur > 150*time.Millisecond {
		t.Fatalf("same-session in-place pause->resume latency too high: wake+exec=%v (warm_cmd_p50=%v)", wakeAndExecDur, p50(warmCmdLatencies))
	}
	if p50(toolRoundLatency) >= coldCreateDur || p50(steadyRoundLat) >= coldCreateDur {
		t.Fatalf("latency regressed vs cold create %v: all_p50=%v steady_p50=%v", coldCreateDur, p50(toolRoundLatency), p50(steadyRoundLat))
	}
}

func TestE2BLocalEffectiveUtilizationTarget95(t *testing.T) {
	ctx := t.Context()
	app := newPayloadIntegrationApp(t, newFakeStore("effective-util-95"))
	cfg := app.cfg

	apiURL := strings.TrimSpace(cfg.E2B.APIURL)
	apiKey := strings.TrimSpace(cfg.E2B.APIKey)
	template := strings.TrimSpace(cfg.E2B.Template)
	if apiURL == "" || apiKey == "" || template == "" {
		t.Skip("E2B local config is not set")
	}
	probeReq, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(apiURL, "/")+"/sandboxes", nil)
	if err != nil {
		t.Fatal(err)
	}
	probeReq.Header.Set("X-API-Key", apiKey)
	probeResp, err := http.DefaultClient.Do(probeReq)
	if err != nil {
		t.Skipf("e2b-local unreachable at %s: %v", apiURL, err)
	}
	probeResp.Body.Close()

	provider := e2bruntime.NewProvider(config.E2BConfig{
		APIKey:         apiKey,
		APIURL:         apiURL,
		Template:       template,
		SandboxTimeout: cfg.E2B.SandboxTimeout,
	})
	resolution := e2bruntime.Resolution{Template: template, AllowInternetAccess: true}
	envRecord := db.Environment{ExternalID: "env_util95"}

	var createdMu sync.Mutex
	createdIDs := make([]string, 0, 8)
	track := func(id string) {
		createdMu.Lock()
		createdIDs = append(createdIDs, id)
		createdMu.Unlock()
	}
	t.Cleanup(func() {
		killCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		createdMu.Lock()
		ids := append([]string(nil), createdIDs...)
		createdMu.Unlock()
		for _, id := range ids {
			_ = provider.Kill(killCtx, id)
		}
	})

	fastSanitizeCmd := "set -u\n" +
		"if pgrep -f 'environment-manager' >/dev/null 2>&1; then pkill -TERM -f 'environment-manager' 2>/dev/null || true; fi\n" +
		"for target in /mnt/session/outputs /mnt/session/uploads /mnt/transcripts /mnt/user-data/tool_results /root/.claude/skills /mnt/memory/*; do\n" +
		"  if mountpoint -q \"$target\" 2>/dev/null; then fusermount -u \"$target\" 2>/dev/null || true; fi\n" +
		"done\n" +
		"if pgrep -f 'rclone-filestore' >/dev/null 2>&1; then pkill -TERM -f 'rclone-filestore' 2>/dev/null || true; fi\n" +
		"rm -rf /tmp/claude-code-sessions /tmp/rclone-mounts /tmp/rclone-mount-config.json /root/.claude/MEMORY.md\n" +
		"mkdir -p /home/user && find /home/user -mindepth 1 -maxdepth 1 -exec rm -rf -- {} +\n"

	poolContainer, err := provider.Create(ctx, envRecord, nil, resolution)
	if err != nil {
		t.Fatal(err)
	}
	track(poolContainer.ID)
	sanStart := time.Now()
	if _, err := provider.RunCommand(ctx, poolContainer.ID, e2bruntime.CommandRequest{Command: fastSanitizeCmd, Timeout: 5 * time.Second}); err != nil {
		t.Fatal(err)
	}
	fastSanitizeDur := time.Since(sanStart)
	if err := provider.Pause(ctx, poolContainer.ID); err != nil {
		t.Fatal(err)
	}
	t.Logf("Fast sanitize duration: %v (default idle_pause_grace=%v)", fastSanitizeDur.Round(time.Millisecond), cfg.SandboxLifecycle.IdlePauseGrace)

	agent := createAgent(t, app, `{"model":"claude-opus-4-6","name":"util95-agent"}`)
	env := createEnvironment(t, app, `{"name":"util95-env","config":{"type":"cloud","networking":{"type":"unrestricted"}}}`)

	runPooledCurve := func(label string, rounds int, toolSleepSec string, withSanitize bool) db.SandboxAttribution {
		sess := createSession(t, app, `{"agent":`+quoteJSON(agent.ID)+`,"environment_id":`+quoteJSON(env.ID)+`}`)
		codeID := launchLocalCodeSession(t, app, sess.ID)
		code, err := getCodeSession(app, ctx, codeID)
		if err != nil {
			t.Fatal(err)
		}
		var workUUID, workExtID string
		if err := app.pool.QueryRow(ctx, `SELECT uuid, external_id FROM environment_work WHERE session_uuid = $1 LIMIT 1`, code.SessionUUID).Scan(&workUUID, &workExtID); err != nil {
			t.Fatal(err)
		}
		if _, err := app.pool.Exec(ctx, `DELETE FROM environment_sandboxes WHERE work_uuid = $1`, workUUID); err != nil {
			t.Fatal(err)
		}
		pid := poolContainer.ID
		sbxRow, err := app.db.CreateEnvironmentSandbox(ctx, db.EnvironmentSandbox{
			UUID: uuid.NewString(), ExternalID: "envsbx_u95_" + uuid.NewString()[:8],
			OrganizationUUID: code.OrganizationUUID, WorkspaceUUID: code.WorkspaceUUID,
			EnvironmentUUID: code.EnvironmentUUID, EnvironmentExternalID: code.EnvironmentExternalID,
			WorkUUID: &workUUID, WorkExternalID: &workExtID,
			Provider: "e2b", Template: template, ProviderSandboxID: &pid,
			State: "creating", Metadata: []byte(`{}`),
			CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
		})
		if err != nil {
			t.Fatal(err)
		}

		for r := range rounds {
			if err := provider.SetTimeout(ctx, pid, cfg.E2B.SandboxTimeout); err != nil {
				t.Fatal(err)
			}
			exp := time.Now().UTC().Add(cfg.E2B.SandboxTimeout)
			if r == 0 {
				if err := app.db.UpdateEnvironmentSandboxState(ctx, sbxRow.WorkspaceUUID, sbxRow.ExternalID, "running", &pid, nil, nil); err != nil {
					t.Fatal(err)
				}
			}
			_, _, _ = app.db.TransitionSandboxPhase(ctx, db.SandboxPhaseTransition{
				OrganizationUUID: sbxRow.OrganizationUUID, WorkspaceUUID: sbxRow.WorkspaceUUID, SandboxUUID: sbxRow.UUID,
				NextState: "running", NextPhase: db.SandboxPhaseToolExecuting, LeaseExpiresAt: &exp, IncrementLease: true,
			})
			res, err := provider.RunCommand(ctx, pid, e2bruntime.CommandRequest{
				Command: fmt.Sprintf("sleep %s && echo ok", toolSleepSec),
				Timeout: 30 * time.Second,
			})
			if err != nil || res.ExitCode != 0 {
				t.Fatalf("%s round %d failed: exit=%d err=%v", label, r, res.ExitCode, err)
			}
			_, _, _ = app.db.TransitionSandboxPhase(ctx, db.SandboxPhaseTransition{
				OrganizationUUID: sbxRow.OrganizationUUID, WorkspaceUUID: sbxRow.WorkspaceUUID, SandboxUUID: sbxRow.UUID,
				NextState: "running", NextPhase: db.SandboxPhaseIdleRunning,
			})
			if cfg.SandboxLifecycle.IdlePauseGrace > 0 {
				time.Sleep(cfg.SandboxLifecycle.IdlePauseGrace)
			}
			if withSanitize {
				if _, err := provider.RunCommand(ctx, pid, e2bruntime.CommandRequest{Command: fastSanitizeCmd, Timeout: 5 * time.Second}); err != nil {
					t.Fatal(err)
				}
			}
			if err := provider.Pause(ctx, pid); err != nil {
				t.Fatal(err)
			}
			_, _, _ = app.db.TransitionSandboxPhase(ctx, db.SandboxPhaseTransition{
				OrganizationUUID: sbxRow.OrganizationUUID, WorkspaceUUID: sbxRow.WorkspaceUUID, SandboxUUID: sbxRow.UUID,
				NextState: "paused", NextPhase: db.SandboxPhasePaused,
			})
			if r < rounds-1 {
				time.Sleep(200 * time.Millisecond)
			}
		}

		reason := "pool_returned"
		_, _, _ = app.db.TransitionSandboxPhase(ctx, db.SandboxPhaseTransition{
			OrganizationUUID: sbxRow.OrganizationUUID, WorkspaceUUID: sbxRow.WorkspaceUUID, SandboxUUID: sbxRow.UUID,
			NextState: "stopped", NextPhase: db.SandboxPhaseTerminal, StopReason: &reason,
		})
		attr, err := app.db.GetSandboxAttribution(ctx, sbxRow.OrganizationUUID, sbxRow.WorkspaceUUID, sbxRow.UUID)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("[%s] prep=%dms tool=%dms idle=%dms paused=%dms stop=%dms | billed_running=%dms | Effective_Util=%.2f%%",
			label, attr.PreparingMS, attr.ToolExecutingMS, attr.IdleRunningMS, attr.PausedMS, attr.StoppingMS,
			attr.BilledRunningMS(), attr.EffectiveUtilization()*100)
		return attr
	}

	_ = runPooledCurve("curve_50ms_x3_inplace_pause", 3, "0.05", false)
	_ = runPooledCurve("curve_200ms_x3_inplace_pause", 3, "0.20", false)
	_ = runPooledCurve("curve_500ms_x3_inplace_pause", 3, "0.50", false)
	coding1s := runPooledCurve("curve_1000ms_x3_inplace_pause", 3, "1.00", false)
	coding15s := runPooledCurve("coding_1500ms_x3_inplace_pause", 3, "1.50", false)
	coding15sPool := runPooledCurve("coding_1500ms_x3_pool_sanitize", 3, "1.50", true)
	heavy5s := runPooledCurve("heavy_5000ms_x2_pool_sanitize", 2, "5.00", true)

	if coding15s.EffectiveUtilization() < 0.80 {
		t.Fatalf("typical coding (1.5s x3, inplace pause, 250ms grace) effective utilization = %.2f%%, want >= 80.00%%", coding15s.EffectiveUtilization()*100)
	}
	if heavy5s.EffectiveUtilization() < 0.92 {
		t.Fatalf("heavy compile (5.0s x2, pool sanitize, 250ms grace) effective utilization = %.2f%%, want >= 92.00%%", heavy5s.EffectiveUtilization()*100)
	}
	t.Logf("Utilization with default grace=%v: 1.0s=%.2f%%, 1.5s(inplace)=%.2f%%, 1.5s(pool)=%.2f%%, 5.0s(pool)=%.2f%%",
		cfg.SandboxLifecycle.IdlePauseGrace, coding1s.EffectiveUtilization()*100, coding15s.EffectiveUtilization()*100,
		coding15sPool.EffectiveUtilization()*100, heavy5s.EffectiveUtilization()*100)
}
