package messages

import (
	"context"
	"math"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/telemetry"
)

type PromptContext struct {
	Compaction        bool
	Checkpoint        bool
	TranscriptHint    bool
	VisibleReferences bool
}

type promptContextKey struct{}

func WithPromptContext(ctx context.Context, meta PromptContext) context.Context {
	return context.WithValue(ctx, promptContextKey{}, meta)
}

type promptObservation struct {
	history  *promptHistory
	scope    promptScope
	snapshot *promptSnapshot
	skip     string
}

func (t *directRoundTripper) observePrompt(call *modelCall, body []byte, backend, model string, attempt *db.HarnessLLMAttempt) {
	h := t.executor.prompts
	ref := t.scope.Lease.Ref
	if h == nil || t.scope.PublicSessionUUID == "" || ref.EffectiveThreadUUID() == "" {
		return
	}
	if !call.span.IsRecording() {
		instruments := promptMetrics.Get()
		if !instruments.requests.Enabled(call.ctx) && !instruments.tokens.Enabled(call.ctx) {
			return
		}
	}
	meta, _ := call.ctx.Value(promptContextKey{}).(PromptContext)
	phase := "main"
	if meta.Compaction {
		phase = "compaction"
	}
	key := promptScope{t.scope.OrganizationUUID, t.scope.WorkspaceUUID, t.scope.PublicSessionUUID, ref.EffectiveThreadUUID(), phase}
	next, skip := h.snapshot(body, backend, model)
	id := ""
	if attempt != nil {
		id = attempt.UUID
	}
	if next != nil {
		next.started = call.startedAt
		next.attempt = id
	}
	call.prompt = &promptObservation{history: h, scope: key, snapshot: next, skip: skip}
	call.span.SetAttributes(
		attribute.String("oma.prompt_cache.phase", phase),
		attribute.String("oma.prompt_cache.thread_uuid", key.thread),
		attribute.String("oma.prompt_cache.turn_uuid", ref.UUID),
		attribute.String("oma.prompt_cache.attempt_uuid", id),
		attribute.Bool("oma.prompt_cache.checkpoint", meta.Checkpoint),
		attribute.Bool("oma.prompt_cache.transcript_hint", meta.TranscriptHint),
		attribute.Bool("oma.prompt_cache.visible_references", meta.VisibleReferences),
	)
}

func (p *promptObservation) attributes(success bool) (string, []attribute.KeyValue) {
	if p.snapshot == nil {
		return p.skip, nil
	}
	prev := p.history.exchange(p.scope, p.snapshot, success)
	d := comparePrompts(prev, p.snapshot)
	attrs := []attribute.KeyValue{attribute.Int("oma.prompt_cache.messages", len(p.snapshot.messages))}
	if prev != nil {
		attrs = append(attrs,
			attribute.String("oma.prompt_cache.previous_attempt_uuid", prev.attempt),
			attribute.Int("oma.prompt_cache.previous_messages", len(prev.messages)),
			attribute.Int("oma.prompt_cache.shared_messages", d.common),
			attribute.Int("oma.prompt_cache.wire_shared_messages", d.wireCommon),
		)
		if d.change == "message" {
			attrs = append(attrs,
				attribute.Int("oma.prompt_cache.first_changed_index", d.common),
				attribute.String("oma.prompt_cache.previous_role", prev.messages[d.common].role),
				attribute.String("oma.prompt_cache.current_role", p.snapshot.messages[d.common].role))
		}
	}
	return d.change, attrs
}

type promptInstruments struct {
	requests metric.Int64Counter
	tokens   metric.Int64Counter
}

var promptMetrics = telemetry.NewInstruments(func(meter metric.Meter) promptInstruments {
	return promptInstruments{
		requests: telemetry.Counter(meter, "oma.prompt_cache.requests", "{request}", "CloudHarness calls by local prompt prefix change and reported cache usage"),
		tokens:   telemetry.Counter(meter, "oma.prompt_cache.input_tokens", "{token}", "CloudHarness input tokens with reported cache reads"),
	}
})

func (u tokenUsage) cacheTotal() (int64, bool) {
	if u.Input == nil || u.CacheRead == nil || *u.Input < 0 || *u.CacheRead < 0 || *u.Input > math.MaxInt64-*u.CacheRead {
		return 0, false
	}
	total := *u.Input + *u.CacheRead
	if u.CacheCreation != nil {
		if *u.CacheCreation < 0 || *u.CacheCreation > math.MaxInt64-total {
			return 0, false
		}
		total += *u.CacheCreation
	}
	return total, total > 0
}

func (c *modelCall) recordPromptCache(m modelCallMeasurement) {
	success := m.ErrorType == "" && m.Status >= 200 && m.Status < 300
	change, attrs := c.prompt.attributes(success)
	instruments := promptMetrics.Get()
	phase := attribute.String("oma.prompt_cache.phase", c.prompt.scope.phase)
	model := attribute.String("gen_ai.request.model", m.Model)
	result := attribute.Bool("oma.prompt_cache.success", success)
	state := "unknown"
	u := m.Usage
	if total, ok := u.cacheTotal(); ok {
		state = "miss"
		if *u.CacheRead > 0 {
			state = "hit"
		}
		attrs = append(attrs, attribute.Int64("oma.prompt_cache.total_input_tokens", total), attribute.Float64("oma.prompt_cache.hit_ratio", float64(*u.CacheRead)/float64(total)))
		for _, part := range tokenUsageEntries(u) {
			if part.kind != "output" {
				instruments.tokens.Add(c.ctx, *part.value, metric.WithAttributes(model, phase, result, attribute.String("gen_ai.token.type", part.kind)))
			}
		}
	}
	changeAttr := attribute.String("oma.prompt_cache.change", change)
	stateAttr := attribute.String("oma.prompt_cache.read", state)
	c.span.SetAttributes(append(attrs, changeAttr, stateAttr)...)
	instruments.requests.Add(c.ctx, 1, metric.WithAttributes(model, phase, changeAttr, stateAttr, result))
}
