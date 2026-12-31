package api

import (
	"errors"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/superduck-ai/open-managed-agents/internal/platformadmin"
	"log/slog"
	"net/http"
	"strings"
	"uuid"

	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/httpapi"
	"github.com/superduck-ai/open-managed-agents/internal/platformsession"
	"github.com/superduck-ai/open-managed-agents/internal/workspaceaccess"
)

func (s *Server) loadPlatformSession(r *http.Request) (platformsession.Session, *httpapi.Error) {
	sessionKey := auth.ExtractPlatformSessionKey(r)
	if sessionKey == "" {
		return platformsession.Session{}, platformIdentityUnauthorized()
	}
	session, err := s.platformStore.Get(r.Context(), sessionKey)
	if err != nil {
		if errors.Is(err, platformsession.ErrNotFound) {
			return platformsession.Session{}, platformIdentityUnauthorized()
		}
		s.logger.ErrorContext(r.Context(), "load platform login identity", "error", err)
		return platformsession.Session{}, platformIdentityUnavailable()
	}
	if session.VerifiedEmail != "" && session.UserUUID != "" {
		return session, nil
	}
	enriched, err := s.db.EnrichPlatformSession(r.Context(), session)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return platformsession.Session{}, platformIdentityUnauthorized()
		}
		s.logger.ErrorContext(r.Context(), "resolve platform login identity", "error", err)
		return platformsession.Session{}, platformIdentityUnavailable()
	}
	if err := s.platformStore.Save(r.Context(), sessionKey, enriched); err != nil {
		s.logger.ErrorContext(r.Context(), "save platform login identity", "error", err)
		return platformsession.Session{}, platformIdentityUnavailable()
	}
	return enriched, nil
}

func (s *Server) resolvePlatformSessionPrincipal(r *http.Request, session platformsession.Session, header string) (auth.Principal, *httpapi.Error) {
	query := strings.TrimSpace(r.URL.Query().Get("organization_uuid"))
	if header != "" && query != "" && header != query {
		return auth.Principal{}, platformOrganizationInvalid()
	}
	organizationUUID := header
	if organizationUUID == "" {
		organizationUUID = query
	}
	if organizationUUID == "" {
		organizationUUID = session.OrganizationUUID
	}
	if _, err := uuid.Parse(organizationUUID); err != nil {
		return auth.Principal{}, platformOrganizationInvalid()
	}
	checkPlatformAdmin := header != "" && session.VerifiedLogin() && s.platformAuth.VerifiedLoginEnabled()
	if s.db == nil {
		return auth.Principal{}, platformIdentityUnavailable()
	}
	resolved, err := s.db.ResolvePlatformRequestAuth(r.Context(), db.PlatformRequestAuthParams{
		OrganizationUUID:   organizationUUID,
		AccountUUID:        session.UserUUID,
		CheckPlatformAdmin: checkPlatformAdmin,
		Email:              session.VerifiedEmail,
		WorkspaceRef:       platformRequestWorkspaceID(r),
	})
	if err != nil {
		s.logger.ErrorContext(r.Context(), "resolve platform request auth", "error", err)
		if checkPlatformAdmin {
			return auth.Principal{}, platformAuthorizationUnavailable()
		}
		return auth.Principal{}, platformIdentityUnavailable()
	}
	return s.principalFromPlatformRequestAuth(r, session, resolved)
}

func (s *Server) principalFromPlatformRequestAuth(r *http.Request, session platformsession.Session, resolved db.PlatformRequestAuth) (auth.Principal, *httpapi.Error) {
	principal := session.Principal()
	principal.AccountUUID = session.UserUUID
	principal.AccountExternalID = session.UserExternalID
	principal.WorkspaceUUID = ""
	principal.WorkspaceExternalID = ""
	if resolved.IsPlatformAdmin {
		if resolved.OrganizationUUID == "" {
			return auth.Principal{}, platformOrganizationNotFound()
		}
		principal.UserUUID = ""
		principal.UserExternalID = ""
		principal.OrganizationUUID = resolved.OrganizationUUID
		principal.OrganizationAccessSource = auth.OrganizationAccessPlatformAdmin
		return s.applyResolvedRequestWorkspace(r, principal, resolved, "admin", "", string(auth.OrganizationAccessPlatformAdmin))
	}
	if resolved.UserUUID == "" {
		return auth.Principal{}, platformOrganizationDenied()
	}
	principal.OrganizationAccessSource = auth.OrganizationAccessMember
	principal.OrganizationUUID = resolved.OrganizationUUID
	principal.UserUUID = resolved.UserUUID
	principal.UserExternalID = resolved.UserExternalID
	return s.applyResolvedRequestWorkspace(r, principal, resolved, resolved.UserRole, resolved.ExplicitWorkspaceRole, "")
}

func (s *Server) applyResolvedRequestWorkspace(
	r *http.Request,
	principal auth.Principal,
	resolved db.PlatformRequestAuth,
	organizationRole string,
	explicitRole string,
	sourceOverride string,
) (auth.Principal, *httpapi.Error) {
	if resolved.WorkspaceMatchCount > 1 {
		s.logger.ErrorContext(r.Context(), "resolve workspace access", "error", "ambiguous workspace identifier")
		return auth.Principal{}, httpapi.NewError(http.StatusInternalServerError, "api_error", "Authentication failed")
	}
	if resolved.WorkspaceMatchCount == 0 ||
		resolved.WorkspaceOrganizationUUID != principal.OrganizationUUID ||
		resolved.WorkspaceArchivedAt != nil {
		return auth.Principal{}, httpapi.NewError(http.StatusForbidden, "permission_error", "Workspace not allowed")
	}
	access, err := workspaceaccess.Effective(organizationRole, resolved.WorkspaceIsDefault, explicitRole)
	if err != nil {
		return auth.Principal{}, httpapi.NewError(http.StatusForbidden, "permission_error", "Workspace not allowed")
	}
	if sourceOverride != "" {
		access.Source = sourceOverride
	}
	principal.WorkspaceUUID = resolved.WorkspaceUUID
	principal.WorkspaceExternalID = resolved.WorkspaceExternalID
	principal.WorkspaceIsDefault = resolved.WorkspaceIsDefault
	principal.WorkspaceAccess = access
	return principal, nil
}

