package db

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/samber/lo"
	"github.com/superduck-ai/open-managed-agents/internal/secrets"
	"github.com/superduck-ai/yourbatis"
)

type Vault struct {
	UUID                string
	ExternalID          string
	OrganizationUUID    string
	WorkspaceUUID       string
	CreatedByAPIKeyUUID string
	DisplayName         string
	Metadata            json.RawMessage
	CreatedAt           time.Time
	UpdatedAt           time.Time
	ArchivedAt          *time.Time
	DeletedAt           *time.Time
}

type VaultPageCursor struct {
	CreatedAt time.Time
	UUID      string
}

type ListVaultsPageParams struct {
	WorkspaceUUID   string
	Limit           int
	Cursor          *VaultPageCursor
	IncludeArchived bool
}

type VaultCredential struct {
	UUID                string
	ExternalID          string
	OrganizationUUID    string
	WorkspaceUUID       string
	VaultUUID           string
	VaultExternalID     string
	CreatedByAPIKeyUUID string
	DisplayName         string
	Metadata            json.RawMessage
	AuthType            string
	CredentialKey       string
	Auth                json.RawMessage
	// SecretPayload is transient plaintext for Seal/Open only; never persist.
	SecretPayload json.RawMessage
	// SecretEnvelope is the at-rest sealed secret; required for active writes.
	SecretEnvelope *secrets.Envelope
	SecretVersion  int64
	CreatedAt      time.Time
	UpdatedAt      time.Time
	ArchivedAt     *time.Time
	DeletedAt      *time.Time
}

type VaultCredentialPageCursor struct {
	CreatedAt time.Time
	UUID      string
}

type ListVaultCredentialsPageParams struct {
	WorkspaceUUID   string
	VaultExternalID string
	Limit           int
	Cursor          *VaultCredentialPageCursor
	IncludeArchived bool
}

func (d *DB) CreateVault(ctx context.Context, vault Vault) (Vault, error) {
	mapper := NewVaultMapper(d.mapperDB)
	row, err := mapper.Insert(ctx, vaultInsertParams(vault))
	if err != nil {
		return Vault{}, err
	}
	return row.vault(), nil
}

func (d *DB) GetVault(ctx context.Context, workspaceUUID, externalID string) (Vault, error) {
	mapper := NewVaultMapper(d.mapperDB)
	row, err := mapper.FindByExternalID(ctx, workspaceUUID, externalID)
	if err != nil {
		return Vault{}, mapNoRows(err)
	}
	return row.vault(), nil
}

func (d *DB) GetPersonalChannelVault(ctx context.Context, workspaceUUID, externalID string) (Vault, error) {
	mapper := NewVaultMapper(d.mapperDB)
	row, err := mapper.FindPersonalChannelByExternalID(ctx, workspaceUUID, externalID)
	if err != nil {
		return Vault{}, mapNoRows(err)
	}
	return row.vault(), nil
}

func (d *DB) GetVaultByExternalIDOrUUID(ctx context.Context, workspaceUUID, identifier string) (Vault, error) {
	mapper := NewVaultMapper(d.mapperDB)
	row, err := mapper.FindByIdentifier(ctx, workspaceUUID, identifier, tryParseDBUUIDIdentifierString(identifier))
	if err != nil {
		return Vault{}, mapNoRows(err)
	}
	return row.vault(), nil
}

func (d *DB) UpdateVault(ctx context.Context, workspaceUUID, externalID string, next Vault) (Vault, error) {
	mapper := NewVaultMapper(d.mapperDB)
	row, err := mapper.UpdateByExternalID(ctx, updateVaultParams{
		WorkspaceUUID: workspaceUUID,
		ExternalID:    externalID,
		DisplayName:   next.DisplayName,
		Metadata:      next.Metadata,
		UpdatedAt:     next.UpdatedAt,
	})
	if err != nil {
		return Vault{}, mapNoRows(err)
	}
	return row.vault(), nil
}

type VaultArchiveResult struct {
	Vault         Vault
	Changed       bool
	CredentialIDs []string
}

