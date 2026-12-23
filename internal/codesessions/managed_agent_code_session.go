package codesessions

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/ids"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

// ManagedAgentCreateInput 汇总为 managed agent 创建 code session 和签发 sandbox 凭证所需的上下文。
type ManagedAgentCreateInput struct {
	Session                    db.Session
	Environment                db.Environment
	EnvironmentWork            db.EnvironmentWork
	Model                      string
	Title                      string
	WorkDir                    string
	PermissionMode             string
	DangerouslySkipPermissions bool
	Config                     json.RawMessage
}

// ManagedAgentCreateResult 只在创建链路内短暂携带两份明文凭证，调用方应立即交给
// environment-manager 的文件描述符合同，不能写入数据库或 session metadata。
type ManagedAgentCreateResult struct {
	CodeSessionID       string
	PublicSessionID     string
	SDKURLPath          string
	WorkerEpoch         int64
	OAuthAccessToken    string
	SessionIngressToken string
}

type ManagedAgentRecoverInput struct {
	Session       db.Session
	CodeSessionID string
}

// CreateManagedAgentCodeSession 原子地建立 code-session 身份上下文，并为 sandbox
// 分别签发 Messages OAuth-compatible token 与 worker session-ingress JWT。
func (s *Service) CreateManagedAgentCodeSession(ctx context.Context, input ManagedAgentCreateInput) (ManagedAgentCreateResult, error) {
	if input.Session.ExecutionRuntime != sessioncontract.CloudHarnessRuntime && strings.TrimSpace(input.EnvironmentWork.UUID) == "" {
		return ManagedAgentCreateResult{}, errors.New("managed agent environment work is required")
	}
	codeSessionID, err := ids.New("cse_")
	if err != nil {
		return ManagedAgentCreateResult{}, err
	}
	oauthAccessToken, err := NewModelAccessToken()
	if err != nil {
		return ManagedAgentCreateResult{}, err
	}
	input.Config, err = s.managedAgentRuntimeConfig(ctx, input.Session, input.Config)
	if err != nil {
		return ManagedAgentCreateResult{}, err
	}
	now := time.Now().UTC()
	metadata, err := managedAgentCodeSessionMetadata(input)
	if err != nil {
		return ManagedAgentCreateResult{}, err
	}
	record, err := s.db.CreateCodeSession(ctx, db.CreateCodeSessionInput{
		ExternalID:            codeSessionID,
		OrganizationUUID:      input.Session.OrganizationUUID,
		WorkspaceUUID:         input.Session.WorkspaceUUID,
		SessionUUID:           input.Session.UUID,
		SessionExternalID:     input.Session.ExternalID,
		EnvironmentUUID:       input.Environment.UUID,
		EnvironmentExternalID: input.Environment.ExternalID,
		WorkDir:               strings.TrimSpace(input.WorkDir),
		PermissionMode:        strings.TrimSpace(input.PermissionMode),
		Model:                 strings.TrimSpace(input.Model),
		Status:                "initializing",
		Metadata:              metadata,
		// OAuth-compatible token 只落 SHA-256 hash；明文仅存在于当前返回值中。
		OAuthAccessTokenHash: auth.HashAPIKey(oauthAccessToken),
		InitialWorkerEpoch:   1,
		CreatedAt:            now,
	})
	if err != nil {
		return ManagedAgentCreateResult{}, err
	}
	needsCleanup := true
	defer func() {
		if !needsCleanup {
			return
		}
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if cleanupErr := s.TerminateManagedAgentCodeSession(cleanupCtx, input.Session, record.ExternalID); cleanupErr != nil {
			s.logger.ErrorContext(
				cleanupCtx,
				"terminate incomplete managed agent code session",
				"code_session_id", record.ExternalID,
				"error", cleanupErr,
			)
		}
	}()
	if err := s.ActivateManagedAgentCodeSession(ctx, record); err != nil {
		return ManagedAgentCreateResult{}, err
	}
	if input.Session.ExecutionRuntime == sessioncontract.CloudHarnessRuntime {
		needsCleanup = false
		return ManagedAgentCreateResult{
			CodeSessionID:   record.ExternalID,
			PublicSessionID: input.Session.ExternalID,
			SDKURLPath:      "/v1/code/sessions/" + record.ExternalID,
			WorkerEpoch:     record.CurrentWorkerEpoch,
		}, nil
	}
	result, err := s.managedAgentCreateResult(
		ctx,
		input.Session,
		record.ExternalID,
		oauthAccessToken,
		record.CurrentWorkerEpoch,
	)
	if err != nil {
		return ManagedAgentCreateResult{}, err
	}
	needsCleanup = false
	return result, nil
}

