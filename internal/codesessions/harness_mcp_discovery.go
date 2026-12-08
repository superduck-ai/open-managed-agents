package codesessions

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/httpapi"
	maevents "github.com/superduck-ai/open-managed-agents/internal/managedagentsevents"
	"github.com/superduck-ai/open-managed-agents/internal/mcpclient"
	"github.com/superduck-ai/open-managed-agents/internal/mcpnames"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
	"github.com/superduck-ai/open-managed-agents/internal/vaults"
)

const (
	harnessMCPDiscoveryTimeout       = 30 * time.Second
	harnessMCPMaxConcurrentDiscovery = 32
)

var validMCPWireToolName = regexp.MustCompile(`^mcp__[a-zA-Z0-9_-]+$`)

type harnessMCPServerSpec struct {
	Name           string            `json:"name"`
	Prefix         string            `json:"-"`
	URL            string            `json:"url"`
	Headers        map[string]string `json:"headers,omitempty"`
	DefaultEnabled bool              `json:"default_enabled"`
	ToolEnabled    map[string]bool   `json:"tool_enabled,omitempty"`
	ConfigSHA256   string            `json:"-"`
}

type harnessMCPTurnScope struct {
	code     db.CodeSession
	lease    db.HarnessTurnLease
	snapshot json.RawMessage
	threadID string
}

func AgentSnapshotHasMCPServers(snapshot json.RawMessage) (bool, error) {
	if len(snapshot) == 0 {
		return false, nil
	}
	var doc struct {
		MCPServers []json.RawMessage `json:"mcp_servers"`
	}
	if err := json.Unmarshal(snapshot, &doc); err != nil {
		return false, err
	}
	return len(doc.MCPServers) > 0, nil
}

func parseHarnessMCPServers(snapshot json.RawMessage) ([]harnessMCPServerSpec, error) {
	if len(snapshot) == 0 {
		return nil, nil
	}
	var doc struct {
		MCPServers []struct {
			Name    string            `json:"name"`
			URL     string            `json:"url"`
			Headers map[string]string `json:"headers"`
		} `json:"mcp_servers"`
		Tools []toolPermissionToolset `json:"tools"`
	}
	if err := json.Unmarshal(snapshot, &doc); err != nil || len(doc.MCPServers) == 0 {
		return nil, err
	}
	toolsets := make(map[string]toolPermissionToolset, len(doc.Tools))
	for _, ts := range doc.Tools {
		if ts.Type == "mcp_toolset" && ts.ServerName != "" {
			toolsets[ts.ServerName] = ts
		}
	}
	specs := make([]harnessMCPServerSpec, 0, len(doc.MCPServers))
	seen := make(map[string]struct{}, len(doc.MCPServers))
	for _, server := range doc.MCPServers {
		if server.Name == "" || !canonicalMCPServerName(server.Name) || server.URL == "" {
			continue
		}
		if _, dup := seen[server.Name]; dup {
			continue
		}
		seen[server.Name] = struct{}{}
		spec := harnessMCPServerSpec{
			Name: server.Name, Prefix: mcpnames.ToolPrefix(server.Name), URL: server.URL,
			Headers: server.Headers, DefaultEnabled: true, ToolEnabled: make(map[string]bool),
		}
		if ts, ok := toolsets[server.Name]; ok {
			if ts.DefaultConfig.Enabled != nil {
				spec.DefaultEnabled = *ts.DefaultConfig.Enabled
			}
			for _, cfg := range ts.Configs {
				if cfg.Name != "" && cfg.Enabled != nil {
					spec.ToolEnabled[cfg.Name] = *cfg.Enabled
				}
			}
		}
		encoded, _ := json.Marshal(spec)
		sum := sha256.Sum256(encoded)
		spec.ConfigSHA256 = hex.EncodeToString(sum[:])
		specs = append(specs, spec)
	}
	return specs, nil
}

func (s harnessMCPServerSpec) allowsTool(remoteName string) bool {
	if enabled, ok := s.ToolEnabled[remoteName]; ok {
		return enabled
	}
	return s.DefaultEnabled
}

