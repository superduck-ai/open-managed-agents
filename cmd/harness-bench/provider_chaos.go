package main

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/billing"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/pricing"
	"go.yaml.in/yaml/v3"
)

const (
	providerChaosProfile   = "provider-chaos"
	providerTransientFault = "provider-transient-429-500"
	providerDeferredFault  = "provider-deferred-retry"
	providerStreamEOFFault = "provider-mid-stream-eof"
	providerAuthFailFault  = "provider-auth-401"
	providerBudgetFault    = "provider-soft-budget"
	providerBudgetModelID  = "claude-budget-test"
	providerDefaultModel   = "claude-sonnet-4-6"
)

type localProviderEntry struct {
	Slug       string
	Name       string
	APIBackend string
	BaseURL    string
	APIKey     string
	ModelID    string
}

type localModelProvidersYAML struct {
	Version   int `yaml:"version"`
	Providers []struct {
		Slug       string   `yaml:"slug"`
		Name       string   `yaml:"name"`
		APIBackend string   `yaml:"api_backend"`
		BaseURL    string   `yaml:"base_url"`
		APIKey     string   `yaml:"api_key"`
		ModelIDs   []string `yaml:"model_ids"`
		Models     []struct {
			ID string `yaml:"id"`
		} `yaml:"models"`
	} `yaml:"providers"`
}

func resolveLocalModelProvidersPath() (string, error) {
	if p := strings.TrimSpace(os.Getenv("OMA_BENCH_MODEL_PROVIDERS_FILE")); p != "" {
		return p, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".oma-dev", "model-providers.yaml"), nil
}

func loadLocalModelProviders() (messages localProviderEntry, openai localProviderEntry, err error) {
	path, err := resolveLocalModelProvidersPath()
	if err != nil {
		return localProviderEntry{}, localProviderEntry{}, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return localProviderEntry{}, localProviderEntry{}, fmt.Errorf("read local model providers %s: %w", path, err)
	}
	var parsed localModelProvidersYAML
	if err := yaml.Unmarshal(data, &parsed); err != nil {
		return localProviderEntry{}, localProviderEntry{}, fmt.Errorf("parse local model providers: %w", err)
	}
	for _, p := range parsed.Providers {
		modelID := ""
		if len(p.Models) > 0 {
			modelID = strings.TrimSpace(p.Models[0].ID)
		} else if len(p.ModelIDs) > 0 {
			modelID = strings.TrimSpace(p.ModelIDs[0])
		}
		if p.BaseURL == "" || p.APIKey == "" || modelID == "" {
			continue
		}
		entry := localProviderEntry{
			Slug:       p.Slug,
			Name:       p.Name,
			APIBackend: p.APIBackend,
			BaseURL:    p.BaseURL,
			APIKey:     p.APIKey,
			ModelID:    modelID,
		}
		if entry.APIBackend == "messages" && messages.ModelID == "" {
			messages = entry
		}
		if entry.APIBackend == "chat_completions" && openai.ModelID == "" {
			openai = entry
		}
	}
	if messages.ModelID == "" || openai.ModelID == "" {
		return localProviderEntry{}, localProviderEntry{}, errors.New("missing local messages or chat_completions provider with api_key and model")
	}
	return messages, openai, nil
}

func loadLocalModelIDs() []string {
	msg, oai, err := loadLocalModelProviders()
	if err != nil {
		return nil
	}
	ids := []string{msg.ModelID}
	if !slices.Contains(ids, oai.ModelID) {
		ids = append(ids, oai.ModelID)
	}
	return ids
}

