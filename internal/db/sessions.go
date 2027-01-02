package db

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"uuid"

	"github.com/superduck-ai/open-managed-agents/internal/ids"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
	"github.com/superduck-ai/yourbatis"
)

type Session struct {
	UUID                string
	ExternalID          string
	OrganizationUUID    string
	WorkspaceUUID       string
	CreatedByAPIKeyUUID string
	// RuntimeUserUUID is server-owned execution identity, not resource ownership.
	RuntimeUserUUID       string
	EnvironmentUUID       string
	EnvironmentExternalID string
	AgentUUID             string
	AgentExternalID       string
	AgentVersion          int
	AgentSnapshot         json.RawMessage
	DeploymentUUID        *string
	DeploymentID          *string
	Title                 *string
	Metadata              json.RawMessage
	VaultIDs              []string
	Status                string
	Budget                json.RawMessage
	BudgetReachedAt       *time.Time
	BudgetRemovedAt       *time.Time
	Usage                 json.RawMessage
	Stats                 json.RawMessage
	OutcomeEvaluations    json.RawMessage
	CreatedAt             time.Time
	UpdatedAt             time.Time
	ArchivedAt            *time.Time
	DeletedAt             *time.Time
	HasPublicResources    bool
}

type SessionThread struct {
	UUID                   string
	ExternalID             string
	OrganizationUUID       string
	WorkspaceUUID          string
	SessionUUID            string
	SessionExternalID      string
	ParentThreadUUID       *string
	ParentThreadExternalID *string
	AgentSnapshot          json.RawMessage
	Status                 string
	StatsInitialized       bool
	UsageInitialized       bool
	Usage                  json.RawMessage
	Stats                  json.RawMessage
	CreatedAt              time.Time
	UpdatedAt              time.Time
	ArchivedAt             *time.Time
	DeletedAt              *time.Time
}

const (
	// SessionResourceTypeFile identifies a Files API object attached to a
	// Session. It is distinct from FilestoreEntryKindFile, which classifies
	// filesystem nodes.
	SessionResourceTypeFile = sessioncontract.FileResourceType
	// SessionResourceTypeMemoryStore identifies a Memory Store attached to a
	// Session. Snapshot fields live in payload, not Filestore path columns.
	SessionResourceTypeMemoryStore = sessioncontract.MemoryStoreResourceType
	// MaxSessionFileResources is the write-time limit for active File resources
	// attached to one Session.
	MaxSessionFileResources       = sessioncontract.MaxFileResources
	MaxSessionMemoryStores        = sessioncontract.MaxMemoryStores
	MaxSessionOutputFileResources = sessioncontract.MaxFileResources
)

type SessionResource struct {
	UUID              string
	ExternalID        string
	OrganizationUUID  string
	WorkspaceUUID     string
	SessionUUID       string
	SessionExternalID string
	ResourceType      string
	SecretPayload     json.RawMessage
	File              *SessionResourceFileReference
	GitHubRepository  *SessionResourceGitHubRepository
	MemoryStore       *SessionResourceMemoryStore
	CreatedAt         time.Time
	UpdatedAt         time.Time
	DeletedAt         *time.Time
}

type SessionResourceFileReference struct {
	FileID        string
	NamespacePath string
	MountPath     string
	Ownership     SessionResourceFileOwnership
}

type SessionResourceGitHubRepository struct {
	URL       string
	MountPath string
	Checkout  *SessionResourceGitHubCheckout
}

type SessionResourceGitHubCheckout struct {
	Type string `json:"type"`
	Name string `json:"name,omitempty"`
	SHA  string `json:"sha,omitempty"`
}

type SessionResourceMemoryStore struct {
	UUID         string
	ExternalID   string
	Access       *string
	Description  *string
	Instructions *string
	MountPath    *string
	Name         *string
}

type SessionEvent struct {
	threadStatusMirror bool
	StatusThreadID     string
	UsageIncrement     *SessionUsageIncrement
	PayloadBlobUUID    *string
	ToolUseID          *string
	TraceParent        *string
	TraceState         *string
	UUID               string
	ExternalID         string
	OrganizationUUID   string
	WorkspaceUUID      string
	SessionUUID        string
	SessionExternalID  string
	ThreadUUID         *string
	ThreadExternalID   *string
	EventType          string
	Payload            json.RawMessage
	ProcessedAt        time.Time
	ClaimExhausted     bool
	TurnCanceled       bool
	CreatedAt          time.Time
	DeletedAt          *time.Time
}

// SessionUsageIncrement contains measured counters; nil means unavailable.
type SessionUsageIncrement struct {
	CacheCreation5mInputTokens *int64
	CacheCreation1hInputTokens *int64
	InputTokens                *int64
	OutputTokens               *int64
	CacheReadInputTokens       *int64
}

const (
	SessionSortByCreatedAt = "created_at"
	SessionSortByUpdatedAt = "updated_at"
)

type SessionPageCursor struct {
	CreatedAt time.Time
	UpdatedAt time.Time
	UUID      string
}

type SessionEventPageCursor struct {
	ExternalID string
}

type SessionThreadPageCursor struct {
	CreatedAt time.Time
	UUID      string
}

type ListSessionsPageParams struct {
	WorkspaceUUID   string
	Limit           int
	Cursor          *SessionPageCursor
	Order           string
	SortBy          string
	IncludeArchived bool
	AgentExternalID string
	AgentVersion    *int
	DeploymentID    string
	MemoryStoreID   string
	Statuses        []string
	CreatedAtGT     *time.Time
	CreatedAtGTE    *time.Time
	CreatedAtLT     *time.Time
	CreatedAtLTE    *time.Time
}