func (h *Handler) handleHarnessMCPTools(w http.ResponseWriter, r *http.Request) {
	code, lease, snapshot, threadID, ok := h.harnessTurnRequestScope(w, r)
	if !ok {
		return
	}
	payload, err := h.resolveHarnessMCPTools(r.Context(), harnessMCPTurnScope{code: code, lease: lease, snapshot: snapshot, threadID: threadID})
	if err != nil {
		h.errorAdapter.Write(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	httpapi.WriteJSON(w, http.StatusOK, payload)
}

func (h *Handler) resolveHarnessMCPTools(ctx context.Context, scope harnessMCPTurnScope) (sessioncontract.HarnessMCPToolsResponse, error) {
	specs, err := parseHarnessMCPServers(scope.snapshot)
	if err != nil {
		return sessioncontract.HarnessMCPToolsResponse{}, sessionMCPConfigFailure(err)
	}
	if len(specs) == 0 {
		return sessioncontract.HarnessMCPToolsResponse{Tools: []sessioncontract.HarnessMCPToolDefinition{}}, nil
	}
	threadUUID := scope.lease.Ref.EffectiveThreadUUID()
	existing, err := h.db.ListHarnessMCPCatalogs(ctx, scope.lease.Ref.SessionUUID, threadUUID)
	if err != nil {
		return sessioncontract.HarnessMCPToolsResponse{}, toolCallOperationError(err)
	}
	catalogs := indexMCPCatalogs(existing)
	var rootCatalogs map[string]db.HarnessMCPCatalog
	if threadUUID != scope.lease.Ref.SessionUUID {
		rootRows, err := h.db.ListHarnessMCPCatalogs(ctx, scope.lease.Ref.SessionUUID, scope.lease.Ref.SessionUUID)
		if err != nil {
			return sessioncontract.HarnessMCPToolsResponse{}, toolCallOperationError(err)
		}
		rootCatalogs = indexMCPCatalogs(rootRows)
	}
	var toDiscover []harnessMCPServerSpec
	for _, spec := range specs {
		cat, found := catalogs[spec.Name]
		if !found && rootCatalogs != nil {
			if rootCat, ok := rootCatalogs[spec.Name]; ok && rootCat.Status == db.HarnessMCPCatalogReady && rootCat.ConfigSHA256 == spec.ConfigSHA256 {
				rootCat.ThreadUUID = threadUUID
				if err := h.db.UpsertHarnessMCPCatalog(ctx, rootCat); err == nil {
					catalogs[spec.Name] = rootCat
					continue
				}
			}
		}
		if !found || cat.ConfigSHA256 != spec.ConfigSHA256 ||
			(cat.Status != db.HarnessMCPCatalogReady && (cat.LastAttemptTurnUUID == nil || *cat.LastAttemptTurnUUID != scope.lease.Ref.UUID)) {
			toDiscover = append(toDiscover, spec)
		}
	}
	if len(toDiscover) > 0 {
		if err := h.discoverHarnessMCPServers(ctx, scope, toDiscover, catalogs); err != nil {
			return sessioncontract.HarnessMCPToolsResponse{}, err
		}
	}
	tools, instructions := collectHarnessMCPToolsAndInstructions(specs, catalogs)
	return sessioncontract.HarnessMCPToolsResponse{
		Tools:              tools,
		ServerInstructions: instructions,
	}, nil
}

func indexMCPCatalogs(rows []db.HarnessMCPCatalog) map[string]db.HarnessMCPCatalog {
	result := make(map[string]db.HarnessMCPCatalog, len(rows))
	for _, row := range rows {
		result[row.ServerName] = row
	}
	return result
}

func (h *Handler) discoverHarnessMCPServers(ctx context.Context, scope harnessMCPTurnScope, specs []harnessMCPServerSpec, catalogs map[string]db.HarnessMCPCatalog) error {
	type outcome struct {
		spec    harnessMCPServerSpec
		catalog db.HarnessMCPCatalog
		err     error
	}
	results := make([]outcome, len(specs))
	var wg sync.WaitGroup
	for i, spec := range specs {
		wg.Go(func() {
			cat, err := h.discoverSingleHarnessMCPServer(ctx, scope, spec)
			results[i] = outcome{spec: spec, catalog: cat, err: err}
		})
	}
	wg.Wait()
	for _, res := range results {
		if res.err != nil {
			return res.err
		}
		if err := h.db.UpsertHarnessMCPCatalog(ctx, res.catalog); err != nil {
			return toolCallOperationError(err)
		}
		catalogs[res.spec.Name] = res.catalog
		if res.catalog.Status == db.HarnessMCPCatalogAuthFailed || res.catalog.Status == db.HarnessMCPCatalogConnectionFailed {
			h.publishHarnessMCPDiscoveryError(ctx, scope, res.spec.Name, res.catalog.Status)
		}
	}
	return nil
}

func (h *Handler) discoverSingleHarnessMCPServer(ctx context.Context, scope harnessMCPTurnScope, spec harnessMCPServerSpec) (db.HarnessMCPCatalog, error) {
	if h.mcpDiscoverySlots != nil {
		select {
		case h.mcpDiscoverySlots <- struct{}{}:
			defer func() { <-h.mcpDiscoverySlots }()
		case <-ctx.Done():
			return db.HarnessMCPCatalog{}, ctx.Err()
		}
	}
	discoverCtx, cancel := context.WithTimeout(ctx, harnessMCPDiscoveryTimeout)
	defer cancel()
	response := mcpclient.Discover(discoverCtx, &directMCPDiscoveryTransport{
		handler: h,
		claims: SessionCredentialClaims{
			SessionID: scope.code.ExternalID, PublicSessionID: scope.code.SessionExternalID,
			OrganizationUUID: scope.code.OrganizationUUID, WorkspaceUUID: scope.code.WorkspaceUUID, WorkerEpoch: scope.lease.Epoch,
		},
		identity: upstreamProxyIdentity{
			codeSessionExternalID: scope.code.ExternalID, sessionThreadID: scope.threadID,
			organizationUUID: scope.code.OrganizationUUID, workspaceUUID: scope.code.WorkspaceUUID,
		},
	}, mcpclient.DiscoveryRequest{ServerName: spec.Name, ServerURL: spec.URL, ServerPrefix: spec.Prefix, Headers: spec.Headers})
	if ctx.Err() != nil {
		return db.HarnessMCPCatalog{}, ctx.Err()
	}
	turnUUID := scope.lease.Ref.UUID
	catalog := db.HarnessMCPCatalog{
		SessionUUID: scope.lease.Ref.SessionUUID, ThreadUUID: scope.lease.Ref.EffectiveThreadUUID(),
		ServerName: spec.Name, ServerPrefix: spec.Prefix, ServerURL: spec.URL, ConfigSHA256: spec.ConfigSHA256,
		LastAttemptTurnUUID: &turnUUID, ErrorCode: response.ErrorCode, Status: db.HarnessMCPCatalogConnectionFailed,
	}
	switch response.Status {
	case db.HarnessMCPCatalogReady:
		tools, valid := filterDiscoveredMCPTools(spec, response.Tools)
		if !valid {
			catalog.ErrorCode = "invalid_tool_catalog"
			return catalog, nil
		}
		catalog.Status, catalog.Tools, catalog.Instructions = db.HarnessMCPCatalogReady, tools, response.Instructions
	case db.HarnessMCPCatalogAuthFailed:
		catalog.Status = db.HarnessMCPCatalogAuthFailed
		catalog.ErrorCode = cmp.Or(catalog.ErrorCode, "mcp_authentication_failed_error")
	default:
		catalog.ErrorCode = cmp.Or(catalog.ErrorCode, "mcp_connection_failed_error")
	}
	return catalog, nil
}

type directMCPDiscoveryTransport struct {
	handler  *Handler
	claims   SessionCredentialClaims
	identity upstreamProxyIdentity
}

func syntheticMCPResponse(req *http.Request, status int, body string, notForwarded bool) *http.Response {
	hdr := make(http.Header)
	if notForwarded {
		hdr.Set(mcpNotForwardedHeader, "true")
	}
	return &http.Response{StatusCode: status, Header: hdr, Body: io.NopCloser(strings.NewReader(body)), Request: req}
}

func (t *directMCPDiscoveryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	rawTarget := req.URL.String()
	target, err := parseMCPProxyURL(rawTarget)
	if err != nil {
		return syntheticMCPResponse(req, http.StatusBadRequest, "MCP URL is invalid", true), nil
	}
	if !t.handler.authorizeMCPProxyTarget(req.Context(), t.identity, target, rawTarget) {
		return syntheticMCPResponse(req, http.StatusForbidden, "MCP upstream is not allowed", true), nil
	}
	out := req.Clone(req.Context())
	out.Header = sanitizedMCPProxyHeaders(req.Header)
	out.Header.Set(sessionIDHeader, t.claims.PublicSessionID)
	out.URL, out.Host = target, target.Host
	if t.handler.tunnelInvoker != nil {
		capture := newMCPDiscoveryCapture()
		if t.handler.tunnelInvoker.ServeTunnel(capture, out, t.claims.OrganizationUUID, t.claims.WorkspaceUUID, target) {
			return &http.Response{
				StatusCode: cmp.Or(capture.status, http.StatusOK), Header: capture.header,
				Body: io.NopCloser(strings.NewReader(capture.body.String())), Request: req,
			}, nil
		}
	}
	resp, err := t.handler.mcpUpstreamTransport(req.Context(), t.claims, target).RoundTrip(out)
	if err != nil {
		if errors.Is(err, vaults.ErrUpstreamAuthenticationRejected) || errors.Is(err, vaults.ErrMCPOAuthReauthorizationRequired) {
			return syntheticMCPResponse(req, http.StatusUnauthorized, "MCP upstream authentication failed", false), nil
		}
		return nil, err
	}
	resp.Header.Del(mcpNotForwardedHeader)
	return resp, nil
}

func filterDiscoveredMCPTools(spec harnessMCPServerSpec, discovered []mcpclient.DiscoveredTool) ([]db.HarnessMCPCatalogTool, bool) {
	tools := make([]db.HarnessMCPCatalogTool, 0, len(discovered))
	seen := make(map[string]struct{}, len(discovered))
	for _, item := range discovered {
		if item.RemoteName == "" || !spec.allowsTool(item.RemoteName) {
			continue
		}
		wireName := "mcp__" + spec.Prefix + "__" + item.RemoteName
		if !validMCPWireToolName.MatchString(wireName) {
			return nil, false
		}
		if _, dup := seen[wireName]; dup {
			return nil, false
		}
		seen[wireName] = struct{}{}
		schema := item.InputSchema
		if len(schema) == 0 || !json.Valid(schema) {
			schema = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		tools = append(tools, db.HarnessMCPCatalogTool{
			Name: wireName, RemoteName: item.RemoteName, Description: cmp.Or(item.Description, item.RemoteName),
			InputSchema: schema, ReadOnly: item.ReadOnly,
		})
	}
	return tools, true
}

func collectHarnessMCPTools(specs []harnessMCPServerSpec, catalogs map[string]db.HarnessMCPCatalog) []sessioncontract.HarnessMCPToolDefinition {
	tools, _ := collectHarnessMCPToolsAndInstructions(specs, catalogs)
	return tools
}

func collectHarnessMCPToolsAndInstructions(specs []harnessMCPServerSpec, catalogs map[string]db.HarnessMCPCatalog) ([]sessioncontract.HarnessMCPToolDefinition, []sessioncontract.HarnessMCPServerInstruction) {
	tools := make([]sessioncontract.HarnessMCPToolDefinition, 0)
	instructions := make([]sessioncontract.HarnessMCPServerInstruction, 0)
	seen := make(map[string]struct{})
	for _, spec := range specs {
		cat, ok := catalogs[spec.Name]
		if !ok || cat.Status != db.HarnessMCPCatalogReady {
			continue
		}
		serverToolCount := 0
		for _, tool := range cat.Tools {
			if !spec.allowsTool(tool.RemoteName) {
				continue
			}
			if _, dup := seen[tool.Name]; dup {
				continue
			}
			seen[tool.Name] = struct{}{}
			serverToolCount++
			tools = append(tools, sessioncontract.HarnessMCPToolDefinition{
				Name: tool.Name, RemoteName: tool.RemoteName, ServerName: spec.Name,
				Description: tool.Description, InputSchema: tool.InputSchema, ReadOnly: tool.ReadOnly,
			})
		}
		if serverToolCount > 0 && cat.Instructions != "" {
			instructions = append(instructions, sessioncontract.HarnessMCPServerInstruction{
				ServerName:   spec.Name,
				Instructions: cat.Instructions,
			})
		}
	}
	slices.SortFunc(instructions, func(a, b sessioncontract.HarnessMCPServerInstruction) int {
		return strings.Compare(a.ServerName, b.ServerName)
	})
	return tools, instructions
}

func (h *Handler) publishHarnessMCPDiscoveryError(ctx context.Context, scope harnessMCPTurnScope, serverName, failureStatus string) {
	now := time.Now().UTC().Truncate(time.Microsecond)
	var preceding []json.RawMessage
	if scope.lease.Ref.EffectiveThreadUUID() == scope.lease.Ref.SessionUUID && h.db != nil {
		if ev, err := h.db.GetSessionEventByUUID(ctx, scope.lease.Ref.WorkspaceUUID, scope.lease.Ref.SessionUUID, scope.lease.Ref.UUID); err == nil && ev.EventType == "user.message" && ev.ProcessedAt.IsZero() {
			if payload, err := json.Marshal(struct {
				ID          string    `json:"id"`
				Type        string    `json:"type"`
				ProcessedAt time.Time `json:"processed_at"`
			}{ID: ev.ExternalID, Type: "user.message", ProcessedAt: now}); err == nil {
				preceding = append(preceding, payload)
			}
		}
	}
	h.publishHarnessMCPErrorEventAt(ctx, scope.code, scope.threadID, serverName, failureStatus, "discovery", now, preceding)
}

func (h *Handler) publishHarnessMCPErrorEventAt(ctx context.Context, code db.CodeSession, threadID, serverName, failureStatus, phase string, now time.Time, preceding []json.RawMessage) {
	if h.service == nil || h.service.sink == nil || code.SessionExternalID == "" {
		return
	}
	phaseLabel := "tool discovery"
	if phase == "tool_call" {
		phaseLabel = "tool execution"
	}
	errorType, message, eventID := "mcp_connection_failed_error", "MCP server connection failed during "+phaseLabel+".", uuid.NewString()
	if failureStatus == db.HarnessMCPCatalogAuthFailed || failureStatus == db.HarnessMCPCallStateAuthFailed {
		errorType, message = "mcp_authentication_failed_error", "MCP server authentication failed during "+phaseLabel+"."
		if phase != "tool_call" {
			eventID = maevents.StablePublicEventID(code.ExternalID, "mcp_auth:"+threadID+":"+serverName)
		}
	}
	payload, err := json.Marshal(map[string]any{
		"id": eventID, "type": "session.error", "processed_at": now,
		"error": map[string]any{
			"type": errorType, "mcp_server_name": serverName, "message": message,
			"retry_status": map[string]string{"type": "exhausted"},
		},
	})
	if err != nil {
		return
	}
	if threadID != "" {
		var withThread map[string]any
		if json.Unmarshal(payload, &withThread) == nil {
			withThread["_owner_session_thread_id"] = threadID
			payload, _ = json.Marshal(withThread)
		}
	}
	if err := h.service.sink.PublishCodeSessionEvents(ctx, code, append(preceding, payload)); err != nil {
		h.logger.WarnContext(ctx, "publish harness mcp session error failed", "code_session_id", code.ExternalID, "server_name", serverName, "error_type", errorType, "error", err)
	}
}