func (s *Service) CreateActiveCloudHarnessCodeSession(
	ctx context.Context,
	input ManagedAgentCreateInput,
	buildSessionPatch func(codeSessionID, publicSessionID, sdkURLPath string) (json.RawMessage, error),
) (ManagedAgentCreateResult, error) {
	codeSessionID, err := ids.New("cse_")
	if err != nil {
		return ManagedAgentCreateResult{}, err
	}
	oauthAccessToken, err := NewModelAccessToken()
	if err != nil {
		return ManagedAgentCreateResult{}, err
	}
	input.Config, err = s.managedAgentRuntimeConfig(ctx, input.Session, input.Config)
	if err != nil {
		return ManagedAgentCreateResult{}, err
	}
	now := time.Now().UTC()
	metadata, err := managedAgentCodeSessionMetadata(input)
	if err != nil {
		return ManagedAgentCreateResult{}, err
	}
	sdkURLPath := "/v1/code/sessions/" + codeSessionID
	sessionPatch, err := buildSessionPatch(codeSessionID, input.Session.ExternalID, sdkURLPath)
	if err != nil {
		return ManagedAgentCreateResult{}, err
	}
	record, err := s.db.CreateActiveCodeSessionWithMetadata(ctx, db.CreateCodeSessionInput{
		ExternalID:            codeSessionID,
		OrganizationUUID:      input.Session.OrganizationUUID,
		WorkspaceUUID:         input.Session.WorkspaceUUID,
		SessionUUID:           input.Session.UUID,
		SessionExternalID:     input.Session.ExternalID,
		EnvironmentUUID:       input.Environment.UUID,
		EnvironmentExternalID: input.Environment.ExternalID,
		WorkDir:               strings.TrimSpace(input.WorkDir),
		PermissionMode:        strings.TrimSpace(input.PermissionMode),
		Model:                 strings.TrimSpace(input.Model),
		Status:                "active",
		Metadata:              metadata,
		OAuthAccessTokenHash:  auth.HashAPIKey(oauthAccessToken),
		InitialWorkerEpoch:    1,
		CreatedAt:             now,
	}, input.Session, sessionPatch)
	if err != nil {
		return ManagedAgentCreateResult{}, err
	}
	return ManagedAgentCreateResult{
		CodeSessionID:   record.ExternalID,
		PublicSessionID: input.Session.ExternalID,
		SDKURLPath:      sdkURLPath,
		WorkerEpoch:     record.CurrentWorkerEpoch,
	}, nil
}

// RecoverManagedAgentCodeSession rotates both sandbox credentials while
// preserving the Code Session identity and its durable inbound queue.
func (s *Service) RecoverManagedAgentCodeSession(
	ctx context.Context,
	input ManagedAgentRecoverInput,
) (ManagedAgentCreateResult, error) {
	oauthAccessToken, err := NewModelAccessToken()
	if err != nil {
		return ManagedAgentCreateResult{}, err
	}
	workerEpoch, err := s.db.RotateManagedAgentCodeSessionCredentials(
		ctx,
		input.Session,
		input.CodeSessionID,
		auth.HashAPIKey(oauthAccessToken),
	)
	if err != nil {
		return ManagedAgentCreateResult{}, err
	}
	return s.managedAgentCreateResult(
		ctx,
		input.Session,
		input.CodeSessionID,
		oauthAccessToken,
		workerEpoch,
	)
}

func (s *Service) managedAgentCreateResult(
	ctx context.Context,
	session db.Session,
	codeSessionID string,
	oauthAccessToken string,
	workerEpoch int64,
) (ManagedAgentCreateResult, error) {
	credentialContext, err := s.db.GetCodeSessionCredentialContextForIssue(
		ctx,
		session.OrganizationUUID,
		session.WorkspaceUUID,
		codeSessionID,
	)
	if err != nil {
		return ManagedAgentCreateResult{}, err
	}
	// 重新从数据库读取签发上下文，保证 JWT claims 与实际持久化的租户、agent
	// 和已预留 worker epoch 一致。
	sessionIngressToken, err := s.issueSessionIngressToken(credentialContext, workerEpoch)
	if err != nil {
		return ManagedAgentCreateResult{}, err
	}
	return ManagedAgentCreateResult{
		CodeSessionID:       credentialContext.CodeSessionExternalID,
		PublicSessionID:     credentialContext.PublicSessionExternalID,
		SDKURLPath:          "/v1/code/sessions/" + credentialContext.CodeSessionExternalID,
		WorkerEpoch:         workerEpoch,
		OAuthAccessToken:    oauthAccessToken,
		SessionIngressToken: sessionIngressToken,
	}, nil
}

