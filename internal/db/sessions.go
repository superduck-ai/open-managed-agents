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
	UUID                string `json:"uuid"`
	ExternalID          string `json:"external_id"`
	OrganizationUUID    string `json:"organization_uuid"`
	WorkspaceUUID       string `json:"workspace_uuid"`
	CreatedByAPIKeyUUID string `json:"created_by_api_key_uuid"`
	// RuntimeUserUUID is server-owned execution identity, not resource ownership.
	RuntimeUserUUID       string               `json:"runtime_user_uuid"`
	ExecutionRuntime      string               `json:"execution_runtime"`
	EnvironmentUUID       string               `json:"environment_uuid"`
	EnvironmentExternalID string               `json:"environment_external_id"`
	AgentUUID             string               `json:"agent_uuid"`
	AgentExternalID       string               `json:"agent_external_id"`
	AgentVersion          int                  `json:"agent_version"`
	AgentSnapshot         json.RawMessage      `json:"agent_snapshot"`
	DeploymentUUID        *string              `json:"deployment_uuid"`
	DeploymentID          *string              `json:"deployment_id"`
	Title                 *string              `json:"title"`
	Metadata              json.RawMessage      `json:"metadata"`
	VaultIDs              []string             `json:"vault_ids"`
	Status                string               `json:"status"`
	Budget                json.RawMessage      `json:"budget"`
	BudgetReachedAt       *time.Time           `json:"budget_reached_at"`
	BudgetRemovedAt       *time.Time           `json:"budget_removed_at"`
	Usage                 json.RawMessage      `json:"usage"`
	Stats                 json.RawMessage      `json:"stats"`
	Activity              SessionActivityState `json:"activity"`
	RuntimeRunningSince   *time.Time           `json:"runtime_running_since"`
	OutcomeEvaluations    json.RawMessage      `json:"outcome_evaluations"`
	CreatedAt             time.Time            `json:"created_at"`
	UpdatedAt             time.Time            `json:"updated_at"`
	ArchivedAt            *time.Time           `json:"archived_at"`
	DeletedAt             *time.Time           `json:"deleted_at"`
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
	Activity               ThreadActivityState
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
	threadStatusMirror     bool
	skipThreadSeq          bool
	ledgerAttemptUUID      string
	CrossPostedCopy        bool
	TargetThreadUUID       string
	StatusThreadID         string
	UsageIncrement         *SessionUsageIncrement
	HarnessInterruptedText *HarnessInterruptedPreview
	PayloadBlobUUID        *string
	ToolUseID              *string
	TraceParent            *string
	TraceState             *string
	WriteID                int64
	ThreadSeq              int64
	UUID                   string
	ExternalID             string
	OrganizationUUID       string
	WorkspaceUUID          string
	SessionUUID            string
	SessionExternalID      string
	ThreadUUID             *string
	ThreadExternalID       *string
	EventType              string
	Payload                json.RawMessage
	ProcessedAt            time.Time
	CreatedAt              time.Time
	DeletedAt              *time.Time
}

// SessionUsageIncrement contains measured counters; nil means unavailable.
type SessionUsageIncrement struct {
	CacheCreation5mInputTokens *int64
	CacheCreation1hInputTokens *int64
	InputTokens                *int64
	OutputTokens               *int64
	CacheReadInputTokens       *int64
}

type SessionPageCursor struct {
	CreatedAt time.Time
	UUID      string
	Backward  bool
}

