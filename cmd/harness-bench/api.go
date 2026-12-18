package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

type api struct {
	orgUUID, base, agent, env, workspace string
	client                               *http.Client
	database                             *db.DB
}

type event struct {
	Stop struct {
		Type string `json:"type"`
	} `json:"stop_reason"`

	MCPUse    string  `json:"mcp_tool_use_id"`
	Failed    bool    `json:"is_error"`
	ToolUse   string  `json:"tool_use_id"`
	Result    string  `json:"result"`
	ID        string  `json:"id"`
	Type      string  `json:"type"`
	Processed *string `json:"processed_at"`
	Content   []block `json:"content"`
	Error     struct {
		Type string `json:"type"`
	} `json:"error"`
	Delta struct {
		Content block `json:"content"`
	} `json:"delta"`
}
type response struct {
	NextPage string  `json:"next_page"`
	ID       string  `json:"id"`
	Data     []event `json:"data"`
}

func (a *api) request(ctx context.Context, path, key string, input any) (*http.Response, error) {
	body, err := json.Marshal(input)
	if err != nil {
		return nil, err
	}
	method := "POST"
	if input == nil {
		method = "GET"
		body = nil
	}
	req, err := http.NewRequestWithContext(ctx, method, a.base+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if strings.HasPrefix(path, "/v1/") {
		query := req.URL.Query()
		query.Set("beta", "true")
		req.URL.RawQuery = query.Encode()
		req.Header.Set("Authorization", "Bearer "+config.DefaultAPIKey)
		req.Header.Set("anthropic-beta", "managed-agents-2026-04-01")
		if path == "/v1/webhooks" {
			req.Header.Add("anthropic-beta", "webhooks-2026-03-01")
		}
		req.Header.Set("anthropic-version", "2023-06-01")
	}
	if strings.HasPrefix(path, "/api/console/") {
		for _, c := range a.client.Jar.Cookies(req.URL) {
			if c.Name == "sessionKey" {
				req.Header.Set("X-CSRF-Token", auth.PlatformCSRFToken(c.Value))
			}
		}
	}
	if key != "" {
		if method == "GET" {
			req.Header.Set("Last-Event-ID", key)
		} else {
			req.Header.Set("Idempotency-Key", key)
		}
	}
	r, err := a.client.Do(req)
	if err != nil {
		return nil, err
	}
	if r.StatusCode/100 != 2 {
		r.Body.Close()
		return nil, fmt.Errorf("%s %s returned %d", method, path, r.StatusCode)
	}
	return r, nil
}

func (a *api) call(ctx context.Context, path, key string, input any) (response, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var result response
	r, err := a.request(ctx, path, key, input)
	if err != nil {
		return result, err
	}
	defer r.Body.Close()
	err = json.NewDecoder(r.Body).Decode(&result)
	return result, err
}

func (a *api) setup(ctx context.Context, cfg config.Config, endpoint string) error {
	jar, err := cookiejar.New(nil)
	if err != nil {
		return err
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.MaxIdleConns = 256
	tr.MaxIdleConnsPerHost = 128
	tr.IdleConnTimeout = 90 * time.Second
	a.client = &http.Client{Jar: jar, Transport: tr}
	key, err := a.database.GetAPIKey(ctx, auth.HashAPIKey(config.DefaultAPIKey))
	if err != nil {
		return err
	}
	a.orgUUID = key.OrganizationUUID.String()
	a.workspace = key.WorkspaceUUID.String()
	_, err = a.call(ctx, "/api/auth/verify_magic_link", "", map[string]any{"credentials": map[string]string{"method": "code", "code": "123456", "email_address": cfg.Bootstrap.UserEmail}})
	if err != nil {
		return err
	}
	path := "/api/console/organizations/" + key.OrganizationUUID.String() + "/workspaces/default/llm_providers"
	_, err = a.call(ctx, path, "", map[string]any{"name": "Bench", "slug": "bench", "api_backend": "messages", "base_url": endpoint, "api_key": "local-only", "model_ids": []string{"claude-sonnet-4-6"}})
	if err != nil {
		return err
	}
	agent, err := a.call(ctx, "/v1/agents", "", map[string]any{"name": "Bench", "model": map[string]string{"id": "bench/claude-sonnet-4-6"}})
	if err != nil {
		return err
	}
	env, err := a.call(ctx, "/v1/environments", "", map[string]string{"name": "Bench"})
	a.agent, a.env = agent.ID, env.ID
	return err
}

func (a *api) session(ctx context.Context, agent, vault string) (db.Session, error) {
	body := map[string]any{"agent": agent, "environment_id": a.env, "title": "Recovery benchmark"}
	if vault != "" {
		body["vault_ids"] = []string{vault}
	}
	result, err := a.call(ctx, "/v1/sessions", "", body)
	if err != nil {
		return db.Session{}, err
	}
	session, found, err := a.database.GetSession(ctx, a.workspace, result.ID)
	if err != nil {
		return session, err
	}
	if !found || session.ExecutionRuntime != "cloud_harness" {
		return session, fmt.Errorf("unexpected session runtime %q", session.ExecutionRuntime)
	}
	return session, nil
}

func (a *api) submit(ctx context.Context, path, text string) (string, error) {
	return a.submitWithKey(ctx, path, text, text)
}

func (a *api) submitWithKey(ctx context.Context, path, key, text string) (string, error) {
	body := map[string]any{"events": []any{map[string]any{"type": "user.message", "content": []block{{Type: "text", Text: text}}}}}
	r, err := a.call(ctx, path+"/events?beta=true", key, body)
	if err != nil {
		return "", err
	}
	if len(r.Data) != 1 || r.Data[0].ID == "" {
		return "", errors.New("missing receipt")
	}
	return r.Data[0].ID, nil
}

func (a *api) preview(ctx context.Context, path, want string) (<-chan error, error) {
	r, err := a.request(ctx, path+"/events/stream?beta=true&event_deltas[]=agent.message", "", nil)
	if err != nil {
		return nil, err
	}
	result := make(chan error, 1)
	go func() {
		defer r.Body.Close()
		scanner := bufio.NewScanner(r.Body)
		for scanner.Scan() {
			data, ok := strings.CutPrefix(scanner.Text(), "data:")
			var e event
			if ok && json.Unmarshal([]byte(data), &e) == nil && e.Type == "event_delta" && e.Delta.Content.Text == want {
				result <- nil
				return
			}
		}
		result <- errors.New("stream ended before expected partial preview")
	}()
	return result, nil
}

func checkHistory(p plan, ids []string, events []event, thread bool) ([]string, error) {
	expected := p.Expected
	if p.Fault == rollbackLimit {
		if err := checkFailedSettlement(events, thread); err != nil {
			return nil, err
		}
		expected = nil
	}
	if p.expectedTurn() == db.HarnessInterrupted {
		expected = nil
	}
	if p.Fault == "F11" {
		expected = expected[1:]
	}
	var replies []string
	inputs := 0
	seen := map[string]bool{}
	for _, e := range events {
		switch e.Type {
		case "event_start", "event_delta":
			return nil, errors.New("preview persisted")
		case "user.message":
			if inputs >= len(ids) || (!thread && e.ID != ids[inputs]) || e.Processed == nil || len(e.Content) != 1 || e.Content[0].Text != p.Inputs[inputs] {
				return nil, fmt.Errorf("invalid input at %d", inputs)
			}
			inputs++
		case "agent.message":
			n := len(replies)
			if inputs <= n+p.Turns-len(expected) || n >= len(expected) || e.ID == "" || seen[e.ID] || len(e.Content) != 1 || e.Content[0].Text != expected[n] {
				return nil, fmt.Errorf("invalid reply at %d", n)
			}
			seen[e.ID] = true
			replies = append(replies, e.ID)
		}
	}
	if inputs != p.Turns || len(replies) != len(expected) {
		return nil, fmt.Errorf("expected %d pairs, got %d inputs %d replies", p.Turns, inputs, len(replies))
	}
	return replies, nil
}

func (a *api) reconnect(ctx context.Context, path, cursor string, ids, texts []string) error {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	r, err := a.request(ctx, path+"/events/stream", cursor, nil)
	if err != nil {
		return err
	}
	defer r.Body.Close()
	scan := bufio.NewScanner(r.Body)
	n := 0
	for scan.Scan() {
		data, ok := strings.CutPrefix(scan.Text(), "data:")
		if !ok {
			continue
		}
		var e event
		if err = json.Unmarshal([]byte(data), &e); err != nil {
			return err
		}
		switch e.Type {
		case "event_start", "event_delta":
			return errors.New("replayed a transient preview")
		case "agent.message":
			if n >= len(ids) || e.ID != ids[n] || len(e.Content) != 1 || e.Content[0].Text != texts[n] {
				return errors.New("SSE replay mismatch")
			}
			n++
		case "session.status_idle":
			if n == len(ids) {
				return nil
			}
		}
	}
	return errors.Join(scan.Err(), errors.New("SSE replay incomplete"))
}

func (a *api) eventHistory(ctx context.Context, prefix string) ([]event, error) {
	events, _, err := a.eventHistoryWithPages(ctx, prefix)
	return events, err
}

func (a *api) eventHistoryWithPages(ctx context.Context, prefix string) ([]event, int, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	base := prefix + "/events?order=asc&limit=100"
	seen := map[string]bool{}
	var events []event
	pages := 0
	for path := base; ; {
		page, err := a.call(ctx, path, "", nil)
		if err != nil {
			return nil, pages, err
		}
		pages++
		events = append(events, page.Data...)
		if page.NextPage == "" {
			return events, pages, nil
		}
		if seen[page.NextPage] {
			return nil, pages, errors.New("repeated history cursor")
		}
		seen[page.NextPage] = true
		path = base + "&page=" + url.QueryEscape(page.NextPage)
	}
}
