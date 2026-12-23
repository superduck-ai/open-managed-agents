package main

import (
	"fmt"
	"strings"
)

func stormStages(path, src string) (string, error) {
	edits := map[string]string{}
	const turns = "internal/db/cloud_harness_turns.go"
	switch path {
	case setupHistoryPath, setupRequestPath, setupTextPath, directPath:
		setupEdits(path, edits)
	case ledgerPath:
		edits["e.ledger.ArmHarnessLLM(writeCtx, a)"] = `pooltrace.TraceLedger(writeCtx,"arm",func(c context.Context) error{return e.ledger.ArmHarnessLLM(c,a)})`
		edits["e.ledger.ObserveHarnessLLM(settleCtx, a, evidence)"] = `pooltrace.TraceLedger(settleCtx,"observe",func(c context.Context) error{return e.ledger.ObserveHarnessLLM(c,a,evidence)})`
	case turns:
		edits["d.waitForLedgerReplay(ctx, lease)"] = `pooltrace.TraceLedger(pooltrace.WithPath(ctx,pooltrace.ReplayWait),"replay_wait",func(c context.Context) error{return d.waitForLedgerReplay(c,lease)})`
		edits["recordHarnessEventsTx(ctx, tx, lease, codeSession, phase, events, completion, d.RuntimeUSDPerHour())"] = `recordHarnessEventsTx(ctx, pooltrace.Statements{Executor:tx}, lease, codeSession, phase, events, completion, d.RuntimeUSDPerHour())`
		for stage, anchor := range map[string]string{
			"confirm":       "confirmHarnessModelInputTx(ctx, executor, session, row, events)",
			"budget":        "recoverAndCheckBudget(ctx, executor, session)",
			"ledger_arm":    "armModelStart(ctx, executor, lease, batch.Events)",
			"ledger_replay": "bindHarnessLedgerEvents(ctx, executor, lease, events)",
			"session":       "lockHarnessModelSession(ctx, executor, lease, codeSession, phase == HarnessModelStart || phase == HarnessModelDeferRetry)",
			"lease_turn":    "row, err := lock(ctx, lease)",
			"lease":         "mapper.LockModelLease(ctx, lease)",
			"events":        "batch, err = insertSessionHistoryWithStateTx(ctx, executor, session, &primary, &worker, nil, events, usdPerHour)",
			"history":       "recordHarnessModelHistory(ctx, executor, lease.Ref, row, *completion)",
			"finish":        "finishHarnessModelTx(ctx, mapper, lease, phase, string(decision.NextPhase))",
			"settle":        "settled, err := settleFinishedHarnessTurnTx(ctx, executor, session, primary, worker, hasEventState, settleRow, decision.StopReason, errorType, time.Time{}, usdPerHour)",
			"idle":          "batch, err := insertSessionHistoryTx(ctx, executor, session, []SessionEvent{{",
		} {
			edits[anchor] = strings.Replace(anchor, "(ctx,", `(pooltrace.Stage(ctx,"`+stage+`"),`, 1)
		}
	case outageCommitPath:
		for stage, anchor := range map[string]string{
			"Prepare": "session, err := h.harnessModelSession(ctx, codeSession, lease, phase)",
			"Record":  "events, exhausted, err := h.commitHarnessModel(ctx, lease.Ref, phase, events, committed, record)",
			"Webhook": "wakeAfterHarnessCommit(h.codeSessions, session, events, false)",
			"Budget":  "err = h.enforceBudgetAfterEvents(ctx, session.WorkspaceUUID, session.ExternalID, events)",
		} {
			edits[anchor] = "if phase==db.HarnessModelEnd {ctx=pooltrace.WithPath(ctx,pooltrace." + stage + ")};" + anchor
		}
		const commit = "events, exhausted, err := h.commitHarnessModel(ctx, lease.Ref, phase, events, committed, record)"
		edits[commit] = `if phase==db.HarnessModelStart {pooltrace.MarkSetup(ctx,"event_prepare")};` + edits[commit] + `;if phase==db.HarnessModelStart {pooltrace.MarkSetup(ctx,"start_record")}`
	case "internal/harnessworker/serve.go":
		edits["if !w.waitDeliveryCapacity(ctx, quota) {"] = "capacityStart:=time.Now();if !w.waitDeliveryCapacity(ctx, quota) {"
		edits["message=probe.Fetched(message,input.Turn.UUID,fetchStarted,received)"] = "message=probe.StormMessage(probe.Fetched(message,input.Turn.UUID,fetchStarted,received),capacityStart,fetchStarted,received)"
		edits["deliveryID := int(nextID.Add(1))\n\t\tdeliveries.Go(func() {\n\t\t\tdefer w.releaseDelivery(quota)\n\t\t\thandle(ctx, deliveryID, message, nil)"] = `probe.Trace(message,"reserved",nil)
 deliveryID := int(nextID.Add(1))
 deliveries.Go(func() {
 defer w.releaseDelivery(quota)
 handle(ctx,deliveryID,message,nil)`
	case "internal/harnessworker/model_stream.go":
		edits["return stream.observe(codesessions.HarnessTextDelta, id, text)"] = `if text!="" {pooltrace.FirstText(ctx)};return stream.observe(codesessions.HarnessTextDelta, id, text)`
		edits["if err := direct.finish(commitCtx, final); err != nil {"] = "commitStart:=time.Now();if err := direct.finish(pooltrace.WithPath(commitCtx,pooltrace.Commit), final); err != nil {"
		edits[`probe.Send("model-commit",req.claim.Lease,0)`] = "probe.ModelCommit(req.claim.Lease,commitStart,pooltrace.SnapshotSetup(ctx))"
	case "internal/codesessions/harness_turns.go":
		anchor := "func (s *Service) publishReadyHarnessResumesWithRoute(ctx context.Context, allowDirect bool) error {"
		edits[anchor] = anchor + "ctx=pooltrace.WithPath(ctx,pooltrace.Resume);"
	case "internal/harnessworker/worker.go":
		edits["w.database.ClaimHarnessTurn(ctx,"] = "w.database.ClaimHarnessTurn(pooltrace.WithPath(ctx,pooltrace.Claim),"
		edits["w.database.RenewHarnessTurn(ctx,"] = "w.database.RenewHarnessTurn(pooltrace.WithPath(ctx,pooltrace.Renew),"
		edits["w.executeWork(withControlWatcher(runCtx,watcher)"] = "w.executeWork(withControlWatcher(pooltrace.StartSetup(pooltrace.WithPath(runCtx,pooltrace.Work)),watcher)"
		edits["shutdown := result.shutdownModel(ctx, claim)"] = "ctx=pooltrace.WithPath(ctx,pooltrace.Settle);shutdown := result.shutdownModel(ctx, claim)"
		edits[`probe.Send("F07",db.HarnessTurnLease{Ref:ref},0) }`] = `probe.Send("F07",db.HarnessTurnLease{Ref:ref},0) };ackStart:=time.Now()`
		edits[`probe.Send("global-ack",db.HarnessTurnLease{Ref:ref},0)`] = "probe.ConfirmedAck(ref,ackStart)"
	}
	switch path {
	case setupHistoryPath, setupRequestPath, directPath, setupTextPath, ledgerPath, turns, outageCommitPath, "internal/harnessworker/worker.go", "internal/harnessworker/model_stream.go":
		edits["import ("] = `import (
 "github.com/superduck-ai/open-managed-agents/cmd/harness-bench/pooltrace"`
	}
	for anchor, replace := range edits {
		if strings.Count(src, anchor) != 1 {
			return "", fmt.Errorf("missing stage anchor in %s: %s", path, anchor)
		}
		src = strings.Replace(src, anchor, replace, 1)
	}
	return src, nil
}

