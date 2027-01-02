package evaluations

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/apperr"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

type vaultValidationStore struct {
	evaluationFixture
	vaults map[string]db.Vault
}

func (s *vaultValidationStore) GetVault(_ context.Context, workspaceUUID, externalID string) (db.Vault, error) {
	vault, ok := s.vaults[workspaceUUID+"\x00"+externalID]
	if !ok {
		return db.Vault{}, db.ErrNotFound
	}
	return vault, nil
}

func TestNormalizeTaskVaultsRejectsHiddenAndArchivedVaults(t *testing.T) {
	const workspaceUUID = "22222222-2222-4222-8222-222222222222"
	archivedAt := time.Date(2026, time.August, 1, 0, 0, 0, 0, time.UTC)
	store := &vaultValidationStore{
		vaults: map[string]db.Vault{
			workspaceUUID + "\x00vlt_shared":   {ExternalID: "vlt_shared", WorkspaceUUID: workspaceUUID},
			workspaceUUID + "\x00vlt_archived": {ExternalID: "vlt_archived", WorkspaceUUID: workspaceUUID, ArchivedAt: &archivedAt},
		},
	}
	handler := NewHandler(store, nil)

	t.Run("failure personal or missing vault returns not found", func(t *testing.T) {
		_, _, err := handler.normalizeTaskVaults(t.Context(), workspaceUUID, []string{"vlt_personal_channel"})
		var appErr *apperr.Error
		if !errors.As(err, &appErr) || appErr.Kind != apperr.NotFound {
			t.Fatalf("err = %v, want NotFound", err)
		}
	})

	t.Run("failure archived vault returns invalid state", func(t *testing.T) {
		_, _, err := handler.normalizeTaskVaults(t.Context(), workspaceUUID, []string{"vlt_archived"})
		var appErr *apperr.Error
		if !errors.As(err, &appErr) || appErr.Kind != apperr.InvalidState {
			t.Fatalf("err = %v, want InvalidState", err)
		}
	})

	t.Run("failure duplicate vault returns invalid argument", func(t *testing.T) {
		_, _, err := handler.normalizeTaskVaults(t.Context(), workspaceUUID, []string{"vlt_shared", "vlt_shared"})
		var appErr *apperr.Error
		if !errors.As(err, &appErr) || appErr.Kind != apperr.InvalidArgument {
			t.Fatalf("err = %v, want InvalidArgument", err)
		}
	})

	t.Run("success active workspace vault is accepted", func(t *testing.T) {
		ids, raw, err := handler.normalizeTaskVaults(t.Context(), workspaceUUID, []string{" vlt_shared "})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(ids) != 1 || ids[0] != "vlt_shared" || string(raw) != `["vlt_shared"]` {
			t.Fatalf("got ids=%v raw=%s", ids, string(raw))
		}
	})
}
