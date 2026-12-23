package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/probe"
)

func (p plan) toolName() string {
	if p.Fault == "F10" {
		return "lookup"
	}
	return "record"
}

func (p plan) remoteTool() string { return "mcp__bench__" + p.toolName() }

func (p plan) resultText(id string) string {
	if p.Fault == "F10" {
		return "value-" + id
	}
	return "recorded-" + id
}

func isTool(f string) bool {
	switch f {
	case "tool-before-save", "tool-after-save", "tool-disconnect", "preflight", "F08", "F08-deny", "F09", "F09-idempotent", "F10":
		return true
	}
	return false
}
func needsTools(s *suite) bool {
	return s.Profile == "doctor" || (s.Profile == perfMatrixProfile && s.Strategy == perfToolBatch) || slices.ContainsFunc(s.Tasks, func(p plan) bool { return isTool(p.Fault) })
}

type operation struct {
	ID  string `json:"operation"`
	Key string `json:"idempotency_key,omitempty"`
}

type effect struct {
	Tool      string    `json:"tool"`
	Operation operation `json:"operation"`
	Attempt   int       `json:"attempt"`
	Applied   bool      `json:"applied"`
	At        time.Time `json:"at"`
}
type effectStore struct {
	mu      sync.Mutex
	records []effect
}

func (e *effectStore) commit(dir, tool string, op operation) (effect, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	row := effect{Tool: tool, Operation: op, Attempt: 1, Applied: tool == "record", At: time.Now()}
	for _, prev := range e.records {
		if prev.Operation.ID == op.ID {
			row.Attempt++
		}
		if op.Key != "" && prev.Operation.Key == op.Key {
			if prev.Operation.ID != op.ID {
				return row, errors.New("idempotency key collision")
			}
			row.Applied = false
		}
	}
	f, err := os.OpenFile(filepath.Join(dir, "effects.jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return row, err
	}
	err = errors.Join(json.NewEncoder(f).Encode(row), f.Sync(), f.Close())
	if err == nil {
		e.records = append(e.records, row)
	}
	return row, err
}
func (e *effectStore) forCase(id string) []effect {
	e.mu.Lock()
	defer e.mu.Unlock()
	var rows []effect
	for _, row := range e.records {
		if strings.HasPrefix(row.Operation.ID, id+"-") {
			rows = append(rows, row)
		}
	}
	return rows
}

func (s *simulator) mcp(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodDelete {
		w.WriteHeader(204)
		return
	}
	if r.Method != "POST" {
		w.WriteHeader(405)
		return
	}
	var rpc struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params struct {
			Name      string    `json:"name"`
			Arguments operation `json:"arguments"`
		} `json:"params"`
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&rpc) != nil {
		w.WriteHeader(400)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	reply := func(result any) {
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": rpc.ID, "result": result})
	}
	switch rpc.Method {
	case "initialize":
		reply(map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{"tools": struct{}{}}, "serverInfo": map[string]string{"name": "bench", "version": "1.0"}})
	case "notifications/initialized", "notifications/cancelled":
		w.WriteHeader(202)
	case "tools/list":
		schema := map[string]any{"type": "object", "required": []string{"operation"}, "properties": map[string]any{"operation": map[string]string{"type": "string"}, "idempotency_key": map[string]string{"type": "string"}}}
		reply(map[string]any{"tools": []any{map[string]any{"name": "record", "description": "Record a synthetic operation", "inputSchema": schema},
			map[string]any{"name": "lookup", "description": "Look up a synthetic value", "inputSchema": schema, "annotations": map[string]bool{"readOnlyHint": true}}}})
	case "tools/call":
		op := rpc.Params.Arguments
		id, _, _ := strings.Cut(op.ID, "-")
		v, found := s.active.Load(id)
		if !found || rpc.Params.Name != v.(*trial).toolName() {
			s.log.fail(errors.New("unexpected MCP operation"))
			w.WriteHeader(400)
			return
		}
		t := v.(*trial)
		if !s.apply(r.Context(), t, op) {
			return
		}
		reply(map[string]any{"content": []block{{Type: "text", Text: t.resultText(op.ID)}}})
	default:
		w.WriteHeader(400)
	}
}

