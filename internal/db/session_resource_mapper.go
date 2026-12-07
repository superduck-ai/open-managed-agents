package db

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"time"
)

//go:generate go tool sqlmapgen -dir $PWD -mapper SessionResourceMapper -sql ./session_resource_mapper.xml -out ./session_resource_mapper.sqlmap.gen.go -dialect postgres

type SessionResourceMapper interface {
	Insert(ctx context.Context, params sessionResourceWriteParams) (sessionResourceRow, error)
	FindByExternalID(ctx context.Context, workspaceUUID, sessionExternalID, resourceExternalID string) (sessionResourceRow, error)
	List(ctx context.Context, workspaceUUID, sessionExternalID string, maxOutputResources int) ([]sessionResourceRow, error)
	ListMemoryMountsByFilesystem(ctx context.Context, workspaceUUID, filesystemUUID string) ([]sessionMemoryMountRow, error)
	UpdateGitHubRepositorySecret(ctx context.Context, params sessionResourceUpdateParams) (sessionResourceRow, error)
	SoftDeleteBySession(ctx context.Context, workspaceUUID, sessionExternalID string) (int64, error)
	CountSessionFileResources(ctx context.Context, workspaceUUID, sessionExternalID, resourceType string) (int, error)
	CountSessionMemoryStoresByStoreID(ctx context.Context, workspaceUUID, sessionExternalID, memoryStoreID string) (int, error)
	FindMountConflict(ctx context.Context, params sessionResourcePathParams) (string, bool, error)
	BindSessionFileResource(ctx context.Context, params sessionFileResourceBindingParams) (sessionResourceRow, error)
	GetSessionResourceForMutation(ctx context.Context, workspaceUUID, sessionExternalID, resourceExternalID string) (sessionResourceRow, error)
	SoftDeleteSessionResource(ctx context.Context, workspaceUUID, sessionExternalID, resourceExternalID string) (int64, error)

	InsertDirectory(ctx context.Context, params sessionResourceDirectoryInsertParams) (int64, error)
	InsertDirectories(ctx context.Context, entries []sessionResourceDirectoryBatchInsertParams) error
	UpdateResourceFile(ctx context.Context, params sessionResourceFileWriteParams) error
	InsertOwnedFileAndResource(ctx context.Context, params sessionResourceFileWriteParams) (int64, error)
	RetireResource(ctx context.Context, params sessionResourceRetireParams) error
	MoveResourceFile(ctx context.Context, params sessionResourceMoveParams) error
	MaxMovedPathBytes(ctx context.Context, params sessionResourceMoveParams) (int, error)
	SubtreeContainsInput(ctx context.Context, params sessionResourceMoveParams) (bool, error)
	FindMoveConflict(ctx context.Context, params sessionResourceMoveParams) (int64, bool, error)
	MoveResourceSubtree(ctx context.Context, params sessionResourceMoveParams) error
	CountDirectoryChildren(ctx context.Context, params sessionResourceSubtreeParams) (int, error)
	SubtreeContainsMountedInput(ctx context.Context, params sessionResourceSubtreeParams) (bool, error)
	RetireResourceSubtree(ctx context.Context, params sessionResourceSubtreeParams) error

	RetireSkillArchiveResources(ctx context.Context, params sessionSkillArchiveRetireParams) error
	InsertSkillArchiveResource(ctx context.Context, params sessionSkillArchiveInsertParams) error
}

type sessionResourceRow struct {
	UUID               string                `db:"uuid"`
	ExternalID         string                `db:"external_id"`
	OrganizationUUID   string                `db:"organization_uuid"`
	WorkspaceUUID      string                `db:"workspace_uuid"`
	SessionUUID        string                `db:"session_uuid"`
	SessionExternalID  string                `db:"session_external_id"`
	ResourceType       string                `db:"resource_type"`
	SecretPayload      []byte                `db:"secret_payload"`
	FileExternalID     *string               `db:"file_external_id"`
	FilePath           *string               `db:"file_path"`
	FileOwnership      *string               `db:"file_ownership"`
	GitHubURL          *string               `db:"github_repository_url"`
	GitHubCheckout     sessionGitHubCheckout `db:"github_repository_checkout"`
	MountPath          *string               `db:"mount_path"`
	MemoryStoreUUID    *string               `db:"memory_store_uuid"`
	MemoryStoreID      *string               `db:"memory_store_external_id"`
	MemoryAccess       *string               `db:"memory_access"`
	MemoryDescription  *string               `db:"memory_description"`
	MemoryInstructions *string               `db:"memory_instructions"`
	MemoryName         *string               `db:"memory_name"`
	CreatedAt          time.Time             `db:"created_at"`
	UpdatedAt          time.Time             `db:"updated_at"`
	DeletedAt          *time.Time            `db:"deleted_at"`
}

