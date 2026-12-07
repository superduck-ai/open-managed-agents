package codesessions

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/superduck-ai/open-managed-agents/internal/auth"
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
	var args struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(arguments, &args); err != nil {
		return failedHarnessSkill("Invalid skill arguments.")
	}
	if !IsHarnessSkillName(args.Name) {
		return failedHarnessSkill(fmt.Sprintf("invalid skill name %q", args.Name))
	}
	catalogDocs, err := s.sessionSkillDocuments(ctx, code, snapshot, "", threadID)
	if err != nil {
		return failedHarnessSkill(fmt.Sprintf("skill %q could not be loaded", args.Name))
	}
	catalog, err := parseRuntimeSkillDocuments(catalogDocs)
	if err != nil {
		return failedHarnessSkill(fmt.Sprintf("skill %q could not be loaded", args.Name))
	}
	summary, found := findHarnessSkill(catalog, args.Name)
	if !found {
		return failedHarnessSkill(fmt.Sprintf("skill %q is unknown or no longer available", args.Name))
	}
	if !summary.ModelInvocable {
		return failedHarnessSkill(fmt.Sprintf("skill %q is not available for model invocation", args.Name))
	}
	loadedDocs, err := s.sessionSkillDocuments(ctx, code, snapshot, summary.Directory, threadID)
	if err != nil {
		return failedHarnessSkill(fmt.Sprintf("skill %q could not be loaded", args.Name))
	}
	loaded, err := parseRuntimeSkillDocuments(loadedDocs)
	if err != nil || len(loaded) != 1 || loaded[0].Name != args.Name {
		return failedHarnessSkill(fmt.Sprintf("skill %q is unknown or no longer available", args.Name))
	}
	if !loaded[0].ModelInvocable {
		return failedHarnessSkill(fmt.Sprintf("skill %q is not available for model invocation", args.Name))
	}
	return sessioncontract.HarnessToolResult{Text: RenderHarnessSkillContent(loaded[0])}
}

func parseRuntimeSkillDocuments(docs []runtimeSkillDocument) ([]HarnessSkillDefinition, error) {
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
	return ParseHarnessSkillCatalog(items)
}

func findHarnessSkill(skills []HarnessSkillDefinition, name string) (HarnessSkillDefinition, bool) {
	for _, skill := range skills {
		if skill.Name == name {
			return skill, true
		}
	}
	return HarnessSkillDefinition{}, false
}

func failedHarnessSkill(text string) sessioncontract.HarnessToolResult {
	return sessioncontract.HarnessToolResult{Text: text, Failed: true}
}