type ListSessionEventsPageParams struct {
	WorkspaceUUID     string
	SessionExternalID string
	ThreadExternalID  string
	PrimaryOnly       bool
	Limit             int
	Cursor            *SessionEventPageCursor
	Order             string
	Types             []string
	CreatedAtGT       *time.Time
	CreatedAtGTE      *time.Time
	CreatedAtLT       *time.Time
	CreatedAtLTE      *time.Time
}

type ListSessionThreadsPageParams struct {
	WorkspaceUUID     string
	SessionExternalID string
	Limit             int
	Cursor            *SessionThreadPageCursor
	Statuses          []string
}

type CreateSessionInput struct {
	IdentityBinding *InsertSessionIdentityParams
	Session         Session
	Thread          SessionThread
	Resources       []CreateSessionResourceInput
	Work            EnvironmentWork
}

// CreateSessionResourceInput contains the normalized resource row and its
// optional Filestore binding. CreateSessionResource applies all write-time
// invariants while holding the owning Session row lock.
type CreateSessionResourceInput struct {
	Resource  SessionResource
	FileMount *SessionFileMount
}

// SessionFileMount is the already-normalized database binding for one file
type SessionFileMount struct {
	ResourceExternalID string
	FileExternalID     string
	MountPath          string
	Path               string
}

// SessionFileResourceLimitError reports that an atomic resource mutation would
// exceed the maximum number of active File resources for one Session.
type SessionFileResourceLimitError struct {
	Limit int
}

func (e *SessionFileResourceLimitError) Error() string {
	return fmt.Sprintf("at most %d managed-agent file resources are allowed", e.Limit)
}

// SessionMemoryStoreLimitError reports that an atomic resource mutation would
// exceed the maximum number of active Memory Store resources for one Session.
type SessionMemoryStoreLimitError struct {
	Limit int
}

func (e *SessionMemoryStoreLimitError) Error() string {
	return fmt.Sprintf("at most %d memory stores are allowed", e.Limit)
}

// SessionMemoryStoreDuplicateError reports that a Session already has an
// active resource for the same memory_store_id.
type SessionMemoryStoreDuplicateError struct{}

func (e *SessionMemoryStoreDuplicateError) Error() string {
	return "memory_store_id must be unique"
}

// SessionFileMountConflictError reports a conflict between two active
// Session-managed File resource paths. Conflicts with ordinary Filestore
// entries continue to use ErrFilestorePathExists.
type SessionFileMountConflictError struct {
	Path            string
	ConflictingPath string
}

func (e *SessionFileMountConflictError) Error() string {
	return fmt.Sprintf(
		"file resource mount path %q conflicts with active resource path %q",
		e.Path,
		e.ConflictingPath,
	)
}

func (d *DB) CreateSession(ctx context.Context, input CreateSessionInput) (Session, SessionThread, []SessionResource, EnvironmentWork, error) {
	session, thread, resources, work, _, err := d.CreateSessionWithEvents(ctx, input, nil, nil)
	return session, thread, resources, work, err
}

func (d *DB) CreateSessionWithEvents(ctx context.Context, input CreateSessionInput, events []SessionEvent, enqueueTitle SessionTitleEnqueuer) (Session, SessionThread, []SessionResource, EnvironmentWork, []SessionEvent, error) {
	var session Session
	var thread SessionThread
	var resources []SessionResource
	var work EnvironmentWork
	var created []SessionEvent
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		var txErr error
		session, thread, resources, work, txErr = insertSessionTx(ctx, executor, input)
		if txErr != nil || len(events) == 0 {
			return txErr
		}
		batch, txErr := insertSessionHistoryTx(ctx, executor, session, events, false, d.RuntimeUSDPerHour())
		if txErr != nil {
			return txErr
		}
		created = batch.Events
		row, found, txErr := NewSessionMapper(executor).FindByExternalID(ctx, session.WorkspaceUUID, session.ExternalID)
		if txErr == nil && !found {
			return ErrNotFound
		}
		if txErr != nil {
			return txErr
		}
		session = row.session()
		threadRow, txErr := NewSessionThreadMapper(executor).FindPrimary(ctx, session.WorkspaceUUID, session.ExternalID)
		if txErr != nil {
			return txErr
		}
		thread = threadRow.thread()
		return enqueueFirstSessionTitle(ctx, executor, session, created, enqueueTitle)
	})
	return session, thread, resources, work, created, err
}

func (d *DB) GetSession(ctx context.Context, workspaceUUID string, externalID string) (Session, bool, error) {
	mapper := NewSessionMapper(d.mapperDB)
	row, found, err := mapper.FindByExternalID(ctx, workspaceUUID, externalID)
	if err != nil || !found {
		return Session{}, found, err
	}
	return row.session(), true, nil
}

func (d *DB) GetSessionCore(ctx context.Context, workspaceUUID string, externalID string) (Session, bool, error) {
	mapper := NewSessionMapper(d.mapperDB)
	row, found, err := mapper.FindByExternalIDWithoutActivity(ctx, workspaceUUID, externalID)
	if err != nil || !found {
		return Session{}, found, err
	}
	return row.session(), true, nil
}

func (d *DB) GetSessionByUUID(ctx context.Context, workspaceUUID string, sessionUUID string) (Session, bool, error) {
	mapper := NewSessionMapper(d.mapperDB)
	row, found, err := mapper.FindByUUID(ctx, workspaceUUID, sessionUUID)
	if err != nil || !found {
		return Session{}, found, err
	}
	return row.session(), true, nil
}

