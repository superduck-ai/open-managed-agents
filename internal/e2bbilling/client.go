package e2bbilling

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/logging"
)

const (
	maxBatchSandboxIDs = 100
	maxResponseBytes   = 32 << 20
	basePath           = "/billing/v1"
)

type money struct {
	Amount   string `json:"amount"`
	Currency string `json:"currency"`
}

type sandboxCost struct {
	SandboxID string    `json:"sandbox_id"`
	State     string    `json:"state"`
	AsOf      time.Time `json:"as_of"`
	Final     bool      `json:"final"`
	Cost      struct {
		Total money `json:"total"`
	} `json:"cost"`
}

type batchGetResult struct {
	Items    []sandboxCost `json:"items"`
	NotFound []string      `json:"not_found"`
	AsOf     time.Time     `json:"as_of"`
}

type timePeriod struct {
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
}

type groupBy struct {
	Type string `json:"type"`
	Key  string `json:"key"`
}

type costQuery struct {
	TimePeriod  timePeriod `json:"time_period"`
	Granularity string     `json:"granularity"`
	TimeZone    string     `json:"time_zone,omitempty"`
	Metrics     []string   `json:"metrics,omitempty"`
	GroupBy     []groupBy  `json:"group_by,omitempty"`
	PageSize    int        `json:"page_size,omitempty"`
	PageToken   string     `json:"page_token,omitempty"`
}

type costRow struct {
	Period      timePeriod         `json:"period"`
	Group       map[string]*string `json:"group"`
	Metrics     costRowMetrics     `json:"metrics"`
	Provisional bool               `json:"provisional"`
}

type costRowMetrics struct {
	Cost *money `json:"cost"`
}

type costQueryResult struct {
	Rows          []costRow `json:"rows"`
	AsOf          time.Time `json:"as_of"`
	NextPageToken string    `json:"next_page_token"`
}

type client struct {
	baseURL string
	apiKey  string
	http    *http.Client
	logger  *slog.Logger
}

func newClient(apiURL, apiKey string, httpClient *http.Client, logger *slog.Logger) (*client, error) {
	parsed, err := url.Parse(apiURL)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return nil, errors.New("e2b-router billing requires an absolute api url")
	}
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	return &client{
		baseURL: strings.TrimRight(parsed.String(), "/") + basePath,
		apiKey:  apiKey,
		http:    httpClient,
		logger:  logging.LoggerOrDefault(logger),
	}, nil
}

func (c *client) batchGetSandboxCosts(ctx context.Context, sandboxIDs []string) (batchGetResult, error) {
	result := batchGetResult{Items: []sandboxCost{}, NotFound: []string{}}
	for start := 0; start < len(sandboxIDs); start += maxBatchSandboxIDs {
		end := min(start+maxBatchSandboxIDs, len(sandboxIDs))
		var page batchGetResult
		body := struct {
			SandboxIDs []string `json:"sandbox_ids"`
		}{SandboxIDs: sandboxIDs[start:end]}
		if err := c.post(ctx, "/sandboxes/cost:batchGet", body, &page); err != nil {
			return batchGetResult{}, err
		}
		result.Items = append(result.Items, page.Items...)
		result.NotFound = append(result.NotFound, page.NotFound...)
		if page.AsOf.After(result.AsOf) {
			result.AsOf = page.AsOf
		}
	}
	return result, nil
}

func (c *client) queryCost(ctx context.Context, query costQuery) (costQueryResult, error) {
	var result costQueryResult
	if err := c.post(ctx, "/cost:query", query, &result); err != nil {
		return costQueryResult{}, err
	}
	return result, nil
}

func (c *client) post(ctx context.Context, path string, body, out any) error {
	payload, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("encode billing request: %w", err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+path, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("build billing request: %w", err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	request.Header.Set("X-API-Key", c.apiKey)
	started := time.Now()
	response, err := c.http.Do(request)
	if err != nil {
		return fmt.Errorf("call e2b-router billing: %w", err)
	}
	defer func() { _ = response.Body.Close() }()
	requestID := response.Header.Get("X-SCP-Request-Id")
	c.logger.DebugContext(ctx, "e2b-router billing request completed",
		"operation", path, "status", response.StatusCode, "x_scp_request_id", requestID, "duration_ms", time.Since(started).Milliseconds())
	data, err := io.ReadAll(io.LimitReader(response.Body, maxResponseBytes))
	if err != nil {
		return fmt.Errorf("read billing response: %w", err)
	}
	if response.StatusCode != http.StatusOK {
		return apiError(response, data, requestID)
	}
	if err := json.Unmarshal(data, out); err != nil {
		return invalidResponse(err)
	}
	return nil
}

func apiError(response *http.Response, data []byte, requestID string) error {
	var payload struct {
		Reason    string `json:"reason"`
		Retryable bool   `json:"retryable"`
	}
	_ = json.Unmarshal(data, &payload)
	return newAPIError(&APIError{
		Status:     response.StatusCode,
		Reason:     payload.Reason,
		Retryable:  payload.Retryable,
		RetryAfter: retryAfter(response.Header.Get("Retry-After")),
		RequestID:  requestID,
	})
}

func retryAfter(value string) time.Duration {
	if seconds, err := strconv.Atoi(strings.TrimSpace(value)); err == nil && seconds >= 0 {
		return time.Duration(seconds) * time.Second
	}
	if at, err := http.ParseTime(value); err == nil {
		return max(time.Until(at), 0)
	}
	return 0
}
