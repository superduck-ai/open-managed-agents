package codesessions

import (
	"context"
	"encoding/json"

	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/skill"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/skill/toolskill"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

func (h *Handler) HarnessSkillDocuments(ctx context.Context, claim db.HarnessTurnClaim, directory string) ([]HarnessSkillDocument, error) {
	snapshot, threadID, err := h.harnessSkillThreadSnapshot(ctx, claim.Lease)
	if err != nil {
		return nil, err
	}
	documents, err := h.service.sessionSkillDocuments(ctx, claim.CodeSession, snapshot, directory, threadID)
	if err != nil {
		return nil, err
	}
	skills := make([]HarnessSkillDocument, 0, len(documents))
	for _, doc := range documents {
		skills = append(skills, HarnessSkillDocument{
			Name:        doc.Name,
			Description: doc.Description,
			Version:     doc.Version,
			Path:        doc.Path,
			Document:    doc.Document,
		})
	}
	return skills, nil
}

func (h *Handler) harnessSkillThreadSnapshot(ctx context.Context, lease db.HarnessTurnLease) (json.RawMessage, string, error) {
	return harnessThreadAgentSnapshot(ctx, h.db, lease)
}

func harnessThreadAgentSnapshot(ctx context.Context, database *db.DB, lease db.HarnessTurnLease) (json.RawMessage, string, error) {
	child, err := database.HarnessSubagent(ctx, lease)
	if err != nil {
		return nil, "", err
	}
	if child != nil {
		return child.AgentSnapshot, child.ExternalID, nil
	}
	session, found, err := database.GetSessionByUUID(ctx, lease.Ref.WorkspaceUUID, lease.Ref.SessionUUID)
	if err != nil {
		return nil, "", err
	}
	if !found || session.OrganizationUUID != lease.Ref.OrganizationUUID {
		return nil, "", db.ErrNotFound
	}
	return session.AgentSnapshot, "", nil
}

func (h *Handler) harnessSkillOutcome(ctx context.Context, code db.CodeSession, lease db.HarnessTurnLease, tool db.HarnessTool) (sessioncontract.HarnessToolResult, error) {
	snapshot, threadID, err := h.harnessSkillThreadSnapshot(ctx, lease)
	if err != nil {
		return sessioncontract.HarnessToolResult{}, err
	}
	return h.service.resolveHarnessSkillOutcome(ctx, code, snapshot, threadID, tool.Arguments), nil
}

func (s *Service) resolveHarnessSkillOutcome(ctx context.Context, code db.CodeSession, snapshot json.RawMessage, threadID string, arguments json.RawMessage) sessioncontract.HarnessToolResult {
	listFn := func(callCtx context.Context) (skill.CatalogSnapshot, error) {
		docs, err := s.sessionSkillDocuments(callCtx, code, snapshot, "", threadID)
		if err != nil {
			return skill.CatalogSnapshot{}, err
		}
		summaries, err := ParseHarnessSkillCatalog(toHarnessSkillDocuments(docs))
		if err != nil {
			return skill.CatalogSnapshot{}, err
		}
		return skill.CatalogSnapshot{
			Skills:   summaries,
			Complete: true,
		}, nil
	}
	loadFn := func(callCtx context.Context, target skill.Summary) (*skill.Definition, error) {
		directory, err := HarnessSkillDirectory(target.Path)
		if err != nil {
			return nil, err
		}
		docs, err := s.sessionSkillDocuments(callCtx, code, snapshot, directory, threadID)
		if err != nil {
			return nil, err
		}
		if len(docs) != 1 {
			return nil, nil
		}
		def, _, err := ParseHarnessSkillDocument(toHarnessSkillDocuments(docs)[0])
		if err != nil {
			return nil, err
		}
		return &def, nil
	}
	res := toolskill.Execute(ctx, listFn, loadFn, nil, "", arguments)
	return sessioncontract.HarnessToolResult{
		Text:   res.Text,
		Failed: res.Failed,
	}
}

func toHarnessSkillDocuments(docs []runtimeSkillDocument) []HarnessSkillDocument {
	items := make([]HarnessSkillDocument, 0, len(docs))
	for _, doc := range docs {
		items = append(items, HarnessSkillDocument{
			Name:        doc.Name,
			Description: doc.Description,
			Version:     doc.Version,
			Path:        doc.Path,
			Document:    doc.Document,
		})
	}
	return items
}
