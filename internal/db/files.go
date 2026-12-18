package db

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/superduck-ai/yourbatis"
)

type FileRecord struct {
	UUID                string
	ExternalID          string
	WorkspaceUUID       string
	Filename            string
	MimeType            string
	SizeBytes           int64
	SHA256              string
	S3Bucket            string
	S3Key               string
	Downloadable        bool
	ScopeType           *string
	ScopeID             *string
	CreatedByAPIKeyUUID string
	CreatedAt           time.Time
}

type ListFilesPageParams struct {
	WorkspaceUUID string
	ScopeID       string
	AfterID       string
	BeforeID      string
	Limit         int
}

func (d *DB) WorkspaceStorageBytes(ctx context.Context, workspaceUUID string) (int64, error) {
	return d.GetWorkspaceStorageBytes(ctx, workspaceUUID)
}

func (d *DB) CreateFile(ctx context.Context, f FileRecord) error {
	return d.CreateFileIfWithinLimit(ctx, f, 0)
}

func (d *DB) CreateFileIfWithinLimit(ctx context.Context, f FileRecord, workspaceStorageLimitBytes int64) error {
	if f.SizeBytes < 0 {
		return ErrStorageUsageUnderflow
	}
	if workspaceStorageLimitBytes > 0 && f.SizeBytes > workspaceStorageLimitBytes {
		return ErrStorageLimitExceeded
	}
	return d.storageGate.run(ctx, f.WorkspaceUUID, func() error {
		return createFileIfWithinLimit(ctx, d.mapperDB, f, workspaceStorageLimitBytes)
	})
}

func (d *DB) GetFile(ctx context.Context, workspaceUUID string, fileExternalID string) (FileRecord, error) {
	mapper := NewFileMapper(d.mapperDB)
	row, err := mapper.GetFile(ctx, workspaceUUID, fileExternalID)
	return fileRecordFromMapperRow(row, err)
}

func (d *DB) GetSessionAttachmentFileByPath(ctx context.Context, workspaceUUID, sessionUUID, entryPath string) (FileRecord, error) {
	mapper := NewFileMapper(d.mapperDB)
	row, err := mapper.GetSessionAttachmentFileByPath(ctx, workspaceUUID, sessionUUID, entryPath)
	return fileRecordFromMapperRow(row, err)
}

func (d *DB) GetSessionAttachmentFile(ctx context.Context, workspaceUUID, sessionUUID, fileExternalID string) (FileRecord, error) {
	mapper := NewFileMapper(d.mapperDB)
	row, err := mapper.GetSessionAttachmentFile(ctx, workspaceUUID, sessionUUID, fileExternalID)
	return fileRecordFromMapperRow(row, err)
}

func (d *DB) GetFileByUUID(ctx context.Context, workspaceUUID string, fileUUID string) (FileRecord, error) {
	mapper := NewFileMapper(d.mapperDB)
	row, err := mapper.GetFileByUUID(ctx, workspaceUUID, fileUUID)
	return fileRecordFromMapperRow(row, err)
}

func (d *DB) GetFileByUUIDInOrganization(ctx context.Context, organizationUUID string, fileUUID string) (FileRecord, error) {
	mapper := NewFileMapper(d.mapperDB)
	row, err := mapper.GetFileByUUIDInOrganization(
		ctx,
		organizationUUID,
		fileUUID,
	)
	return fileRecordFromMapperRow(row, err)
}

func (d *DB) ListFiles(ctx context.Context, workspaceUUID string, scopeID string) ([]FileRecord, error) {
	params := newFileMapperListParams(workspaceUUID, scopeID)
	mapper := NewFileMapper(d.mapperDB)
	var (
		rows []fileRecordRow
		err  error
	)
	if params.SessionScope {
		rows, err = mapper.ListSessionFiles(ctx, params)
	} else {
		rows, err = mapper.ListFiles(ctx, params)
	}
	return fileRecordsFromMapperRows(rows, err)
}

func (d *DB) ListFilesPage(ctx context.Context, params ListFilesPageParams) ([]FileRecord, bool, error) {
	return listFilesPage(ctx, d.mapperDB, params)
}

func (d *DB) ListFilesByIDs(ctx context.Context, workspaceUUID string, scopeID string, externalIDs []string) ([]FileRecord, error) {
	if len(externalIDs) == 0 {
		return []FileRecord{}, nil
	}
	params := newFileMapperListParams(workspaceUUID, scopeID)
	params.ExternalIDs = externalIDs
	mapper := NewFileMapper(d.mapperDB)
	var (
		rows []fileRecordRow
		err  error
	)
	if params.SessionScope {
		rows, err = mapper.ListSessionFilesByExternalIDs(ctx, params)
	} else {
		rows, err = mapper.ListFilesByExternalIDs(ctx, params)
	}
	return fileRecordsFromMapperRows(rows, err)
}

