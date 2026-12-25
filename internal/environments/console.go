package environments

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/httpapi"
)

type consoleResourceSpec struct {
	CPU    uint32 `json:"cpu,omitempty"`
	Memory uint32 `json:"memory,omitempty"`
	Disk   uint32 `json:"disk,omitempty"`
}

type consoleResourceOptions struct {
	Defaults consoleResourceSpec `json:"defaults"`
	Limits   consoleResourceSpec `json:"limits"`
}

type consoleOptionsResponse struct {
	PrebuildsEnabled bool                   `json:"prebuilds_enabled"`
	TerminalEnabled  bool                   `json:"terminal_enabled"`
	Runtimes         []runtimeLanguage      `json:"runtimes"`
	Resources        consoleResourceOptions `json:"resources"`
}

type terminalSessionRequest struct {
	Mode        string          `json:"mode"`
	Fresh       bool            `json:"fresh"`
	DraftConfig json.RawMessage `json:"draft_config"`
}

type terminalSessionResponse struct {
	Ticket string `json:"ticket"`
	Mode   string `json:"mode"`
}

func (h *Handler) WithTerminals(terminals *Terminals) *Handler { h.terminals = terminals; return h }

func (h *Handler) ConsoleRoutes() http.Handler {
	router := chi.NewRouter()
	router.Get("/options", h.errors.Wrap(h.consoleOptions))
	router.Get("/{environment_id}/terminal/session", h.errors.Wrap(h.getTerminalSession))
	router.Delete("/{environment_id}/terminal/session", h.errors.Wrap(h.stopTerminalSession))
	router.Post("/{environment_id}/terminal/sessions", h.errors.Wrap(h.createTerminalSession))
	router.Get("/{environment_id}/terminal", h.errors.Wrap(h.openTerminal))
	return router
}

func parseDiskSizeGiB(raw string) uint32 {
	trimmed := strings.TrimSpace(raw)
	for _, suffix := range []string{"GiB", "gib", "Gi", "gi", "GB", "gb", "G", "g"} {
		if strings.HasSuffix(trimmed, suffix) {
			trimmed = strings.TrimSpace(strings.TrimSuffix(trimmed, suffix))
			break
		}
	}
	parsed, err := strconv.ParseUint(trimmed, 10, 32)
	if err != nil {
		return 0
	}
	return uint32(parsed)
}

func consoleResourcesForConfig(cfg config.EnvironmentPrebuildConfig) consoleResourceOptions {
	return consoleResourceOptions{
		Defaults: consoleResourceSpec{
			CPU:    cfg.Template.CPU,
			Memory: cfg.Template.Memory,
			Disk:   parseDiskSizeGiB(cfg.Template.DiskSize),
		},
		Limits: consoleResourceSpec{
			CPU:    cfg.Template.MaxResources.CPU,
			Memory: cfg.Template.MaxResources.Memory,
			Disk:   cfg.Template.MaxResources.Disk,
		},
	}
}

func (h *Handler) consoleOptions(w http.ResponseWriter, r *http.Request) error {
	if _, err := requireWorkspaceCredential(r); err != nil {
		return err
	}
	w.Header().Set("Cache-Control", "no-store")
	httpapi.WriteJSON(w, http.StatusOK, consoleOptionsResponse{
		PrebuildsEnabled: h.cfg.EnvironmentPrebuilds.Enabled,
		TerminalEnabled:  h.terminalsEnabled(),
		Runtimes:         runtimeCatalog,
		Resources:        consoleResourcesForConfig(h.cfg.EnvironmentPrebuilds),
	})
	return nil
}

func (h *Handler) terminalsEnabled() bool {
	return h.terminals != nil && h.cfg.EnvironmentTerminal.Enabled
}

func (h *Handler) getTerminalSession(w http.ResponseWriter, r *http.Request) error {
	principal, err := requireWorkspaceCredential(r)
	if err != nil {
		return err
	}
	if !h.terminalsEnabled() {
		return terminalDisabled()
	}
	id := chi.URLParam(r, "environment_id")
	env, err := h.db.GetEnvironment(r.Context(), principal.WorkspaceUUID, id)
	if err != nil {
		return terminalEnvironmentError(id, err)
	}
	status := h.terminals.SessionStatus(terminalOwner(principal), principal.WorkspaceUUID, env.ExternalID, env.Config)
	w.Header().Set("Cache-Control", "no-store")
	httpapi.WriteJSON(w, http.StatusOK, status)
	return nil
}

