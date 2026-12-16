package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
)

const (
	batchCancel  = "sandbox-batch-cancel"
	batchWorker  = "sandbox-batch-worker"
	batchFailure = "sandbox-batch-failure"
	batchLoss    = "sandbox-batch-loss"
	batchReads   = 3
	batchSize    = batchReads + 1
)

var batchCases = []string{batchCancel, batchWorker, batchFailure, batchLoss}

type batchProof struct {
	Turn                                    db.HarnessTurnRef
	Calls                                   [batchSize]string
	AtFault, Final                          [batchSize]string
	Overlap, Replayed, NoReclaim            bool
	WorkerPID, ReaderPID, Writes, Histories int
	scope                                   db.SandboxToolCallScope
	dir                                     string
}

type batchRun struct {
	*batchProof
	held    heldRead
	clients [batchSize]sandboxClient
	plan
}

func (b *bench) runBatches(ctx context.Context, s *suite) error {
	if err := b.runSerialFaults(ctx, s); err != nil {
		return err
	}
	for i, r := range s.Results {
		if err := b.auditBatch(ctx, s.Tasks[i], r.Batch); err != nil {
			return err
		}
	}
	return nil
}

func (b *bench) exerciseBatch(ctx context.Context, t *trial, s db.Session, id string, c sandboxClient) (outcome, error) {
	p := &batchProof{scope: c.scope}
	t.batchProof = p
	r := outcome{Batch: p}
	run := batchRun{batchProof: p, plan: t.plan}
	event, err := t.wait(ctx, "model-commit", 15*time.Second)
	if err != nil {
		return r, err
	}
	p.Turn = event.Lease.Ref
	if p.Turn.SessionUUID != s.UUID || p.Turn.UUID == "" {
		return r, errors.New("wrong batch session")
	}
	p.dir, err = os.MkdirTemp(b.dir, "batch-")
	if err != nil {
		return r, err
	}
	defer run.held.stop()
	if err = run.prepare(ctx, b, c); err != nil {
		return r, err
	}
	at := time.Now()
	switch t.Fault {
	case batchCancel:
		err = b.control(ctx, "/v1/sessions/"+s.ExternalID, map[string]string{"type": "user.interrupt"})
	case batchWorker:
		p.WorkerPID = event.PID
		at, err = b.restart(ctx, t, b.children[event.PID])
	case batchFailure:
		err = run.releaseRead(ctx)
	case batchLoss:
		err = run.held.stop()
		b.sim.log.add("faults", t.ID, fmt.Sprintf("killed Read executor pid=%d", p.ReaderPID))
	}
	if err != nil {
		return r, err
	}
	t.confirm(at)
	r.Hit = true
	b.sim.log.add("faults", t.ID, p.AtFault)
	if err = run.finish(ctx, b, c); err != nil {
		return r, err
	}
	if err = b.verify(ctx, t, s, []string{id}); err != nil {
		return r, err
	}
	r.RecoveryMS = time.Since(at).Milliseconds()
	if err = b.auditBatch(ctx, t.plan, p); err != nil {
		return r, err
	}
	return r, nil
}

func (p plan) readInput(i int) (string, []byte) {
	return "Read", []byte(fmt.Sprintf(`{"file_path":"/work/%s-%d"}`, p.ID, i))
}

func (r *batchRun) claimReads(ctx context.Context, c sandboxClient) error {
	for n := 0; n < batchReads; {
		var claims sandboxClaims
		if err := c.request(ctx, "claims?max=4&block_ms=15000", "", 200, &claims); err != nil {
			return err
		}
		if len(claims.Calls) == 0 {
			return fmt.Errorf("only %d parallel reads", n)
		}
		for _, call := range claims.Calls {
			var args map[string]string
			if call.Tool != "read" || call.State != "dispatched" || call.Attempt != 1 || call.UUID == "" || call.ID == "" || json.Unmarshal(call.Input, &args) != nil || len(args) != 1 {
				return fmt.Errorf("unexpected batch claim %s %s", call.Tool, call.State)
			}
			index := -1
			for i := range batchReads {
				if args["file_path"] == fmt.Sprintf("/work/%s-%d", r.ID, i) {
					index = i
				}
			}
			if index < 0 || r.Calls[index] != "" {
				return errors.New("unknown or repeated read")
			}
			c.call = call
			c.scope.CallID = call.ID
			r.clients[index] = c
			r.Calls[index] = call.UUID
			n++
		}
	}
	return nil
}

