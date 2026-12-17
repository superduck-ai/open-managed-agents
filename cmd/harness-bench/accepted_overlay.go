package main

import (
	"context"
	"fmt"
	"strings"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/probe"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

func acceptedOverlay(path, src string) (string, error) {
	var edits map[string]string
	switch path {
	case "internal/codesessions/harness_turns.go":
		published := `probe.Send("F02",db.HarnessTurnLease{Ref:ref},0)`
		edits = map[string]string{published: `if !allowDirect{probe.Send("scan-published",db.HarnessTurnLease{Ref:ref},0)}else{` + published + "}"}
	case "internal/harnessworker/serve.go":
		edits = map[string]string{
			"admission.Lock()\n\t\tdefer admission.Unlock()": `in,decodeErr:=decodeDelivery(msg.Data)
 suppress:=decodeErr==nil&&probe.DropReply("direct-slot",db.HarnessTurnLease{Ref:in.Turn})
 admission.Lock()
 defer admission.Unlock()`,
			"respondDirectStatus(msg, directStatusAccepted)": `if !suppress{respondDirectStatus(msg,directStatusAccepted)}`,
			"handle(ctx, deliveryID, nil, payload)": `if suppress{probe.Send("reply-suppressed",db.HarnessTurnLease{Ref:in.Turn},0)}
 handle(ctx, deliveryID, nil, payload)`,
			"import (": `import (
 "github.com/superduck-ai/open-managed-agents/internal/db"`,
		}
	case "internal/harnessworker/worker.go":
		edits = map[string]string{
			"ctx=probe.ClaimContext(ctx,message,ref)": `if message==nil{probe.Send("before-direct-claim",db.HarnessTurnLease{Ref:ref},0)}
 ctx=probe.ClaimContext(ctx,message,ref)`,
			"probe.ArmFence(w.database,claim)": `if message==nil&&claim.Lease.Epoch>0{probe.HoldDirect(w.database,claim)}`,
			"return w.runDelivery(execute, delivery, nil, loop)": `defer probe.Send("direct-return",db.HarnessTurnLease{Ref:delivery.Turn},0)
 return w.runDelivery(execute, delivery, nil, loop)`,
			`w.logger.InfoContext(ctx, "harness settled delivery acknowledged"`: `if message!=nil&&claim.State=="completed"{probe.Send("duplicate-ack",db.HarnessTurnLease{Ref:ref},0)}
 w.logger.InfoContext(ctx, "harness settled delivery acknowledged"`,
		}
	}
	for anchor, edit := range edits {
		if strings.Count(src, anchor) != 1 {
			return "", fmt.Errorf("missing accepted probe %q", anchor)
		}
		src = strings.Replace(src, anchor, edit, 1)
	}
	return src, nil
}

func (t *trial) acceptedBarrier(ctx context.Context, e probe.Event) bool {
	switch t.Fault {
	case acceptedCrash:
		if e.Point != "before-direct-claim" {
			return false
		}
	case acceptedLost:
		if e.Point != "direct-held" {
			return false
		}
	case acceptedStale:
		if e.Point == "direct-held" {
			select {
			case <-ctx.Done():
			case <-t.fenceGate:
			case <-t.gate:
			}
			return true
		}
		if e.Point != "claim" || e.ResumeKind != db.HarnessTurnRecovery {
			return false
		}
	default:
		return false
	}
	t.barrier(ctx)
	return true
}
