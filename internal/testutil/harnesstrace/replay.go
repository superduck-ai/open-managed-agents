package harnesstrace

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
)

type Command struct {
	Op   string   `json:"op"`
	Args []string `json:"args"`
}

type step struct {
	Command
	Expect json.RawMessage `json:"expect"`
}

type trace struct {
	Schema int    `json:"schema"`
	Quint  string `json:"quint"`
	Model  string `json:"model"`
	SHA256 string `json:"sha256"`
	Name   string `json:"name"`
	Seed   string `json:"seed"`
	Steps  []step `json:"steps"`
}

func (c Command) hasArgument(allowed ...string) bool {
	return len(c.Args) == 1 && slices.Contains(allowed, c.Args[0])
}

var noArgumentOps = map[string][]string{
	"requestCrash":      {"init", "beforeSend", "send", "disconnect", "loseBuffered", "partial", "receive", "trailing", "loseUsage", "recover", "switchWorker", "late", "abandon", "improve", "sweep", "commit", "redeliver"},
	"softBudget":        {"init", "start", "finishOther", "mark", "park", "loseAtPark", "retryInline", "retryDeferred", "restart", "transient", "deferRetry", "crash", "takeover", "staleWorker", "finish", "replay"},
	"metering":          {"init", "rollback", "premium", "free", "standard", "duplicate", "raiseLimit", "retry", "resume", "finish"},
	"renewal":           {"init", "lost", "rollback", "blocked", "probe", "release", "expire", "win", "late", "stale", "takeover", "start", "finish"},
	"commitUnknown":     {"init", "claimLost", "claimRollback", "resolveClaim", "repeat", "claim", "start", "writeLost", "writeRollback", "finishRetry", "ack"},
	"shardOutbox":       {"init", "joinWorker", "refresh", "mark", "crashPublisher", "republish", "replay", "claimOld", "claimNew", "conflict", "expire", "deferRetry", "late", "commit", "ack"},
	"compactionQueue":   {"init", "textReply", "toolResult", "claim", "probe", "expire", "late", "failAttempt", "save", "resume", "interrupt", "claimNext", "finishNext"},
	"budgetHarness":     {"init", "reach", "start", "park", "raiseLimit", "lateCap", "publish", "redeliver", "claim", "stalePark", "commit"},
	"subagentWake":      {"init", "park", "report", "reject", "failChild", "settleTool", "retryTool", "latePark", "publish", "resume", "duplicate", "interrupt", "lateResult"},
	"approvalExecution": {"init", "grant", "deny", "inspect", "accept", "claim", "begin", "interrupt", "stop", "finish", "nextTurn", "lateChoice"},
	"queueCancel":       {"init", "scan", "publish", "claim", "interrupt", "commit", "redeliver", "rescan", "claimNext", "finishNext"},
}

