package evaluations

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
	"github.com/superduck-ai/open-managed-agents/internal/tooleval"
)

func validateToolRule(raw json.RawMessage) error {
	if _, _, err := tooleval.Parse(raw); err != nil {
		return invalidArgument(toolRuleInvalidMessage, err)
	}
	return nil
}

func isToolEvaluation(raw json.RawMessage) bool {
	_, enabled, _ := tooleval.Parse(raw)
	return enabled
}

func (r *TaskRunner) scoreTools(ctx context.Context, score db.EvaluationTaskScore, item db.EvaluationTaskItem, events []db.SessionEvent) error {
	score.JudgeModel, score.JudgePromptVersion = tooleval.Version, tooleval.Version
	session, ok, err := r.store.GetSession(ctx, item.WorkspaceUUID, item.SessionExternalID)
	if err != nil {
		return err
	}
	rule, _, err := tooleval.Parse(item.ExpectedToolTrace)
	if err != nil || !ok || session.ExecutionRuntime != sessioncontract.CloudHarnessRuntime {
		score.Status, score.ErrorMessage = scoreFailed, "Invalid tool evaluation rule or runtime"
		return r.saveScore(ctx, score)
	}
	result, answer, err := evaluateTrace(rule, events)
	score.Answer = clipMiddle(redactText(answer), maxScoredAnswer)
	if err != nil {
		score.Status, score.ErrorMessage = scoreFailed, "Incomplete or unsupported tool evaluation evidence"
		return r.saveScore(ctx, score)
	}
	score.Status, score.Passed = scoreCompleted, result.Passed
	if score.Passed {
		score.Score = 100
	}
	score.Explanation = fmt.Sprintf("工具调用 %d 次，执行失败 %d 次，恢复步数 %v，参数异常位置 %v", result.Calls, result.Failures, result.RecoverySteps, result.Invalid)
	score.Dimensions, err = json.Marshal(toolDimensions(result))
	if err != nil {
		return err
	}
	report, err := json.Marshal(result)
	score.JudgeResponse = string(report)
	if err != nil {
		return err
	}
	return r.saveScore(ctx, score)
}

func evaluateTrace(rule tooleval.Rule, events []db.SessionEvent) (tooleval.Result, string, error) {
	var trace []tooleval.Event
	var answer string
	for _, e := range events {
		if e.EventType == "agent.message" {
			answer = eventText(e.Payload)
		}
		event, err := tooleval.DecodeEvent(e.ExternalID, e.EventType, e.Payload)
		if err != nil {
			return tooleval.Result{}, answer, err
		}
		trace = append(trace, event)
	}
	result, err := rule.Score(trace, answer)
	if answer == "" {
		result.Passed = false
		result.AnswerOK = false
	}
	return result, answer, err
}

func toolDimensions(result tooleval.Result) []scoreDimension {
	var dimensions []scoreDimension
	add := func(name string, ok bool) {
		d := scoreDimension{Name: name}
		if ok {
			d.Score = 100
		}
		dimensions = append(dimensions, d)
	}
	add("工具轨迹", result.Trajectory)
	add("参数契约", result.Contract)
	add("工具限制", result.Allowed)
	add("调用结果与恢复", result.Outcome)
	add("调用预算", result.WithinBudget)
	add("最终回答", result.AnswerOK)
	return dimensions
}
