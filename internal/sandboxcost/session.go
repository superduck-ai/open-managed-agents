package sandboxcost

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/logging"
)

const defaultMaxCacheEntries = 10000

type SessionStore interface {
	FindSandboxCostSyncState(ctx context.Context) (db.SandboxCostSyncState, bool, error)
	ListSessionSandboxCosts(ctx context.Context, query db.SessionSandboxCostQuery) ([]db.SessionSandboxCost, error)
	RecordSandboxCostObservation(ctx context.Context, cost db.SandboxCostObservation) error
}

type cacheEntry struct {
	amount    Amount
	found     bool
	expiresAt time.Time
}

type SessionCosts struct {
	store      SessionStore
	source     CurrentCostSource
	timeout    time.Duration
	ttl        time.Duration
	maxEntries int
	logger     *slog.Logger
	now        func() time.Time
	group      singleflight.Group

	mu           sync.Mutex
	entries      map[string]cacheEntry
	enabledSince *time.Time
}

func NewSessionCosts(store SessionStore, source CurrentCostSource, cfg config.SandboxCostConfig, logger *slog.Logger) *SessionCosts {
	return &SessionCosts{
		store:      store,
		source:     source,
		timeout:    cfg.RequestTimeout,
		ttl:        cfg.CacheTTL,
		maxEntries: defaultMaxCacheEntries,
		logger:     logging.LoggerOrDefault(logger),
		now:        time.Now,
		entries:    map[string]cacheEntry{},
	}
}

func (s *SessionCosts) SessionCost(ctx context.Context, session db.Session) (Amount, bool) {
	now := s.now()
	entry, cached := s.cached(session.UUID)
	if cached && now.Before(entry.expiresAt) {
		return entry.amount, entry.found
	}
	value, err, _ := s.group.Do(session.UUID, func() (any, error) {
		loadCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.timeout)
		defer cancel()
		loaded, err := s.loadMany(loadCtx, []db.Session{session})
		fresh, ok := loaded[session.UUID]
		if !ok {
			return nil, errors.Join(errSessionCostUnavailable, err)
		}
		return fresh, nil
	})
	if err == nil {
		fresh := value.(cacheEntry)
		return fresh.amount, fresh.found
	}
	s.logger.WarnContext(ctx, "session sandbox cost unavailable", "session_id", session.ExternalID, "stale", cached && entry.found, "error", err)
	if cached {
		return entry.amount, entry.found
	}
	return Amount{}, false
}

func (s *SessionCosts) SessionCosts(ctx context.Context, sessions []db.Session) map[string]Amount {
	now := s.now()
	costs := make(map[string]Amount, len(sessions))
	stale := map[string]cacheEntry{}
	misses := make([]db.Session, 0, len(sessions))
	for _, session := range sessions {
		entry, cached := s.cached(session.UUID)
		switch {
		case cached && now.Before(entry.expiresAt):
			if entry.found {
				costs[session.UUID] = entry.amount
			}
		case cached:
			stale[session.UUID] = entry
			misses = append(misses, session)
		default:
			misses = append(misses, session)
		}
	}
	if len(misses) == 0 {
		return costs
	}
	loadCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.timeout)
	defer cancel()
	loaded, err := s.loadMany(loadCtx, misses)
	if err != nil {
		s.logger.WarnContext(ctx, "session list sandbox cost unavailable", "sessions", len(misses), "loaded", len(loaded), "error", err)
	}
	for _, session := range misses {
		entry, ok := loaded[session.UUID]
		if !ok {
			entry, ok = stale[session.UUID]
		}
		if ok && entry.found {
			costs[session.UUID] = entry.amount
		}
	}
	return costs
}

func (s *SessionCosts) loadMany(ctx context.Context, sessions []db.Session) (map[string]cacheEntry, error) {
	since, ready, err := s.trackingSince(ctx)
	if err != nil {
		return nil, err
	}
	tallies := make(map[string]*sessionTally, len(sessions))
	for _, session := range sessions {
		tallies[session.UUID] = &sessionTally{session: session}
	}
	var remoteErr error
	if ready {
		pending, err := s.collect(ctx, sessions, since, tallies)
		if err != nil {
			return nil, err
		}
		remoteErr = s.price(ctx, pending, tallies)
	}
	expiresAt := s.now().Add(s.ttl)
	loaded := make(map[string]cacheEntry, len(tallies))
	for sessionUUID, tally := range tallies {
		if tally.awaitingPrice {
			continue
		}
		entry := cacheEntry{expiresAt: expiresAt}
		entry.amount, entry.found = s.settle(ctx, tally)
		s.remember(sessionUUID, entry)
		loaded[sessionUUID] = entry
	}
	return loaded, remoteErr
}

