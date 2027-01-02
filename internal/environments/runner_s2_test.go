package environments

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
)

func TestS2CommitUncertainDisconnectAndStoppingLeakFixes(t *testing.T) {
	for _, tc := range []struct {
		name        string
		sbxUUID     string
		providerID  string
		stub        *runnerStubDB
		wantStopped bool
		wantKills   []string
	}{
		{
			name:       "commit_uncertain_persistent_db_error_kills_orphan",
			sbxUUID:    "sbx-s2-a",
			providerID: "prov-s2-a",
			stub: &runnerStubDB{
				sandboxState: "creating", workState: "active", pendingUUID: "sbx-s2-a",
				pendingErr: context.DeadlineExceeded, lockOwnerErr: func(int) error { return context.DeadlineExceeded },
			},
			wantKills: []string{"prov-s2-a"},
		},
		{
			name:        "commit_uncertain_concurrent_stopping_with_nil_provider_kills_orphan",
			sbxUUID:     "sbx-s2-b",
			providerID:  "prov-s2-b",
			stub:        &runnerStubDB{sandboxState: "stopping", workState: "active", pendingUUID: "sbx-s2-b"},
			wantStopped: true,
			wantKills:   []string{"prov-s2-b"},
		},
		{
			name:        "commit_uncertain_concurrent_stopping_with_matching_provider_skips_duplicate_kill",
			sbxUUID:     "sbx-s2-c",
			providerID:  "prov-s2-c",
			stub:        &runnerStubDB{sandboxState: "stopping", workState: "active", pendingUUID: "sbx-s2-c", pendingProviderID: "prov-s2-c"},
			wantStopped: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider := &fastPathRecordingProvider{}
			runner := &Runner{db: newStubRunnerDB(t, tc.stub), provider: provider, logger: slog.New(slog.DiscardHandler), failCleanupBudget: 40 * time.Millisecond}
			record := db.EnvironmentSandbox{UUID: tc.sbxUUID, OrganizationUUID: "org-1", WorkspaceUUID: "ws-1", ExternalID: "env" + tc.sbxUUID}
			work := db.EnvironmentWork{UUID: "work-1", OrganizationUUID: "org-1", WorkspaceUUID: "ws-1", EnvironmentExternalID: "env_1", ExternalID: "work_1", State: "active"}
			stopped := runner.failCreatedSandboxAttempt(t.Context(), record, &work, tc.providerID, errors.New("commit EOF"), sandboxBindCommitUncertain)
			if stopped != tc.wantStopped || !slices.Equal(provider.kills, tc.wantKills) {
				t.Fatalf("stopped=%t kills=%v, want %t/%v", stopped, provider.kills, tc.wantStopped, tc.wantKills)
			}
		})
	}
}