func providerChaosPrices(extraModels []string) []pricing.CatalogPrice {
	out := []pricing.CatalogPrice{
		{
			Model: providerDefaultModel,
			Price: billing.ModelPrice{
				Source:         "openrouter",
				SourceModel:    providerDefaultModel,
				SourceCurrency: "USD",
				Version:        "ledger-benchmark",
				Rates:          &billing.Rates{Input: new("3"), Output: new("15")},
			},
			Original: []byte("{}"),
		},
		{
			Model: providerBudgetModelID,
			Price: billing.ModelPrice{
				Source:         "openrouter",
				SourceModel:    providerBudgetModelID,
				SourceCurrency: "USD",
				Version:        "provider-chaos-budget",
				Rates:          &billing.Rates{Input: new("50000"), Output: new("50000")},
			},
			Original: []byte("{}"),
		},
	}
	seen := map[string]bool{providerDefaultModel: true, providerBudgetModelID: true}
	for _, m := range extraModels {
		if m == "" || seen[m] {
			continue
		}
		seen[m] = true
		out = append(out, pricing.CatalogPrice{
			Model: m,
			Price: billing.ModelPrice{
				Source:         "openrouter",
				SourceModel:    m,
				SourceCurrency: "USD",
				Version:        "provider-chaos-real",
				Rates:          &billing.Rates{Input: new("0.28"), Output: new("0.42")},
			},
			Original: []byte("{}"),
		})
	}
	return out
}

type providerProxyStats struct {
	attempts       atomic.Int32
	injectedFaults atomic.Int32
	upstreamOK     atomic.Int32
}