func (d *DB) UpdateSession(ctx context.Context, next Session, event SessionEvent, replacementLimit int64) (Session, SessionEvent, error) {
	var updated Session
	var stored SessionEvent
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		row, err := NewSessionMapper(executor).UpdateByExternalID(ctx, sessionUpdateParams{
			WorkspaceUUID: next.WorkspaceUUID, ExternalID: next.ExternalID,
			AgentSnapshot: agentJSONArg(next.AgentSnapshot), Title: next.Title, Metadata: agentJSONArg(next.Metadata),
			Budget: agentJSONArg(next.Budget), BudgetReachedAt: next.BudgetReachedAt, BudgetRemovedAt: next.BudgetRemovedAt,
			PreviousUpdatedAt: next.UpdatedAt, PreviousStatus: next.Status,
		})
		if errors.Is(err, sql.ErrNoRows) {
			return ErrSessionUpdateConflict
		}
		if err != nil {
			return err
		}
		updated = row.session()
		if err := checkSessionBudget(ctx, executor, updated, replacementLimit); err != nil {
			return err
		}
		primary, err := NewSessionThreadMapper(executor).FindPrimary(ctx, updated.WorkspaceUUID, updated.ExternalID)
		if err != nil {
			return err
		}
		write, err := insertSessionEventTx(ctx, executor, &updated, primary.thread(), event, d.RuntimeUSDPerHour())
		stored = write.Event
		return err
	})
	return updated, stored, err
}

func (d *DB) SetSessionUsage(ctx context.Context, workspaceUUID, externalID string, usage json.RawMessage) error {
	_, err := NewSessionMapper(d.mapperDB).SetUsage(ctx, workspaceUUID, externalID, agentJSONArg(usage))
	return err
}

func (d *DB) PatchSessionMetadata(ctx context.Context, workspaceUUID string, externalID string, patch json.RawMessage) (Session, error) {
	mapper := NewSessionMapper(d.mapperDB)
	row, err := mapper.PatchMetadata(ctx, workspaceUUID, externalID, agentJSONArg(patch))
	return row.session(), mapNoRows(err)
}

func (d *DB) SetSessionOutcomeEvaluations(ctx context.Context, workspaceUUID string, externalID string, evaluations json.RawMessage) (Session, error) {
	mapper := NewSessionMapper(d.mapperDB)
	row, err := mapper.SetOutcomeEvaluations(ctx, workspaceUUID, externalID, agentJSONArg(evaluations))
	return row.session(), mapNoRows(err)
}

func (d *DB) SetSessionStatus(ctx context.Context, workspaceUUID string, externalID, status string) (SessionRemoval, error) {
	var removal SessionRemoval
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		mapper := NewSessionMapper(executor)
		session, err := lockSessionForEvents(ctx, mapper, workspaceUUID, externalID)
		if err != nil {
			return err
		}
		if session.Status == "terminated" && status != "terminated" {
			return ErrInvalidState
		}
		rows, err := mapper.SetStatus(ctx, workspaceUUID, externalID, status)
		if err != nil {
			return err
		}
		removal.Session = session
		if rows > 0 {
			removal.Session.Status = status
		}
		if status == "terminated" && session.Status != "terminated" {
			return d.retireSessionWorkersTx(ctx, executor, &removal)
		}
		return nil
	})
	if err != nil {
		return SessionRemoval{}, err
	}
	return removal, nil
}

func (d *DB) SetSessionThreadStatus(ctx context.Context, workspaceUUID string, sessionExternalID, threadExternalID, status string) error {
	mapper := NewSessionThreadMapper(d.mapperDB)
	rowsAffected, err := mapper.SetStatus(ctx, workspaceUUID, sessionExternalID, threadExternalID, status)
	if err != nil {
		return err
	}
	if rowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

func (d *DB) CreateSessionThreadIfAbsent(ctx context.Context, thread SessionThread) (SessionThread, error) {
	mapper := NewSessionThreadMapper(d.mapperDB)
	row, found, err := mapper.InsertIfAbsent(ctx, sessionThreadWriteParameters(thread))
	if err != nil {
		return SessionThread{}, err
	}
	if found {
		return row.thread(), nil
	}
	return d.GetSessionThread(ctx, thread.WorkspaceUUID, thread.SessionExternalID, thread.ExternalID)
}

func (d *DB) ArchiveSession(ctx context.Context, workspaceUUID string, externalID string) (SessionRemoval, bool, error) {
	var removal SessionRemoval
	var changed bool
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		var err error
		if removal, err = prepareSessionRemovalTx(ctx, executor, workspaceUUID, externalID, true, d.RuntimeUSDPerHour()); err != nil {
			return err
		}
		row, err := NewSessionMapper(executor).Archive(ctx, workspaceUUID, externalID)
		if errors.Is(err, sql.ErrNoRows) {
			current, found, loadErr := NewSessionMapper(executor).FindByExternalID(ctx, workspaceUUID, externalID)
			if loadErr != nil {
				return loadErr
			}
			if !found || current.ArchivedAt == nil {
				return ErrNotFound
			}
			removal.Session = current.session()
		} else {
			if err != nil {
				return mapNoRows(err)
			}
			removal.Session = row.session()
			changed = true
		}
		return d.retireSessionWorkersTx(ctx, executor, &removal)
	})
	return removal, changed && err == nil, err
}