type SessionEventPageCursor struct {
	ExternalID string
	ID         int64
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
	UseEventWriteOrder bool
	ExcludePending     bool
	WorkspaceUUID      string
	SessionExternalID  string
	ThreadExternalID   string
	PrimaryOnly        bool
	Limit              int
	Cursor             *SessionEventPageCursor
	Order              string
	Types              []string
	CreatedAtGT        *time.Time
	CreatedAtGTE       *time.Time
	CreatedAtLT        *time.Time
	CreatedAtLTE       *time.Time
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
		batch, txErr := insertSessionHistoryTx(ctx, executor, &session, events, d.RuntimeUSDPerHour())
		if txErr != nil {
			return txErr
		}
		created = batch.Events
		for _, event := range created {
			if err := enqueueHarnessTurnTx(ctx, NewHarnessTurnMapper(executor), session, event); err != nil {
				return err
			}
		}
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
		if err != nil {
			return err
		}
		stored = write.Event
		if updated.ExecutionRuntime == sessioncontract.CloudHarnessRuntime && updated.BudgetReachedAt == nil {
			if _, err := resumeHarnessBudgetTx(ctx, executor, updated); err != nil {
				return err
			}
		}
		return nil
	})
	return updated, stored, err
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
		now := time.Now().UTC().Truncate(time.Microsecond)
		nextActivity := session.Activity
		nextRuntime := cloneTimePtr(session.RuntimeRunningSince)
		if status == "running" && session.Status != "running" && nextRuntime == nil {
			nextRuntime = copyTimePtr(now)
		} else if status != "running" {
			nextRuntime = nil
		}
		if status == "terminated" && session.Status != "terminated" {
			nextActivity, _ = nextActivity.CloseAll(now)
			if err := NewSessionThreadMapper(executor).CloseRunningBySession(ctx, workspaceUUID, session.UUID, now); err != nil {
				return err
			}
		}
		params := sessionStatusActivityParams{
			WorkspaceUUID:       workspaceUUID,
			SessionExternalID:   externalID,
			Status:              status,
			Activity:            nextActivity,
			RuntimeRunningSince: nextRuntime,
		}
		if _, err := mapper.SetStatusAndActivity(ctx, params); err != nil {
			return err
		}
		removal.Session = session
		removal.Session.Status = status
		removal.Session.Activity = nextActivity
		removal.Session.RuntimeRunningSince = nextRuntime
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
	return d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		sessionMapper := NewSessionMapper(executor)
		session, err := lockSessionForEvents(ctx, sessionMapper, workspaceUUID, sessionExternalID)
		if err != nil {
			return err
		}
		threadMapper := NewSessionThreadMapper(executor)
		thread, err := threadMapper.FindEventThread(ctx, workspaceUUID, session.UUID, threadExternalID)
		if err != nil {
			return mapNoRows(err)
		}
		now := time.Now().UTC().Truncate(time.Microsecond)
		nextSessionActivity, nextThreadActivity, _ := session.Activity.ApplyThreadTransition(thread.activityState(), thread.Status, status, now)
		rowsAffected, err := threadMapper.SetStatusAndActivity(ctx, threadStatusActivityParams{
			WorkspaceUUID:     workspaceUUID,
			SessionExternalID: sessionExternalID,
			ThreadExternalID:  threadExternalID,
			Status:            status,
			Activity:          nextThreadActivity,
		})
		if err != nil {
			return err
		}
		if rowsAffected == 0 {
			return ErrNotFound
		}
		if _, err := sessionMapper.SetActivity(ctx, workspaceUUID, sessionExternalID, nextSessionActivity); err != nil {
			return err
		}
		return nil
	})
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
		if err := NewSandboxLifecycleMapper(executor).BeginRemovalStop(ctx, removal.Session.OrganizationUUID, workspaceUUID, removal.Session.UUID); err != nil {
			return err
		}
		if err := NewHarnessSandboxProvisionMapper(executor).CancelActiveBySession(ctx, removal.Session.UUID); err != nil {
			return err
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
		if txErr = NewSandboxLifecycleMapper(executor).BeginRemovalStop(ctx, session.OrganizationUUID, workspaceUUID, session.UUID); txErr != nil {
			return txErr
		}
		if txErr = NewHarnessSandboxProvisionMapper(executor).CancelActiveBySession(ctx, session.UUID); txErr != nil {
			return txErr
		}
		if _, txErr = workMapper.StopForDeletedSession(ctx, workspaceUUID, session.EnvironmentExternalID, session.UUID); txErr != nil {
			return txErr
		}
		if err := d.retireSessionWorkersTx(ctx, executor, &removal); err != nil {
			return err
		}
		if session.ExecutionRuntime == sessioncontract.CloudHarnessRuntime {
			if err := NewHarnessTurnMapper(executor).DeleteBySession(ctx, harnessTurnRef(session, "")); err != nil {
				return err
			}
			return deleteHarnessConversation(ctx, executor, session)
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
	if params.Cursor != nil && params.Cursor.Backward {
		slices.Reverse(sessions)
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
	row, found, err := NewSessionThreadMapper(d.mapperDB).FindPrimaryIdentity(ctx, workspaceUUID, sessionExternalID)
	return row.ExternalID, found, err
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

func (d *DB) GetSessionThreadByUUID(ctx context.Context, orgUUID, workspaceUUID, sessionUUID, threadUUID string) (SessionThread, error) {
	mapper := NewSessionThreadMapper(d.mapperDB)
	row, err := mapper.FindByUUID(ctx, orgUUID, workspaceUUID, sessionUUID, threadUUID)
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
			}}, d.RuntimeUSDPerHour(),
			)
			if err != nil {
				return err
			}
			removal.StatusEvents, err = appendArchivedThreadPrimaryEventsTx(ctx, executor, session, result.Events)
			if err != nil {
				return err
			}
			if result.SessionTerminated {
				if err := d.retireSessionWorkersTx(ctx, executor, &removal); err != nil {
					return err
				}
			}
		}
		if thread.ParentThreadUUID != nil {
			removal.ArchivedThreadUUID = thread.UUID
			if session.ExecutionRuntime == sessioncontract.CloudHarnessRuntime {
				if err := NewHarnessTurnMapper(executor).DeleteByThread(ctx, session.UUID, thread.UUID); err != nil {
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
	return d.appendSessionEvents(ctx, workspaceUUID, sessionExternalID, events, outcomeEvaluations, nil, nil, nil, false)
}

func (d *DB) AppendSessionInputRequest(ctx context.Context, workspaceUUID, sessionID string, events []SessionEvent, outcomeEvaluations json.RawMessage, request SessionInputRequest) (SessionEventChanges, error) {
	return d.appendSessionEvents(ctx, workspaceUUID, sessionID, events, outcomeEvaluations, nil, &request, nil, false)
}

func (d *DB) AppendSessionUserEvents(ctx context.Context, workspaceUUID, sessionID string, events []SessionEvent, outcomes json.RawMessage, request *SessionInputRequest, enqueueTitle SessionTitleEnqueuer) (SessionEventChanges, error) {
	return d.appendSessionEvents(ctx, workspaceUUID, sessionID, events, outcomes, nil, request, enqueueTitle, true)
}

type SessionBudgetTransition struct {
	Budget    json.RawMessage
	ReachedAt time.Time
}

func (d *DB) AppendSessionBudgetReachedEvents(ctx context.Context, workspaceUUID, sessionID string, events []SessionEvent, transition SessionBudgetTransition) (SessionEventChanges, error) {
	return d.appendSessionEvents(ctx, workspaceUUID, sessionID, events, nil, &transition, nil, nil, false)
}

func (d *DB) appendSessionEvents(ctx context.Context, workspaceUUID, sessionExternalID string, events []SessionEvent, outcomeEvaluations json.RawMessage, transition *SessionBudgetTransition, request *SessionInputRequest, enqueueTitle SessionTitleEnqueuer, autoCompleteHarnessHandoff bool) (SessionEventChanges, error) {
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
		changes.HarnessControlSignals = result.HarnessControlSignals
		if result.SessionTerminated {
			removal := SessionRemoval{Session: session}
			if txErr := d.retireSessionWorkersTx(ctx, executor, &removal); txErr != nil {
				return txErr
			}
			changes.RetiredCodeSessionIDs = removal.CodeSessionIDs
		}
		if session.ExecutionRuntime == sessioncontract.CloudHarnessRuntime {
			changes.HarnessEvaluated = true
			changes.HarnessActive = result.WorkerActive && !result.SessionTerminated
			if autoCompleteHarnessHandoff {
				changes.InputHandoffCompleted = true
			}
			if changes.HarnessActive {
				if result.CheckHarnessDispatch {
					scope := harnessTurnRef(session, "")
					rows, listErr := NewHarnessTurnMapper(executor).ListDispatchableForSession(ctx, scope)
					changes.DispatchableHarnessTurns, txErr = decodeHarnessSessionTurns(scope, rows, listErr)
					if txErr != nil {
						return txErr
					}
				} else if len(result.DispatchableHarnessTurns) > 0 {
					changes.DispatchableHarnessTurns = result.DispatchableHarnessTurns
				}
			}
		}
		if len(outcomeEvaluations) != 0 {
			_, txErr = sessionMapper.SetOutcomeEvaluations(ctx, session.WorkspaceUUID, session.ExternalID, agentJSONArg(outcomeEvaluations))
			if txErr != nil {
				return mapNoRows(txErr)
			}
		}
		if !result.SkipTitleEnqueue {
			if txErr := enqueueFirstSessionTitle(ctx, executor, session, result.Events, enqueueTitle); txErr != nil {
				return txErr
			}
		}
		if request != nil {
			return saveSessionInputRequest(ctx, executor, session, *request, changes)
		}
		return nil
	})
	if err != nil {
		return SessionEventChanges{}, err
	}
	return changes, nil
}

