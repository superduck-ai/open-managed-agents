package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

func writeJSON(path string, value any) error {
	b, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0600)
}

func instrument(path string, loss, compact bool) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	edits := map[string]string{"import (": `import (
 "github.com/superduck-ai/open-managed-agents/cmd/harness-bench/probe"`}
	if path == directPath || path == ledgerPath {
		ledgerEdits(path, edits)
	} else if strings.HasSuffix(path, toolWorkerPath) {
		toolLossEdits(edits)
	} else if filepath.Base(path) == "cloud_harness_turns.go" {
		edits = map[string]string{"watermark, err := claimResultWatermark(ctx, executor, ref, claimed)": `if window,ok:=ctx.(interface{PauseClaim(string)});ok{window.PauseClaim("claim-cancel")}
 watermark, err := claimResultWatermark(ctx, executor, ref, claimed)`}
		edits["return claim, claimFailure(ctx, phase, err)"] = `if window,ok:=ctx.(interface{PauseClaim(string)});ok&&err==nil&&claim.Lease.Epoch>0{
 window.PauseClaim("claim-committed")
 err=ctx.Err()
 }
 return claim,claimFailure(ctx,phase,err)`
		anchor := "func (d *DB) ReleaseHarnessTurn(ctx context.Context, lease HarnessTurnLease) error {"
		edits[anchor] = anchor + `
 if window,ok:=ctx.(interface{ReleaseLocked()});ok{
 lockCtx,stop:=context.WithTimeout(context.WithoutCancel(ctx),10*time.Second)
 defer stop()
 blocker,err:=d.mapperDB.BeginTx(lockCtx,nil)
 if err!=nil{return err}
 defer blocker.Rollback()
 if _,found,err:=NewCloudHarnessMapper(blocker).LockCurrentTurn(lockCtx,lease.Ref);err!=nil||!found{return ErrNotFound}
 window.ReleaseLocked()
 }`
	} else if file := filepath.Base(path); file == "serve.go" || file == "main.go" {
		shutdownEdits(file, edits)
	} else if file == "worker.go" {
		anchor := "claim, err := w.database.ClaimHarnessTurn(ctx, ref, work, tokenHash, time.Now().Add(leaseDuration))"
		start := "ref, work := delivery.Turn, delivery.claim(message != nil)"
		edits[start] = "received:=time.Now();" + start
		edits["w.runWork(ctx, message, ref, work, delivery, loop)"] = "w.runWork(ctx, message, ref, work, delivery, loop,received)"
		edits["input deliveryEnvelope, loop *deliveryLoop)"] = "input deliveryEnvelope, loop *deliveryLoop,received time.Time)"
		edits[anchor] = `ctx=probe.ClaimContext(ctx,message,ref)
 probe.Trace(message,"claim_start",nil)
 ` + anchor
		registered := "defer w.registry.Track(claim.CodeSession.SessionExternalID, claim.Lease, tokenHash)()\n\t}"
		edits[registered] = registered + `
 probe.Trace(message,"claim_end",err)
 benchDelay:=probe.Delivery(message,input.resumeKind(),ref,claim,err,received,retryDelay)
 if err==nil{probe.ArmFence(w.database,claim)}`
		renew := "err := w.database.RenewHarnessTurn(ctx, lease, time.Now().Add(leaseDuration))"
		edits[renew] = renew + "\n probe.PartitionRenewal(lease,err);if err==nil{probe.Mark(\"renewed\")}"
		edits["shutdown := result.shutdownModel(ctx, claim)"] = `probe.Trace(message,"settle",result.runErr)
 shutdown := result.shutdownModel(ctx, claim)`
		edits["task, state, err := w.database.HarnessTurnTask(ctx, lease.Ref)"] = `task, state, err := w.database.HarnessTurnTask(ctx, lease.Ref)
 probe.Trace(message,"task_read",err)`
		edits["settledState, runErr = w.executeWork(withControlWatcher(runCtx, watcher), claim, token, input)"] = `if probe.PauseBeforeWork(runCtx,claim.Lease) {
 runErr=runCtx.Err()
 }else{settledState,runErr=w.executeWork(withControlWatcher(runCtx,watcher),claim,token,input)}`
		edits["return w.database.ReleaseHarnessTurn(ctx, lease)"] = `probe.Trace(message,"release_start",nil)
 releaseCtx:=probe.ReleaseContext(ctx,message,lease)
 err := w.database.ReleaseHarnessTurn(releaseCtx, lease)
 probe.ReleaseResult(releaseCtx,err)
 probe.Trace(message,"release_end",err)
 return err`
		edits["return nil, w.handoffDelivery(ctx, message, ref, err)"] = `if message==nil{return nil, w.handoffDelivery(ctx, message, ref, err)};if probe.FixedShutdown(){return nil,redeliver(message,err)}
 return nil,handoffModel(probe.HandoffMessage{Msg:message,Lease:db.HarnessTurnLease{Ref:ref}},err)`
		edits["return nil, w.redeliverDelivery(ctx, message, ref, retryDelay, err)\n\t}\n\tif len(claim.StatusEvents) > 0"] = `return nil,w.redeliverDelivery(ctx,message,ref,benchDelay,err)
 }
 if len(claim.StatusEvents) > 0`
		edits["return nil, w.handoffDelivery(ctx, message, lease.Ref, runErr)"] = `probe.Send("released",lease,0)
 if message==nil{return nil, w.handoffDelivery(ctx, message, lease.Ref, runErr)};if probe.FixedShutdown(){return nil,redeliver(message,runErr)}
 return nil, handoffModel(probe.HandoffMessage{Msg:message, Lease:lease},runErr)`
		ack := "\n\tif err := ackMessage(ctx, message); err != nil {"
		edits[ack] = `
 if message==nil {probe.DirectEnd(ref,state)} else if state=="completed" { probe.Send("F07",db.HarnessTurnLease{Ref:ref},0) }
 ` + ack
		if !loss {
			done := "w.logger.InfoContext(ctx, \"harness turn acknowledged\""
			edits[done] = `if message!=nil&&state=="completed"{probe.Send("global-ack",db.HarnessTurnLease{Ref:ref},0)}
 ` + done
		}
	} else if filepath.Base(path) == "cloud_harness.go" {
		edits["return h.db.RecordHarnessModelEvents(ctx, lease, codeSession, phase, events, committed)"] = `stored,saveErr:=h.db.RecordHarnessModelEvents(ctx, lease, codeSession, phase, events, committed)
 if saveErr==nil&&phase==db.HarnessModelEnd{probe.Send("model-commit",lease,0)}
 return stored,saveErr`
		if compact {
			anchor := "return h.db.RecordHarnessModelEvents(ctx, lease, codeSession, phase, events, committed)"
			edits[anchor] = `stored,saveErr:=h.db.RecordHarnessModelEvents(ctx,lease,codeSession,phase,events,committed)
 if saveErr==nil&&committed!=nil&&committed.StepSummary!=nil&&probe.DropReply("compact-saved",lease){
 probe.Send("compact-reply-lost",lease,0)
 return nil,context.DeadlineExceeded
 }
 return stored,saveErr`
		}
	} else if filepath.Base(path) == "model_stream.go" {
		edits["committed = true"] = `committed = true
 probe.Send("model-commit",req.claim.Lease,0)`
	} else if filepath.Base(path) == "compaction_extensions.go" {
		anchor := "if w.historyCache != nil {\n\t\tw.historyCache.EvictThread(string(event.ThreadID))\n\t}"
		edits[anchor] = `probe.Send("F12-after",exec.params.claim.Lease,0)
 ` + anchor
	} else if filepath.Base(path) == "mcp_proxy.go" {
		anchor := "transport := h.mcpProxyTransport"
		edits[anchor] = anchor + `
 if local:=probe.LocalMCP(target);local!=nil{transport=local}`
	} else {
		dispatch := `s.runImmediateOutboxStep("harness turn publication failed", func(ctx context.Context) error {
			return s.publishDispatchableHarnessTurnsWithRoute(ctx, true, scope)
		})`
		edits["go "+dispatch] = "if probe.GlobalScan(){scope=nil};probe.Dispatch(func(){" + dispatch + "})"
		scan := "func (s *Service) publishDispatchableHarnessTurnsWithRoute(ctx context.Context, allowDirect bool, scope *db.HarnessTurnRef) error {"
		edits[scan] = scan + "\n defer probe.StartScan()()"
		wake := "func (s *Service) publishHarnessWake(ctx context.Context, input db.HarnessWake, allowDirect bool) error {"
		edits[wake] = wake + `
 if input.Kind==db.HarnessSubagentResult {probe.Send("F13",db.HarnessTurnLease{Ref:input.Turn},0)}`
		publish := "directAccepted, err := sendHarnessInput(ctx, s.harnessInputs(session), inputMessage, ref.UUID, allowDirect)"
		edits[publish] = `probe.Send("F01",db.HarnessTurnLease{Ref:ref},0)
 ` + publish
		accepted := "if directAccepted {\n\t\treturn nil\n\t}\n\treturn markPublished(ctx, ref)"

		edits[accepted] = `if directAccepted {probe.Send("accepted",db.HarnessTurnLease{Ref:ref},0);return nil}
 probe.Send("F02",db.HarnessTurnLease{Ref:ref},0)
 return markPublished(ctx,ref)`
	}
	if loss && !strings.HasSuffix(path, toolWorkerPath) {
		lossEdits(filepath.Base(path), edits)
	}
	src := string(raw)
	for anchor, replacement := range edits {
		if strings.Count(src, anchor) != 1 {
			return "", fmt.Errorf("ambiguous or missing probe in %s: %s", path, anchor)
		}
		src = strings.Replace(src, anchor, replacement, 1)
	}
	return src, nil
}

