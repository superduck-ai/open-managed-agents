package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/runtime/e2bruntime"
	"github.com/superduck-ai/open-managed-agents/internal/tooleval"
)

type client struct {
	db                               *db.DB
	provider                         *e2bruntime.E2BProvider
	base, key, workspace, agent, env string
	http                             *http.Client
	e2bURL, e2bKey                   string
}

type message struct {
	tooleval.Event
	Content json.RawMessage `json:"content"`
	Stop    struct {
		Type string `json:"type"`
	} `json:"stop_reason"`
	Usage struct {
		Input  int64 `json:"input_tokens"`
		Output int64 `json:"output_tokens"`
		Cache  int64 `json:"cache_read_input_tokens"`
		Write  int64 `json:"cache_creation_input_tokens"`
	} `json:"model_usage"`
	Error struct {
		Type string `json:"type"`
	} `json:"error"`
}
type response struct {
	ID      string    `json:"id"`
	Runtime string    `json:"execution_runtime"`
	Data    []message `json:"data"`
	Next    string    `json:"next_page"`
}

func open(ctx context.Context, port int) (*client, error) {
	var state struct {
		Runtime struct {
			Port int `json:"api_port"`
		} `json:"runtime"`
	}
	data, err := os.ReadFile(".run/generated/state.json")
	if err != nil || json.Unmarshal(data, &state) != nil || port != state.Runtime.Port {
		return nil, errors.New("port must match bound worktree API")
	}
	var creds struct {
		Keys []struct {
			Key string `json:"key"`
			Ref string `json:"workspace_ref"`
		} `json:"api_keys"`
	}
	b, err := os.ReadFile(".run/generated/credentials.json")
	if err != nil || json.Unmarshal(b, &creds) != nil || len(creds.Keys) == 0 || creds.Keys[0].Ref != "default" {
		return nil, errors.New("missing bound default workspace")
	}
	cfg, err := config.Load()
	if err != nil {
		return nil, err
	}
	database, err := db.OpenExisting(ctx, cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		return nil, err
	}
	key := creds.Keys[0].Key
	scope, err := database.GetAPIKey(ctx, auth.HashAPIKey(key))
	if err != nil {
		database.Close()
		return nil, err
	}
	return &client{e2bURL: cfg.E2B.APIURL, e2bKey: cfg.E2B.APIKey, db: database, provider: e2bruntime.NewProvider(cfg.E2B), base: fmt.Sprintf("http://127.0.0.1:%d/v1/", port), key: key, workspace: scope.WorkspaceUUID.String(), http: &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}

func (c *client) call(ctx context.Context, path string, input any) (response, error) {
	var value response
	method := http.MethodGet
	var body io.Reader
	if input != nil {
		data, err := json.Marshal(input)
		if err != nil {
			return value, err
		}
		method = http.MethodPost
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return value, err
	}
	req.Header.Set("x-api-key", c.key)
	req.Header.Set("anthropic-version", "2023-06-01")
	req.Header.Set("anthropic-beta", "managed-agents-2026-04-01")
	req.Header.Set("Content-Type", "application/json")
	res, err := c.http.Do(req)
	if err != nil {
		return value, err
	}
	defer res.Body.Close()
	if res.StatusCode/100 != 2 {
		var problem struct {
			Error struct {
				Type string `json:"type"`
			} `json:"error"`
		}
		json.NewDecoder(res.Body).Decode(&problem)
		return value, fmt.Errorf("%s %s HTTP %d %s", method, path, res.StatusCode, problem.Error.Type)
	}
	if strings.HasSuffix(path, "/archive") {
		return value, nil
	}
	err = json.NewDecoder(res.Body).Decode(&value)
	return value, err
}

func (c *client) setup(ctx context.Context, model string) error {
	var configs []map[string]any
	for _, name := range []string{"read", "write", "edit", "bash", "grep", "glob"} {
		configs = append(configs, map[string]any{"name": name, "enabled": true, "permission_policy": map[string]string{"type": "always_allow"}})
	}
	tools := map[string]any{"type": "agent_toolset_20260401", "default_config": map[string]bool{"enabled": false}, "configs": configs}
	agent, err := c.call(ctx, "agents", map[string]any{"name": "Tool baseline", "model": map[string]string{"id": model}, "system": "Follow the user's output format exactly. Use only the six enabled sandbox tools. Do not delegate. Treat each request as independent.", "tools": []any{tools}})
	if err != nil {
		return err
	}
	c.agent = agent.ID
	env, err := c.call(ctx, "environments", map[string]string{"name": fmt.Sprintf("Tool baseline %d", time.Now().UnixNano())})
	c.env = env.ID
	return err
}

func (c *client) archive(kind, id string) error {
	if id == "" {
		return nil
	}
	_, err := c.call(context.Background(), kind+"/"+id+"/archive", struct{}{})
	return err
}

func (c *client) turn(ctx context.Context, id, text string) ([]message, error) {
	path := "sessions/" + id + "/events"
	body := map[string]any{"events": []any{map[string]any{"type": "user.message", "content": []any{map[string]string{"type": "text", "text": text}}}}}
	receipt, err := c.call(ctx, path, body)
	if err != nil {
		return nil, err
	}
	if len(receipt.Data) != 1 {
		return nil, errors.New("missing user receipt")
	}
	start := receipt.Data[0].ID
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(850 * time.Millisecond):
		}
		page, err := c.call(ctx, path+"?order=asc&limit=100", nil)
		if err != nil {
			return nil, err
		}
		if page.Next != "" {
			return nil, errors.New("history over 100 events")
		}
		found := -1
		for i, e := range page.Data {
			if e.ID == start {
				found = i
			}
			if found < 0 {
				continue
			}
			if e.Type == "session.error" {
				return nil, fmt.Errorf("session error %s", e.Error.Type)
			}
			if e.Type == "session.status_idle" {
				if e.Stop.Type != "end_turn" {
					return nil, fmt.Errorf("stop %s", e.Stop.Type)
				}
				return page.Data[found+1 : i], nil
			}
		}
	}
}