func (d *DB) SoftDeleteFile(ctx context.Context, workspaceUUID string, fileExternalID string) (FileRecord, error) {
	var deleted FileRecord
	err := d.storageGate.run(ctx, workspaceUUID, func() error {
		var deleteErr error
		deleted, deleteErr = softDeleteFile(ctx, d.mapperDB, workspaceUUID, fileExternalID)
		return deleteErr
	})
	if err != nil {
		return FileRecord{}, err
	}
	return deleted, nil
}

func createFileIfWithinLimit(
	ctx context.Context,
	database *yourbatis.DB,
	file FileRecord,
	workspaceStorageLimitBytes int64,
) error {
	mapper := NewFileMapper(database)
	affected, err := mapper.InsertFileWithStorageLimit(ctx, fileMapperRecordParameters(file), workspaceStorageLimitBytes)
	if err != nil {
		return err
	}
	if affected == 0 {
		return ErrStorageLimitExceeded
	}
	return nil
}

func listFilesPage(
	ctx context.Context,
	database yourbatis.Executor,
	params ListFilesPageParams,
) ([]FileRecord, bool, error) {
	params = normalizeListFilesPageParams(params)
	mapper := NewFileMapper(database)
	mapperParams := newFileMapperListParams(params.WorkspaceUUID, params.ScopeID)
	mapperParams.CursorExternalID = params.AfterID
	if mapperParams.CursorExternalID == "" {
		mapperParams.CursorExternalID = params.BeforeID
	}
	cursor, found, err := getFilePageCursor(ctx, mapper, mapperParams)
	if err != nil || !found {
		return nil, false, err
	}
	mapperParams.HasCursor = mapperParams.CursorExternalID != ""
	mapperParams.CursorUUID = cursor.UUID
	mapperParams.CursorCreatedAt = cursor.CreatedAt
	mapperParams.Limit = params.Limit + 1
	mapperParams.Before = params.BeforeID != ""

	var rows []fileRecordRow
	if mapperParams.SessionScope {
		rows, err = mapper.ListSessionFilesPage(ctx, mapperParams)
	} else {
		rows, err = mapper.ListFilesPage(ctx, mapperParams)
	}
	files, err := fileRecordsFromMapperRows(rows, err)
	if err != nil {
		return nil, false, err
	}
	hasMore := len(files) > params.Limit
	if hasMore {
		files = files[:params.Limit]
	}
	if params.BeforeID != "" {
		slices.Reverse(files)
	}
	return files, hasMore, nil
}

func normalizeListFilesPageParams(params ListFilesPageParams) ListFilesPageParams {
	if params.Limit <= 0 {
		params.Limit = 20
	}
	if params.AfterID != "" {
		params.BeforeID = ""
	}
	return params
}

func getFilePageCursor(
	ctx context.Context,
	mapper FileMapper,
	params fileMapperListParams,
) (filePageCursorRow, bool, error) {
	if params.CursorExternalID == "" {
		return filePageCursorRow{}, true, nil
	}
	if params.SessionScope {
		return mapper.FindSessionPageCursor(ctx, params)
	}
	return mapper.FindPageCursor(ctx, params)
}

func isSessionFilesScope(scopeID string) bool {
	return strings.HasPrefix(scopeID, "sesn_")
}

func softDeleteFile(
	ctx context.Context,
	database *yourbatis.DB,
	workspaceUUID string,
	fileExternalID string,
) (FileRecord, error) {
	var deleted FileRecord
	err := database.Transaction(ctx, func(executor yourbatis.Executor) error {
		mapper := NewFileMapper(executor)
		fileRow, err := mapper.GetFileForDelete(ctx, workspaceUUID, fileExternalID)
		file, err := fileRecordFromMapperRow(fileRow, err)
		if err != nil {
			return err
		}
		affected, err := mapper.SoftDeleteFile(ctx, workspaceUUID, file.UUID)
		if err != nil {
			return err
		}
		if affected == 0 {
			return ErrFileInUse
		}
		if file.SizeBytes > 0 {
			if err := applyWorkspaceStorageDeltaTx(ctx, executor, workspaceUUID, -file.SizeBytes, 0, 0); err != nil {
				return err
			}
		}
		deleted = file
		return nil
	})
	if err != nil {
		return FileRecord{}, err
	}
	return deleted, nil
}