func (d *DB) DeleteSession(ctx context.Context, workspaceUUID string, externalID string) (SessionRemoval, error) {
	var removal SessionRemoval
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		var err error
		if removal, err = prepareSessionRemovalTx(ctx, executor, workspaceUUID, externalID, false, d.RuntimeUSDPerHour()); err != nil {
			return err
		}
		sessionMapper := NewSessionMapper(executor)
		threadMapper := NewSessionThreadMapper(executor)
		resourceMapper := NewSessionResourceMapper(executor)
		eventMapper := NewSessionEventMapper(executor)
		workMapper := NewEnvironmentWorkMapper(executor)

		row, txErr := sessionMapper.SoftDelete(ctx, workspaceUUID, externalID)
		if txErr != nil {
			return mapNoRows(txErr)
		}
		session := row.session()
		removal.Session = session
		if txErr = retireSessionFilesystemTx(ctx, executor, session); txErr != nil {
			return txErr
		}
		if _, txErr = threadMapper.SoftDeleteBySession(ctx, workspaceUUID, externalID); txErr != nil {
			return txErr
		}
		if _, txErr = resourceMapper.SoftDeleteBySession(ctx, workspaceUUID, externalID); txErr != nil {
			return txErr
		}
		if _, txErr = eventMapper.SoftDeleteBySession(ctx, workspaceUUID, externalID); txErr != nil {
			return txErr
		}
		if txErr = d.retireSessionWorkersTx(ctx, executor, &removal); txErr != nil {
			return txErr
		}
		if _, txErr = workMapper.StopForDeletedSession(ctx, workspaceUUID, session.EnvironmentExternalID, session.UUID); txErr != nil {
			return txErr
		}
		return nil
	})
	return removal, err
}

func (d *DB) ListSessionsPage(ctx context.Context, params ListSessionsPageParams) ([]Session, bool, error) {
	if params.Limit <= 0 {
		params.Limit = 20
	}
	mapper := NewSessionMapper(d.mapperDB)
	rows, err := mapper.ListPage(ctx, sessionPageParameters(params))
	if err != nil {
		return nil, false, err
	}
	sessions := sessionsFromRows(rows)
	hasMore := len(sessions) > params.Limit
	if hasMore {
		sessions = sessions[:params.Limit]
	}
	return sessions, hasMore, nil
}

type SessionTrajectorySummary struct {
	ExternalID      string
	AgentExternalID string
	AgentVersion    int
	Title           *string
	Status          string
	SubagentCount   int
}

func (d *DB) ListSessionTrajectorySummaries(ctx context.Context, workspaceUUID string, externalIDs []string) ([]SessionTrajectorySummary, error) {
	if len(externalIDs) == 0 {
		return nil, nil
	}
	rows, err := NewSessionMapper(d.mapperDB).ListTrajectorySummaries(ctx, workspaceUUID, externalIDs)
	if err != nil {
		return nil, err
	}
	summaries := make([]SessionTrajectorySummary, 0, len(rows))
	for _, row := range rows {
		summaries = append(summaries, SessionTrajectorySummary(row))
	}
	return summaries, nil
}

func (d *DB) ListSubagentThreadNames(ctx context.Context, workspaceUUID string, threadExternalIDs []string) (map[string]string, error) {
	names := make(map[string]string, len(threadExternalIDs))
	if len(threadExternalIDs) == 0 {
		return names, nil
	}
	rows, err := NewSessionThreadMapper(d.mapperDB).ListSubagentNames(ctx, workspaceUUID, threadExternalIDs)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		names[row.ExternalID] = row.Name
	}
	return names, nil
}

func (d *DB) GetPrimarySessionThreadExternalID(ctx context.Context, workspaceUUID, sessionExternalID string) (string, bool, error) {
	return NewSessionThreadMapper(d.mapperDB).FindPrimaryExternalID(ctx, workspaceUUID, sessionExternalID)
}

func (d *DB) GetPrimarySessionThread(ctx context.Context, workspaceUUID string, sessionExternalID string) (SessionThread, bool, error) {
	mapper := NewSessionThreadMapper(d.mapperDB)
	row, err := mapper.FindPrimary(ctx, workspaceUUID, sessionExternalID)
	if errors.Is(err, sql.ErrNoRows) {
		return SessionThread{}, false, nil
	}
	if err != nil {
		return SessionThread{}, false, err
	}
	return row.thread(), true, nil
}

func (d *DB) GetSessionThread(ctx context.Context, workspaceUUID string, sessionExternalID, threadExternalID string) (SessionThread, error) {
	mapper := NewSessionThreadMapper(d.mapperDB)
	row, err := mapper.FindByExternalID(ctx, workspaceUUID, sessionExternalID, threadExternalID)
	return row.thread(), mapNoRows(err)
}

func (d *DB) ListSessionThreadsPage(ctx context.Context, params ListSessionThreadsPageParams) ([]SessionThread, bool, error) {
	if params.Limit <= 0 {
		params.Limit = 20
	}
	mapper := NewSessionThreadMapper(d.mapperDB)
	rows, err := mapper.ListPage(ctx, sessionThreadPageMapperParams{
		WorkspaceUUID:     params.WorkspaceUUID,
		SessionExternalID: params.SessionExternalID,
		Statuses:          params.Statuses,
		FetchLimit:        params.Limit + 1,
		Cursor:            params.Cursor,
	})
	if err != nil {
		return nil, false, err
	}
	threads := sessionThreadsFromRows(rows)
	hasMore := len(threads) > params.Limit
	if hasMore {
		threads = threads[:params.Limit]
	}
	return threads, hasMore, nil
}

