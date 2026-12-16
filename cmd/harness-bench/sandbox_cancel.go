package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http/httptrace"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
)

const (
	cancelBeforeStart = "sandbox-write-before-start"
	cancelRunning     = "sandbox-bash-stop"
	cancelUpload      = "sandbox-write-upload"
	cancelRace        = "sandbox-bash-competing"
	cancelAfter       = "sandbox-write-completed"
	deadlineStop      = "sandbox-bash-deadline-stop"
	deadlineSuccess   = "sandbox-write-deadline-success"
)

var sandboxCancelCases = []string{cancelBeforeStart, cancelRunning, cancelUpload, cancelRace, cancelAfter, deadlineStop, deadlineSuccess}

type cancelProof struct {
	Reason, AtStop, Turn string
	InFlight, Heartbeats int
	ElapsedMS            int64
}

func (p plan) cancelCase() bool { return slices.Contains(sandboxCancelCases, p.Fault) }

func (p plan) isSandbox() bool {
	return p.batchCase() || p.cancelCase() || slices.Contains(sandboxCases, p.Fault)
}

func (p plan) deadlineCase() bool { return p.Fault == deadlineStop || p.Fault == deadlineSuccess }

func (p plan) expectedTurn() string {
	if p.Fault == rollbackLimit {
		return "failed"
	}
	if p.Fault == batchCancel || p.cancelCase() && !p.deadlineCase() && p.Fault != cancelAfter {
		return db.HarnessInterrupted
	}
	return "completed"
}

func (p plan) sandboxFailed() bool {
	return p.sandboxLost() || p.Fault == deadlineStop || p.expectedTurn() == db.HarnessInterrupted
}

func (p plan) effectCount() int {
	switch p.Fault {
	case cancelBeforeStart, cancelRunning, deadlineStop:
		return 0
	}
	return 1
}