const outageCommitPath = "internal/sessions/cloud_harness.go"

func (s *stack) instrumentTurnDispatch(src string) (string, error) {
	if redisCrashFault(s.strategy) && strings.Count(src, "total += recovered") != 1 {
		return "", errors.New("missing or ambiguous expired turn counter")
	}
	if redisCrashFault(s.strategy) {
		src = strings.Replace(src, "total += recovered", `if recovered>0 {probe.Send("expired-sweep",db.HarnessTurnLease{},uint64(recovered))};total += recovered`, 1)
	}
	src = strings.Replace(src, "import (", `import (
 "github.com/superduck-ai/open-managed-agents/cmd/harness-bench/pooltrace"`, 1)
	src = strings.Replace(src, "defer probe.StartScan()()", `defer probe.StartScan()()
 if allowDirect {var finish func();ctx,finish=pooltrace.Start(ctx);defer finish()}`, 1)
	return src, nil
}

func installPrebuiltBinaries(srcDir, dstDir string) error {
	for _, bin := range []string{"oma-server", "oma-harness-worker", "oma-tool-worker"} {
		src := filepath.Join(srcDir, bin)
		dst := filepath.Join(dstDir, bin)
		if err := os.Link(src, dst); err == nil {
			continue
		}
		data, err := os.ReadFile(src)
		if err != nil {
			return err
		}
		if err = os.WriteFile(dst, data, 0700); err != nil {
			return err
		}
	}
	return nil
}

