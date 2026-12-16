package main

import (
	"context"
	"encoding/json"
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
		edits = map[string]string{"convMapper := NewHarnessConversationMapper(executor)": `if window,ok:=ctx.(interface{PauseClaim(string)});ok{window.PauseClaim("claim-cancel")}
 convMapper := NewHarnessConversationMapper(executor)`}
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
	} else if file := filepath.Base(path); file == "affinity.go" || file == "serve.go" || file == "main.go" {
		shutdownEdits(file, edits)
	} else if file == "worker.go" {
		anchor := "claim, err := w.database.ClaimHarnessTurn(ctx, ref, work, tokenHash, time.Now().Add(leaseDuration))"
		edits["delivery, err := decodeDelivery(message.Data())"] = `received:=time.Now()
 delivery, err := decodeDelivery(message.Data())`
		edits["w.runWork(ctx, message, ref, work, delivery, loop)"] = "w.runWork(ctx, message, ref, work, delivery, loop,received)"
		edits["input deliveryEnvelope, loop *deliveryLoop)"] = "input deliveryEnvelope, loop *deliveryLoop,received time.Time)"
		edits[anchor] = `ctx=probe.ClaimContext(ctx,message,ref)
 probe.Trace(message,"claim_start",nil)
 ` + anchor + `
 probe.Trace(message,"claim_end",err)
 benchDelay:=probe.Delivery(message,ref,claim,err,received,retryDelay)
 if err==nil{probe.ArmFence(w.database,claim)}`
		renew := "err := w.database.RenewHarnessTurn(ctx, lease, time.Now().Add(leaseDuration))"
		edits[renew] = renew + "\n probe.PartitionRenewal(lease,err)"
		edits["shutdown := result.shutdownModel(ctx, claim)"] = `probe.Trace(message,"settle",result.runErr)
 shutdown := result.shutdownModel(ctx, claim)`
		edits["task, state, err := w.database.HarnessTurnTask(ctx, lease.Ref)"] = `task, state, err := w.database.HarnessTurnTask(ctx, lease.Ref)
 probe.Trace(message,"task_read",err)`
		edits["runErr = w.executeWork(withControlWatcher(runCtx, watcher), claim, token, input)"] = `if probe.PauseBeforeWork(runCtx,claim.Lease) {
 runErr=runCtx.Err()
 }else{runErr=w.executeWork(withControlWatcher(runCtx,watcher),claim,token,input)}`
		edits["return w.database.ReleaseHarnessTurn(ctx, lease)"] = `probe.Trace(message,"release_start",nil)
 releaseCtx:=probe.ReleaseContext(ctx,message,lease)
 err := w.database.ReleaseHarnessTurn(releaseCtx, lease)
 probe.ReleaseResult(releaseCtx,err)
 probe.Trace(message,"release_end",err)
 return err`
		edits["return nil, handoffModel(message, err)"] = `if probe.FixedShutdown(){return nil,redeliver(message,err)}
 return nil,handoffModel(probe.HandoffMessage{Msg:message,Lease:db.HarnessTurnLease{Ref:ref}},err)`
		edits["return nil, redeliver(message, err)\n\t}\n\tif claim.Superseded"] = `return nil, redeliverWithDelay(message,benchDelay,err)
 }
 if claim.Superseded`
		edits["return nil, handoffModel(message, runErr)"] = `probe.Send("released",lease,0)
 if probe.FixedShutdown(){return nil,redeliver(message,runErr)}
 return nil, handoffModel(probe.HandoffMessage{Msg:message, Lease:lease},runErr)`
		ack := "\n\tif err := message.DoubleAck(ctx); err != nil {"
		edits[ack] = `
 if state=="completed" { probe.Send("F07",db.HarnessTurnLease{Ref:ref},0) }
 ` + ack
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
		anchor := "rt.recordSummaryEpoch(event.ThreadID, upToSeq)"
		edits[anchor] = `probe.Send("F12-after",scope.claim.Lease,0)
 ` + anchor
	} else if filepath.Base(path) == "mcp_proxy.go" {
		anchor := "transport := h.mcpProxyTransport"
		edits[anchor] = anchor + `
 if local:=probe.LocalMCP(target);local!=nil{transport=local}`
	} else {
		dispatch := `s.runImmediateOutboxStep("harness turn publication failed", s.publishDispatchableHarnessTurns)`
		edits["go "+dispatch] = "probe.Dispatch(func(){" + dispatch + "})"
		scan := "func (s *Service) publishDispatchableHarnessTurns(ctx context.Context) error {"
		edits[scan] = scan + "\n defer probe.StartScan()()"
		wake := "func (s *Service) publishHarnessWake(ctx context.Context, input db.HarnessWake) error {"
		edits[wake] = wake + `
 if input.Kind==db.HarnessSubagentResult {probe.Send("F13",db.HarnessTurnLease{Ref:input.Turn},0)}`
		publish := "if err := s.harnessInputs(session).SendToInputQueue(ctx, inputMessage, ref.UUID); err != nil {"
		edits[publish] = `probe.Send("F01",db.HarnessTurnLease{Ref:ref},0)
 ` + publish
		edits["return markPublished(ctx, ref)"] = `probe.Send("F02",db.HarnessTurnLease{Ref:ref},0)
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

func (s *stack) build(ctx context.Context) error {
	dir := s.dir
	files := map[string]string{}
	paths := overlayPaths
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
		if (s.loadedInfra || s.responseLoss) && path == "internal/harnessworker/model_stream.go" {
			path = outageCommitPath
		}
		src, err := instrument(path, s.responseLoss, s.compaction)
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
	}
	overlay := filepath.Join(dir, "overlay.json")
	if err := writeJSON(overlay, map[string]any{"Replace": files}); err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, "go", "build", "-overlay", overlay, "-o", dir+"/", "./cmd/oma-server", "./cmd/oma-harness-worker", "./cmd/oma-tool-worker")
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

var overlayPaths = []string{"internal/db/cloud_harness_turns.go", "internal/harnessworker/model_stream.go", "internal/harnessworker/compaction_extensions.go", "internal/harnessworker/worker.go", "internal/codesessions/harness_turns.go", "internal/codesessions/mcp_proxy.go", "internal/harnessworker/affinity.go", "internal/harnessworker/serve.go", "cmd/oma-harness-worker/main.go"}
