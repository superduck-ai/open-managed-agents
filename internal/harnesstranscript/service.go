package harnesstranscript

import (
	"log/slog"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/logging"
	"github.com/superduck-ai/open-managed-agents/internal/storage"
)

type Service struct {
	database         *db.DB
	objects          storage.ObjectStore
	policy           config.HarnessTranscriptConfig
	logger           *slog.Logger
	now              func() time.Time
	maxPruneSegments int
	maxPruneRawBytes int64
}

func New(database *db.DB, objects storage.ObjectStore, policy config.HarnessTranscriptConfig, logger *slog.Logger) (*Service, error) {
	if err := config.ValidateHarnessTranscript(policy); err != nil {
		return nil, err
	}
	return &Service{
		database:         database,
		objects:          objects,
		policy:           policy,
		logger:           logging.LoggerOrDefault(logger),
		now:              time.Now,
		maxPruneSegments: pruneMaxSegmentsPerJob,
		maxPruneRawBytes: pruneMaxRawBytesPerJob,
	}, nil
}

func ObjectKey(thread db.HarnessTranscriptThread, segmentUUID string) string {
	return "harness-transcripts/" + thread.OrganizationUUID + "/" + thread.WorkspaceUUID + "/" + thread.SessionUUID + "/" + thread.ThreadUUID + "/" + segmentUUID + ".jsonl.zst"
}