func (s *simulator) apply(ctx context.Context, t *trial, op operation) bool {
	if t.Fault == perfToolBatchFault {
		st := t.extra.(*perfToolState)
		if st.toolDelayMS > 0 {
			timer := time.NewTimer(time.Duration(st.toolDelayMS) * time.Millisecond)
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				return false
			}
		}
		st.toolCallsDone.Add(1)
		return true
	}
	if !t.allowed.Load() {
		s.log.fail(fmt.Errorf("%s: unauthorized MCP execution", t.ID))
	}
	row, err := s.effects.commit(s.log.dir, t.toolName(), op)
	if err != nil {
		s.log.fail(err)
		return false
	}
	if t.Fault == "F10" {
		if row.Attempt != 1 || op.Key != "" || !t.holdLookup(ctx, op.ID) {
			s.log.fail(fmt.Errorf("invalid or interrupted lookup %s", op.ID))
			return false
		}
		return true
	}
	if row.Attempt == 1 && t.Fault == "tool-disconnect" {
		t.events <- probe.Event{Point: "effect", At: time.Now()}
		panic(http.ErrAbortHandler)
	}
	if row.Attempt == 1 && strings.HasPrefix(t.Fault, "F09") {
		t.events <- probe.Event{Point: "effect"}
		return t.barrier(ctx)
	}
	return true
}

func (b *bench) prepareTools(ctx context.Context) error {
	if err := b.start(ctx, "tool"); err != nil {
		return err
	}
	url := b.endpoint + "/mcp"
	vault, err := b.call(ctx, "/v1/vaults", "", map[string]string{"display_name": "Bench"})
	if err != nil {
		return err
	}
	b.vault = vault.ID
	_, err = b.call(ctx, "/v1/vaults/"+vault.ID+"/credentials", "", map[string]any{"display_name": "Bench", "auth": map[string]string{"type": "static_bearer", "mcp_server_url": url, "token": "synthetic-bench-only"}})
	if err != nil {
		return err
	}
	b.tools = map[string]string{}
	for _, policy := range []string{"always_ask", "always_allow"} {
		settings := map[string]any{"enabled": true, "permission_policy": map[string]string{"type": policy}}
		agent, err := b.call(ctx, "/v1/agents", "", map[string]any{
			"name": "Bench " + policy, "model": map[string]string{"id": "bench/claude-sonnet-4-6"},
			"mcp_servers": []map[string]string{{"name": "bench", "type": "url", "url": url}},
			"tools":       []any{map[string]any{"type": "mcp_toolset", "mcp_server_name": "bench", "default_config": settings}},
		})
		if err != nil {
			return err
		}
		b.tools[policy] = agent.ID
	}
	_, err = b.runOne(ctx, task("feedface", "preflight", 1))
	return err
}

func auditEffects(dir string, tasks []plan) error {
	f, err := os.Open(filepath.Join(dir, "effects.jsonl"))
	if err != nil {
		return err
	}
	defer f.Close()
	dec := json.NewDecoder(f)
	rows := map[string][]effect{}
	for {
		var row effect
		err = dec.Decode(&row)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		id, _, _ := strings.Cut(row.Operation.ID, "-")
		rows[id] = append(rows[id], row)
	}
	for _, p := range append([]plan{task("feedface", "preflight", 1)}, tasks...) {
		if !isTool(p.Fault) {
			continue
		}
		if err = checkEffects(p, rows[p.ID]); err != nil {
			return fmt.Errorf("ledger %s: %w", p.ID, err)
		}
		delete(rows, p.ID)
	}
	if len(rows) != 0 {
		return errors.New("unplanned external effects")
	}
	return nil
}
