package channels

import (
	"context"
	"errors"
	"maps"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/httpapi"
	"github.com/superduck-ai/open-managed-agents/internal/identities"
)

func (s *Service) ActorName(ctx context.Context, in identities.Ingress) string {
	scope := db.ChannelInputScope{OrganizationUUID: in.OrganizationUUID, WorkspaceUUID: in.WorkspaceUUID, ChannelUUID: in.ChannelUUID, ChannelType: in.ChannelType, AccountID: in.AppID}
	return s.local.actorNames(ctx, scope, []string{in.ActorID})[in.ActorID]
}

func (s *localService) actorNames(ctx context.Context, scope db.ChannelInputScope, ids []string) map[string]string {
	if scope.ChannelType != "feishu" || s.feishuNames == nil {
		return nil
	}
	actors, err := s.store.ListChannelActorUnionIDs(ctx, scope, ids)
	if err != nil || len(actors) == 0 {
		return nil
	}
	unionIDs := make([]string, len(actors))
	for i, actor := range actors {
		unionIDs[i] = actor.UnionID
	}
	resolved := s.feishuNames(ctx, unionIDs)
	names := make(map[string]string, len(resolved))
	for _, actor := range actors {
		if name := resolved[actor.UnionID]; name != "" {
			names[actor.ActorID] = name
		}
	}
	return names
}

func (h *localHandler) sessionActorNames(w http.ResponseWriter, r *http.Request) error {
	principal, err := h.principal(r, true)
	if err != nil {
		return err
	}
	var input struct {
		SessionIDs []string `json:"session_ids"`
	}
	if err := decodeStrictJSON(w, r, 8<<10, &input); err != nil || len(input.SessionIDs) == 0 || len(input.SessionIDs) > 20 {
		return invalidSessionIDs(err)
	}
	names, err := h.service.sessionActorNames(r.Context(), principal, chi.URLParam(r, "agent_id"), chi.URLParam(r, "channel_id"), input.SessionIDs)
	if err != nil {
		return err
	}
	httpapi.WriteJSON(w, http.StatusOK, names)
	return nil
}

func (s *localService) sessionActorNames(ctx context.Context, principal auth.Principal, agentID, channelID string, sessionIDs []string) (map[string]string, error) {
	channel, err := s.store.GetChannelRecord(ctx, principal.OrganizationUUID, principal.WorkspaceUUID, agentID, channelID)
	if errors.Is(err, db.ErrNotFound) {
		return nil, channelNotFound()
	}
	if err != nil {
		return nil, unavailable(err)
	}
	actors, err := s.store.ListChannelSessionActors(ctx, channel, sessionIDs)
	if err != nil {
		return nil, unavailable(err)
	}
	names := make(map[string]string, len(actors))
	var missing []string
	for _, actor := range actors {
		if actor.DisplayName == "" {
			missing = append(missing, actor.ActorID)
		} else {
			names[actor.ActorID] = actor.DisplayName
		}
	}
	if len(missing) > 0 {
		maps.Copy(names, s.actorNames(ctx, channelInputScope(channel), missing))
	}
	return names, nil
}