func (h *Handler) stopTerminalSession(w http.ResponseWriter, r *http.Request) error {
	principal, err := requireWorkspaceCredential(r)
	if err != nil {
		return err
	}
	if !h.terminalsEnabled() {
		return terminalDisabled()
	}
	id := chi.URLParam(r, "environment_id")
	env, err := h.db.GetEnvironment(r.Context(), principal.WorkspaceUUID, id)
	if err != nil {
		return terminalEnvironmentError(id, err)
	}
	h.terminals.StopSession(terminalOwner(principal), principal.WorkspaceUUID, env.ExternalID)
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (h *Handler) createTerminalSession(w http.ResponseWriter, r *http.Request) error {
	principal, err := requireWorkspaceCredential(r)
	if err != nil {
		return err
	}
	if !h.terminalsEnabled() {
		return terminalDisabled()
	}
	id := chi.URLParam(r, "environment_id")
	env, err := h.db.GetEnvironment(r.Context(), principal.WorkspaceUUID, id)
	if err != nil {
		return terminalEnvironmentError(id, err)
	}
	if !cloudEnvironment(env) || env.ArchivedAt != nil {
		return terminalSessionUnavailable()
	}
	body, err := httpapi.DecodeObjectBodyAs[terminalSessionRequest](w, r, maxEnvironmentBodySize)
	if err != nil {
		return invalidRequest(err)
	}
	mode := body.Mode
	if mode == "" {
		mode = terminalModeTemplate
	}
	if mode != terminalModeTemplate && mode != terminalModeLive {
		return terminalSessionModeInvalid()
	}
	var configRaw json.RawMessage
	if mode == terminalModeLive && len(body.DraftConfig) > 0 && !isJSONNull(body.DraftConfig) {
		normalized, err := normalizeConfigForUpdate(env.Config, body.DraftConfig)
		if err != nil {
			return invalidRequest(err)
		}
		if err := validateTemplateSpecPolicy(normalized, h.cfg.EnvironmentPrebuilds); err != nil {
			return invalidRequest(err)
		}
		configRaw = normalized
	}
	ticket := h.terminals.issueTicket(principal.WorkspaceUUID, env.ExternalID, terminalOwner(principal), mode, body.Fresh, configRaw)
	w.Header().Set("Cache-Control", "no-store")
	httpapi.WriteJSON(w, http.StatusCreated, terminalSessionResponse{Ticket: ticket, Mode: mode})
	return nil
}

func (h *Handler) openTerminal(w http.ResponseWriter, r *http.Request) error {
	principal, err := requireWorkspaceCredential(r)
	if err != nil {
		return err
	}
	if !h.terminalsEnabled() {
		return terminalDisabled()
	}
	if !TerminalOriginAllowed(r, h.terminals.console) {
		return terminalOriginRejected()
	}
	id := chi.URLParam(r, "environment_id")
	env, err := h.db.GetEnvironment(r.Context(), principal.WorkspaceUUID, id)
	if err != nil {
		return terminalEnvironmentError(id, err)
	}
	owner := terminalOwner(principal)
	spec := terminalSessionSpec{owner: owner, mode: terminalModeTemplate, env: env}
	if ticketID := r.URL.Query().Get("ticket"); ticketID != "" {
		ticket, ok := h.terminals.consumeTicket(ticketID, principal.WorkspaceUUID, env.ExternalID, owner)
		if !ok {
			return terminalSessionNotFound()
		}
		spec.mode = ticket.mode
		spec.fresh = ticket.fresh
		if len(ticket.config) > 0 {
			spec.env.Config = ticket.config
		}
	}
	conn, err := h.terminals.upgrader.Upgrade(w, r, nil)
	if err != nil {
		return nil
	}
	if !cloudEnvironment(env) || env.ArchivedAt != nil {
		h.terminals.reject(conn, errTerminalUnavailable)
		return nil
	}
	ctx, cancel := httpapi.StreamContext(r.Context())
	defer cancel()
	h.terminals.serve(ctx, conn, spec, terminalSizeFromQuery(r.URL.Query()))
	return nil
}
