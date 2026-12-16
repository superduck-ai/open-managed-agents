package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
)

type sandboxProof struct {
	Cancel                                                *cancelProof `json:"cancel,omitempty"`
	dir, caseID                                           string
	scope                                                 db.SandboxToolCallScope
	WorkerPID                                             int
	UUID, State                                           string
	Attempt, Effects, Histories                           int
	Killed, Discarded, Retried, Conflict, Late, NoReclaim bool
}

func (p *sandboxProof) valid(t plan) bool {
	if p == nil || p.UUID == "" || p.Attempt != 1 || p.Effects != 1 || p.Histories != 2 || !p.Retried || !p.Conflict || !p.NoReclaim {
		return false
	}
	if t.sandboxLost() {
		return p.WorkerPID == 0 && p.Killed && !p.Discarded && p.Late && p.State == "lost"
	}
	return (p.WorkerPID > 0) == t.workerCrash() && !p.Killed && p.Discarded != t.workerCrash() && !p.Late && p.State == "succeeded"
}

func (s *suite) checkSandbox() error {
	if len(s.Results) != len(sandboxCases) || len(s.Tasks) != len(sandboxCases) || s.ConvergedAt == nil {
		return errors.New("incomplete sandbox run")
	}
	for i, r := range s.Results {
		if r.Fault != sandboxCases[i] || !r.Sandbox.valid(s.Tasks[i]) {
			return fmt.Errorf("invalid sandbox evidence %s", r.ID)
		}
	}
	return nil
}

func (s *suite) sandboxReport() string {
	if s.Profile != "sandbox-loss" {
		return ""
	}
	var out strings.Builder
	out.WriteString("\n## Sandbox effects (local executor, simulated E2B)\n\n|Case|State|Attempts|Effects|Late|Retry|Conflict rejected|No reclaim|Histories|\n|---|---|---|---|---|---|---|---|---|\n")
	for _, r := range s.Results {
		if p := r.Sandbox; p != nil {
			fmt.Fprintf(&out, "|%s|%s|%d|%d|%t|%t|%t|%t|%d|\n", r.Fault, p.State, p.Attempt, p.Effects, p.Late, p.Retried, p.Conflict, p.NoReclaim, p.Histories)
		}
	}
	return out.String()
}

func (b *bench) sandboxCase(ctx context.Context, t *trial, s db.Session) (outcome, error) {
	var r outcome
	c, err := b.sandboxFixture(ctx, s)
	if err != nil {
		return r, err
	}
	t.release()
	id, err := b.submit(ctx, "/v1/sessions/"+s.ExternalID, t.Inputs[0])
	if err != nil {
		return r, err
	}
	if t.batchCase() {
		return b.exerciseBatch(ctx, t, s, id, c)
	}
	p := &sandboxProof{}
	t.sandbox = p
	r.Sandbox = p
	if err = c.start(ctx, t.plan); err != nil {
		return r, err
	}
	p.UUID, p.Attempt = c.call.UUID, c.call.Attempt
	dir, err := os.MkdirTemp(b.dir, "effect-")
	if err != nil {
		return r, err
	}
	p.dir, p.caseID, p.scope = dir, t.ID, c.scope
	if t.cancelCase() {
		return b.cancelCase(ctx, t, s, id, c)
	}
	if err = applySandboxEffect(ctx, t.plan, dir); err != nil {
		return r, err
	}

	body := fmt.Sprintf(`{"content":[{"type":"text","text":"applied-%s"}],"isError":false}`, t.ID)
	at, err := b.interruptSandbox(ctx, t, c, body)
	if err != nil {
		return r, err
	}
	b.sim.log.add("faults", t.ID, struct {
		Fault, Call string
		WorkerPID   int
		At          time.Time
	}{t.Fault, p.UUID, p.WorkerPID, at})
	t.confirm(at)
	r.Hit = true
	if err = b.replaySandbox(ctx, c, p, body); err != nil {
		return r, err
	}
	if err = b.verify(ctx, t, s, []string{id}); err != nil {
		return r, err
	}
	r.RecoveryMS = time.Since(at).Milliseconds()
	var extra sandboxClaims
	if err = c.request(ctx, "claims?max=2", "", 200, &extra); err != nil {
		return r, err
	}
	p.NoReclaim = len(extra.Calls) == 0
	if err = readEffect(dir, t.plan); err != nil {
		return r, err
	}
	p.Effects = 1
	if !p.valid(t.plan) {
		return r, fmt.Errorf("sandbox proof %+v", p)
	}
	return r, nil
}

