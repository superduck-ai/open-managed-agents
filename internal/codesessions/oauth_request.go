package codesessions

import (
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/networkpolicy"
	"github.com/superduck-ai/open-managed-agents/internal/vaults"
)

type EnvOAuthProviderPolicy func(context.Context, db.CodeSession) (EnvOAuthAccess, error)

func (s *Service) WithEnvOAuthProviderPolicy(policy EnvOAuthProviderPolicy) {
	s.envOAuthProviderPolicy = policy
}

type EnvOAuthAccess struct {
	Providers     []string
	Restricted    bool
	ReuseExisting bool
}

func (s *Service) envOAuthAccess(ctx context.Context, code db.CodeSession) (EnvOAuthAccess, error) {
	if s.envOAuthProviderPolicy == nil {
		return EnvOAuthAccess{}, nil
	}
	access, err := s.envOAuthProviderPolicy(ctx, code)
	if err != nil {
		s.logger.ErrorContext(ctx, "load channel OAuth policy", "code_session_id", code.ExternalID, "error", err)
		return EnvOAuthAccess{}, errChannelOAuthUnavailable
	}
	return access, nil
}

func (a EnvOAuthAccess) allows(provider string) bool {
	return !a.Restricted || slices.Contains(a.Providers, provider)
}

func (s *Service) WithToolOAuthAvailability(available func(context.Context, db.CodeSession) bool) {
	s.toolOAuthAvailable = available
}

func (s *Service) allowsToolOAuth(ctx context.Context, code db.CodeSession) bool {
	return s.toolOAuthAvailable != nil && s.toolOAuthAvailable(ctx, code)
}

type OAuthRequest struct {
	NextTurn                bool   `json:"-"`
	ResumeThreadID          string `json:"-"`
	ResumeEventID           string `json:"-"`
	FailedCredentialID      string `json:"-"`
	FailedCredentialVersion int64  `json:"-"`
	Kind                    string `json:"kind"`
	Provider                string `json:"provider,omitempty"`
	TargetHost              string `json:"target_host,omitempty"`
	ProviderName            string `json:"provider_name,omitempty"`
	SecretName              string `json:"secret_name,omitempty"`
	MCPServerName           string `json:"mcp_server_name,omitempty"`
	MCPServerURL            string `json:"mcp_server_url,omitempty"`
	ParentCallID            string `json:"parent_call_id"`
	Reason                  string `json:"reason"`
	InvocationID            string `json:"invocation_id,omitempty"`
}

func (r OAuthRequest) Validate() error {
	if r.ParentCallID == "" || len(r.ParentCallID) > 256 {
		return errors.New("OAuth request requires a tool call")
	}
	nameTooLong := len(r.ProviderName) > 256
	if r.Provider == vaults.EnvOAuthProviderInline {
		nameTooLong = utf8.RuneCountInString(r.ProviderName) > vaults.EnvOAuthInlineNameMaxRunes
	}
	if len(r.InvocationID) > 128 || nameTooLong {
		return errors.New("invalid OAuth invocation")
	}
	if r.Reason != "missing" && r.Reason != "reauthorization_required" {
		return errors.New("invalid OAuth request reason")
	}
	switch r.Kind {
	case "env_oauth":
		return r.validateEnvironment()
	case "mcp_oauth":
		target, err := url.Parse(r.MCPServerURL)
		if err != nil || len(r.MCPServerURL) > 4096 || len(r.MCPServerName) > 256 || target.Hostname() == "" || target.Scheme != "https" || target.User != nil || target.Fragment != "" || r.MCPServerName == "" || r.Provider != "" || r.SecretName != "" || r.TargetHost != "" {
			return errors.New("OAuth MCP request requires a configured HTTPS server")
		}
	default:
		return errors.New("invalid OAuth credential kind")
	}
	return nil
}

func (r OAuthRequest) validateEnvironment() error {
	var providerErr error
	if r.Provider != "" {
		_, _, providerErr = vaults.ParseEnvOAuthProviderKey(r.Provider)
	}
	_, nameErr := vaults.ParseEnvOAuthSecretName(r.SecretName)
	if providerErr != nil || nameErr != nil || r.Provider == "" && r.TargetHost == "" || len(r.Provider) > 256 || r.MCPServerName != "" || r.MCPServerURL != "" {
		return errors.New("OAuth environment request requires a provider or target host and variable")
	}
	if r.TargetHost != "" {
		host, err := networkpolicy.NormalizeHost(r.TargetHost)
		if err != nil || host != r.TargetHost {
			return errors.New("invalid OAuth target host")
		}
	}
	return nil
}

func (s *Service) handleOAuthRequest(ctx context.Context, codeSessionID string, workerEpoch int64, payload *workerControlRequestPayload, meta EventMetadata) error {
	data, err := jsonv2.Marshal(payload.Request.Input)
	if err != nil {
		return err
	}
	var input OAuthRequest
	if err := jsonv2.Unmarshal(data, &input, jsonv2.RejectUnknownMembers(true)); err != nil {
		return err
	}
	if err := input.Validate(); err != nil {
		return err
	}
	if payload.Request.ToolUseID == "" || !strings.HasPrefix(payload.Request.ToolUseID, input.ParentCallID+":oauth:") {
		return errors.New("OAuth request does not match its tool call")
	}
	request := toolPermissionRequestFromWorkerEvent(payload, meta)
	request.ToolName = "RequestOAuth"
	request.RequestedAt = time.Now().UTC()
	request, raw, err := toolCallPublicPayload(codeSessionID, request, toolIdentity{Kind: "oauth"}, resolvedToolPermissionAllow, request.RequestedAt)
	if err != nil {
		return err
	}
	if err := s.persistToolPermissionRequest(ctx, codeSessionID, workerEpoch, request); err != nil {
		return err
	}
	pending, err := toolRequiresActionPayload(codeSessionID, request, request.RequestedAt)
	if err != nil {
		return err
	}
	return s.publishWorkerPublicPayloadsForEpoch(ctx, codeSessionID, workerEpoch, []json.RawMessage{raw, pending})
}

func OAuthGranted(text string) bool {
	var grant struct {
		Authorized bool `json:"authorized"`
	}
	return jsonv2.Unmarshal([]byte(text), &grant) == nil && grant.Authorized
}