func (s *stack) build(ctx context.Context) error {
	if s.prebuiltDir != "" {
		return installPrebuiltBinaries(s.prebuiltDir, s.dir)
	}
	dir := s.dir
	files := map[string]string{}
	paths := overlayPaths
	if s.stormLoad {
		if err := addPoolOverlay(dir, files); err != nil {
			return err
		}
	}
	if s.ledger {
		paths = append([]string{directPath, ledgerPath}, paths...)
	}
	if s.compaction {
		paths = append([]string{outageCommitPath}, paths...)
	}
	if s.toolLoss {
		paths = append([]string{toolWorkerPath}, paths...)
	}
	for _, path := range paths {
		if err := s.writeOverlayTarget(dir, path, files); err != nil {
			return err
		}
	}
	if err := s.localityOverlay(files); err != nil {
		return err
	}
	overlay := filepath.Join(dir, "overlay.json")
	if err := writeJSON(overlay, map[string]any{"Replace": files}); err != nil {
		return err
	}
	args, err := s.buildArguments(ctx, overlay)
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, "go", args...)
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return err
	}
	if s.oomMode {
		return s.buildLinuxWorker(ctx, overlay)
	}
	return nil
}

func (s *stack) writeOverlayTarget(dir, path string, files map[string]string) error {
	if (s.loadedInfra || s.responseLoss) && path == "internal/harnessworker/model_stream.go" {
		path = outageCommitPath
	}
	src, err := instrument(path, s.responseLoss, s.compaction)
	if err == nil && s.stormSlots && path == "internal/harnessworker/serve.go" {
		src, err = stormSlotOverlay(src, s.strategy)
	}
	if err == nil && s.stormLoad {
		src, err = stormStages(path, src)
	}
	if err == nil && s.stormLoad && path == "internal/codesessions/harness_turns.go" {
		src, err = s.instrumentTurnDispatch(src)
	}
	if err == nil && s.stormLoad && path == "cmd/oma-harness-worker/main.go" {
		src = strings.Replace(src, "defer database.Close()", "defer database.Close();go probe.SamplePool(ctx,database)", 1)
	}
	if err == nil && s.accepted {
		src, err = acceptedOverlay(path, src)
	}
	if err == nil && s.settlement {
		src, err = settlementOverlay(path, src)
	}
	if err != nil {
		return err
	}
	target := filepath.Join(dir, filepath.Base(filepath.Dir(path))+"-"+filepath.Base(path))
	if err = os.WriteFile(target, []byte(src), 0600); err != nil {
		return err
	}
	files[path] = target
	return nil
}

var overlayPaths = []string{"internal/db/cloud_harness_turns.go", "internal/harnessworker/model_stream.go", "internal/harnessworker/compaction_extensions.go", "internal/harnessworker/worker.go", "internal/codesessions/harness_turns.go", "internal/codesessions/mcp_proxy.go", "internal/harnessworker/serve.go", "cmd/oma-harness-worker/main.go"}