// convertSessionEventToInbound maps one public session event to a stable
// JetStream publication. Its message ID survives activation retries.
func (s *Service) convertSessionEventToInbound(
	ctx context.Context,
	codeSession db.CodeSession,
	event db.SessionEvent,
) (preparedInboundEvent, error) {
	payload, err := s.publicWorkerPayload(ctx, codeSession, event)
	if err != nil {
		return preparedInboundEvent{}, err
	}
	return s.prepareInboundEvent(
		ctx,
		codeSession,
		payload,
		"public-session",
		"session-event:"+firstNonEmpty(event.UUID, event.ExternalID),
	)
}

// TerminateManagedAgentCodeSession revokes a Code Session created for a
// sandbox launch that failed before the runtime became usable.
func (s *Service) TerminateManagedAgentCodeSession(
	ctx context.Context,
	session db.Session,
	codeSessionID string,
) error {
	if s == nil {
		return nil
	}
	codeSessionID = strings.TrimSpace(codeSessionID)
	err := s.db.TerminateManagedAgentCodeSession(
		ctx,
		session.OrganizationUUID,
		session.WorkspaceUUID,
		codeSessionID,
	)
	if err != nil && !errors.Is(err, db.ErrNotFound) {
		return err
	}
	if purgeErr := s.workerEvents.PurgeSession(ctx, codeSessionID); purgeErr != nil {
		return purgeErr
	}
	return nil
}

func managedAgentCodeSessionMetadata(input ManagedAgentCreateInput) (json.RawMessage, error) {
	// metadata 只记录非秘密运行信息，两份明文凭证都不进入 JSON。
	return marshalRaw(map[string]any{
		"source":                         "managed_agents_local",
		"public_session_id":              input.Session.ExternalID,
		"environment_id":                 input.Environment.ExternalID,
		"title":                          input.Title,
		"config":                         input.Config,
		"dangerously_skip_permissions":   input.DangerouslySkipPermissions,
		"managed_agent_session_work_dir": strings.TrimSpace(input.WorkDir),
	})
}

func (s *Service) managedAgentRuntimeConfig(ctx context.Context, session db.Session, raw json.RawMessage) (json.RawMessage, error) {
	config, err := parseManagedAgentRuntimeConfig(raw)
	if err != nil {
		return nil, err
	}
	catalog := s.builtinTools()
	subagents, err := resolveRuntimeSubagents(ctx, s.db, session, catalog)
	if err != nil {
		return nil, err
	}
	config.Subagents = subagents
	tools, err := runtimeRootToolsets(session.AgentSnapshot)
	if err != nil {
		return nil, err
	}
	config.RuntimeTools = catalog.enabledSandboxTools(tools)
	config.RuntimeToolPolicies = catalog.toolPolicies(tools)
	return config.encode()
}

func (s *Service) SandboxIngressToken(ctx context.Context, session db.Session, codeSessionID, sandboxUUID string) (string, error) {
	credentials, err := s.db.GetCodeSessionCredentialContextForIssue(ctx, session.OrganizationUUID, session.WorkspaceUUID, codeSessionID)
	if err != nil {
		return "", err
	}
	if err := s.db.ValidateCodeSessionSandbox(ctx, session.OrganizationUUID, session.WorkspaceUUID, codeSessionID, sandboxUUID); err != nil {
		return "", err
	}
	return s.credentials.IssueSandbox(sessionCredentialIdentity(credentials, 0), sandboxUUID)
}

func (s *Service) TerminateManagedAgentLaunch(ctx context.Context, session db.Session, codeSessionID string, workerEpoch int64) error {
	terminated, err := s.db.TerminateManagedAgentLaunch(ctx, session, codeSessionID, workerEpoch)
	if err != nil || !terminated {
		return err
	}
	return s.workerEvents.PurgeSession(ctx, codeSessionID)
}