func (d *DB) ArchiveVault(ctx context.Context, workspaceUUID, externalID string) (VaultArchiveResult, error) {
	var result VaultArchiveResult
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		mapper := NewVaultMapper(executor)
		row, err := mapper.ArchiveByExternalID(ctx, workspaceUUID, externalID)
		if errors.Is(err, sql.ErrNoRows) {
			row, err = mapper.FindByExternalID(ctx, workspaceUUID, externalID)
			if err != nil {
				return mapNoRows(err)
			}
			result.Vault = row.vault()
			return nil
		}
		if err != nil {
			return err
		}
		credentials, err := NewVaultCredentialMapper(executor).ArchiveByVaultUUID(ctx, workspaceUUID, row.UUID)
		if err != nil {
			return err
		}
		result = VaultArchiveResult{Vault: row.vault(), Changed: true, CredentialIDs: credentialReferenceIDs(credentials)}
		return nil
	})
	return result, err
}

func (d *DB) DeleteVault(ctx context.Context, workspaceUUID, externalID string) ([]string, error) {
	var credentialIDs []string
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		mapper := NewVaultMapper(executor)
		vaultUUID, err := mapper.FindUUIDForUpdate(ctx, workspaceUUID, externalID)
		if err != nil {
			return mapNoRows(err)
		}
		credentials, err := NewVaultCredentialMapper(executor).DeleteByVaultUUID(ctx, workspaceUUID, vaultUUID)
		if err != nil {
			return err
		}
		credentialIDs = credentialReferenceIDs(credentials)
		return mapper.DeleteByUUID(ctx, workspaceUUID, vaultUUID)
	})
	return credentialIDs, err
}

func credentialReferenceIDs(rows []vaultCredentialReferenceRow) []string {
	ids := make([]string, len(rows))
	for index, row := range rows {
		ids[index] = row.ExternalID
	}
	return ids
}

func (d *DB) ListVaultsPage(ctx context.Context, params ListVaultsPageParams) ([]Vault, bool, error) {
	if params.Limit <= 0 {
		params.Limit = 20
	}
	mapper := NewVaultMapper(d.mapperDB)
	rows, err := mapper.ListPage(ctx, listVaultsMapperParams{
		WorkspaceUUID:   params.WorkspaceUUID,
		Limit:           params.Limit + 1,
		Cursor:          params.Cursor,
		IncludeArchived: params.IncludeArchived,
	})
	if err != nil {
		return nil, false, err
	}
	vaults := vaultsFromRows(rows)
	return trimAdminPage(vaults, params.Limit), len(vaults) > params.Limit, nil
}

func (d *DB) CreateVaultCredential(ctx context.Context, credential VaultCredential) (VaultCredential, error) {
	var created VaultCredential
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		var err error
		created, err = createVaultCredential(ctx, executor, credential)
		return err
	})
	return created, err
}

func createVaultCredential(ctx context.Context, executor yourbatis.Executor, credential VaultCredential) (VaultCredential, error) {
	vaultUUID, err := NewVaultMapper(executor).FindActiveUUIDForUpdate(ctx, credential.WorkspaceUUID, credential.VaultExternalID)
	if err != nil {
		return VaultCredential{}, mapNoRows(err)
	}
	mapper := NewVaultCredentialMapper(executor)
	activeCount, err := mapper.CountActive(ctx, credential.WorkspaceUUID, vaultUUID)
	if err != nil {
		return VaultCredential{}, err
	}
	if activeCount >= 20 {
		return VaultCredential{}, ErrLimitExceeded
	}
	credential.VaultUUID = vaultUUID
	params, err := vaultCredentialInsertParams(credential)
	if err != nil {
		return VaultCredential{}, err
	}
	row, err := mapper.Insert(ctx, params)
	if isUniqueViolation(err) {
		return VaultCredential{}, ErrDuplicate
	}
	if err != nil {
		return VaultCredential{}, err
	}
	return row.credential(), nil
}

func (d *DB) GetVaultCredential(ctx context.Context, workspaceUUID, vaultExternalID, credentialExternalID string) (VaultCredential, error) {
	mapper := NewVaultCredentialMapper(d.mapperDB)
	row, err := mapper.FindByExternalID(ctx, workspaceUUID, vaultExternalID, credentialExternalID)
	if err != nil {
		return VaultCredential{}, mapNoRows(err)
	}
	return row.credential(), nil
}