func (b *bench) replaySandbox(ctx context.Context, c sandboxClient, p *sandboxProof, body string) error {
	want := "succeeded"
	if p.Killed {
		want = "lost"
	}
	err := poll(ctx, 90*time.Second, func() (bool, error) {
		row, err := b.database.GetSandboxToolCall(ctx, c.scope)
		if err != nil {
			return false, err
		}
		if row.State == "running" && p.Killed {
			var extra sandboxClaims
			if err := c.request(ctx, "claims?max=2", "", 200, &extra); err != nil {
				return false, err
			}
			if len(extra.Calls) != 0 {
				return false, errors.New("sandbox reclaimed during executor loss")
			}

			select {
			case <-ctx.Done():
				return false, ctx.Err()
			case <-time.After(900 * time.Millisecond):
			}
			return false, nil
		}
		if row.State != want || row.UUID != p.UUID || row.Attempt != 1 {
			return false, fmt.Errorf("unexpected sandbox state %s attempt %d", row.State, row.Attempt)
		}
		return true, nil
	})
	if err != nil {
		return fmt.Errorf("sandbox terminal: %w", err)
	}
	path := p.UUID + "/result"
	if p.Killed {
		if err = c.request(ctx, path, body, 200, nil); err != nil {
			return err
		}
	}
	var reply sandboxClaim
	if err = c.request(ctx, path, body, 200, &reply); err != nil {
		return err
	}
	p.Retried = reply.State == want && reply.UUID == p.UUID && reply.Attempt == 1
	if err = c.request(ctx, path, strings.Replace(body, "applied", "altered", 1), 409, nil); err != nil {
		return err
	}
	p.Conflict = true
	row, err := b.database.GetSandboxToolCall(ctx, c.scope)
	if err != nil {
		return err
	}
	p.State = row.State
	p.Late = len(row.LateResult) > 0
	if p.Killed {
		if len(row.Result) > 0 || !strings.Contains(string(row.LateResult), "applied-"+p.caseID) {
			return errors.New("late result not audit-only")
		}
	} else if row.ResultSHA256 == nil || *row.ResultSHA256 != fmt.Sprintf("%x", sha256.Sum256([]byte(body))) {
		return errors.New("changed result digest")
	}
	return nil
}

func readEffect(dir string, p plan) error {
	want := p.ID
	if strings.Contains(p.Fault, "-bash-") {
		want += "\n"
	}
	for name, expected := range map[string]string{"output": want, "ledger": p.ID + "\n"} {
		data, err := os.ReadFile(dir + "/" + name)
		if err != nil || string(data) != expected {
			return errors.Join(err, fmt.Errorf("unexpected sandbox %s", name))
		}
	}
	return nil
}

