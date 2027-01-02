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
	t.Run("commit_uncertain_persistent_db_error_kills_orphan", func(t *testing.T) {
		stub := &runnerStubDB{
			sandboxState:      "creating",
			workState:         "active",
			pendingUUID:       "sbx-s2-a",
			pendingProviderID: "",
			pendingErr:        context.DeadlineExceeded,
			lockOwnerErr:      func(int) error { return context.DeadlineExceeded },
		}
		provider := &fastPathRecordingProvider{}
		runner := &Runner{
			db:                newStubRunnerDB(t, stub),
			provider:          provider,
			logger:            slog.New(slog.DiscardHandler),
			failCleanupBudget: 40 * time.Millisecond,
		}
		record := db.EnvironmentSandbox{UUID: "sbx-s2-a", OrganizationUUID: "org-1", WorkspaceUUID: "ws-1", ExternalID: "envsbx_s2_a"}
		work := db.EnvironmentWork{UUID: "work-1", OrganizationUUID: "org-1", WorkspaceUUID: "ws-1", EnvironmentExternalID: "env_1", ExternalID: "work_1", State: "active"}
		runner.failCreatedSandboxAttempt(t.Context(), record, &work, "prov-s2-a", errors.New("commit EOF"), sandboxBindCommitUncertain)
		if !slices.Equal(provider.kills, []string{"prov-s2-a"}) {
			t.Fatalf("kills = %v, want [prov-s2-a]", provider.kills)
		}
	})

	t.Run("commit_uncertain_concurrent_stopping_with_nil_provider_kills_orphan", func(t *testing.T) {
		stub := &runnerStubDB{
			sandboxState:      "stopping",
			workState:         "active",
			pendingUUID:       "sbx-s2-b",
			pendingProviderID: "",
		}
		provider := &fastPathRecordingProvider{}
		runner := &Runner{
			db:                newStubRunnerDB(t, stub),
			provider:          provider,
			logger:            slog.New(slog.DiscardHandler),
			failCleanupBudget: 40 * time.Millisecond,
		}
		record := db.EnvironmentSandbox{UUID: "sbx-s2-b", OrganizationUUID: "org-1", WorkspaceUUID: "ws-1", ExternalID: "envsbx_s2_b"}
		work := db.EnvironmentWork{UUID: "work-1", OrganizationUUID: "org-1", WorkspaceUUID: "ws-1", EnvironmentExternalID: "env_1", ExternalID: "work_1", State: "active"}
		stopped := runner.failCreatedSandboxAttempt(t.Context(), record, &work, "prov-s2-b", errors.New("commit EOF"), sandboxBindCommitUncertain)
		if !stopped || !slices.Equal(provider.kills, []string{"prov-s2-b"}) {
			t.Fatalf("stopped=%t kills=%v, want true/[prov-s2-b]", stopped, provider.kills)
		}
	})

	t.Run("commit_uncertain_concurrent_stopping_with_matching_provider_skips_duplicate_kill", func(t *testing.T) {
		stub := &runnerStubDB{
			sandboxState:      "stopping",
			workState:         "active",
			pendingUUID:       "sbx-s2-c",
			pendingProviderID: "prov-s2-c",
		}
		provider := &fastPathRecordingProvider{}
		runner := &Runner{
			db:                newStubRunnerDB(t, stub),
			provider:          provider,
			logger:            slog.New(slog.DiscardHandler),
			failCleanupBudget: 40 * time.Millisecond,
		}
		record := db.EnvironmentSandbox{UUID: "sbx-s2-c", OrganizationUUID: "org-1", WorkspaceUUID: "ws-1", ExternalID: "envsbx_s2_c"}
		work := db.EnvironmentWork{UUID: "work-1", OrganizationUUID: "org-1", WorkspaceUUID: "ws-1", EnvironmentExternalID: "env_1", ExternalID: "work_1", State: "active"}
		stopped := runner.failCreatedSandboxAttempt(t.Context(), record, &work, "prov-s2-c", errors.New("commit EOF"), sandboxBindCommitUncertain)
		if !stopped || len(provider.kills) != 0 {
			t.Fatalf("stopped=%t kills=%v, want true/[]", stopped, provider.kills)
		}
	})
}
