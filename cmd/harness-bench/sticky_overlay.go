package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/pooltrace"
)

func traceSticky(strategy string) bool {
	return pooltrace.RuntimeMode(strategy) || strategy == stickyStall || strategy == pooltrace.StickyTrace || strategy == pooltrace.StickyPG || strategy == pooltrace.StickyAck
}

func (s *stack) localityOverlay(files map[string]string) error {
	if s.strategy == "global-only" {
		return globalQueueOverlay(s.dir, files)
	}
	if !traceSticky(s.strategy) {
		return nil
	}
	for _, path := range []string{"internal/harnessworker/affinity.go", "internal/harnessworker/serve.go", "internal/db/cloud_harness_turns.go"} {
		source := files[path]
		if source == "" {
			source = path
		}
		raw, err := os.ReadFile(source)
		if err != nil {
			return err
		}
		src, err := stickyOverlay(filepath.Base(path), string(raw))
		if err != nil {
			return err
		}
		if pooltrace.RuntimeMode(s.strategy) && filepath.Base(path) == "serve.go" {
			src = strings.Replace(src, `Kind:"worker",Start:`, `Kind:"worker",Queued:msg.BenchQueuedNS,Start:`, 1)
		}
		if wireExperiment(s.strategy) && filepath.Base(path) == "cloud_harness_turns.go" {
			const anchor = "session := locked.session()"
			if strings.Count(src, anchor) != 1 {
				return fmt.Errorf("missing Claim session lock anchor")
			}
			src = strings.Replace(src, anchor, "pooltrace.SessionLocked(ctx);"+anchor, 1)
		}
		if (s.strategy == pooltrace.WireLong || s.strategy == pooltrace.WireLockLong) && filepath.Base(path) == "affinity.go" {
			const anchor = "reqCtx, cancel := context.WithTimeout(ctx, timeout)"
			if strings.Count(src, anchor) != 1 {
				return fmt.Errorf("missing direct timeout anchor")
			}
			src = strings.Replace(src, anchor, "timeout=400*time.Millisecond;"+anchor, 1)
		}
		target := filepath.Join(s.dir, "sticky-"+filepath.Base(path))
		if err = os.WriteFile(target, []byte(src), 0600); err != nil {
			return err
		}
		files[path] = target
	}
	return nil
}

func stickyOverlay(file, src string) (string, error) {
	edits := map[string]string{}
	switch file {
	case "affinity.go":
		edits["entry, found, err := q.affinity.Get(ctx, sessionUUID)"] = `st:=pooltrace.Sticky{Kind:"dispatch",Start:time.Now().UnixNano(),Outcome:"miss"}
 defer func(){st.End=time.Now().UnixNano();in,_:=decodeDelivery(payload);st.Turn=in.Turn.UUID;st.Save()}()
 entry, found, err := q.affinity.Get(ctx, sessionUUID)
 st.Lookup=time.Now().UnixNano()
 if err!=nil{st.Outcome="redis_error"}`
		edits["reply, err := q.conn.RequestWithContext"] = `deadline,_:=reqCtx.Deadline();st.Deadline=deadline.UnixNano()
 st.Request=time.Now().UnixNano()
 reply, err := q.conn.RequestWithContext`
		edits["routeKind), payload)\n\tif err != nil {"] = `routeKind), payload)
 if err!=nil{
 st.Outcome="nats_error"
 if errors.Is(err,context.DeadlineExceeded){st.Outcome="timeout"}`
		edits["return resp.Status == directStatusAccepted"] = `st.Outcome=resp.Status
 return resp.Status == directStatusAccepted`
	case "serve.go":
		edits["subject, func(msg *nats.Msg) {"] = `subject, func(msg *nats.Msg) {
 st:=pooltrace.Sticky{Kind:"worker",Start:time.Now().UnixNano()}`
		edits["respondDirectStatus(msg, directStatusAccepted)"] = `st.Accept()
 respondDirectStatus(msg,directStatusAccepted)
 st.End=time.Now().UnixNano()
 defer func(){in,_:=decodeDelivery(payload);st.Turn=in.Turn.UUID;st.Save()}()`
	case "cloud_harness_turns.go":
		edits[`phase := "begin"`] = `st:=pooltrace.Sticky{Turn:ref.UUID,Kind:"claim",Start:time.Now().UnixNano(),Global:delivery.FromTurnsQueue}
 ctx=st.Claim(ctx)
 phase:="begin"`
		edits[`phase = "transaction"`] = `st.Tx=time.Now().UnixNano();phase="transaction"`
		edits[`phase = "commit"`] = `st.BeforeCommit();phase="commit"`
		edits["if err != nil && claim.RecoveryScheduled {"] = `st.End=time.Now().UnixNano()
 if err==nil && claim.Lease.Epoch>0{st.Outcome="won"}else{st.Outcome="rejected"}
 st.Save()
 if err != nil && claim.RecoveryScheduled {`
	}
	if file != "cloud_harness_turns.go" {
		edits["import ("] = `import (
 "github.com/superduck-ai/open-managed-agents/cmd/harness-bench/pooltrace"`
	}
	for anchor, edit := range edits {
		if strings.Count(src, anchor) != 1 {
			return "", fmt.Errorf("ambiguous or missing sticky probe in %s: %s", file, anchor)
		}
		src = strings.Replace(src, anchor, edit, 1)
	}
	return src, nil
}
