package platformapi

import "github.com/superduck-ai/open-managed-agents/internal/auth"

type Account struct {
	DefaultOrganizationUUID   string         `json:"default_organization_uuid"`
	Permissions               []string       `json:"permissions"`
	TaggedID                  string         `json:"tagged_id"`
	UUID                      string         `json:"uuid"`
	EmailAddress              string         `json:"email_address"`
	FullName                  *string        `json:"full_name"`
	DisplayName               *string        `json:"display_name"`
	IsVerified                bool           `json:"is_verified"`
	AgeIsVerified             bool           `json:"age_is_verified"`
	IsAnonymous               bool           `json:"is_anonymous"`
	CreatedAt                 string         `json:"created_at"`
	UpdatedAt                 string         `json:"updated_at"`
	Settings                  map[string]any `json:"settings"`
	Memberships               []Membership   `json:"memberships"`
	WorkspaceMemberships      []any          `json:"workspace_memberships"`
	Invites                   []any          `json:"invites"`
	CompletedVerificationAt   string         `json:"completed_verification_at"`
	AcceptedClickwrapVersions map[string]any `json:"accepted_clickwrap_versions"`
	VerifiedPhoneNumberLast4  string         `json:"verified_phone_number_last4"`
}

type Membership struct {
	UserUUID                string         `json:"user_uuid"`
	UserID                  string         `json:"user_id"`
	Organization            map[string]any `json:"organization"`
	Role                    string         `json:"role"`
	SeatTier                string         `json:"seat_tier"`
	CreatedAt               string         `json:"created_at"`
	UpdatedAt               string         `json:"updated_at"`
	NotificationPreferences map[string]any `json:"notification_preferences"`
}

type OrganizationAccess struct {
	Source           auth.OrganizationAccessSource  `json:"source"`
	Organization     OrganizationAccessOrganization `json:"organization"`
	OrganizationRole string                         `json:"organization_role"`
	WorkspaceRole    string                         `json:"workspace_role"`
}
type OrganizationAccessOrganization struct {
	UUID string `json:"uuid"`
	Name string `json:"name"`
}

type BootstrapCompatibilityResponse struct {
	OrganizationAccess       *OrganizationAccess       `json:"organization_access"`
	PlatformAccess           PlatformAccess            `json:"platform_access"`
	CSRFToken                string                    `json:"csrf_token"`
	Account                  *Account                  `json:"account"`
	SessionExecutionRuntimes *SessionExecutionRuntimes `json:"session_execution_runtimes,omitempty"`
	Statsig                  *BootstrapStatsig         `json:"statsig,omitempty"`
	Growthbook               *BootstrapGrowthbook      `json:"growthbook,omitempty"`
	OrgStatsig               BootstrapStatsig          `json:"org_statsig"`
	OrgGrowthbook            BootstrapGrowthbook       `json:"org_growthbook"`
	CurrentUserAccess        CurrentUserAccess         `json:"current_user_access"`
	IntercomAccountHash      any                       `json:"intercom_account_hash"`
	Locale                   any                       `json:"locale"`
	SystemPrompts            map[string]any            `json:"system_prompts"`
	GatedMessages            BootstrapGatedMessages    `json:"gated_messages"`
	GatedImports             map[string]any            `json:"gated_imports"`
	ServerLocalizations      map[string]string         `json:"server_localizations,omitempty"`
	ClaudeAITranslationsPath string                    `json:"claude_ai_translations_path,omitempty"`
	Metadata                 map[string]any            `json:"metadata,omitempty"`
}

type PlatformAccess struct {
	Role        *string  `json:"role"`
	Permissions []string `json:"permissions"`
}

type SessionExecutionRuntimes struct {
	Available []string `json:"available"`
	Default   string   `json:"default"`
}

type BootstrapStatsig struct {
	User       map[string]any `json:"user"`
	Values     map[string]any `json:"values"`
	ValuesHash string         `json:"values_hash"`
}

type BootstrapGrowthbook struct {
	Features         map[string]any `json:"features"`
	HashingAlgorithm string         `json:"hashing_algorithm"`
	User             map[string]any `json:"user"`
}

type BootstrapGatedMessages struct {
	Messages map[string]any `json:"messages"`
	Gates    []any          `json:"gates"`
	Locale   string         `json:"locale"`
}

type CurrentUserAccess struct {
	Permissions        []string                   `json:"permissions"`
	Role               string                     `json:"role"`
	Features           []CurrentUserFeature       `json:"features"`
	AccountPermissions []CurrentAccountPermission `json:"account_permissions"`
}

type CurrentUserFeature struct {
	Feature string `json:"feature"`
	Status  string `json:"status"`
}

type CurrentAccountPermission struct {
	Permission string `json:"permission"`
	Status     string `json:"status"`
}
