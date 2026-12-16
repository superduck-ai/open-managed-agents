package db

import (
	"context"
	"log/slog"
	"net"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/superduck-ai/open-managed-agents/internal/config"
)

const cancelRequestTimeout = 500 * time.Millisecond

func OpenHarnessWorker(ctx context.Context, cfg config.Config, logger *slog.Logger) (*DB, error) {
	poolCfg, err := harnessWorkerPoolConfig(cfg.Database.URL, cfg.Database.MaxConns)
	if err != nil {
		return nil, err
	}
	pool, err := connectPool(ctx, poolCfg)
	if err != nil {
		return nil, err
	}
	return newDB(pool, logger), nil
}

func harnessWorkerPoolConfig(url string, maxConns int) (*pgxpool.Config, error) {
	cfg, err := poolConfig(url, maxConns)
	if err != nil {
		return nil, err
	}
	cfg.BeforeConnect = boundCancelRequest
	return cfg, nil
}

func boundCancelRequest(_ context.Context, cfg *pgx.ConnConfig) error {
	var connected atomic.Bool
	after := cfg.Config.AfterConnect
	cfg.Config.AfterConnect = func(ctx context.Context, pg *pgconn.PgConn) error {
		if after != nil {
			if err := after(ctx, pg); err != nil {
				return err
			}
		}
		connected.Store(true)
		return nil
	}
	dial := cfg.DialFunc
	cfg.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if !connected.Load() {
			return dial(ctx, network, addr)
		}
		ctx, cancel := context.WithTimeout(ctx, cancelRequestTimeout)
		defer cancel()
		deadline, _ := ctx.Deadline()
		conn, err := dial(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		if err = conn.SetDeadline(deadline); err != nil {
			_ = conn.Close()
			return nil, err
		}
		return conn, nil
	}
	return nil
}