func applySandboxEffect(ctx context.Context, p plan, dir string) error {
	script := `printf %s "$1" > output`
	if strings.Contains(p.Fault, "-bash-") {
		script = `echo "$1" >> output`
	}
	script += ` && echo "$1" >> ledger`
	if p.sandboxLost() {
		script += ` && read -r unused`
	}
	cmd := exec.CommandContext(ctx, "/bin/bash", "--noprofile", "--norc", "-ec", script, "bench", p.ID)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=/usr/bin:/bin"}
	if !p.sandboxLost() {
		return errors.Join(cmd.Run(), readEffect(dir, p))
	}
	pipe, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	defer pipe.Close()
	if err = cmd.Start(); err != nil {
		return err
	}
	err = poll(ctx, 5*time.Second, func() (bool, error) { return readEffect(dir, p) == nil, nil })
	killErr := cmd.Process.Kill()
	waitErr := cmd.Wait()
	if err != nil || killErr != nil || waitErr == nil {
		return errors.Join(err, killErr, errors.New("executor kill failed"))
	}
	return nil
}

func (p plan) workerCrash() bool { return strings.HasSuffix(p.Fault, "-worker") }

func (c sandboxClient) dropResult(ctx context.Context, body string) error {
	target, err := url.Parse(c.base)
	if err != nil {
		return err
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	var accepted atomic.Bool
	proxy.ModifyResponse = func(res *http.Response) error {
		if res.StatusCode != http.StatusOK {
			return nil
		}
		accepted.Store(true)
		return io.ErrUnexpectedEOF
	}
	proxy.ErrorHandler = func(w http.ResponseWriter, _ *http.Request, _ error) {
		conn, _, err := http.NewResponseController(w).Hijack()
		if err == nil {
			conn.Close()
		}
	}
	server := httptest.NewServer(proxy)
	defer server.Close()
	c.base = server.URL + "/"
	err = c.request(ctx, c.call.UUID+"/result", body, 200, nil)
	if !accepted.Load() || !errors.Is(err, io.EOF) {
		return errors.Join(err, errors.New("missing committed PUT with lost response"))
	}
	return nil
}

func (b *bench) interruptSandbox(ctx context.Context, t *trial, c sandboxClient, body string) (time.Time, error) {
	p := t.sandbox
	if t.sandboxLost() {
		p.Killed = true
		return time.Now(), nil
	}
	if !t.workerCrash() {
		err := c.dropResult(ctx, body)
		p.Discarded = err == nil
		return time.Now(), err
	}
	commit, err := t.wait(ctx, "model-commit", 5*time.Second)
	if err != nil {
		return time.Time{}, err
	}
	worker := b.children[commit.PID]
	if worker == nil || !strings.HasPrefix(worker.name, "w") {
		return time.Time{}, errors.New("missing originating harness worker")
	}
	p.WorkerPID = commit.PID
	at, err := b.restart(ctx, t, worker)
	if err != nil {
		return at, err
	}
	return at, c.request(ctx, p.UUID+"/result", body, 200, nil)
}

func (b *bench) auditSandbox(ctx context.Context, t plan, p *sandboxProof) error {
	row, err := b.database.GetSandboxToolCall(ctx, p.scope)
	if err != nil {
		return err
	}
	if row.UUID != p.UUID || row.State != p.State || row.Attempt != 1 {
		return errors.New("sandbox state changed during drain")
	}
	more, err := b.database.ClaimSandboxToolCalls(ctx, p.scope, 1)
	if err != nil || len(more) != 0 {
		return errors.Join(err, errors.New("sandbox reclaim after drain"))
	}
	return checkEffect(p.dir, t, p.Effects)
}

func (b *bench) runSandboxLoss(ctx context.Context, s *suite) error {
	split := slices.IndexFunc(s.Tasks, plan.workerCrash)
	if split < 0 {
		return errors.New("missing worker cases")
	}
	if err := b.batch(ctx, s, s.Tasks[:split]); err != nil {
		return err
	}
	for i := split; i < len(s.Tasks); i++ {
		if err := b.batch(ctx, s, s.Tasks[i:i+1]); err != nil {
			return err
		}
	}
	if err := b.drain(ctx); err != nil {
		return err
	}
	for i, r := range s.Results {
		if err := b.auditSandbox(ctx, s.Tasks[i], r.Sandbox); err != nil {
			return err
		}
	}
	return nil
}
