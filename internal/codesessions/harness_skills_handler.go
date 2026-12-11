package codesessions

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/skill"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/skill/toolskill"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/httpapi"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

func (h *Handler) handleHarnessSkills(w http.ResponseWriter, r *http.Request) {
	code, _, snapshot, threadID, ok := h.harnessTurnRequestScope(w, r)
	if !ok {
		return
	}
	documents, err := h.service.sessionSkillDocuments(r.Context(), code, snapshot, r.URL.Query().Get("directory"), threadID)
	if err != nil {
		h.errorAdapter.Write(w, r, runtimeSkillsFailure(err))
		return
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
	w.Header().Set("Cache-Control", "no-store")
	httpapi.WriteJSON(w, http.StatusOK, HarnessSkillCatalogResponse{Skills: skills})
}

func (h *Handler) harnessTurnRequestScope(w http.ResponseWriter, r *http.Request) (db.CodeSession, db.HarnessTurnLease, json.RawMessage, string, bool) {
	credential, err := h.db.GetCodeSessionByOAuthAccessTokenHash(r.Context(), auth.HashAPIKey(auth.ExtractAPIKey(r)))
	if err != nil || credential.ExecutionRuntime != sessioncontract.CloudHarnessRuntime ||
		credential.CodeSessionExternalID != chi.URLParam(r, "code_session_id") {
		h.errorAdapter.Write(w, r, sessionIngressTokenInvalid(err))
		return db.CodeSession{}, db.HarnessTurnLease{}, nil, "", false
	}
	turn, err := uuid.Parse(chi.URLParam(r, "turn_uuid"))
	if err != nil {
		h.errorAdapter.Write(w, r, toolCallInputError(err))
		return db.CodeSession{}, db.HarnessTurnLease{}, nil, "", false
	}
	if credential.HarnessTurnUUID != "" && credential.HarnessTurnUUID != turn.String() {
		h.errorAdapter.Write(w, r, sessionIngressTokenInvalid(db.ErrWorkerEpochMismatch))
		return db.CodeSession{}, db.HarnessTurnLease{}, nil, "", false
	}
	ref := db.HarnessTurnRef{
		UUID:             turn.String(),
		OrganizationUUID: credential.OrganizationUUID,
		WorkspaceUUID:    credential.WorkspaceUUID,
		SessionUUID:      credential.PublicSessionUUID,
		ThreadUUID:       credential.HarnessThreadUUID,
	}
	lease := db.HarnessTurnLease{Ref: ref, CodeSessionUUID: credential.CodeSessionUUID, Epoch: credential.WorkerEpoch}
	code, found, err := h.db.GetScopedCodeSession(r.Context(), ref.OrganizationUUID, ref.WorkspaceUUID, credential.CodeSessionExternalID)
	if err != nil {
		h.errorAdapter.Write(w, r, toolCallOperationError(err))
		return db.CodeSession{}, db.HarnessTurnLease{}, nil, "", false
	}
	if !found {
		h.errorAdapter.Write(w, r, toolCallOperationError(db.ErrNotFound))
		return db.CodeSession{}, db.HarnessTurnLease{}, nil, "", false
	}
	snapshot, threadID, err := h.harnessSkillThreadSnapshot(r.Context(), lease)
	if err != nil {
		h.errorAdapter.Write(w, r, toolCallOperationError(err))
		return db.CodeSession{}, db.HarnessTurnLease{}, nil, "", false
	}
	return code, lease, snapshot, threadID, true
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