func (s *Server) platformIdentityMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		session, err := s.loadPlatformSession(r)
		if err != nil {
			if err.Status == http.StatusUnauthorized {
				clearPlatformSessionCookies(w)
			}
			httpapi.WriteError(w, r, err)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions {
			if !auth.ValidatePlatformCSRFToken(auth.ExtractPlatformSessionKey(r), r.Header.Get("X-CSRF-Token")) {
				httpapi.WriteError(w, r, platformCSRFRejected())
				return
			}
		}
		next.ServeHTTP(w, r.WithContext(platformsession.WithSession(r.Context(), session)))
	})
}

func verifiedInvitationEmail(r *http.Request) (string, bool) {
	session, ok := platformsession.SessionFromContext(r.Context())
	return session.VerifiedEmail, ok && session.VerifiedEmail != ""
}

func (s *Server) resolvePlatformAdministrator(r *http.Request, session platformsession.Session, organizationUUID, targetWorkspace string) (auth.Principal, bool, *httpapi.Error) {
	_, err := s.platformAccess.Authorize(r.Context(), session.UserUUID)
	if errors.Is(err, platformadmin.ErrDenied) {
		return auth.Principal{}, false, nil
	}
	if err != nil {
		s.logger.ErrorContext(r.Context(), "authorize platform organization request", "actor_account_uuid", session.UserUUID, "error_code", "authorization_unavailable")
		return auth.Principal{}, false, platformAuthorizationUnavailable()
	}
	var workspaceScope db.PlatformAdminWorkspaceScope
	if targetWorkspace != "" {
		workspaceScope, err = s.db.GetWorkspaceOrganization(r.Context(), targetWorkspace)
		if errors.Is(err, db.ErrNotFound) {
			return auth.Principal{}, false, platformWorkspaceNotFound()
		}
		organizationUUID = workspaceScope.OrganizationUUID
	} else {
		organization, lookupErr := s.db.GetPlatformOrganization(r.Context(), organizationUUID)
		err = lookupErr
		if err == nil {
			organizationUUID = organization.UUID
		}
	}
	if errors.Is(err, db.ErrNotFound) {
		return auth.Principal{}, false, platformOrganizationNotFound()
	}
	if err != nil {
		s.logger.ErrorContext(r.Context(), "resolve platform target organization", "actor_account_uuid", session.UserUUID, "error_code", "organization_lookup_unavailable")
		return auth.Principal{}, false, platformAuthorizationUnavailable()
	}
	principal := session.Principal()
	principal.AccountUUID = session.UserUUID
	principal.AccountExternalID = session.UserExternalID
	principal.UserUUID = ""
	principal.UserExternalID = ""
	principal.OrganizationUUID = organizationUUID
	principal.WorkspaceUUID = workspaceScope.WorkspaceUUID
	principal.WorkspaceExternalID = workspaceScope.ExternalID
	principal.WorkspaceIsDefault = workspaceScope.IsDefault
	principal.OrganizationAccessSource = auth.OrganizationAccessPlatformAdmin
	principal.WorkspaceAccess = auth.WorkspaceAccess{OrganizationRole: "admin", Role: "workspace_admin", Source: string(auth.OrganizationAccessPlatformAdmin)}
	return principal, true, nil
}

func (s *Server) workspaceBootstrapPrincipal(r *http.Request, session platformsession.Session, workspaceID string) (auth.Principal, *httpapi.Error) {
	if !session.VerifiedLogin() || !s.platformAuth.VerifiedLoginEnabled() || r.Header.Get("X-Api-Key") != "" || r.Header.Get("Authorization") != "" {
		return auth.Principal{}, platformOrganizationDenied()
	}
	if workspaceID == "" || r.Header.Get("X-Organization-UUID") != "" || r.URL.Query().Has("organization_uuid") || platformRequestWorkspaceID(r) != "" {
		return auth.Principal{}, platformOrganizationInvalid()
	}
	principal, granted, err := s.resolvePlatformAdministrator(r, session, "", workspaceID)
	if err != nil {
		return auth.Principal{}, err
	}
	if !granted {
		return auth.Principal{}, platformOrganizationDenied()
	}
	return principal, nil
}

func (s *Server) servePlatformPrincipal(w http.ResponseWriter, r *http.Request, next http.Handler, principal auth.Principal) {
	if !principal.PlatformOrganizationAdmin(principal.OrganizationUUID) {
		next.ServeHTTP(w, r)
		return
	}
	response := middleware.NewWrapResponseWriter(w, r.ProtoMajor)
	next.ServeHTTP(response, r)
	status := response.Status()
	if status == 0 {
		status = http.StatusOK
	}
	level, outcome := slog.LevelInfo, "success"
	if status >= 500 {
		level, outcome = slog.LevelError, "failed"
	} else if status >= 400 {
		level, outcome = slog.LevelWarn, "denied"
	}
	s.logger.Log(r.Context(), level, "platform organization request", "request_id", httpapi.RequestID(r.Context()), "actor_account_uuid", principal.AccountUUID, "organization_uuid", principal.OrganizationUUID, "workspace_uuid", principal.WorkspaceUUID, "access_source", principal.OrganizationAccessSource, "action", r.Method, "resource_type", "console_request", "outcome", outcome, "status", status)
}