type sessionMemoryMountRow struct {
	SessionExternalID     string     `db:"session_external_id"`
	MemoryStoreExternalID string     `db:"memory_store_external_id"`
	Access                string     `db:"access"`
	MountPath             string     `db:"mount_path"`
	MemoryStoreUUID       *string    `db:"memory_store_uuid"`
	ArchivedAt            *time.Time `db:"archived_at"`
	DeletedAt             *time.Time `db:"deleted_at"`
}

type sessionResourceWriteParams struct {
	UUID               string
	ExternalID         string
	OrganizationUUID   string
	WorkspaceUUID      string
	SessionExternalID  string
	ResourceType       string
	SecretPayload      []byte
	GitHubURL          *string
	GitHubCheckout     sessionGitHubCheckout
	MountPath          *string
	MemoryStoreID      *string
	MemoryAccess       *string
	MemoryDescription  *string
	MemoryInstructions *string
	MemoryName         *string
	CreatedAt          time.Time
}

type sessionResourceUpdateParams struct {
	WorkspaceUUID      string
	SessionExternalID  string
	ResourceExternalID string
	SecretPayload      []byte
}

type sessionResourcePathParams struct {
	WorkspaceUUID string
	SessionUUID   string
	EntryPath     string
}

type sessionFileResourceBindingParams struct {
	SourceFileUUID string
	FileExternalID string
	EntryPath      string
	ParentPath     string
	MountPath      string
	FileUUID       string
	UpdatedAt      time.Time
	ResourceUUID   string
	WorkspaceUUID  string
	SessionUUID    string
}

type sessionResourceDirectoryInsertParams struct {
	ResourceUUID       string
	ResourceExternalID string
	OrganizationUUID   string
	WorkspaceUUID      string
	SessionUUID        string
	EntryPath          string
	ParentPath         string
	Now                time.Time
}

type sessionResourceDirectoryBatchInsertParams struct {
	ResourceUUID       string
	ResourceExternalID string
	OrganizationUUID   string
	WorkspaceUUID      string
	SessionUUID        string
	SessionExternalID  string
	EntryPath          string
	ParentPath         string
	Now                time.Time
}

type sessionResourceFileWriteParams struct {
	FileUUID              string
	FileExternalID        string
	ResourceUUID          string
	ResourceExternalID    string
	OrganizationUUID      string
	WorkspaceUUID         string
	SessionUUID           string
	EntryPath             string
	ParentPath            string
	Filename              string
	SizeBytes             int64
	MediaType             string
	DetectedMimeType      any
	Metadata              string
	AuthorizationMetadata string
	Tags                  []string
	Downloadable          bool
	MD5                   string
	SHA256                string
	S3Bucket              string
	S3Key                 string
	S3ETag                any
	S3VersionID           any
	ExpiresAt             *time.Time
	CreatedByAPIKeyUUID   *string
	Now                   time.Time
}

type sessionResourceRetireParams struct {
	ResourceUUID  string
	WorkspaceUUID string
	RetiredAt     time.Time
}

type sessionResourceMoveParams struct {
	WorkspaceUUID         string
	SessionUUID           string
	ResourceUUID          string
	SourcePath            string
	DestinationPath       string
	DestinationParentPath string
	Now                   time.Time
}

type sessionResourceSubtreeParams struct {
	WorkspaceUUID string
	SessionUUID   string
	EntryPath     string
	Now           time.Time
}

type sessionSkillArchiveRetireParams struct {
	WorkspaceUUID string
	SessionUUID   string
	Now           time.Time
}

type sessionSkillArchiveInsertParams struct {
	FileUUID           string
	FileExternalID     string
	ResourceUUID       string
	ResourceExternalID string
	WorkspaceUUID      string
	SessionUUID        string
	EntryPath          string
	Filename           string
	Source             string
	ArchiveDirectory   string
	SizeBytes          int64
	SHA256             string
	S3Bucket           string
	S3Key              string
	Now                time.Time
}

type sessionGitHubCheckout struct {
	Checkout *SessionResourceGitHubCheckout
}

func (c *sessionGitHubCheckout) Scan(source any) error {
	var raw []byte
	switch value := source.(type) {
	case nil:
		c.Checkout = nil
		return nil
	case []byte:
		raw = value
	case string:
		raw = []byte(value)
	default:
		return fmt.Errorf("scan Git checkout: unsupported type %T", source)
	}
	var checkout *SessionResourceGitHubCheckout
	if err := json.Unmarshal(raw, &checkout); err != nil {
		return fmt.Errorf("scan Git checkout: %w", err)
	}
	c.Checkout = checkout
	return nil
}

func (c sessionGitHubCheckout) Value() (driver.Value, error) {
	if c.Checkout == nil {
		return nil, nil
	}
	raw, err := json.Marshal(c.Checkout)
	return string(raw), err
}
