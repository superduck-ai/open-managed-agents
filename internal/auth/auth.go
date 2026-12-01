package auth

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"net/http"
	"strings"
)

const platformCSRFDomain = "oma-platform-csrf-v1\x00"

type contextKey struct{}
type platformMirrorOrganizationAliasKey struct{}

const (
	CredentialTypeAPIKey           = "api_key"
	CredentialTypeCodeSessionOAuth = "code_session_oauth"
	CredentialTypeEnvironmentKey   = "environment_key"
	CredentialTypeWorkToken        = "work_token"
	CredentialTypePlatformSession  = "platform_session"
)

type OrganizationAccessSource string

const (
	OrganizationAccessMember        OrganizationAccessSource = "organization_member"
	OrganizationAccessPlatformAdmin OrganizationAccessSource = "platform_admin"
)

type Principal struct {
	AccountUUID               string
	AccountExternalID         string
	OrganizationAccessSource  OrganizationAccessSource
	WorkspaceAccess           WorkspaceAccess
	CredentialType            string
	APIKeyUUID                string
	APIKeyExternalID          string
	OrganizationUUID          string
	WorkspaceUUID             string
	WorkspaceExternalID       string
	UserUUID                  string
	UserExternalID            string
	PlatformSessionExternalID string
	EnvironmentKeyUUID        string
	EnvironmentUUID           string
	EnvironmentExternalID     string
	// code-session OAuth 鉴权会填充以下关联字段，供 Messages 请求审计使用；
	// 实际授权仍由 active session 数据库查询决定，不能只信任这些上下文值。
	CodeSessionUUID         string
	CodeSessionExternalID   string
	PublicSessionUUID       string
	PublicSessionExternalID string
	AgentUUID               string
	AgentExternalID         string
	AgentVersion            int
	ExecutionRuntime        string
	WorkerEpoch             int64
	HarnessThreadUUID       string
	HarnessTurnUUID         string
}

func HashSecret(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

func HashAPIKey(key string) string {
	return HashSecret(key)
}

func PlatformCSRFToken(sessionKey string) string {
	return HashSecret(platformCSRFDomain + sessionKey)
}

func ValidatePlatformCSRFToken(sessionKey, token string) bool {
	expected := PlatformCSRFToken(sessionKey)
	return subtle.ConstantTimeCompare([]byte(expected), []byte(token)) == 1
}

func ExtractAPIKey(r *http.Request) string {
	if key := strings.TrimSpace(r.Header.Get("X-Api-Key")); key != "" {
		return key
	}
	return ExtractBearerToken(r)
}

// ExtractBearerToken 只读取 Authorization: Bearer，供不接受 API key 的资源使用。
func ExtractBearerToken(r *http.Request) string {
	authz := strings.TrimSpace(r.Header.Get("Authorization"))
	scheme, token, ok := strings.Cut(authz, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	return strings.TrimSpace(token)
}

func ExtractPlatformSessionKey(r *http.Request) string {
	cookie, err := r.Cookie("sessionKey")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(cookie.Value)
}

func WithPrincipal(ctx context.Context, principal Principal) context.Context {
	return context.WithValue(ctx, contextKey{}, principal)
}

func PrincipalFromContext(ctx context.Context) (Principal, bool) {
	principal, ok := ctx.Value(contextKey{}).(Principal)
	return principal, ok
}

func WithPlatformMirrorOrganizationAlias(ctx context.Context, orgUUID string) context.Context {
	return context.WithValue(ctx, platformMirrorOrganizationAliasKey{}, strings.TrimSpace(orgUUID))
}

func PlatformMirrorOrganizationAliasFromContext(ctx context.Context) string {
	orgUUID, _ := ctx.Value(platformMirrorOrganizationAliasKey{}).(string)
	return strings.TrimSpace(orgUUID)
}
