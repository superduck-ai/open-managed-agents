// Package riverjobs owns River infrastructure shared by resource workers.
package riverjobs

import (
	"context"
	"database/sql"
	"log/slog"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverdatabasesql"
	"github.com/riverqueue/river/rivermigrate"
	"github.com/riverqueue/river/rivertype"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/logging"
)

const SoftStopTimeout = 10 * time.Second

func Migrate(ctx context.Context, database *db.DB, logger *slog.Logger) error {
	migrator, err := rivermigrate.New(riverdatabasesql.New(database.RiverSQLDB()), &rivermigrate.Config{Schema: "public", Logger: logging.LoggerOrDefault(logger)})
	if err != nil {
		return err
	}
	_, err = migrator.Migrate(ctx, rivermigrate.DirectionUp, nil)
	return err
}

func NewClient(database *db.DB, logger *slog.Logger, workers *river.Workers, queues map[string]river.QueueConfig, periodicJobs ...*river.PeriodicJob) (*river.Client[*sql.Tx], error) {
	return river.NewClient(
		riverdatabasesql.NewWithPgxListener(database.RiverSQLDB(), database.ListenerPool()),
		&river.Config{
			Schema:              "public",
			Middleware:          []rivertype.Middleware{&telemetryMiddleware{}},
			Workers:             workers,
			Queues:              queues,
			PeriodicJobs:        periodicJobs,
			Logger:              riverClientLogger(logger),
			JobTimeout:          2 * time.Minute,
			SoftStopTimeout:     SoftStopTimeout,
			DurablePeriodicJobs: river.DurablePeriodicJobsConfig{Enabled: true},
		})
}

func riverClientLogger(logger *slog.Logger) *slog.Logger {
	return slog.New(logging.NewLevelHandler(logging.LoggerOrDefault(logger).Handler(), slog.LevelWarn))
}