func (r *batchRun) prepare(ctx context.Context, b *bench, c sandboxClient) error {
	if err := r.claimReads(ctx, c); err != nil {
		return err
	}
	for i := range 2 {
		if err := r.clients[i].started(ctx); err != nil {
			return err
		}
	}
	if err := r.holdRead(ctx); err != nil {
		return err
	}
	states, err := r.snapshot(ctx, b)
	if err != nil {
		return err
	}
	if states != [batchSize]string{"running", "running", "dispatched", "staged"} {
		return fmt.Errorf("no overlap %v", states)
	}
	r.Overlap = true
	if err = r.read(ctx, 0); err != nil {
		return err
	}
	if err = poll(ctx, 12*time.Second, func() (bool, error) {
		rows, e := b.database.ListHarnessTools(ctx, r.Turn)
		if e != nil || len(rows) != batchSize {
			return false, errors.Join(e, fmt.Errorf("batch size %d", len(rows)))
		}
		return rows[0].Result != nil && strings.Contains(*rows[0].Result, r.value(0)), nil
	}); err != nil {
		return fmt.Errorf("first Read not settled: %w", err)
	}
	r.AtFault, err = r.snapshot(ctx, b)
	if err != nil {
		return err
	}
	if r.AtFault != partialBatch {
		return fmt.Errorf("wrong injection point %v", r.AtFault)
	}
	return nil
}

var partialBatch = [batchSize]string{"succeeded", "running", "dispatched", "staged"}

func (r *batchRun) snapshot(ctx context.Context, b *bench) ([batchSize]string, error) {
	var states [batchSize]string
	rows, err := b.database.ListHarnessTools(ctx, r.Turn)
	if err != nil || len(rows) != batchSize {
		return states, errors.Join(err, fmt.Errorf("batch size %d", len(rows)))
	}
	for i, row := range rows {
		if row.CallID != r.batchID(i) || row.MessageID == "" || row.MessageID != rows[0].MessageID || row.ConcurrencySafe != (i < batchReads) {
			return states, errors.New("wrong batch or concurrency policy")
		}
		if i == batchReads {
			if row.SandboxCallUUID != nil {
				return states, errors.New("premature write dispatch")
			}
			states[i] = row.DispatchState
			continue
		}
		c := r.clients[i]
		if row.UUID != c.call.ID || row.SandboxCallUUID == nil || *row.SandboxCallUUID != c.call.UUID {
			return states, errors.New("read binding mismatch")
		}
		call, err := b.database.GetSandboxToolCall(ctx, c.scope)
		if err != nil {
			return states, err
		}
		states[i] = call.State
	}
	return states, nil
}

func (r *batchRun) read(ctx context.Context, i int) error {
	target := fmt.Sprintf("%s/input-%d", r.dir, i)
	if err := os.WriteFile(target, []byte(r.value(i)), 0600); err != nil {
		return err
	}
	data, err := os.ReadFile(target)
	if err != nil {
		return err
	}
	return r.clients[i].batchResult(ctx, string(data))
}

func (c sandboxClient) batchResult(ctx context.Context, value string) error {
	body := fmt.Sprintf(`{"content":[{"type":"text","text":%q}],"isError":%t}`, value, c.failed || c.reason != "")
	return c.request(ctx, c.call.UUID+"/result", body, 200, nil)
}

func (r *batchRun) finish(ctx context.Context, b *bench, c sandboxClient) error {
	if err := r.clients[0].batchResult(ctx, r.value(0)); err != nil {
		return err
	}
	r.Replayed = true
	second, third := r.clients[1], r.clients[2]
	if r.Fault == batchCancel {
		states, err := r.snapshot(ctx, b)
		if err != nil {
			return err
		}
		if states != [batchSize]string{"succeeded", "cancel_requested", "cancelled", "cancelled"} {
			return fmt.Errorf("cancel propagation %v", states)
		}
		if err = r.held.stop(); err != nil {
			return err
		}
		second.reason = "stop_requested"
		if err = second.batchResult(ctx, "stopped"); err != nil {
			return err
		}
		var stale sandboxClaim
		if err = third.request(ctx, third.call.UUID+"/events", `{"attempt":1,"event":"started"}`, 200, &stale); err != nil {
			return err
		}
		if stale.State != "cancelled" {
			return errors.New("late start accepted")
		}
		return nil
	}
	if err := third.started(ctx); err != nil {
		return err
	}
	if err := r.read(ctx, 2); err != nil {
		return err
	}
	switch r.Fault {
	case batchWorker:
		if err := r.releaseRead(ctx); err != nil {
			return err
		}
	case batchLoss:
		if err := poll(ctx, 90*time.Second, func() (bool, error) {
			row, err := b.database.GetSandboxToolCall(ctx, second.scope)
			if err != nil {
				return false, err
			}
			if row.State == "lost" {
				return true, nil
			}
			if row.State != "running" {
				return false, fmt.Errorf("second Read %s", row.State)
			}

			select {
			case <-ctx.Done():
				return false, ctx.Err()
			case <-time.After(time.Second):
				return false, nil
			}
		}); err != nil {
			return err
		}
	}
	if err := c.start(ctx, r.plan); err != nil {
		return err
	}
	rows, err := b.database.ListHarnessTools(ctx, r.Turn)
	if err != nil || len(rows) != batchSize {
		return errors.Join(err, errors.New("missing batch at write"))
	}
	for _, row := range rows[:batchReads] {
		if row.Result == nil {
			return errors.New("write before reads settled")
		}
	}
	r.Calls[batchReads] = c.call.UUID
	if err := applySandboxEffect(ctx, r.plan, r.dir); err != nil {
		return err
	}
	r.Writes = 1
	return c.batchResult(ctx, r.value(batchReads))
}