func checkEffect(dir string, p plan, count int) error {
	if count == 1 {
		return readEffect(dir, p)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 0 || count != 0 {
		return errors.Join(err, errors.New("unexpected sandbox effect"))
	}
	return nil
}

func (p *sandboxProof) validCancel(t plan) bool {
	if p == nil || p.Cancel == nil || p.UUID == "" || p.Attempt != 1 || p.Effects != t.effectCount() || p.Histories != 2 || !p.NoReclaim || !p.Conflict || p.Late {
		return false
	}
	c := p.Cancel
	if c.Turn != t.expectedTurn() || p.Retried != (t.Fault != cancelBeforeStart) {
		return false
	}
	return c.validOutcome(t, p.State)
}

func (c cancelProof) validOutcome(t plan, state string) bool {
	if t.deadlineCase() {
		if c.Reason != "deadline" || c.Heartbeats < 1 || c.ElapsedMS < 180000 {
			return false
		}
	} else if t.Fault != cancelAfter && c.Reason != "user" {
		return false
	}
	if t.Fault == cancelBeforeStart {
		return c.AtStop == "cancelled" && state == "cancelled"
	}
	if t.Fault == cancelAfter {
		return c.Reason == "" && c.AtStop == "succeeded" && state == "succeeded"
	}
	if c.AtStop != "cancel_requested" {
		return false
	}
	switch t.Fault {
	case cancelRunning, deadlineStop:
		return state == "cancelled"
	case cancelUpload:
		return c.InFlight == 1 && state == "succeeded"
	case cancelRace:
		return c.InFlight == 2 && (state == "cancelled" || state == "succeeded")
	case deadlineSuccess:
		return state == "succeeded"
	}
	return false
}

func (s *suite) checkSandboxCancel() error {
	if len(s.Results) != len(sandboxCancelCases) || len(s.Tasks) != len(sandboxCancelCases) || s.ConvergedAt == nil {
		return errors.New("incomplete sandbox cancellation run")
	}
	for i, r := range s.Results {
		if r.Fault != sandboxCancelCases[i] || !r.Sandbox.validCancel(s.Tasks[i]) {
			return fmt.Errorf("invalid cancellation evidence %s", r.ID)
		}
	}
	return nil
}

func (s *suite) cancelReport() string {
	if s.Profile != "sandbox-cancel" {
		return ""
	}
	var out strings.Builder
	out.WriteString("\n## Sandbox cancellation (local executor, simulated E2B)\n\n|Case|At stop|Reason|In-flight PUTs|Final|Turn|Effects|\n|---|---|---|---|---|---|---|\n")
	for _, r := range s.Results {
		if p := r.Sandbox; p != nil && p.Cancel != nil {
			c := p.Cancel
			fmt.Fprintf(&out, "|%s|%s|%s|%d|%s|%s|%d|\n", r.Fault, c.AtStop, c.Reason, c.InFlight, p.State, c.Turn, p.Effects)
		}
	}
	return out.String()
}

func (b *bench) runSandboxCancel(ctx context.Context, s *suite) error {
	if err := b.batch(ctx, s, s.Tasks); err != nil {
		return err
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

func (b *bench) cancelCase(ctx context.Context, t *trial, s db.Session, id string, c sandboxClient) (outcome, error) {
	p := t.sandbox
	p.Cancel = &cancelProof{}
	r := outcome{Sandbox: p}
	if t.effectCount() == 1 {
		if err := applySandboxEffect(ctx, t.plan, p.dir); err != nil {
			return r, err
		}
	}
	success := fmt.Sprintf(`{"content":[{"type":"text","text":"applied-%s"}],"isError":false}`, t.ID)
	stop := `{"content":[{"type":"text","text":"stopped"}],"isError":true}`
	interrupted := c
	interrupted.reason = "stop_requested"
	if t.deadlineCase() {
		interrupted.reason = "deadline"
	}
	path := c.call.UUID + "/result"
	interrupt := func() error {
		return b.control(ctx, "/v1/sessions/"+s.ExternalID, map[string]string{"type": "user.interrupt"})
	}
	if t.Fault == cancelAfter {
		if err := c.request(ctx, path, success, 200, nil); err != nil {
			return r, err
		}
		if _, err := t.wait(ctx, "F07", 20*time.Second); err != nil {
			return r, err
		}
	}
	capture := func() error {
		if t.deadlineCase() {
			if err := c.awaitDeadline(ctx, p.Cancel); err != nil {
				return err
			}
		} else if err := interrupt(); err != nil {
			return err
		}
		t.confirm(time.Now())
		row, err := b.database.GetSandboxToolCall(ctx, c.scope)
		if err != nil {
			return err
		}
		p.Cancel.AtStop = row.State
		if row.CancelReason != nil {
			p.Cancel.Reason = *row.CancelReason
		}
		b.sim.log.add("faults", t.ID, *p.Cancel)
		return nil
	}
	var err error
	switch t.Fault {
	case cancelUpload, cancelRace:
		err = raceSandboxReports(ctx, t, c, interrupted, success, stop, capture)
	default:
		err = capture()
	}
	if err != nil {
		return r, err
	}
	r.Hit = true
	switch t.Fault {
	case cancelBeforeStart:
		var state sandboxClaim
		err = c.request(ctx, c.call.UUID+"/events", `{"attempt":1,"event":"started"}`, 200, &state)
		if err == nil && state.State != "cancelled" {
			err = errors.New("stale start accepted")
		}
	case cancelRunning, deadlineStop:
		err = interrupted.request(ctx, path, stop, 200, nil)
	case deadlineSuccess:
		err = c.request(ctx, path, success, 200, nil)
	}
	if err != nil {
		return r, err
	}
	if err = b.checkCancelResult(ctx, p, c, interrupted, success, stop); err != nil {
		return r, err
	}

	if err = b.verify(ctx, t, s, []string{id}); err != nil {
		return r, err
	}
	p.Cancel.Turn = t.expectedTurn()
	p.Effects = t.effectCount()
	if err = checkEffect(p.dir, t.plan, p.Effects); err != nil {
		return r, err
	}
	r.RecoveryMS = time.Since(t.confirmed).Milliseconds()
	if !p.validCancel(t.plan) {
		return r, fmt.Errorf("invalid stop %+v state %s", *p.Cancel, p.State)
	}
	return r, nil
}

func (c sandboxClient) awaitDeadline(ctx context.Context, p *cancelProof) error {
	start := time.Now()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Second):
		}
		var reply sandboxClaim
		if err := c.request(ctx, c.call.UUID+"/events", `{"attempt":1,"event":"heartbeat"}`, 200, &reply); err != nil {
			return err
		}
		p.Heartbeats++
		p.ElapsedMS = time.Since(start).Milliseconds()
		if reply.State == "cancel_requested" {
			return nil
		}
		if reply.State != "running" {
			return fmt.Errorf("unexpected heartbeat state %s", reply.State)
		}
	}
}