func newProviderFaultProxy(upstreamBaseURL string, injectStatus int, retryAfter string) (*httptest.Server, *providerProxyStats, error) {
	target, err := url.Parse(upstreamBaseURL)
	if err != nil {
		return nil, nil, err
	}
	stats := &providerProxyStats{}
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.FlushInterval = -1
	baseDirector := proxy.Director
	proxy.Director = func(req *http.Request) {
		baseDirector(req)
		req.Host = target.Host
	}
	proxy.Transport = &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		ResponseHeaderTimeout: 30 * time.Second,
	}
	proxy.ModifyResponse = func(resp *http.Response) error {
		if resp.StatusCode/100 == 2 {
			stats.upstreamOK.Add(1)
		}
		return nil
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if stats.attempts.Add(1) == 1 {
			stats.injectedFaults.Add(1)
			w.Header().Set("Content-Type", "application/json")
			if retryAfter != "" {
				w.Header().Set("Retry-After", retryAfter)
			}
			w.WriteHeader(injectStatus)
			if injectStatus == http.StatusTooManyRequests {
				_, _ = w.Write([]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"injected proxy 429"}}`))
			} else {
				_, _ = w.Write([]byte(`{"error":{"message":"injected proxy 503","type":"server_error"}}`))
			}
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	return srv, stats, nil
}

type providerChaosProof struct {
	TransientAttempts      int
	TransientInput         int64
	TransientOutput        int64
	TransientModelUSD      string
	TransientEndEvents     int
	DeferredAttempts       int
	DeferredDelayMS        int64
	DeferredMaxEpoch       int64
	DeferredInput          int64
	DeferredOutput         int64
	DeferredModelUSD       string
	StreamEOFAttempts      int
	StreamEOFMaxEpoch      int64
	StreamEOFInput         int64
	StreamEOFOutput        int64
	StreamEOFModelUSD      string
	StreamEOFMessages      int
	AuthFailAttempts       int
	AuthFailErrorType      string
	AuthFailStopReason     string
	AuthFailInput          int64
	AuthFailOutput         int64
	AuthFailModelUSD       string
	BudgetPaused           bool
	BudgetGateRejected     bool
	BudgetResumed          bool
	BudgetInput            int64
	BudgetOutput           int64
	BudgetModelUSD         string
	RealMessagesModel      string
	RealMessagesInjected   int
	RealMessagesUpstreamOK int
	RealMessagesInput      int64
	RealMessagesOutput     int64
	RealMessagesModelUSD   string
	RealOpenAIModel        string
	RealOpenAIInjected     int
	RealOpenAIUpstreamOK   int
	RealOpenAIInput        int64
	RealOpenAIOutput       int64
	RealOpenAIModelUSD     string
	AfterCanaryMS          int64
}

func positiveUSD(s string) bool {
	r, ok := new(big.Rat).SetString(s)
	return ok && r.Sign() > 0
}

func (p *providerChaosProof) validSynthetic() bool {
	if p.TransientAttempts != 3 || p.TransientInput != 1000 || p.TransientOutput != 500 || p.TransientModelUSD != "0.010500" || p.TransientEndEvents < 1 {
		return false
	}
	if p.DeferredAttempts != 2 || p.DeferredDelayMS < 4500 || p.DeferredMaxEpoch < 2 || p.DeferredInput != 1000 || p.DeferredOutput != 500 || p.DeferredModelUSD != "0.010500" {
		return false
	}
	if p.StreamEOFAttempts != 2 || p.StreamEOFMaxEpoch < 2 || p.StreamEOFMessages != 1 || p.StreamEOFInput != 1400 || p.StreamEOFOutput != 500 || p.StreamEOFModelUSD != "0.011700" {
		return false
	}
	if p.AuthFailAttempts != 1 || p.AuthFailErrorType != "model_request_failed_error" || p.AuthFailStopReason != "retries_exhausted" || p.AuthFailInput != 0 || p.AuthFailOutput != 0 || p.AuthFailModelUSD != "0.000000" {
		return false
	}
	return p.BudgetPaused && p.BudgetGateRejected && p.BudgetResumed && p.BudgetInput == 2000 && p.BudgetOutput == 1000 && p.BudgetModelUSD == "150.000000"
}

func (p *providerChaosProof) valid() bool {
	if p == nil || !p.validSynthetic() {
		return false
	}
	if p.RealMessagesModel == "" || p.RealMessagesInjected != 1 || p.RealMessagesUpstreamOK < 1 || p.RealMessagesInput <= 0 || p.RealMessagesOutput <= 0 || !positiveUSD(p.RealMessagesModelUSD) {
		return false
	}
	if p.RealOpenAIModel == "" || p.RealOpenAIInjected != 1 || p.RealOpenAIUpstreamOK < 1 || p.RealOpenAIInput <= 0 || p.RealOpenAIOutput <= 0 || !positiveUSD(p.RealOpenAIModelUSD) {
		return false
	}
	return p.AfterCanaryMS > 0
}

type providerChaosTrialState struct {
	mu      sync.Mutex
	firstAt time.Time
	delayMS int64
}

func (p plan) providerChaosCase() bool {
	return p.Fault == providerTransientFault ||
		p.Fault == providerDeferredFault ||
		p.Fault == providerStreamEOFFault ||
		p.Fault == providerAuthFailFault ||
		p.Fault == providerBudgetFault
}

func (t *trial) providerChaosCase() bool {
	return t != nil && t.plan.providerChaosCase()
}

func sendProviderChaosSSE(w http.ResponseWriter, id, model, answer string, inputTokens, outputTokens int64) {
	w.Header().Set("Content-Type", "text/event-stream")
	send := func(kind, fields string) {
		fmt.Fprintf(w, "event: %s\ndata: {\"type\":%q,%s}\n\n", kind, kind, fields)
		w.(http.Flusher).Flush()
	}
	send("message_start", fmt.Sprintf(`"message":{"id":"msg_%s","type":"message","role":"assistant","model":%q,"content":[],"usage":{"input_tokens":%d,"output_tokens":0}}`, id, model, inputTokens))
	send("content_block_start", `"index":0,"content_block":{"type":"text","text":""}`)
	send("content_block_delta", fmt.Sprintf(`"index":0,"delta":{"type":"text_delta","text":%q}`, answer))
	send("content_block_stop", `"index":0`)
	send("message_delta", fmt.Sprintf(`"delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":%d}`, outputTokens))
	send("message_stop", `"stop_sequence":null`)
}

func hijackStreamEOF(w http.ResponseWriter, id string, inputTokens int64) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	send := func(kind, fields string) {
		fmt.Fprintf(w, "event: %s\ndata: {\"type\":%q,%s}\n\n", kind, kind, fields)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}
	send("message_start", fmt.Sprintf(`"message":{"id":"msg_%s_eof","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[],"usage":{"input_tokens":%d,"output_tokens":0}}`, id, inputTokens))
	if hj, ok := w.(http.Hijacker); ok {
		if conn, _, err := hj.Hijack(); err == nil {
			_ = conn.Close()
		}
	}
}

func (s *simulator) handleProviderChaos(w http.ResponseWriter, _ *http.Request, t *trial, rawMessages []message) {
	id, answer, err := derive(rawMessages)
	if err != nil {
		s.log.fail(fmt.Errorf("providerChaos bad history %s err=%v", t.ID, err))
		w.WriteHeader(400)
		return
	}
	n := t.attempts.Add(1)
	s.log.add("observations", t.ID, fmt.Sprintf("provider-chaos-%s-attempt-%d", t.Fault, n))
	switch t.Fault {
	case providerTransientFault:
		if n == 1 {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"synthetic 429"}}`))
			return
		}
		if n == 2 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"api_error","message":"synthetic 500"}}`))
			return
		}
		sendProviderChaosSSE(w, fmt.Sprintf("%s_%d", id, n), providerDefaultModel, answer, 1000, 500)
	case providerDeferredFault:
		st, _ := t.extra.(*providerChaosTrialState)
		if n == 1 {
			if st != nil {
				st.mu.Lock()
				st.firstAt = time.Now()
				st.mu.Unlock()
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After", "6")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"deferred 429"}}`))
			return
		}
		if st != nil {
			st.mu.Lock()
			if !st.firstAt.IsZero() && st.delayMS == 0 {
				st.delayMS = time.Since(st.firstAt).Milliseconds()
			}
			st.mu.Unlock()
		}
		sendProviderChaosSSE(w, fmt.Sprintf("%s_%d", id, n), providerDefaultModel, answer, 1000, 500)
	case providerStreamEOFFault:
		if n == 1 {
			hijackStreamEOF(w, id, 400)
			return
		}
		sendProviderChaosSSE(w, fmt.Sprintf("%s_%d", id, n), providerDefaultModel, answer, 1000, 500)
	case providerAuthFailFault:
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"type":"error","error":{"type":"authentication_error","message":"invalid api key"}}`))
	case providerBudgetFault:
		sendProviderChaosSSE(w, fmt.Sprintf("%s_%d", id, n), providerBudgetModelID, answer, 1000, 500)
	}
}

func maxTrialEpoch(tr *trial) int64 {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	var maxEpoch int64
	for _, ev := range tr.eventsSeen {
		if ev.Lease.Epoch > maxEpoch {
			maxEpoch = ev.Lease.Epoch
		}
	}
	return maxEpoch
}

func (b *bench) activateTrial(sess db.Session, p plan, extra any) (*trial, func()) {
	tr := newTrial(p)
	tr.extra = extra
	tr.release()
	b.sim.active.Store(sess.UUID, tr)
	b.sim.active.Store(p.ID, tr)
	return tr, func() {
		b.sim.active.Delete(sess.UUID)
		b.sim.active.Delete(p.ID)
	}
}

func (b *bench) runProviderTransient(ctx context.Context, prefix string, proof *providerChaosProof) error {
	p := task(prefix+"1", providerTransientFault, 1)
	sess, err := b.session(ctx, b.agent, "")
	if err != nil {
		return err
	}
	tr, cleanup := b.activateTrial(sess, p, nil)
	defer cleanup()

	id1, err := b.submit(ctx, "/v1/sessions/"+sess.ExternalID, p.Inputs[0])
	if err != nil {
		return err
	}
	if err = b.verify(ctx, tr, sess, []string{id1}); err != nil {
		return err
	}
	history, err := b.eventHistory(ctx, "/v1/sessions/"+sess.ExternalID)
	if err != nil {
		return err
	}
	totals, err := b.database.SumSessionUsageTotals(ctx, sess.WorkspaceUUID, sess.ExternalID)
	if err != nil {
		return err
	}
	for _, ev := range history {
		if ev.Type == "span.model_request_end" {
			proof.TransientEndEvents++
		}
	}
	proof.TransientAttempts = int(tr.attempts.Load())
	proof.TransientInput = totals.InputTokens
	proof.TransientOutput = totals.OutputTokens
	proof.TransientModelUSD = totals.ModelCostUSD
	return nil
}

func (b *bench) runProviderDeferred(ctx context.Context, prefix string, proof *providerChaosProof) error {
	p := task(prefix+"2", providerDeferredFault, 1)
	sess, err := b.session(ctx, b.agent, "")
	if err != nil {
		return err
	}
	st := &providerChaosTrialState{}
	tr, cleanup := b.activateTrial(sess, p, st)
	defer cleanup()

	id1, err := b.submit(ctx, "/v1/sessions/"+sess.ExternalID, p.Inputs[0])
	if err != nil {
		return err
	}
	if err = b.verify(ctx, tr, sess, []string{id1}); err != nil {
		return err
	}
	totals, err := b.database.SumSessionUsageTotals(ctx, sess.WorkspaceUUID, sess.ExternalID)
	if err != nil {
		return err
	}
	st.mu.Lock()
	delayMS := st.delayMS
	st.mu.Unlock()
	proof.DeferredAttempts = int(tr.attempts.Load())
	proof.DeferredDelayMS = delayMS
	proof.DeferredMaxEpoch = maxTrialEpoch(tr)
	proof.DeferredInput = totals.InputTokens
	proof.DeferredOutput = totals.OutputTokens
	proof.DeferredModelUSD = totals.ModelCostUSD
	return nil
}

func (b *bench) runProviderStreamEOF(ctx context.Context, prefix string, proof *providerChaosProof) error {
	p := task(prefix+"3", providerStreamEOFFault, 1)
	sess, err := b.session(ctx, b.agent, "")
	if err != nil {
		return err
	}
	tr, cleanup := b.activateTrial(sess, p, nil)
	defer cleanup()

	id1, err := b.submit(ctx, "/v1/sessions/"+sess.ExternalID, p.Inputs[0])
	if err != nil {
		return err
	}
	if err = b.verify(ctx, tr, sess, []string{id1}); err != nil {
		return err
	}
	history, err := b.eventHistory(ctx, "/v1/sessions/"+sess.ExternalID)
	if err != nil {
		return err
	}
	totals, err := b.database.SumSessionUsageTotals(ctx, sess.WorkspaceUUID, sess.ExternalID)
	if err != nil {
		return err
	}
	for _, ev := range history {
		if ev.Type == "agent.message" {
			proof.StreamEOFMessages++
		}
	}
	proof.StreamEOFAttempts = int(tr.attempts.Load())
	proof.StreamEOFMaxEpoch = maxTrialEpoch(tr)
	proof.StreamEOFInput = totals.InputTokens
	proof.StreamEOFOutput = totals.OutputTokens
	proof.StreamEOFModelUSD = totals.ModelCostUSD
	return nil
}

func (b *bench) waitProviderEvent(ctx context.Context, path, kind string, limit time.Duration) (event, error) {
	var found event
	err := poll(ctx, limit, func() (bool, error) {
		res, err := b.call(ctx, path+"/events?order=asc&limit=100", "", nil)
		if err != nil {
			return false, err
		}
		for _, e := range res.Data {
			if e.Type == kind {
				found = e
				return true, nil
			}
		}
		return false, nil
	})
	if err != nil {
		return found, fmt.Errorf("waiting for %s: %w", kind, err)
	}
	return found, nil
}

func (b *bench) runProviderAuthFail(ctx context.Context, prefix string, proof *providerChaosProof) error {
	p := task(prefix+"4", providerAuthFailFault, 1)
	sess, err := b.session(ctx, b.agent, "")
	if err != nil {
		return err
	}
	tr, cleanup := b.activateTrial(sess, p, nil)
	defer cleanup()

	if _, err = b.submit(ctx, "/v1/sessions/"+sess.ExternalID, p.Inputs[0]); err != nil {
		return err
	}
	path := "/v1/sessions/" + sess.ExternalID
	idle, err := b.waitProviderEvent(ctx, path, "session.status_idle", 30*time.Second)
	if err != nil {
		return err
	}
	history, err := b.eventHistory(ctx, path)
	if err != nil {
		return err
	}
	totals, err := b.database.SumSessionUsageTotals(ctx, sess.WorkspaceUUID, sess.ExternalID)
	if err != nil {
		return err
	}
	for _, ev := range history {
		if ev.Type == "session.error" {
			proof.AuthFailErrorType = ev.Error.Type
		}
	}
	proof.AuthFailAttempts = int(tr.attempts.Load())
	proof.AuthFailStopReason = idle.Stop.Type
	proof.AuthFailInput = totals.InputTokens
	proof.AuthFailOutput = totals.OutputTokens
	proof.AuthFailModelUSD = totals.ModelCostUSD
	return nil
}

func (b *bench) runProviderBudget(ctx context.Context, prefix string, proof *providerChaosProof) error {
	provPath := "/api/console/organizations/" + b.orgUUID + "/workspaces/default/llm_providers"
	if _, err := b.call(ctx, provPath, "", map[string]any{
		"name":        "BenchBudget",
		"slug":        "bench-budget",
		"api_backend": "messages",
		"base_url":    b.endpoint,
		"api_key":     "local-only",
		"model_ids":   []string{providerBudgetModelID},
	}); err != nil {
		return err
	}
	agentResp, err := b.call(ctx, "/v1/agents", "", map[string]any{
		"name":  "BenchBudget",
		"model": map[string]string{"id": "bench-budget/" + providerBudgetModelID},
	})
	if err != nil {
		return err
	}
	created, err := b.call(ctx, "/v1/sessions", "", map[string]any{
		"agent":          agentResp.ID,
		"environment_id": b.env,
		"title":          "Budget benchmark",
		"budget": map[string]any{
			"type": "limit",
			"max_list_cost": map[string]string{
				"amount":   "100",
				"currency": "USD",
			},
		},
	})
	if err != nil {
		return err
	}
	sess, found, err := b.database.GetSession(ctx, b.workspace, created.ID)
	if err != nil || !found {
		return fmt.Errorf("load budget session found=%t err=%w", found, err)
	}
	p := task(prefix+"5", providerBudgetFault, 2)
	tr, cleanup := b.activateTrial(sess, p, nil)
	defer cleanup()

	path := "/v1/sessions/" + sess.ExternalID
	id1, err := b.submit(ctx, path, p.Inputs[0])
	if err != nil {
		return err
	}
	if err = b.pollSessionIdle(ctx, sess.ExternalID, 30*time.Second); err != nil {
		return fmt.Errorf("budget turn 1 idle: %w", err)
	}
	err = poll(ctx, 5*time.Second, func() (bool, error) {
		cur, ok, getErr := b.database.GetSession(ctx, b.workspace, sess.ExternalID)
		if getErr != nil || !ok {
			return false, getErr
		}
		return cur.BudgetReachedAt != nil, nil
	})
	proof.BudgetPaused = err == nil
	if err != nil {
		return fmt.Errorf("session BudgetReachedAt not set: %w", err)
	}
	if _, gateErr := b.submitWithKey(ctx, path, p.Inputs[1]+"-blocked", p.Inputs[1]); gateErr != nil {
		proof.BudgetGateRejected = true
	} else {
		return errors.New("expected budget gate to reject user.message while paused")
	}
	if _, err = b.call(ctx, path, "", map[string]any{
		"budget": map[string]any{
			"type": "limit",
			"max_list_cost": map[string]string{
				"amount":   "20000",
				"currency": "USD",
			},
		},
	}); err != nil {
		return err
	}
	id2, err := b.submit(ctx, path, p.Inputs[1])
	if err != nil {
		return err
	}
	if err = b.verify(ctx, tr, sess, []string{id1, id2}); err != nil {
		return err
	}
	proof.BudgetResumed = true
	totals, err := b.database.SumSessionUsageTotals(ctx, sess.WorkspaceUUID, sess.ExternalID)
	if err != nil {
		return err
	}
	proof.BudgetInput = totals.InputTokens
	proof.BudgetOutput = totals.OutputTokens
	proof.BudgetModelUSD = totals.ModelCostUSD
	return nil
}

type realSmokeResult struct {
	model      string
	injected   int
	upstreamOK int
	input      int64
	output     int64
	modelUSD   string
}

func (b *bench) runSingleRealSmoke(ctx context.Context, slug string, entry localProviderEntry, injectStatus int, retryAfter string) (realSmokeResult, error) {
	proxy, stats, err := newProviderFaultProxy(entry.BaseURL, injectStatus, retryAfter)
	if err != nil {
		return realSmokeResult{}, err
	}
	defer proxy.Close()

	provPath := "/api/console/organizations/" + b.orgUUID + "/workspaces/default/llm_providers"
	if _, err := b.call(ctx, provPath, "", map[string]any{
		"name":        slug,
		"slug":        slug,
		"api_backend": entry.APIBackend,
		"base_url":    proxy.URL,
		"api_key":     entry.APIKey,
		"model_ids":   []string{entry.ModelID},
	}); err != nil {
		return realSmokeResult{}, err
	}
	agentResp, err := b.call(ctx, "/v1/agents", "", map[string]any{
		"name":  slug,
		"model": map[string]string{"id": slug + "/" + entry.ModelID},
	})
	if err != nil {
		return realSmokeResult{}, err
	}
	sess, err := b.session(ctx, agentResp.ID, "")
	if err != nil {
		return realSmokeResult{}, err
	}
	path := "/v1/sessions/" + sess.ExternalID
	if _, err := b.submitWithKey(ctx, path, slug+"-pong", "Reply with exactly one word: PONG."); err != nil {
		return realSmokeResult{}, err
	}
	if _, err := b.waitProviderEvent(ctx, path, "session.status_idle", 45*time.Second); err != nil {
		return realSmokeResult{}, fmt.Errorf("%s real smoke idle: %w", slug, err)
	}
	history, err := b.eventHistory(ctx, path)
	if err != nil {
		return realSmokeResult{}, err
	}
	var replied bool
	for _, ev := range history {
		if ev.Type == "session.error" {
			return realSmokeResult{}, fmt.Errorf("%s real smoke session.error: %s", slug, ev.Error.Type)
		}
		if ev.Type == "agent.message" && len(ev.Content) > 0 && strings.TrimSpace(ev.Content[0].Text) != "" {
			replied = true
		}
	}
	if !replied {
		return realSmokeResult{}, fmt.Errorf("%s real smoke missing non-empty agent.message", slug)
	}
	totals, err := b.database.SumSessionUsageTotals(ctx, sess.WorkspaceUUID, sess.ExternalID)
	if err != nil {
		return realSmokeResult{}, err
	}
	return realSmokeResult{
		model:      entry.ModelID,
		injected:   int(stats.injectedFaults.Load()),
		upstreamOK: int(stats.upstreamOK.Load()),
		input:      totals.InputTokens,
		output:     totals.OutputTokens,
		modelUSD:   totals.ModelCostUSD,
	}, nil
}

func (b *bench) runProviderRealSmoke(ctx context.Context, proof *providerChaosProof) error {
	msgEntry, oaiEntry, err := loadLocalModelProviders()
	if err != nil {
		return err
	}
	msgRes, err := b.runSingleRealSmoke(ctx, "real-messages", msgEntry, http.StatusTooManyRequests, "1")
	if err != nil {
		return err
	}
	proof.RealMessagesModel = msgRes.model
	proof.RealMessagesInjected = msgRes.injected
	proof.RealMessagesUpstreamOK = msgRes.upstreamOK
	proof.RealMessagesInput = msgRes.input
	proof.RealMessagesOutput = msgRes.output
	proof.RealMessagesModelUSD = msgRes.modelUSD

	oaiRes, err := b.runSingleRealSmoke(ctx, "real-openai", oaiEntry, http.StatusServiceUnavailable, "")
	if err != nil {
		return err
	}
	proof.RealOpenAIModel = oaiRes.model
	proof.RealOpenAIInjected = oaiRes.injected
	proof.RealOpenAIUpstreamOK = oaiRes.upstreamOK
	proof.RealOpenAIInput = oaiRes.input
	proof.RealOpenAIOutput = oaiRes.output
	proof.RealOpenAIModelUSD = oaiRes.modelUSD
	return nil
}

func (b *bench) runProviderChaos(ctx context.Context, s *suite) error {
	p := s.Tasks[0]
	proof := &providerChaosProof{}
	prefix := p.ID[:min(12, len(p.ID))]
	start := time.Now()
	runErr := b.runProviderTransient(ctx, prefix, proof)
	if runErr == nil {
		runErr = b.runProviderDeferred(ctx, prefix, proof)
	}
	if runErr == nil {
		runErr = b.runProviderStreamEOF(ctx, prefix, proof)
	}
	if runErr == nil {
		runErr = b.runProviderAuthFail(ctx, prefix, proof)
	}
	if runErr == nil {
		runErr = b.runProviderBudget(ctx, prefix, proof)
	}
	if runErr == nil {
		runErr = b.runProviderRealSmoke(ctx, proof)
	}
	if runErr == nil {
		canaryTrial := newTrial(p)
		if err := b.canary(ctx, canaryTrial, 0); err != nil {
			runErr = fmt.Errorf("after-provider-chaos canary: %w", err)
		} else {
			proof.AfterCanaryMS = canaryTrial.canaries[0]
		}
	}
	drainErr := b.drain(ctx)
	sampleErr := b.sample(ctx, s, p.ID)
	combinedErr := errors.Join(runErr, drainErr, sampleErr)
	r := outcome{
		ID:            p.ID,
		Fault:         providerChaosProfile,
		ProviderChaos: proof,
		CanaryMS:      []int64{proof.AfterCanaryMS},
		Hit:           combinedErr == nil && proof.valid(),
		DurationMS:    time.Since(start).Milliseconds(),
	}
	if combinedErr != nil {
		r.Failure = combinedErr.Error()
	}
	s.Results = append(s.Results, r)
	return combinedErr
}

func (s *suite) checkProviderChaos() error {
	if len(s.Tasks) != 1 || len(s.Results) != 1 {
		return errors.New("incomplete provider-chaos suite")
	}
	r := s.Results[0]
	if r.Fault != providerChaosProfile || !r.ProviderChaos.valid() || len(r.CanaryMS) != 1 {
		return errors.New("missing provider-chaos proof")
	}
	return nil
}

func (s *suite) providerChaosReport() string {
	if s.Profile != providerChaosProfile || len(s.Results) == 0 || s.Results[0].ProviderChaos == nil {
		return ""
	}
	p := s.Results[0].ProviderChaos
	return fmt.Sprintf("\n### Provider chaos, retry & billing\n\n- Transient 429->500->200: attempts=%d usage=%d/%d model_usd=%s ends=%d\n- Deferred Retry-After=6s: attempts=%d delay=%dms max_epoch=%d usage=%d/%d model_usd=%s\n- Mid-stream EOF: attempts=%d max_epoch=%d messages=%d usage=%d/%d model_usd=%s\n- Auth 401 fail-fast: attempts=%d error=%s stop=%s usage=%d/%d model_usd=%s\n- Soft budget gate: paused=%t rejected=%t resumed=%t usage=%d/%d model_usd=%s\n- Real Messages (%s): injected=%d upstream_ok=%d usage=%d/%d model_usd=%s\n- Real OpenAI (%s): injected=%d upstream_ok=%d usage=%d/%d model_usd=%s\n- Canary=%d ms\n",
		p.TransientAttempts, p.TransientInput, p.TransientOutput, p.TransientModelUSD, p.TransientEndEvents,
		p.DeferredAttempts, p.DeferredDelayMS, p.DeferredMaxEpoch, p.DeferredInput, p.DeferredOutput, p.DeferredModelUSD,
		p.StreamEOFAttempts, p.StreamEOFMaxEpoch, p.StreamEOFMessages, p.StreamEOFInput, p.StreamEOFOutput, p.StreamEOFModelUSD,
		p.AuthFailAttempts, p.AuthFailErrorType, p.AuthFailStopReason, p.AuthFailInput, p.AuthFailOutput, p.AuthFailModelUSD,
		p.BudgetPaused, p.BudgetGateRejected, p.BudgetResumed, p.BudgetInput, p.BudgetOutput, p.BudgetModelUSD,
		p.RealMessagesModel, p.RealMessagesInjected, p.RealMessagesUpstreamOK, p.RealMessagesInput, p.RealMessagesOutput, p.RealMessagesModelUSD,
		p.RealOpenAIModel, p.RealOpenAIInjected, p.RealOpenAIUpstreamOK, p.RealOpenAIInput, p.RealOpenAIOutput, p.RealOpenAIModelUSD,
		p.AfterCanaryMS)
}
