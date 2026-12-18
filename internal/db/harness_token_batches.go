package db

import (
	"context"
	"database/sql"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/superduck-ai/open-managed-agents/internal/billing"
	"github.com/superduck-ai/yourbatis"
)

var errTokenEvidence = errors.New("invalid persisted token evidence")
var errTokenConflict = errors.New("token batch requires individual settlement")

type tokenBatchEntry struct {
	Attempt    string          `json:"attempt"`
	Position   int             `json:"position"`
	Payload    json.RawMessage `json:"payload"`
	Observed   time.Time       `json:"observed"`
	Amount     string          `json:"amount"`
	Cents      *int64          `json:"cents"`
	Complete   bool            `json:"complete"`
	Input      int64           `json:"input_tokens"`
	Output     int64           `json:"output_tokens"`
	CacheRead  int64           `json:"cache_read"`
	CacheWrite int64           `json:"cache_write"`
	ShortCache int64           `json:"short_cache"`
	LongCache  int64           `json:"long_cache"`
	Searches   int64           `json:"searches"`
}

func appendTokenCount(total **int64, value *int64) error {
	if value == nil {
		return nil
	}
	if *total == nil {
		*total = new(int64)
	}
	if *value < 0 || **total > math.MaxInt64-*value {
		return ErrInvalidState
	}
	**total += *value
	return nil
}

func sumTokenUsage(total *SessionUsageIncrement, usage billing.Usage) error {
	u := tokenIncrement(nil, usage)
	return errors.Join(appendTokenCount(&total.InputTokens, u.InputTokens), appendTokenCount(&total.OutputTokens, u.OutputTokens),
		appendTokenCount(&total.CacheReadInputTokens, u.CacheReadInputTokens), appendTokenCount(&total.CacheCreation5mInputTokens, u.CacheCreation5mInputTokens),
		appendTokenCount(&total.CacheCreation1hInputTokens, u.CacheCreation1hInputTokens))
}

func tokenBatchWrite(ctx context.Context, tx yourbatis.Executor, s Session, primary SessionThread, rows []tokenRecoveryRow) error {
	floor, err := latestRecoveredEventTime(ctx, tx, s)
	if err != nil {
		return err
	}
	entries := make([]tokenBatchEntry, 0, len(rows))
	var total SessionUsageIncrement
	seen := make(map[string]bool, len(rows))
	for _, row := range rows {
		p, err := row.payload()
		if err != nil {
			return err
		}
		if p.ProcessedAt.Before(floor) {
			p.ProcessedAt = floor
		} else {
			floor = p.ProcessedAt
		}
		if seen[p.ID] {
			return errTokenConflict
		}
		seen[p.ID] = true
		raw, err := jsonv2.Marshal(p)
		if err != nil {
			return err
		}
		record, err := sessionUsageRecord(SessionEvent{Payload: raw})
		if err != nil {
			return err
		}
		if err = sumTokenUsage(&total, p.Usage); err != nil {
			return err
		}
		entries = append(entries, tokenBatchEntry{
			Attempt: row.UUID, Position: len(entries) + 1, Payload: raw, Observed: p.ProcessedAt,
			Amount: record.ModelCostUSD, Cents: record.ModelCents, Complete: record.Complete,
			Input: record.InputTokens, Output: record.OutputTokens, CacheRead: record.CacheReadTokens,
			CacheWrite: record.CacheWriteTokens, ShortCache: record.CacheWrite5mTokens, LongCache: record.CacheWrite1hTokens, Searches: record.SearchRequests,
		})
	}
	data, err := jsonv2.Marshal(entries)
	if err != nil {
		return err
	}
	n, err := NewHarnessLLMMapper(tx).WriteRecovery(ctx, recoveryWrite{OrganizationUUID: s.OrganizationUUID, WorkspaceUUID: s.WorkspaceUUID,
		SessionUUID: s.UUID, ThreadUUID: primary.UUID, Entries: data})
	if err != nil {
		return err
	}
	if n != int64(len(rows)) {
		return errTokenConflict
	}
	_, err = NewSessionMapper(tx).AddUsage(ctx, s.WorkspaceUUID, s.UUID, primary.UUID, total)
	return err
}

func canBatchTokens(rows []tokenRecoveryRow, s Session, primary SessionThread) bool {
	if len(rows) < 2 {
		return false
	}
	for _, row := range rows {
		if row.EventID != "" || row.ThreadUUID != s.UUID && row.ThreadUUID != primary.UUID {
			return false
		}
	}
	return true
}

func tokenRowFailure(err error) bool {
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		return pg.Code == "23505" || pg.Code == "23514" || pg.Code == "22003"
	}
	return errors.Is(err, errTokenEvidence) || errors.Is(err, ErrInvalidState) || errors.Is(err, sql.ErrNoRows)
}

func recoverySavepoint(ctx context.Context, m HarnessLLMMapper, fn func() error) (error, error) {
	if err := m.BeginRecovery(ctx); err != nil {
		return nil, err
	}
	err := fn()
	if err != nil {
		if !tokenRowFailure(err) && !errors.Is(err, errTokenConflict) {
			return nil, err
		}
		if rollback := m.UndoRecovery(ctx); rollback != nil {
			return nil, errors.Join(err, rollback)
		}
	}
	return err, m.ReleaseRecovery(ctx)
}

func settleTokenRows(ctx context.Context, tx yourbatis.Executor, s Session, primary SessionThread, rows []tokenRecoveryRow, background *RecoveryResult) (int, error) {
	m := NewHarnessLLMMapper(tx)
	if canBatchTokens(rows, s, primary) {
		failure, err := recoverySavepoint(ctx, m, func() error { return tokenBatchWrite(ctx, tx, s, primary, rows) })
		if err != nil {
			return 0, err
		}
		if failure == nil {
			return len(rows), nil
		}
	}
	var count int
	for _, row := range rows {
		settle := func() error { return settleTokenEvidence(ctx, tx, s, primary, row) }
		if background == nil {
			if err := settle(); err != nil {
				return 0, err
			}
		} else {
			failure, err := recoverySavepoint(ctx, m, settle)
			if err != nil {
				return 0, err
			}
			if failure != nil {
				if err := requireTokenWrite(m.RotateRecovery(ctx, s.WorkspaceUUID, s.UUID, row.UUID)); err != nil {
					return 0, err
				}
				background.Deferred++
				background.DeferredError = errors.Join(background.DeferredError, fmt.Errorf("deferred attempt %s: %w", row.UUID, errTokenEvidence))
				continue
			}
		}
		count++
	}
	return count, nil
}