func (d *DB) ListSessionThreads(ctx context.Context, workspaceUUID string, sessionExternalID string) ([]SessionThread, error) {
	mapper := NewSessionThreadMapper(d.mapperDB)
	rows, err := mapper.List(ctx, workspaceUUID, sessionExternalID)
	return sessionThreadsFromRows(rows), err
}

func (d *DB) ArchiveSessionThread(ctx context.Context, workspaceUUID string, sessionExternalID, threadExternalID string) (SessionThread, SessionRemoval, bool, error) {
	var archived SessionThread
	var removal SessionRemoval
	var changed bool
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		session, err := lockSessionForEvents(ctx, NewSessionMapper(executor), workspaceUUID, sessionExternalID)
		if err != nil {
			return err
		}
		removal.Session = session
		mapper := NewSessionThreadMapper(executor)
		row, err := mapper.FindByExternalID(ctx, workspaceUUID, sessionExternalID, threadExternalID)
		if err != nil {
			return mapNoRows(err)
		}
		thread := row.thread()
		if thread.ArchivedAt != nil {
			archived = thread
			return nil
		}
		if thread.Status == "running" || thread.Status == "rescheduling" {
			return ErrInvalidState
		}
		if thread.Status != "terminated" {
			eventID, err := ids.New("sevt_")
			if err != nil {
				return err
			}
			now := time.Now().UTC().Truncate(time.Microsecond)
			result, err := insertSessionEventsTx(ctx, executor, session, []SessionEvent{{
				UUID: uuid.NewV4().String(), ExternalID: eventID, EventType: "session.thread_status_terminated",
				ThreadExternalID: &threadExternalID, StatusThreadID: threadExternalID, CreatedAt: now, ProcessedAt: now,
			}}, d.RuntimeUSDPerHour())
			if err != nil {
				return err
			}
			removal.StatusEvents, err = appendArchivedThreadPrimaryEventsTx(ctx, executor, session, result.Events)
			if err != nil {
				return err
			}
			if result.SessionTerminated {
				removal.Session.Status = "terminated"
				if err := d.retireSessionWorkersTx(ctx, executor, &removal); err != nil {
					return err
				}
			}
		}
		row, err = mapper.Archive(ctx, workspaceUUID, sessionExternalID, threadExternalID)
		archived = row.thread()
		changed = err == nil
		return mapNoRows(err)
	})
	return archived, removal, changed && err == nil, err
}

func (d *DB) CreateSessionResource(
	ctx context.Context,
	input CreateSessionResourceInput,
) (SessionResource, error) {
	resource := sessionResourceWithFileMount(input.Resource, input.FileMount)
	var created SessionResource
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		sessionMapper := NewSessionMapper(executor)
		row, txErr := sessionMapper.LockForResourceMutation(ctx, resource.WorkspaceUUID, resource.SessionExternalID)
		if txErr != nil {
			return mapNoRows(txErr)
		}
		session := row.session()
		if session.ArchivedAt != nil {
			return ErrInvalidState
		}
		if session.OrganizationUUID != resource.OrganizationUUID {
			return ErrPreconditionFailed
		}
		if resource.ResourceType == SessionResourceTypeFile {
			if txErr = enforceSessionFileResourceCapacityTx(ctx, executor, resource.WorkspaceUUID, resource.SessionExternalID, 1); txErr != nil {
				return txErr
			}
		}
		created, txErr = insertSessionResourceWithLockedSessionTx(ctx, executor, resource)
		if txErr != nil {
			return txErr
		}
		if created.ResourceType != SessionResourceTypeFile {
			if input.FileMount != nil {
				return ErrPreconditionFailed
			}
			return nil
		}
		filesystem, txErr := lockSessionFilestoreMutationTx(ctx, executor, session)
		if txErr != nil {
			return txErr
		}
		created, txErr = bindSessionFileResourceWithLockedFilesystemTx(ctx, executor, session, filesystem, created, input.FileMount)
		return txErr
	})
	return created, err
}

func (d *DB) GetSessionResource(ctx context.Context, workspaceUUID string, sessionExternalID, resourceExternalID string) (SessionResource, error) {
	mapper := NewSessionResourceMapper(d.mapperDB)
	row, err := mapper.FindByExternalID(ctx, workspaceUUID, sessionExternalID, resourceExternalID)
	return row.resource(), mapNoRows(err)
}

func (d *DB) ListSessionResources(ctx context.Context, workspaceUUID string, sessionExternalID string) ([]SessionResource, error) {
	mapper := NewSessionResourceMapper(d.mapperDB)
	rows, err := mapper.List(ctx, workspaceUUID, sessionExternalID, MaxSessionOutputFileResources)
	return sessionResourcesFromRows(rows), err
}

func (d *DB) ListSessionResourcesBySessionUUIDs(ctx context.Context, workspaceUUID string, sessionUUIDs []string) (map[string][]SessionResource, error) {
	if len(sessionUUIDs) == 0 {
		return map[string][]SessionResource{}, nil
	}
	mapper := NewSessionResourceMapper(d.mapperDB)
	rows, err := mapper.ListBySessionUUIDs(ctx, workspaceUUID, sessionUUIDs, MaxSessionOutputFileResources)
	if err != nil {
		return nil, err
	}
	grouped := make(map[string][]SessionResource, len(sessionUUIDs))
	for _, row := range rows {
		grouped[row.SessionUUID] = append(grouped[row.SessionUUID], row.resource())
	}
	return grouped, nil
}

