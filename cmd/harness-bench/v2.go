package main

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
)

func (b *bench) runV2(ctx context.Context, t *trial) (outcome, error) {
	agent, vault := b.agent, ""
	if t.Fault == "F13" {
		parent, err := b.call(ctx, "/v1/agents", "", map[string]any{"name": "Coordinator", "model": map[string]string{"id": "bench/claude-sonnet-4-6"}, "multiagent": map[string]any{"type": "multiagent_20261001", "subagents": map[string]any{"type": "enabled", "inline_agents": map[string]string{"type": "enabled"}}}})
		if err != nil {
			return outcome{}, err
		}
		agent = parent.ID
	}
	if isTool(t.Fault) {
		policy := "always_allow"
		if strings.HasPrefix(t.Fault, "F08") {
			policy = "always_ask"
		} else {
			t.allowed.Store(true)
		}
		agent, vault = b.tools[policy], b.vault
	}
	session, err := b.session(ctx, agent, vault)
	if err != nil {
		return outcome{}, err
	}
	b.sim.active.Store(session.UUID, t)
	b.sim.active.Store(t.ID, t)
	defer b.sim.active.Delete(session.UUID)
	defer b.sim.active.Delete(t.ID)
	if t.compactCase() {
		return b.compactSession(ctx, t, session)
	}
	if t.isSandbox() {
		return b.sandboxCase(ctx, t, session)
	}
	at, err := b.exercise(ctx, t, session)
	t.confirm(at)
	r := outcome{Withheld: t.withheld, ToolLoss: t.toolLoss, Infra: t.infra, Partition: t.partition, Crashes: t.crashes, Replacements: t.replacements, CanaryMS: t.canaries, Parallel: t.parallel, FirstClaimRedelivered: t.redeliveries, Hit: !at.IsZero()}
	if r.Hit {
		r.RecoveryMS = time.Since(at).Milliseconds()
	}
	return r, err
}

func (b *bench) exercise(ctx context.Context, t *trial, s db.Session) (time.Time, error) {
	var zero time.Time
	if t.Fault == stickyRecovery {
		return b.stickyRecovery(ctx, t, s)
	}
	if strings.HasPrefix(t.Fault, "failback") {
		return b.failback(ctx, t, s)
	}
	if t.Fault == combinedExpiry || t.Fault == quorumFault || t.Fault == streamFullFault {
		if err := b.pinCacheOwner(ctx, t, s.UUID, "w1"); err != nil {
			return zero, err
		}
	}
	path := "/v1/sessions/" + s.ExternalID
	id, err := b.submit(ctx, path, t.Inputs[0])
	if err != nil {
		return zero, err
	}
	b.sim.log.add("observations", t.ID, id)
	if b.services != nil && isInfra(t.Fault) {
		t.infra = &infraProof{}
		return b.infrastructure(ctx, t, s, id)
	}
	if slices.Contains(partitionCases, t.Fault) {
		return b.partition(ctx, t, s, id)
	}
	if slices.Contains(crashCases, t.Fault) {
		return b.crash(ctx, t, s, id)
	}
	switch t.Fault {
	case "F11", "F11-completed":
		return b.interrupt(ctx, t, s, id)
	case "rate-limit", "exhausted":
		return b.throttle(ctx, t, s, id)
	case "claim-cancel", "claim-committed":
		return b.cancelClaim(ctx, t, s, id)
	case "graceful", drainGlobal, drainDirect, drainDirectTimeout, repeatDirect, repeatGlobal:
		return b.graceful(ctx, t, s, id)
	case "F06":
		at, err := b.inject(ctx, t, nil)
		if err != nil {
			return at, err
		}
		return at, b.verify(ctx, t, s, []string{id})
	}
	if slices.Contains(v3Cases, t.Fault) {
		return b.longTask(ctx, t, s, id)
	}
	if !isTool(t.Fault) {
		return zero, fmt.Errorf("unsupported case %s", t.Fault)
	}
	if b.toolLoss && t.Fault != "preflight" {
		return b.toolLossFault(ctx, t, s, id)
	}
	at, err := b.toolFault(ctx, t, s)
	t.release()
	if err != nil {
		return at, err
	}
	if err = b.verify(ctx, t, s, []string{id}); err != nil {
		return at, err
	}
	return at, checkEffects(t.plan, b.sim.effects.forCase(t.ID))
}
