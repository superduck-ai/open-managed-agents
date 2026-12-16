package main

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
)

func TestBatchEvidence(t *testing.T) {
	args := []string{"run", "--profile", "sandbox-batch"}
	for _, extra := range [][]string{{"--case", "F10"}, {"--strategy", "fixed"}, {"--rps", "6"}, {"--rounds", "1"}, {"--recovery-only"}} {
		if _, err := parse(append(args, extra...)); err == nil {
			t.Fatal(extra)
		}
	}
	s, err := parse(args)
	if err != nil || len(s.Tasks) != 4 || needsTools(s) || s.validate() == nil {
		t.Fatal(err)
	}
	now := time.Now()
	s.ConvergedAt = &now
	for _, task := range s.Tasks {
		p := batchProof{ReaderPID: 144, Turn: db.HarnessTurnRef{UUID: task.ID}, Calls: [4]string{"a", "b", "c", "d"}, AtFault: partialBatch, Final: [4]string{"succeeded", "succeeded", "succeeded", "succeeded"}, Overlap: true, NoReclaim: true, Replayed: true, Histories: 2, Writes: 1}
		switch task.Fault {
		case batchWorker:
			p.WorkerPID = 123
		case batchCancel:
			p.Writes = 0
			p.Calls[3] = ""
			p.Final = [4]string{"succeeded", "cancelled", "cancelled", "not dispatched"}
		case batchFailure:
			p.Final[1] = "failed"
		case batchLoss:
			p.Final[1] = "lost"
		}
		for _, change := range []func(*batchProof){
			func(p *batchProof) { p.Overlap = false }, func(p *batchProof) { p.Writes++ }, func(p *batchProof) { p.AtFault[3] = "queued" }, func(p *batchProof) { p.AtFault[0] = "running" }, func(p *batchProof) { p.NoReclaim = false }, func(p *batchProof) { p.Calls[1] = p.Calls[0] }, func(p *batchProof) { p.Histories-- }, func(p *batchProof) { p.Final[0] = "cancelled" }, func(p *batchProof) { p.Replayed = false },
		} {
			bad := p
			change(&bad)
			if bad.valid(task) {
				t.Fatal(task.Fault, bad)
			}
		}
		s.Results = append(s.Results, outcome{ID: task.ID, Fault: task.Fault, Hit: true, Batch: &p})
	}
	if err = s.validate(); err != nil {
		t.Fatal(err)
	}
}

func TestBatchContinuation(t *testing.T) {
	p := task("test", batchFailure, 1)
	var uses, results []modelPart
	for i := range batchSize {
		uses = append(uses, modelPart{Type: "tool_use", ID: p.batchID(i)})
		results = append(results, modelPart{Type: "tool_result", ToolID: p.batchID(i), Failed: i == 1, Content: json.RawMessage(fmt.Sprintf("%q", p.value(i)))})
	}
	check := func(parts []modelPart) error {
		calls, _ := json.Marshal(uses)
		data, _ := json.Marshal(parts)
		_, err := p.batchHistory([]message{{Role: "assistant", Content: calls}, {Role: "user", Content: data}})
		return err
	}
	if check(results[:2]) == nil {
		t.Fatal("partial batch accepted")
	}
	if check(append(results, results[0])) == nil {
		t.Fatal("duplicate accepted")
	}
	results[1].Failed = false
	if check(results) == nil {
		t.Fatal("false success accepted")
	}
	results[1].Failed = true
	if err := check(results); err != nil {
		t.Fatal(err)
	}
}