func raceSandboxReports(ctx context.Context, t *trial, c, interrupted sandboxClient, success, stop string, capture func() error) error {
	count := 1
	if t.Fault == cancelRace {
		count++
	}
	ready := make(chan struct{}, count)
	release := make(chan struct{})
	done := make(chan error, count)
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	upload := func(client sandboxClient, body string) {
		trace := &httptrace.ClientTrace{Got100Continue: func() {
			ready <- struct{}{}
			select {
			case <-release:
			case <-ctx.Done():
			}
		}}
		done <- client.request(httptrace.WithClientTrace(ctx, trace), client.call.UUID+"/result", body, 200, nil)
	}
	go upload(c, success)
	if count == 2 {
		go upload(interrupted, stop)
	}
	for range count {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-done:
			return errors.Join(err, errors.New("PUT ended before interrupt"))
		case <-ready:
			t.sandbox.Cancel.InFlight++
		}
	}
	err := capture()
	close(release)
	accepted, conflicts := 0, 0
	for range count {
		e := <-done
		switch {
		case e == nil:
			accepted++
		case errors.Is(e, errSandboxConflict):
			conflicts++
		default:
			err = errors.Join(err, e)
		}
	}
	if accepted != 1 || conflicts != count-1 {
		return errors.Join(err, fmt.Errorf("accepted %d conflicts %d", accepted, conflicts))
	}
	return err
}

func (b *bench) checkCancelResult(ctx context.Context, p *sandboxProof, c, interrupted sandboxClient, success, stop string) error {
	row, err := b.database.GetSandboxToolCall(ctx, c.scope)
	if err != nil {
		return err
	}
	p.State = row.State
	path := p.UUID + "/result"
	winner, loser, body, other := c, interrupted, success, stop
	if row.State == "cancelled" {
		winner, loser, body, other = interrupted, c, stop, success
	}
	if p.Cancel.AtStop != "cancelled" {
		if row.ResultSHA256 == nil || *row.ResultSHA256 != fmt.Sprintf("%x", sha256.Sum256([]byte(body))) {
			return errors.New("winner digest mismatch")
		}
		var replay sandboxClaim
		if err = winner.request(ctx, path, body, 200, &replay); err != nil {
			return err
		}
		p.Retried = replay.State == row.State && replay.UUID == p.UUID && replay.Attempt == 1
	} else if row.ResultSHA256 != nil {
		return errors.New("unexpected pre-start result")
	}
	if err = loser.request(ctx, path, other, 409, nil); err != nil {
		return err
	}
	p.Conflict = true
	final, err := b.database.GetSandboxToolCall(ctx, c.scope)
	if err != nil {
		return err
	}
	if final.State != row.State || final.Attempt != 1 || final.UUID != p.UUID || final.FinishedAt == nil || row.FinishedAt == nil || !final.FinishedAt.Equal(*row.FinishedAt) || !sameDigest(row.ResultSHA256, final.ResultSHA256) {
		return errors.New("terminal sandbox result changed")
	}
	p.Late = len(final.LateResult) > 0
	var extra sandboxClaims
	if err = c.request(ctx, "claims?max=2", "", 200, &extra); err != nil {
		return err
	}
	p.NoReclaim = len(extra.Calls) == 0
	return nil
}

func sameDigest(a, b *string) bool { return a == nil && b == nil || a != nil && b != nil && *a == *b }