func (c Command) valid(model string) bool {
	if c.Args == nil {
		return false
	}
	if ops, ok := noArgumentOps[model]; ok {
		return len(c.Args) == 0 && slices.Contains(ops, c.Op)
	}
	switch model {
	case "stickyDispatch":
		switch c.Op {
		case "init", "accepted", "lostReply", "dropDirect", "due", "publish", "expire", "sweep", "lateWith", "commit":
			return len(c.Args) == 0
		case "claim", "markWith":
			return c.hasArgument("1", "2")
		}
	case "harness":
		switch c.Op {
		case "init", "move", "expire", "redeliver", "delayedNak", "wake", "ack":
			return len(c.Args) == 0
		case "claim", "response", "crash", "busy", "deferRetry", "lostLease", "commit", "rejectTurn", "failTurn":
			return c.hasArgument("1", "2")
		}
	case "toolExecution":
		switch c.Op {
		case "init":
			return c.hasArgument("bash", "write")
		case "waitOAuth", "lateResult", "conflictAudit", "resumeOAuth", "accept", "ack", "dispatch", "begin", "execute", "receive", "persist", "succeedCall", "failCall", "crash", "recover", "requestCancel", "stopped", "publish", "duplicate", "consume":
			return len(c.Args) == 0
		}
	case "outbox":
		switch c.Op {
		case "init", "advance", "expire":
			return len(c.Args) == 0
		case "scan", "accept", "pubAck", "crash", "mark", "commit", "ack":
			return c.hasArgument("1", "2")
		}
	case "sandbox":
		switch c.Op {
		case "init", "bindRow", "sendCreate", "crash", "expire", "recover", "nextGeneration":
			return len(c.Args) == 0
		case "created", "record", "complete", "pause", "sweep", "cleanupFailed", "kill":
			return c.hasArgument("1", "2", "3")
		}
	case "toolWake":
		switch c.Op {
		case "init", "publish", "runB", "resumeModel":
			return len(c.Args) == 0
		case "inspect", "settle", "retry", "replay", "confirm":
			return c.hasArgument("A", "C")
		}
	case "transcriptSegments":
		switch c.Op {
		case "init", "startTurn", "appendMessage", "finishTurn", "discardTurn", "pruneBound", "pruneVerify", "pruneCommit", "pruneAbort", "deleteSession", "exportSnapshot", "exportReadTail", "exportFinish":
			return len(c.Args) == 0
		case "register", "uploadOk", "uploadCorrupt", "verifyUpload", "attach", "crash", "resume":
			return c.hasArgument("1", "2")
		case "compact":
			return c.hasArgument("1", "2", "3")
		case "expireCrashed", "expireSlow", "gc":
			return c.hasArgument("1", "2", "3", "4")
		case "takeOver":
			return len(c.Args) == 2 && slices.Contains([]string{"1", "2"}, c.Args[0]) && slices.Contains([]string{"1", "2", "3", "4"}, c.Args[1])
		}
	}
	return false
}

func Replay[T any](model string, source, data []byte, apply func(Command) error, observe func() (T, error)) error {
	return replay(model, source, data, apply, observe, 2)
}

func ReplayPrefix[T any](model string, source, data []byte, apply func(Command) error, observe func() (T, error)) error {
	return replay(model, source, data, apply, observe, 1)
}

func replay[T any](model string, source, data []byte, apply func(Command) error, observe func() (T, error), minSteps int) error {
	var tr trace
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&tr); err != nil {
		return err
	}
	if !json.Valid(data) || tr.Schema != 1 || tr.Quint != "0.35.0" || tr.Model != model || tr.Name == "" || tr.Seed == "" || tr.SHA256 != fmt.Sprintf("%x", sha256.Sum256(source)) || len(tr.Steps) < minSteps {
		return fmt.Errorf("invalid or stale %s trace contract", model)
	}
	for i, s := range tr.Steps {
		if !s.valid(model) || (i == 0) != (s.Op == "init") || !bytes.HasPrefix(s.Expect, []byte("{")) {
			return fmt.Errorf("%s/%s seed=%s step=%d %s%v: unsupported or invalid step", model, tr.Name, tr.Seed, i, s.Op, s.Args)
		}
	}
	for i, s := range tr.Steps {
		label := fmt.Sprintf("%s/%s seed=%s step=%d %s%v", model, tr.Name, tr.Seed, i, s.Op, s.Args)
		if err := apply(s.Command); err != nil {
			return fmt.Errorf("%s: %w", label, err)
		}
		got, err := observe()
		if err != nil {
			return fmt.Errorf("%s: observation: %w", label, err)
		}
		encoded, err := json.Marshal(got)
		if err != nil {
			return err
		}
		actual, err := decodeProjection(encoded)
		if err != nil {
			return err
		}
		want, err := decodeProjection(s.Expect)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(actual, want) {
			return fmt.Errorf("%s: want %s, got %s", label, s.Expect, encoded)
		}
	}
	return nil
}

func decodeProjection(data []byte) (any, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var value any
	err := decoder.Decode(&value)
	return value, err
}