func (d *DB) UpdateSessionGitHubRepositorySecret(ctx context.Context, workspaceUUID string, sessionExternalID, resourceExternalID string, secretPayload json.RawMessage) (SessionResource, error) {
	mapper := NewSessionResourceMapper(d.mapperDB)
	row, err := mapper.UpdateGitHubRepositorySecret(ctx, sessionResourceUpdateParams{
		WorkspaceUUID:      workspaceUUID,
		SessionExternalID:  sessionExternalID,
		ResourceExternalID: resourceExternalID,
		SecretPayload:      agentJSONArg(secretPayload),
	})
	return row.resource(), mapNoRows(err)
}

func (d *DB) DeleteSessionResource(ctx context.Context, workspaceUUID string, sessionExternalID, resourceExternalID string) error {
	return d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		sessionMapper := NewSessionMapper(executor)
		row, err := sessionMapper.LockForResourceMutation(ctx, workspaceUUID, sessionExternalID)
		if err != nil {
			return mapNoRows(err)
		}
		session := row.session()
		if session.ArchivedAt != nil {
			return ErrInvalidState
		}
		resource, err := getSessionResourceForMutation(ctx, executor, workspaceUUID, sessionExternalID, resourceExternalID)
		if err != nil {
			return err
		}
		if err = unbindSessionFileResourceTx(ctx, executor, session, resource); err != nil {
			return err
		}
		return softDeleteSessionResource(ctx, executor, workspaceUUID, sessionExternalID, resourceExternalID)
	})
}

func (d *DB) AppendSessionEvents(
	ctx context.Context,
	workspaceUUID string,
	sessionExternalID string,
	events []SessionEvent,
	outcomeEvaluations json.RawMessage,
) (SessionEventChanges, error) {
	return d.appendSessionEvents(ctx, workspaceUUID, sessionExternalID, events, outcomeEvaluations, nil, nil, nil, nil)
}

func (d *DB) AppendSessionInputRequest(ctx context.Context, workspaceUUID, sessionID string, events []SessionEvent, outcomeEvaluations json.RawMessage, request SessionInputRequest) (SessionEventChanges, error) {
	return d.appendSessionEvents(ctx, workspaceUUID, sessionID, events, outcomeEvaluations, nil, &request, nil, nil)
}

func (d *DB) AppendSessionUserEvents(ctx context.Context, workspaceUUID, sessionID string, events []SessionEvent, outcomes json.RawMessage, request *SessionInputRequest, oauthTurn *ChannelOAuthTurnGuard, enqueueTitle SessionTitleEnqueuer) (SessionEventChanges, error) {
	return d.appendSessionEvents(ctx, workspaceUUID, sessionID, events, outcomes, nil, request, oauthTurn, enqueueTitle)
}

type SessionBudgetTransition struct {
	Budget    json.RawMessage
	ReachedAt time.Time
}

func (d *DB) AppendSessionBudgetReachedEvents(ctx context.Context, workspaceUUID, sessionID string, events []SessionEvent, transition SessionBudgetTransition) (SessionEventChanges, error) {
	return d.appendSessionEvents(ctx, workspaceUUID, sessionID, events, nil, &transition, nil, nil, nil)
}

func (d *DB) appendSessionEvents(ctx context.Context, workspaceUUID, sessionExternalID string, events []SessionEvent, outcomeEvaluations json.RawMessage, transition *SessionBudgetTransition, request *SessionInputRequest, oauthTurn *ChannelOAuthTurnGuard, enqueueTitle SessionTitleEnqueuer) (SessionEventChanges, error) {
	var changes SessionEventChanges
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		sessionMapper := NewSessionMapper(executor)
		session, txErr := lockSessionForEvents(ctx, sessionMapper, workspaceUUID, sessionExternalID)
		if txErr != nil {
			return txErr
		}
		if request != nil {
			var found bool
			changes, found, txErr = findSessionInputRequest(ctx, executor, session, *request)
			if txErr != nil || found {
				return txErr
			}
		}
		if session.ArchivedAt != nil {
			return ErrInvalidState
		}
		if oauthTurn != nil {
			if txErr := validateChannelOAuthTurnTx(ctx, executor, session, *oauthTurn); txErr != nil {
				return txErr
			}
		}
		if transition != nil {
			if len(session.Budget) == 0 || session.BudgetReachedAt != nil || !bytes.Equal(session.Budget, transition.Budget) {
				return nil
			}
			if _, txErr := sessionMapper.SetBudgetReached(ctx, workspaceUUID, sessionExternalID, transition.ReachedAt); txErr != nil {
				return txErr
			}
		}
		result, txErr := insertSessionEventsTx(ctx, executor, session, events, d.RuntimeUSDPerHour())
		if txErr != nil {
			return txErr
		}
		changes.Events = result.Events
		changes.SettledInputEventIDs = result.SettledInputEventIDs
		changes.SessionTerminated = result.SessionTerminated
		if result.SessionTerminated {
			removal := SessionRemoval{Session: session}
			removal.Session.Status = "terminated"
			if txErr := d.retireSessionWorkersTx(ctx, executor, &removal); txErr != nil {
				return txErr
			}
			changes.RetiredCodeSessionIDs = removal.CodeSessionIDs
		}
		if len(outcomeEvaluations) != 0 {
			_, txErr = sessionMapper.SetOutcomeEvaluations(ctx, session.WorkspaceUUID, session.ExternalID, agentJSONArg(outcomeEvaluations))
			if txErr != nil {
				return mapNoRows(txErr)
			}
		}
		if txErr := enqueueFirstSessionTitle(ctx, executor, session, result.Events, enqueueTitle); txErr != nil {
			return txErr
		}
		if slices.ContainsFunc(result.Events, func(event SessionEvent) bool { return event.EventType == "user.interrupt" }) {
			if txErr := NewSessionInputRequestMapper(executor).SettleInterruptedPendingBySession(ctx, session.OrganizationUUID, session.WorkspaceUUID, session.UUID); txErr != nil {
				return txErr
			}
		}
		handoff := request
		if handoff == nil && hasWorkerInputEvents(changes) {
			auto := internalAutoHandoffRequest()
			handoff = &auto
		}
		if handoff != nil {
			if txErr := saveSessionInputRequest(ctx, executor, session, *handoff, changes); txErr != nil {
				return txErr
			}
			reqCopy := *handoff
			changes.HandoffRequest = &reqCopy
			changes.InputHandoffCompleted = !hasWorkerInputEvents(changes)
		}
		return nil
	})
	if err != nil {
		return SessionEventChanges{}, err
	}
	return changes, nil
}