func (s *SessionCosts) collect(ctx context.Context, sessions []db.Session, since time.Time, tallies map[string]*sessionTally) (map[string]pendingSandbox, error) {
	pending := map[string]pendingSandbox{}
	now := s.now()
	for scope, sessionUUIDs := range sessionScopes(sessions) {
		sandboxes, err := s.store.ListSessionSandboxCosts(ctx, db.SessionSandboxCostQuery{
			OrganizationUUID: scope.organizationUUID,
			WorkspaceUUID:    scope.workspaceUUID,
			SessionUUIDs:     sessionUUIDs,
			CreatedSince:     since,
		})
		if err != nil {
			return nil, err
		}
		for _, sandbox := range sandboxes {
			tally, ok := tallies[sandbox.SessionUUID]
			if !ok {
				continue
			}
			if sandbox.Observed && !now.Before(sandbox.StableAfter) {
				tally.add(sandbox.Amount, sandbox.Currency, sandbox.AsOf)
				continue
			}
			tally.awaitingPrice = true
			pending[sandbox.ProviderSandboxID] = pendingSandbox{session: tally.session, sandbox: sandbox}
		}
	}
	return pending, nil
}

func (s *SessionCosts) price(ctx context.Context, pending map[string]pendingSandbox, tallies map[string]*sessionTally) error {
	if len(pending) == 0 {
		return nil
	}
	ids := make([]string, 0, len(pending))
	for id := range pending {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	result, err := s.source.CurrentCosts(ctx, ids)
	if err != nil {
		return err
	}
	for _, observation := range result.Observations {
		owner, ok := pending[observation.ExternalID]
		if !ok {
			continue
		}
		tally := tallies[owner.session.UUID]
		tally.add(observation.Amount, observation.Currency, observation.AsOf)
		tally.provisional = tally.provisional || observation.Provisional
		if !observation.StableAfter.IsZero() {
			s.recordObservation(ctx, owner, observation)
		}
	}
	s.markMissing(ctx, result.Missing, pending, tallies)
	for _, owner := range pending {
		tallies[owner.session.UUID].awaitingPrice = false
	}
	return nil
}

func (s *SessionCosts) markMissing(ctx context.Context, missing []string, pending map[string]pendingSandbox, tallies map[string]*sessionTally) {
	sessions := map[string]struct{}{}
	for _, id := range missing {
		owner, ok := pending[id]
		if !ok {
			continue
		}
		tallies[owner.session.UUID].provisional = true
		sessions[owner.session.UUID] = struct{}{}
	}
	if len(sessions) > 0 {
		s.logger.WarnContext(ctx, "sandbox cost source missing sandboxes", "sessions", len(sessions), "missing", len(missing))
	}
}

func (s *SessionCosts) settle(ctx context.Context, tally *sessionTally) (Amount, bool) {
	if tally.err != nil {
		s.logger.WarnContext(ctx, "session sandbox cost omitted", "session_id", tally.session.ExternalID, "error", tally.err)
		return Amount{}, false
	}
	if tally.sum.total == nil {
		return Amount{}, false
	}
	return Amount{Amount: tally.sum.String(), Currency: tally.sum.currency, Provisional: tally.provisional, AsOf: tally.asOf.UTC()}, true
}

func (s *SessionCosts) recordObservation(ctx context.Context, owner pendingSandbox, observation CurrentCostObservation) {
	err := s.store.RecordSandboxCostObservation(ctx, db.SandboxCostObservation{
		WorkspaceUUID: owner.session.WorkspaceUUID,
		SandboxUUID:   owner.sandbox.SandboxUUID,
		Amount:        observation.Amount,
		Currency:      observation.Currency,
		AsOf:          observation.AsOf.UTC(),
		StableAfter:   observation.StableAfter.UTC(),
	})
	if err != nil {
		s.logger.WarnContext(ctx, "record sandbox cost observation failed", "session_id", owner.session.ExternalID, "sandbox_id", owner.sandbox.SandboxUUID, "error", err)
	}
}

func (s *SessionCosts) trackingSince(ctx context.Context) (time.Time, bool, error) {
	s.mu.Lock()
	since := s.enabledSince
	s.mu.Unlock()
	if since != nil {
		return *since, true, nil
	}
	state, found, err := s.store.FindSandboxCostSyncState(ctx)
	if err != nil || !found {
		return time.Time{}, false, err
	}
	s.mu.Lock()
	s.enabledSince = &state.EnabledSince
	s.mu.Unlock()
	return state.EnabledSince, true, nil
}

func (s *SessionCosts) cached(sessionUUID string) (cacheEntry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.entries[sessionUUID]
	return entry, ok
}

func (s *SessionCosts) remember(sessionUUID string, entry cacheEntry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.entries[sessionUUID]; !exists && len(s.entries) >= s.maxEntries {
		s.evictLocked()
	}
	s.entries[sessionUUID] = entry
}

func (s *SessionCosts) evictLocked() {
	now := s.now()
	for key, entry := range s.entries {
		if !now.Before(entry.expiresAt) {
			delete(s.entries, key)
		}
	}
	for key := range s.entries {
		if len(s.entries) < s.maxEntries/2 {
			return
		}
		delete(s.entries, key)
	}
}

func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}