func (d *DB) UpdateVaultCredential(ctx context.Context, workspaceUUID, vaultExternalID, credentialExternalID string, next VaultCredential) (VaultCredential, error) {
	if err := requireCompleteSecretEnvelope(next.SecretEnvelope); err != nil {
		return VaultCredential{}, err
	}
	mapper := NewVaultCredentialMapper(d.mapperDB)
	row, err := mapper.UpdateByExternalID(ctx, vaultCredentialUpdateParams(workspaceUUID, vaultExternalID, credentialExternalID, next))
	if err == nil {
		return row.credential(), nil
	}
	if isUniqueViolation(err) {
		return VaultCredential{}, ErrDuplicate
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return VaultCredential{}, err
	}
	current, getErr := mapper.FindByExternalID(ctx, workspaceUUID, vaultExternalID, credentialExternalID)
	if getErr != nil {
		return VaultCredential{}, mapNoRows(getErr)
	}
	if current.ArchivedAt != nil {
		return VaultCredential{}, ErrNotFound
	}
	if current.Version != next.SecretVersion {
		return VaultCredential{}, ErrVersionConflict
	}
	return VaultCredential{}, ErrNotFound
}

func (d *DB) ClearVaultCredentialSecret(ctx context.Context, expected VaultCredential) error {
	if err := requireCompleteSecretEnvelope(expected.SecretEnvelope); err != nil {
		return err
	}
	return NewVaultCredentialMapper(d.mapperDB).ClearSecretIfMatches(ctx,
		vaultCredentialUpdateParams(expected.WorkspaceUUID, expected.VaultExternalID, expected.ExternalID, expected))
}

func (d *DB) ArchiveVaultCredential(ctx context.Context, workspaceUUID, vaultExternalID, credentialExternalID string) (VaultCredential, bool, error) {
	mapper := NewVaultCredentialMapper(d.mapperDB)
	row, err := mapper.ArchiveByExternalID(ctx, workspaceUUID, vaultExternalID, credentialExternalID)
	if !errors.Is(err, sql.ErrNoRows) {
		return row.credential(), err == nil, err
	}
	current, loadErr := d.GetVaultCredential(ctx, workspaceUUID, vaultExternalID, credentialExternalID)
	return current, false, loadErr
}