type SessionWorkerEpochFence struct {
	CodeSessionExternalID string
	WorkerEpoch           int64
}

func (d *DB) AppendSessionEventsIfAbsent(ctx context.Context, workspaceUUID string, sessionExternalID string, events []SessionEvent) (SessionEventChanges, error) {
	return d.appendSessionEventsIfAbsent(ctx, workspaceUUID, sessionExternalID, nil, events, nil, nil)
}

func (d *DB) AppendSessionEventsIfAbsentWithThreads(ctx context.Context, workspaceUUID string, sessionExternalID string, threads []SessionThread, events []SessionEvent) (SessionEventChanges, error) {
	return d.appendSessionEventsIfAbsent(ctx, workspaceUUID, sessionExternalID, threads, events, nil, nil)
}

func (d *DB) AppendSessionEventsIfAbsentForEpoch(ctx context.Context, workspaceUUID string, sessionExternalID string, fence SessionWorkerEpochFence, threads []SessionThread, events []SessionEvent) (SessionEventChanges, error) {
	return d.appendSessionEventsIfAbsent(ctx, workspaceUUID, sessionExternalID, threads, events, nil, &fence)
}

func (d *DB) AppendBrainClaimFailure(ctx context.Context, claim CodeSessionClaim, events []SessionEvent) (SessionEventChanges, error) {
	return d.appendSessionEventsIfAbsent(ctx, claim.WorkspaceUUID, claim.SessionExternalID, nil, events, &claim, nil)
}

func (d *DB) appendSessionEventsIfAbsent(ctx context.Context, workspaceUUID, sessionExternalID string, stagedThreads []SessionThread, events []SessionEvent, claim *CodeSessionClaim, fence *SessionWorkerEpochFence) (SessionEventChanges, error) {
	var changes SessionEventChanges
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		sessionMapper := NewSessionMapper(executor)
		session, txErr := lockSessionForEvents(ctx, sessionMapper, workspaceUUID, sessionExternalID)
		if txErr != nil {
			return txErr
		}
		if fence != nil {
			if err := verifySessionWorkerEpochFenceTx(ctx, executor, session, *fence); err != nil {
				return err
			}
		}
		if session.ArchivedAt != nil {
			return ErrInvalidState
		}
		if fence != nil && session.Status == "terminated" {
			return ErrInvalidState
		}
		if claim != nil {
			held, err := NewCodeSessionClaimMapper(executor).LockExhausted(ctx, workspaceUUID, session.UUID, claim.CodeSessionUUID, claim.WorkerEpoch)
			if err != nil {
				return err
			}
			if !held {
				return ErrPreconditionFailed
			}
		}
		if session.Status != "terminated" && len(stagedThreads) > 0 {
			threadMapper := NewSessionThreadMapper(executor)
			for _, thread := range stagedThreads {
				if _, _, err := threadMapper.InsertIfAbsent(ctx, sessionThreadWriteParameters(thread)); err != nil {
					return err
				}
			}
		}
		result, txErr := insertSessionHistoryTx(ctx, executor, session, events, fence == nil && claim == nil, d.RuntimeUSDPerHour())
		if txErr != nil {
			return txErr
		}
		changes.Events = result.Events
		changes.SessionTerminated = result.SessionTerminated
		if claim != nil {
			if txErr := NewSessionInputRequestMapper(executor).SettleInterruptedPendingBySession(ctx, session.OrganizationUUID, session.WorkspaceUUID, session.UUID); txErr != nil {
				return txErr
			}
		}
		if result.SessionTerminated {
			removal := SessionRemoval{Session: session}
			if txErr := d.retireSessionWorkersTx(ctx, executor, &removal); txErr != nil {
				return txErr
			}
			changes.RetiredCodeSessionIDs = removal.CodeSessionIDs
		}
		return nil
	})
	if err != nil {
		return SessionEventChanges{}, err
	}
	return changes, nil
}

func verifySessionWorkerEpochFenceTx(ctx context.Context, executor yourbatis.Executor, session Session, fence SessionWorkerEpochFence) error {
	if fence.CodeSessionExternalID == "" || fence.WorkerEpoch <= 0 {
		return ErrWorkerEpochMismatch
	}
	worker, found, err := NewCodeSessionMapper(executor).LockCodeSessionByExternalID(ctx, fence.CodeSessionExternalID)
	if err != nil {
		return err
	}
	if !found || worker.WorkspaceUUID != session.WorkspaceUUID || worker.OrganizationUUID != session.OrganizationUUID || worker.SessionUUID != session.UUID {
		return ErrNotFound
	}
	if worker.CurrentWorkerEpoch != fence.WorkerEpoch {
		return ErrWorkerEpochMismatch
	}
	if worker.Status != "active" {
		return ErrInvalidState
	}
	return nil
}