func setupEdits(path string, edits map[string]string) {
	switch path {
	case setupHistoryPath:
		for source, anchor := range map[string]string{
			`"empty",0`:         "if !wm.Exists {\n\t\treturn LoadedHistory{completeFromZero: true}, nil",
			`"cold",remoteRows`: "if built.TailSeq > 0 || remoteRows > 0 {\n\t\tc.coldLoads.Add(1)",
			`outcome.source+"/"+outcome.syncMode,outcome.remoteRows`: "c.applyOutcomeCounters(sessionUUID, threadUUID, outcome, started)\n\treturn snapshot, nil",
		} {
			edits[anchor] = "pooltrace.SetupHistory(ctx," + source + ");" + anchor
		}
	case setupRequestPath:
		anchor := "threadID, child, err := s.resolveClaimedHarnessThread(ctx, claim)\n\tif err != nil {\n\t\treturn nil, err\n\t}"
		edits[anchor] = anchor + "\n\t" + `pooltrace.MarkSetup(ctx,"thread")`
		anchor = "event := modelRequestEvent{ID: request.StartID, Type: " + `"span.model_request_start", PriceSnapshot: request.frozenPrice`
		edits[anchor] = `pooltrace.MarkSetup(ctx,"pricing_budget");` + anchor
	case setupTextPath:
		for name, anchor := range map[string]string{
			"dispatch":   "inputs, err := w.modelInputs(ctx, claim, delivery)",
			"inputs":     "session, err := w.resolveClaimSession(ctx, claim)",
			"session":    "toolStep, mcpInstructions, err := w.buildToolStep(ctx, session, claim)",
			"tools":      "loaded, err := w.loadThreadHistory(ctx, conversation, claim, threadID)",
			"history":    "catalog, model, err := w.loadModelCatalogAndConfig(ctx, claim, session.AgentSnapshot)",
			"catalog":    "stateStore := w.database.HarnessState(claim.Lease)",
			"step_state": "_, committed, err := w.runModelStep(withClaimTraceContext(ctx, claim.TraceAnchor), modelStepRequest{",
		} {
			edits[anchor] = `pooltrace.MarkSetup(ctx,"` + name + `");` + anchor
		}
	case directPath:
		for name, anchor := range map[string]string{
			"request_build": "backend, path := directBackendAndPath(req.URL.Path)",
			"upstream":      "principal := t.scope.principal()",
			"payload":       "modelReq, err := t.beginTurn(ctx, upstream.QualifiedModelID, attempt)",
			"model_start":   "settle := t.armTokenAttempt(ctx, observation, attempt)",
			"ledger_arm":    "response, err := t.executor.client.Do(upstreamReq)",
		} {
			edits[anchor] = `pooltrace.MarkSetup(req.Context(),"` + name + `");` + anchor
			if name == "model_start" || name == "ledger_arm" {
				edits[anchor] = `pooltrace.MarkSetup(ctx,"` + name + `");` + anchor
			}
		}
	}
}
