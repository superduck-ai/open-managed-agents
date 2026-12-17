package e2bbilling

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/superduck-ai/open-managed-agents/internal/sandboxcost"
)

const (
	sessionTagGroup  = "tag:session_uuid"
	sessionTagKey    = "session_uuid"
	queryPageSize    = 1000
	granularityDaily = "DAILY"
	timeZoneUTC      = "UTC"
	groupTypeTag     = "TAG"
	costMetric       = "cost"
	day              = 24 * time.Hour
)

type SourceConfig struct {
	APIURL      string
	APIKey      string
	LateDays    int
	PageTimeout time.Duration
}

type Source struct {
	client      *client
	correction  time.Duration
	pageTimeout time.Duration
	now         func() time.Time
}

func NewSource(cfg SourceConfig, httpClient *http.Client, logger *slog.Logger) (*Source, error) {
	c, err := newClient(cfg.APIURL, cfg.APIKey, httpClient, logger)
	if err != nil {
		return nil, err
	}
	return &Source{
		client:      c,
		correction:  time.Duration(cfg.LateDays+1) * day,
		pageTimeout: cfg.PageTimeout,
		now:         time.Now,
	}, nil
}

func (s *Source) CorrectionWindow() time.Duration {
	return s.correction
}

func (s *Source) CurrentCosts(ctx context.Context, externalIDs []string) (sandboxcost.CurrentCosts, error) {
	result, err := s.client.batchGetSandboxCosts(ctx, externalIDs)
	if err != nil {
		return sandboxcost.CurrentCosts{}, err
	}
	observedAt := s.now().UTC()
	costs := sandboxcost.CurrentCosts{
		Observations: make([]sandboxcost.CurrentCostObservation, 0, len(result.Items)),
		Missing:      result.NotFound,
	}
	for _, item := range result.Items {
		observation := sandboxcost.CurrentCostObservation{
			ExternalID:  item.SandboxID,
			Amount:      item.Cost.Total.Amount,
			Currency:    item.Cost.Total.Currency,
			Provisional: !item.Final,
			AsOf:        later(item.AsOf, result.AsOf).UTC(),
		}
		if item.Final {
			observation.StableAfter = observedAt.Add(s.correction)
		}
		costs.Observations = append(costs.Observations, observation)
	}
	return costs, nil
}

func (s *Source) DailyCosts(ctx context.Context, window sandboxcost.TimeWindow) (sandboxcost.DailyCosts, error) {
	query := costQuery{
		TimePeriod:  timePeriod{Start: window.Start, End: window.End},
		Granularity: granularityDaily,
		TimeZone:    timeZoneUTC,
		Metrics:     []string{costMetric},
		GroupBy:     []groupBy{{Type: groupTypeTag, Key: sessionTagKey}},
		PageSize:    queryPageSize,
	}
	var costs sandboxcost.DailyCosts
	for {
		page, err := s.queryPage(ctx, query)
		if err != nil {
			return sandboxcost.DailyCosts{}, err
		}
		costs.AsOf = later(costs.AsOf, page.AsOf)
		for _, row := range page.Rows {
			if cost, ok := sessionDayCost(row); ok {
				costs.Days = append(costs.Days, cost)
			}
		}
		if page.NextPageToken == "" {
			return costs, nil
		}
		query.PageToken = page.NextPageToken
	}
}

func (s *Source) queryPage(ctx context.Context, query costQuery) (costQueryResult, error) {
	pageCtx, cancel := context.WithTimeout(ctx, s.pageTimeout)
	defer cancel()
	return s.client.queryCost(pageCtx, query)
}

func sessionDayCost(row costRow) (sandboxcost.SessionDayCost, bool) {
	value := row.Group[sessionTagGroup]
	if value == nil || row.Metrics.Cost == nil {
		return sandboxcost.SessionDayCost{}, false
	}
	sessionUUID, err := uuid.Parse(*value)
	if err != nil {
		return sandboxcost.SessionDayCost{}, false
	}
	return sandboxcost.SessionDayCost{
		SessionUUID: sessionUUID.String(),
		Day:         row.Period.Start.UTC(),
		Amount:      row.Metrics.Cost.Amount,
		Currency:    row.Metrics.Cost.Currency,
		Provisional: row.Provisional,
	}, true
}

func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}
