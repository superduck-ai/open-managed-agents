package filestore

import (
	"context"
	"time"
)

type principalContextKey struct{}

type Principal struct {
	Subject             string
	OrganizationUUID    string
	WorkspaceUUID       string
	WorkspaceExternalID string
	AccountUUID         string
	AccountExternalID   string

	FilesystemUUID       string
	FilesystemExternalID string
	SessionUUID          string
	CodeSessionUUID      *string
	CreatedByAPIKeyUUID  *string
	FilesystemCreatedAt  time.Time
	FilesystemUpdatedAt  time.Time
	Readonly             bool
	OrganizationTaints   []string
	WorkspaceCMEKEnabled bool
}

// WithPrincipal 把 Filestore 身份写入资源私有的 context key，防止其他 API
// 将其误读为全局身份，或把全局 Principal 误送入 Filestore handler。
func WithPrincipal(ctx context.Context, principal Principal) context.Context {
	return context.WithValue(ctx, principalContextKey{}, principal)
}

// PrincipalFromContext 只读取 Filestore 自己写入的授权身份。
func PrincipalFromContext(ctx context.Context) (Principal, bool) {
	principal, ok := ctx.Value(principalContextKey{}).(Principal)
	return principal, ok
}