func (d *DB) GetSessionEvent(ctx context.Context, workspaceUUID string, sessionExternalID string, eventExternalID string) (SessionEvent, error) {
	eventExternalID = strings.TrimSpace(eventExternalID)
	if eventExternalID == "" {
		return SessionEvent{}, ErrNotFound
	}
	mapper := NewSessionEventMapper(d.mapperDB)
	row, err := mapper.FindByExternalID(ctx, workspaceUUID, sessionExternalID, eventExternalID)
	return row.event(), mapNoRows(err)
}

type CodeSessionQuestionResultState struct {
	CodeSession            CodeSession
	PrimaryThreadID        string
	Anchor                 *SessionEvent
	Answer                 *SessionEvent
	InterruptedAfterAnchor bool
}

func (d *DB) GetCodeSessionQuestionResultState(
	ctx context.Context,
	organizationUUID string,
	workspaceUUID string,
	codeSessionExternalID string,
	sessionExternalID string,
	workerEpoch int64,
	anchorExternalID string,
) (CodeSessionQuestionResultState, error) {
	if workerEpoch <= 0 {
		return CodeSessionQuestionResultState{}, ErrWorkerEpochMismatch
	}
	var state CodeSessionQuestionResultState
	err := d.mapperDB.TransactionOptions(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(executor yourbatis.Executor) error {
		codeRow, found, err := NewCodeSessionMapper(executor).FindScopedByExternalID(ctx, organizationUUID, workspaceUUID, codeSessionExternalID)
		if err != nil {
			return err
		}
		if !found {
			return ErrNotFound
		}
		if sessionExternalID != "" && codeRow.SessionExternalID != sessionExternalID {
			return ErrNotFound
		}
		if codeRow.Status != "active" {
			return ErrInvalidState
		}
		if codeRow.CurrentWorkerEpoch != workerEpoch {
			return ErrWorkerEpochMismatch
		}
		primaryRow, err := NewSessionThreadMapper(executor).FindPrimary(ctx, workspaceUUID, codeRow.SessionExternalID)
		if err != nil {
			return mapNoRows(err)
		}
		state.CodeSession = codeRow.session()
		state.PrimaryThreadID = primaryRow.ExternalID
		eventMapper := NewSessionEventMapper(executor)
		anchorRow, anchorFound, err := eventMapper.FindPrimaryEventByExternalID(ctx, workspaceUUID, codeRow.SessionUUID, primaryRow.UUID, anchorExternalID)
		if err != nil {
			return err
		}
		if !anchorFound {
			return nil
		}
		anchor := anchorRow.event()
		state.Anchor = &anchor
		answerRow, answerFound, err := eventMapper.FindQuestionAnswer(ctx, workspaceUUID, codeRow.SessionUUID, primaryRow.UUID, anchorExternalID)
		if err != nil {
			return err
		}
		if answerFound {
			answer := answerRow.event()
			state.Answer = &answer
		}
		interrupted, err := eventMapper.HasQuestionWindowInterrupt(ctx, workspaceUUID, codeRow.SessionUUID, primaryRow.UUID, anchorExternalID)
		if err != nil {
			return err
		}
		state.InterruptedAfterAnchor = interrupted
		return nil
	})
	if err != nil {
		return CodeSessionQuestionResultState{}, err
	}
	return state, nil
}

func (d *DB) HasSettledToolControlInput(ctx context.Context, workspaceUUID, sessionUUID, inputEventID, toolRef, altToolRef, ownerThreadID string) (bool, error) {
	if inputEventID == "" || toolRef == "" {
		return false, nil
	}
	return NewSessionEventMapper(d.mapperDB).HasSettledToolControlInput(ctx, workspaceUUID, sessionUUID, inputEventID, toolRef, altToolRef, ownerThreadID)
}

func (d *DB) ListSessionEventsPage(ctx context.Context, params ListSessionEventsPageParams) ([]SessionEvent, bool, error) {
	if params.Limit <= 0 {
		params.Limit = 20
	}
	mapper := NewSessionEventMapper(d.mapperDB)
	if params.Cursor != nil {
		exists, err := mapper.CursorExists(ctx, params.WorkspaceUUID, params.SessionExternalID, params.Cursor.ExternalID)
		if err != nil {
			return nil, false, err
		}
		if !exists {
			return nil, false, ErrInvalidCursor
		}
	}
	rows, err := mapper.ListPage(ctx, sessionEventPageParameters(params))
	if err != nil {
		return nil, false, err
	}
	events := sessionEventsFromRows(rows)
	hasMore := len(events) > params.Limit
	if hasMore {
		events = events[:params.Limit]
	}
	return events, hasMore, nil
}

func (d *DB) ChildSessionToolUseIDs(ctx context.Context, workspaceUUID string, sessionExternalID string, toolUseIDs []string) (map[string]struct{}, error) {
	if len(toolUseIDs) == 0 {
		return map[string]struct{}{}, nil
	}
	mapper := NewSessionEventMapper(d.mapperDB)
	toolUseIDRows, err := mapper.ChildSessionToolUseIDs(
		ctx,
		workspaceUUID,
		sessionExternalID,
		[]string{"agent.tool_use", "agent.mcp_tool_use", "agent.custom_tool_use"},
		toolUseIDs,
	)
	if err != nil {
		return nil, err
	}
	found := make(map[string]struct{})
	for _, toolUseID := range toolUseIDRows {
		toolUseID = strings.TrimSpace(toolUseID)
		if toolUseID != "" {
			found[toolUseID] = struct{}{}
		}
	}
	return found, nil
}