func (d *DB) DeleteVaultCredential(ctx context.Context, workspaceUUID, vaultExternalID, credentialExternalID string) error {
	mapper := NewVaultCredentialMapper(d.mapperDB)
	rowsAffected, err := mapper.DeleteByExternalID(ctx, workspaceUUID, vaultExternalID, credentialExternalID)
	if err != nil {
		return err
	}
	if rowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

func (d *DB) ListVaultCredentialsPage(ctx context.Context, params ListVaultCredentialsPageParams) ([]VaultCredential, bool, error) {
	if params.Limit <= 0 {
		params.Limit = 20
	}
	mapper := NewVaultCredentialMapper(d.mapperDB)
	rows, err := mapper.ListPage(ctx, listVaultCredentialsMapperParams{
		WorkspaceUUID:   params.WorkspaceUUID,
		VaultExternalID: params.VaultExternalID,
		Limit:           params.Limit + 1,
		Cursor:          params.Cursor,
		IncludeArchived: params.IncludeArchived,
	})
	if err != nil {
		return nil, false, err
	}
	credentials := vaultCredentialsFromRows(rows)
	return trimAdminPage(credentials, params.Limit), len(credentials) > params.Limit, nil
}

// ListActiveVaultCredentialsForVaultIDs returns active credentials in vaultIDs
// order. Missing or archived vaults contribute nothing.
func (d *DB) ListActiveVaultCredentialsForVaultIDs(ctx context.Context, workspaceUUID string, vaultIDs []string) ([]VaultCredential, error) {
	if len(vaultIDs) == 0 {
		return []VaultCredential{}, nil
	}

	vaultMapper := NewVaultMapper(d.mapperDB)
	vaults, err := vaultMapper.ListActiveByExternalIDs(ctx, workspaceUUID, vaultIDs)
	if err != nil {
		return nil, err
	}
	if len(vaults) == 0 {
		return []VaultCredential{}, nil
	}

	vaultUUIDs := lo.Map(vaults, func(vault vaultReferenceRow, _ int) string {
		return vault.UUID
	})
	credentialMapper := NewVaultCredentialMapper(d.mapperDB)
	credentialRows, err := credentialMapper.ListActiveByVaultUUIDs(ctx, workspaceUUID, vaultUUIDs)
	if err != nil {
		return nil, err
	}
	credentialsByVaultID := lo.GroupByMap(credentialRows, func(row vaultCredentialRow) (string, VaultCredential) {
		return row.VaultExternalID, row.credential()
	})
	return lo.FlatMap(vaultIDs, func(vaultID string, _ int) []VaultCredential {
		return credentialsByVaultID[vaultID]
	}), nil
}

func vaultInsertParams(vault Vault) insertVaultParams {
	return insertVaultParams{
		UUID:                vault.UUID,
		ExternalID:          vault.ExternalID,
		OrganizationUUID:    vault.OrganizationUUID,
		WorkspaceUUID:       vault.WorkspaceUUID,
		CreatedByAPIKeyUUID: nullableString(vault.CreatedByAPIKeyUUID),
		DisplayName:         vault.DisplayName,
		Metadata:            vault.Metadata,
		CreatedAt:           vault.CreatedAt,
	}
}

func vaultCredentialSecretColumns(envelope *secrets.Envelope) (ciphertext, nonce, wrappedDEK []byte, formatVersion *int32, keyProvider *string, keyVersion *int64) {
	if envelope == nil {
		return nil, nil, nil, nil, nil, nil
	}
	version := int32(envelope.FormatVersion)
	provider := envelope.KeyProvider
	keyVer := envelope.KeyVersion
	return bytes.Clone(envelope.Ciphertext),
		bytes.Clone(envelope.Nonce),
		bytes.Clone(envelope.WrappedDEK),
		&version,
		&provider,
		&keyVer
}

// requireCompleteSecretEnvelope rejects active credential writes that would
// persist NULL or partial envelope columns. Archive clears secrets via archive SQL.
func requireCompleteSecretEnvelope(envelope *secrets.Envelope) error {
	if envelope == nil {
		return fmt.Errorf("%w: missing", ErrIncompleteSecretEnvelope)
	}
	if len(envelope.Ciphertext) == 0 || len(envelope.Nonce) == 0 || len(envelope.WrappedDEK) == 0 {
		return fmt.Errorf("%w: ciphertext, nonce, and wrapped_dek are required", ErrIncompleteSecretEnvelope)
	}
	if envelope.FormatVersion < 1 || envelope.FormatVersion > math.MaxInt32 {
		return fmt.Errorf("%w: format_version must fit PostgreSQL integer", ErrIncompleteSecretEnvelope)
	}
	if strings.TrimSpace(envelope.KeyProvider) == "" || envelope.KeyVersion < 1 {
		return fmt.Errorf("%w: key_provider and key_version are required", ErrIncompleteSecretEnvelope)
	}
	return nil
}

func vaultCredentialInsertParams(credential VaultCredential) (insertVaultCredentialParams, error) {
	if err := requireCompleteSecretEnvelope(credential.SecretEnvelope); err != nil {
		return insertVaultCredentialParams{}, err
	}
	ciphertext, nonce, wrappedDEK, formatVersion, keyProvider, keyVersion := vaultCredentialSecretColumns(credential.SecretEnvelope)
	return insertVaultCredentialParams{
		UUID:                credential.UUID,
		ExternalID:          credential.ExternalID,
		OrganizationUUID:    credential.OrganizationUUID,
		WorkspaceUUID:       credential.WorkspaceUUID,
		VaultUUID:           credential.VaultUUID,
		VaultExternalID:     credential.VaultExternalID,
		CreatedByAPIKeyUUID: optionalVaultString(credential.CreatedByAPIKeyUUID),
		DisplayName:         credential.DisplayName,
		Metadata:            credential.Metadata,
		AuthType:            credential.AuthType,
		CredentialKey:       credential.CredentialKey,
		Auth:                credential.Auth,
		Ciphertext:          ciphertext,
		Nonce:               nonce,
		WrappedDEK:          wrappedDEK,
		FormatVersion:       formatVersion,
		KeyProvider:         keyProvider,
		KeyVersion:          keyVersion,
		Version:             credential.SecretVersion,
		CreatedAt:           credential.CreatedAt,
	}, nil
}

func vaultCredentialUpdateParams(
	workspaceUUID, vaultExternalID, credentialExternalID string,
	credential VaultCredential,
) updateVaultCredentialParams {
	ciphertext, nonce, wrappedDEK, formatVersion, keyProvider, keyVersion := vaultCredentialSecretColumns(credential.SecretEnvelope)
	return updateVaultCredentialParams{
		WorkspaceUUID:        workspaceUUID,
		VaultExternalID:      vaultExternalID,
		CredentialExternalID: credentialExternalID,
		DisplayName:          credential.DisplayName,
		Metadata:             credential.Metadata,
		CredentialKey:        credential.CredentialKey,
		Auth:                 credential.Auth,
		Ciphertext:           ciphertext,
		Nonce:                nonce,
		WrappedDEK:           wrappedDEK,
		FormatVersion:        formatVersion,
		KeyProvider:          keyProvider,
		KeyVersion:           keyVersion,
		ExpectedVersion:      credential.SecretVersion,
		UpdatedAt:            credential.UpdatedAt,
	}
}

func optionalVaultString(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

func vaultsFromRows(rows []vaultRow) []Vault {
	vaults := make([]Vault, len(rows))
	for index := range rows {
		vaults[index] = rows[index].vault()
	}
	return vaults
}

func vaultCredentialsFromRows(rows []vaultCredentialRow) []VaultCredential {
	credentials := make([]VaultCredential, len(rows))
	for index := range rows {
		credentials[index] = rows[index].credential()
	}
	return credentials
}

func (r vaultRow) vault() Vault {
	return Vault{
		UUID:                r.UUID,
		ExternalID:          r.ExternalID,
		OrganizationUUID:    r.OrganizationUUID,
		WorkspaceUUID:       r.WorkspaceUUID,
		CreatedByAPIKeyUUID: stringFromNullable(r.CreatedByAPIKeyUUID),
		DisplayName:         r.DisplayName,
		Metadata:            bytes.Clone(r.Metadata),
		CreatedAt:           r.CreatedAt,
		UpdatedAt:           r.UpdatedAt,
		ArchivedAt:          r.ArchivedAt,
		DeletedAt:           r.DeletedAt,
	}
}

func (r vaultCredentialRow) credential() VaultCredential {
	createdByAPIKeyUUID := ""
	if r.CreatedByAPIKeyUUID.Valid {
		createdByAPIKeyUUID = r.CreatedByAPIKeyUUID.String
	}
	credential := VaultCredential{
		UUID:                r.UUID,
		ExternalID:          r.ExternalID,
		OrganizationUUID:    r.OrganizationUUID,
		WorkspaceUUID:       r.WorkspaceUUID,
		VaultUUID:           r.VaultUUID,
		VaultExternalID:     r.VaultExternalID,
		CreatedByAPIKeyUUID: createdByAPIKeyUUID,
		DisplayName:         r.DisplayName,
		Metadata:            bytes.Clone(r.Metadata),
		AuthType:            r.AuthType,
		CredentialKey:       r.CredentialKey,
		Auth:                bytes.Clone(r.Auth),
		SecretVersion:       r.Version,
		CreatedAt:           r.CreatedAt,
		UpdatedAt:           r.UpdatedAt,
		ArchivedAt:          r.ArchivedAt,
		DeletedAt:           r.DeletedAt,
	}
	if len(r.Ciphertext) > 0 {
		credential.SecretEnvelope = &secrets.Envelope{
			Ciphertext:    bytes.Clone(r.Ciphertext),
			Nonce:         bytes.Clone(r.Nonce),
			WrappedDEK:    bytes.Clone(r.WrappedDEK),
			FormatVersion: int(r.FormatVersion.Int32),
			KeyProvider:   r.KeyProvider.String,
			KeyVersion:    r.KeyVersion.Int64,
		}
	}
	return credential
}
