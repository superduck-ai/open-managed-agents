package sessions

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
)

type stubAgentVersionReader struct {
	current db.Agent
	version db.Agent
}

func (s stubAgentVersionReader) GetAgent(context.Context, string, string) (db.Agent, error) {
	return s.current, nil
}

func (s stubAgentVersionReader) GetAgentVersion(context.Context, string, string, int) (db.Agent, error) {
	return s.version, nil
}

func TestResolveAgentRejectsArchivedAgentByPinnedVersion(t *testing.T) {
	archivedAt := time.Date(2026, 12, 18, 4, 40, 45, 0, time.UTC)
	reader := stubAgentVersionReader{
		current: db.Agent{
			ExternalID:     "agent_123",
			CurrentVersion: 2,
			ArchivedAt:     &archivedAt,
		},
		version: db.Agent{
			ExternalID:     "agent_123",
			CurrentVersion: 1,
			ArchivedAt:     nil,
		},
	}
	_, _, err := resolveAgentConfig(
		context.Background(),
		reader,
		"wrkspc_1",
		json.RawMessage(`{"type":"agent","id":"agent_123","version":1}`),
		func(agent db.Agent, _ json.RawMessage) (db.Agent, error) {
			return agent, nil
		},
	)
	if err == nil || err.Error() != "agent must not be archived" {
		t.Fatalf("resolveAgentConfig() err = %v, want agent must not be archived", err)
	}
}
