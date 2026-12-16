package e2bruntime

import (
	"context"
	"errors"
	"maps"
	"strings"

	"github.com/google/uuid"
	e2b "github.com/superduck-ai/e2b-go-sdk"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

const provisionMarker = "oma_harness_provision"

func (r Resolution) WithProvision(record db.EnvironmentSandbox, provisionUUID string) Resolution {
	metadata := map[string]string{}
	maps.Copy(metadata, r.Metadata)
	metadata[provisionMarker] = "v1"
	metadata["workspace_id"] = record.WorkspaceUUID
	metadata["oma_sandbox_uuid"] = record.UUID
	metadata["oma_provision_uuid"] = provisionUUID
	r.Metadata = metadata
	return r
}

func (p *E2BProvider) VisitProvisionSandboxes(ctx context.Context, visit func(db.HarnessSandboxCreation) error) error {
	if p == nil || (p.cfg.APIKey == "" && !p.cfg.Debug) {
		return nil
	}
	pages := e2b.List(&e2b.SandboxListOpts{
		Limit: 100,
		Query: &struct {
			Metadata map[string]string
			State    []e2b.SandboxState
		}{Metadata: map[string]string{provisionMarker: "v1"}, State: []e2b.SandboxState{"running", "paused"}},
	})
	var failures error
	for pages.HasNext {
		token := pages.NextToken
		items, err := pages.NextItemsContext(ctx, p.sandboxAPIOpts())
		if err != nil {
			return errors.Join(failures, err)
		}
		for _, item := range items {
			if err := ctx.Err(); err != nil {
				return errors.Join(failures, err)
			}
			creation, valid := provisionCreation(item)
			if valid {
				if err := visit(creation); err != nil {
					failures = errors.Join(failures, err)
				}
			}
		}
		if pages.HasNext && token == pages.NextToken {
			return errors.Join(failures, errors.New("repeated E2B sandbox cursor"))
		}
	}
	return failures
}

func provisionCreation(item e2b.SandboxInfo) (db.HarnessSandboxCreation, bool) {
	metadata := item.Metadata
	if metadata[provisionMarker] != "v1" || item.SandboxID == "" || strings.ContainsAny(item.SandboxID, "/\\?#%.") {
		return db.HarnessSandboxCreation{}, false
	}
	creation := db.HarnessSandboxCreation{
		WorkspaceUUID: metadata["workspace_id"], SandboxUUID: metadata["oma_sandbox_uuid"], ProvisionUUID: metadata["oma_provision_uuid"], ProviderSandboxID: item.SandboxID,
	}
	for _, id := range []string{creation.WorkspaceUUID, creation.SandboxUUID, creation.ProvisionUUID} {
		parsed, err := uuid.Parse(id)
		if err != nil || parsed == uuid.Nil || parsed.String() != id {
			return db.HarnessSandboxCreation{}, false
		}
	}
	return creation, true
}