func (d *DB) AppendSessionEventsIfAbsent(ctx context.Context, workspaceUUID string, sessionExternalID string, events []SessionEvent) (SessionEventChanges, error) {
	var changes SessionEventChanges
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		sessionMapper := NewSessionMapper(executor)
		session, txErr := lockSessionForEvents(ctx, sessionMapper, workspaceUUID, sessionExternalID)
		if txErr != nil {
			return txErr
		}
		if session.ArchivedAt != nil {
			return ErrInvalidState
		}
		result, txErr := insertSessionHistoryTx(ctx, executor, &session, events, d.RuntimeUSDPerHour())
		if txErr != nil {
			return txErr
		}
		changes.Events = result.Events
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

func (d *DB) GetSessionEvent(ctx context.Context, workspaceUUID string, sessionExternalID string, eventExternalID string) (SessionEvent, error) {
	eventExternalID = strings.TrimSpace(eventExternalID)
	if eventExternalID == "" {
		return SessionEvent{}, ErrNotFound
	}
	mapper := NewSessionEventMapper(d.mapperDB)
	row, err := mapper.FindByExternalID(ctx, workspaceUUID, sessionExternalID, eventExternalID)
	return row.event(), mapNoRows(err)
}

func (d *DB) ListSessionEventsPage(ctx context.Context, params ListSessionEventsPageParams) ([]SessionEvent, bool, error) {
	if params.Limit <= 0 {
		params.Limit = 20
	}
	mapper := NewSessionEventMapper(d.mapperDB)
	var cursor *sessionEventCursorRow
	if params.Cursor != nil {
		if params.UseEventWriteOrder && params.Cursor.ID > 0 {
			cursor = &sessionEventCursorRow{ID: params.Cursor.ID}
		} else {
			foundCursor, found, err := mapper.FindCursor(ctx, params.WorkspaceUUID, params.SessionExternalID, params.Cursor.ExternalID)
			if err != nil {
				return nil, false, err
			}
			if !found {
				return nil, false, ErrInvalidCursor
			}
			cursor = &foundCursor
		}
	}
	rows, err := listSessionEventRows(ctx, mapper, params, cursor)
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

func listSessionEventRows(ctx context.Context, mapper SessionEventMapper, params ListSessionEventsPageParams, cursor *sessionEventCursorRow) ([]sessionEventRow, error) {
	base := sessionEventPageParameters(params)
	if params.UseEventWriteOrder {
		if cursor != nil {
			base.CursorID = cursor.ID
		}
		return mapper.ListPageByWriteOrder(ctx, base)
	}
	if params.ExcludePending {
		return listReplayProcessedEventRows(ctx, mapper, base, cursor)
	}
	hasTimeFilter := params.CreatedAtGT != nil || params.CreatedAtGTE != nil || params.CreatedAtLT != nil || params.CreatedAtLTE != nil
	if hasTimeFilter {
		return listProcessedEventRows(ctx, mapper, base, cursor)
	}
	if cursor == nil {
		return mapper.ListPage(ctx, base)
	}
	if base.Descending {
		return listSessionEventRowsDesc(ctx, mapper, base, *cursor)
	}
	return listSessionEventRowsAsc(ctx, mapper, base, *cursor)
}

func listReplayProcessedEventRows(ctx context.Context, mapper SessionEventMapper, base sessionEventPageMapperParams, cursor *sessionEventCursorRow) ([]sessionEventRow, error) {
	base.ProcessedOnly = true
	if cursor != nil {
		anchor := cursor.ProcessedAt
		if anchor == nil {
			createdAt := cursor.CreatedAt
			anchor = &createdAt
		}
		base.CursorID, base.CursorProcessedAt = cursor.ID, anchor
	}
	return mapper.ListPage(ctx, base)
}

func listProcessedEventRows(ctx context.Context, mapper SessionEventMapper, base sessionEventPageMapperParams, cursor *sessionEventCursorRow) ([]sessionEventRow, error) {
	base.ProcessedOnly = true
	if cursor != nil {
		if cursor.ProcessedAt == nil {
			if !base.Descending {
				return nil, nil
			}
			return mapper.ListPage(ctx, base)
		}
		base.CursorID, base.CursorProcessedAt = cursor.ID, cursor.ProcessedAt
	}
	return mapper.ListPage(ctx, base)
}

func listSessionEventRowsAsc(ctx context.Context, mapper SessionEventMapper, base sessionEventPageMapperParams, cursor sessionEventCursorRow) ([]sessionEventRow, error) {
	if cursor.ProcessedAt == nil {
		base.PendingOnly, base.CursorID = true, cursor.ID
		return mapper.ListPage(ctx, base)
	}
	processed := base
	processed.ProcessedOnly, processed.CursorID, processed.CursorProcessedAt = true, cursor.ID, cursor.ProcessedAt
	rows, err := mapper.ListPage(ctx, processed)
	if err != nil || len(rows) >= base.FetchLimit {
		return rows, err
	}
	pending := base
	pending.PendingOnly, pending.FetchLimit = true, base.FetchLimit-len(rows)
	tail, err := mapper.ListPage(ctx, pending)
	return append(rows, tail...), err
}

func listSessionEventRowsDesc(ctx context.Context, mapper SessionEventMapper, base sessionEventPageMapperParams, cursor sessionEventCursorRow) ([]sessionEventRow, error) {
	if cursor.ProcessedAt != nil {
		base.ProcessedOnly, base.CursorID, base.CursorProcessedAt = true, cursor.ID, cursor.ProcessedAt
		return mapper.ListPage(ctx, base)
	}
	pending := base
	pending.PendingOnly, pending.CursorID = true, cursor.ID
	rows, err := mapper.ListPage(ctx, pending)
	if err != nil || len(rows) >= base.FetchLimit {
		return rows, err
	}
	processed := base
	processed.ProcessedOnly = true
	tail, err := mapper.ListPage(ctx, processed)
	if err != nil {
		return nil, err
	}
	return appendUniqueSessionEventRows(rows, tail, base.FetchLimit), nil
}

func appendUniqueSessionEventRows(head, tail []sessionEventRow, limit int) []sessionEventRow {
	seen := make(map[string]struct{}, len(head))
	for _, row := range head {
		seen[row.UUID] = struct{}{}
	}
	for _, row := range tail {
		if _, exists := seen[row.UUID]; exists {
			continue
		}
		head = append(head, row)
		if len(head) >= limit {
			break
		}
	}
	return head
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
