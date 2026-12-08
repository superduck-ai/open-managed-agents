package pricing

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"sync"
	"time"
)

type priceSource struct {
	name  string
	url   string
	parse func([]byte) ([]CatalogPrice, error)
}

func (s *Store) Start(ctx context.Context) func() {
	ctx, cancel := context.WithCancel(ctx)
	var workers sync.WaitGroup
	if s.config.ReadOnly {
		workers.Go(func() { s.watch(ctx) })
	} else {
		s.notifyCapacityRefresh()
		workers.Go(func() { s.refreshNarrowsCapacityLoop(ctx) })
		for _, source := range []priceSource{{"openrouter", endpoint, Parse}, {"narrows", narrowsEndpoint, ParseNarrows}} {
			workers.Go(func() { s.refreshLoop(ctx, source) })
		}
	}
	return func() { cancel(); workers.Wait() }
}

func (s *Store) refreshLoop(ctx context.Context, source priceSource) {
	client := catalogHTTPClient()
	catalog := s.current.Load().file.Sources[source.name]
	delay := max(time.Duration(0), time.Until(catalog.FetchedAt.Add(s.config.RefreshInterval)))
	if source.name == "openrouter" && catalog.ModelInputs == nil {
		delay = 0
	}
	failures := 0
	for wait(ctx, delay) {
		err := s.refresh(ctx, client, source)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			failures++
			delay = retryDelay(failures)
			s.logger.WarnContext(ctx, "refresh model prices failed", "source", source.name, "failures", failures, "error", err)
			continue
		}
		failures = 0
		catalog := s.current.Load().file.Sources[source.name]
		s.logger.InfoContext(ctx, "model prices refreshed", "source", source.name, "revision", catalog.Revision, "model_count", len(catalog.Models), "fetched_at", catalog.FetchedAt)
		delay = time.Duration(float64(s.config.RefreshInterval) * (0.9 + rand.Float64()*0.2))
	}
}

func (s *Store) refresh(ctx context.Context, client *http.Client, source priceSource) error {
	body, err := fetchCatalog(ctx, client, source.url)
	if err != nil {
		return err
	}
	prices, err := source.parse(body)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.Replace(source.name, prices)
}

func catalogHTTPClient() *http.Client {
	return &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

type catalogHTTPStatus int

func (status catalogHTTPStatus) Error() string {
	return fmt.Sprintf("模型目录返回 HTTP %d", status)
}

func fetchCatalog(ctx context.Context, client *http.Client, endpoint string) ([]byte, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, catalogHTTPStatus(response.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, (8<<20)+1))
	if err != nil {
		return nil, err
	}
	if len(body) > 8<<20 {
		return nil, errors.New("模型目录超过大小限制")
	}
	return body, nil
}

func (s *Store) watch(ctx context.Context) {
	for wait(ctx, s.config.ReloadInterval) {
		if err := s.Reload(); err != nil {
			s.logger.WarnContext(ctx, "reload model prices failed", "error", err)
		}
	}
}

func wait(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return ctx.Err() == nil
	}
}

func retryDelay(failures int) time.Duration {
	delays := [...]time.Duration{time.Minute, 5 * time.Minute, 30 * time.Minute, time.Hour}
	return delays[min(max(failures-1, 0), len(delays)-1)]
}
