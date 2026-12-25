package sandboxcost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

const (
	costQueryPath    = "billing/v1/cost:query"
	sessionTagKey    = "session_uuid"
	sessionTagGroup  = "tag:" + sessionTagKey
	queryPageSize    = 5000
	maxQueryPages    = 1000
	maxResponseBytes = 32 << 20
	requestTimeout   = 45 * time.Second
	minimumRetryWait = time.Second
)

type money struct {
	Amount   string `json:"amount"`
	Currency string `json:"currency"`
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
	TimeZone    string     `json:"time_zone"`
	Metrics     []string   `json:"metrics"`
	GroupBy     []groupBy  `json:"group_by"`
	PageSize    int        `json:"page_size"`
	PageToken   string     `json:"page_token,omitempty"`
}

type costRow struct {
	Period  timePeriod         `json:"period"`
	Group   map[string]*string `json:"group"`
	Metrics struct {
		Cost *money `json:"cost"`
	} `json:"metrics"`
	Provisional bool `json:"provisional"`
}

type costPage struct {
	Rows          []costRow `json:"rows"`
	AsOf          time.Time `json:"as_of"`
	NextPageToken string    `json:"next_page_token"`
}

type RouterSource struct {
	endpoint string
	apiKey   string
	http     *http.Client
}

func NewRouterSource(cfg config.SandboxCostConfig) (*RouterSource, error) {
	endpoint, err := url.JoinPath(cfg.APIURL, costQueryPath)
	if err != nil {
		return nil, fmt.Errorf("build e2b-router billing url: %w", err)
	}
	return &RouterSource{
		endpoint: endpoint,
		apiKey:   cfg.APIKey,
		http: &http.Client{
			Timeout:       requestTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

func (s *RouterSource) DailyCosts(ctx context.Context, start, end time.Time) (DailyCosts, error) {
	query := costQuery{
		TimePeriod:  timePeriod{Start: start, End: end},
		Granularity: "DAILY",
		TimeZone:    "UTC",
		Metrics:     []string{"cost"},
		GroupBy:     []groupBy{{Type: "TAG", Key: sessionTagKey}},
		PageSize:    queryPageSize,
	}
	var costs DailyCosts
	for range maxQueryPages {
		page, err := s.queryPage(ctx, query)
		if err != nil {
			return DailyCosts{}, err
		}
		costs.AsOf = page.AsOf
		for _, row := range page.Rows {
			if day, ok := sessionDay(row); ok {
				costs.Days = append(costs.Days, day)
			}
		}
		if page.NextPageToken == "" {
			return costs, nil
		}
		query.PageToken = page.NextPageToken
	}
	return DailyCosts{}, errTooManyPages
}

func (s *RouterSource) queryPage(ctx context.Context, query costQuery) (costPage, error) {
	for {
		page, err := s.post(ctx, query)
		var failure *RouterError
		if !errors.As(err, &failure) || failure.Status != http.StatusTooManyRequests {
			return page, err
		}
		select {
		case <-ctx.Done():
			return costPage{}, errors.Join(ctx.Err(), err)
		case <-time.After(max(failure.RetryAfter, minimumRetryWait)):
		}
	}
}

func (s *RouterSource) post(ctx context.Context, query costQuery) (costPage, error) {
	payload, err := json.Marshal(query)
	if err != nil {
		return costPage{}, fmt.Errorf("encode billing request: %w", err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, s.endpoint, bytes.NewReader(payload))
	if err != nil {
		return costPage{}, fmt.Errorf("build billing request: %w", err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-API-Key", s.apiKey)
	response, err := s.http.Do(request)
	if err != nil {
		return costPage{}, fmt.Errorf("call e2b-router billing: %w", err)
	}
	defer func() { _ = response.Body.Close() }()
	body := io.LimitReader(response.Body, maxResponseBytes)
	if response.StatusCode != http.StatusOK {
		return costPage{}, routerError(response, body)
	}
	var page costPage
	if err := json.NewDecoder(body).Decode(&page); err != nil {
		return costPage{}, fmt.Errorf("decode billing response: %w", err)
	}
	if page.AsOf.IsZero() {
		return costPage{}, errMissingAsOf
	}
	return page, nil
}

func sessionDay(row costRow) (db.SandboxCostDay, bool) {
	tag := row.Group[sessionTagGroup]
	if tag == nil || row.Metrics.Cost == nil {
		return db.SandboxCostDay{}, false
	}
	sessionUUID, err := uuid.Parse(*tag)
	if err != nil {
		return db.SandboxCostDay{}, false
	}
	return db.SandboxCostDay{
		SessionUUID: sessionUUID.String(),
		UsageDate:   row.Period.Start.UTC().Format(time.DateOnly),
		Currency:    row.Metrics.Cost.Currency,
		Amount:      row.Metrics.Cost.Amount,
		Provisional: row.Provisional,
	}, true
}

func routerError(response *http.Response, body io.Reader) error {
	var payload struct {
		Reason string `json:"reason"`
	}
	_ = json.NewDecoder(body).Decode(&payload)
	seconds, _ := strconv.Atoi(response.Header.Get("Retry-After"))
	return &RouterError{
		Status:     response.StatusCode,
		Reason:     payload.Reason,
		RequestID:  response.Header.Get("X-SCP-Request-Id"),
		RetryAfter: time.Duration(seconds) * time.Second,
	}
}
