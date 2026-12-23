package db

import (
	"bytes"
	"context"
	"time"
	"uuid"

	maevents "github.com/superduck-ai/open-managed-agents/internal/managedagentsevents"
	"github.com/superduck-ai/yourbatis"
)

func insertSessionTx(
	ctx context.Context,
	executor yourbatis.Executor,
	input CreateSessionInput,
) (Session, SessionThread, []SessionResource, EnvironmentWork, error) {
	sessionMapper := NewSessionMapper(executor)
	threadMapper := NewSessionThreadMapper(executor)
	workMapper := NewEnvironmentWorkMapper(executor)

	sessionRow, err := sessionMapper.Insert(ctx, sessionWriteParameters(input.Session))
	if err != nil {
		return Session{}, SessionThread{}, nil, EnvironmentWork{}, err
	}
	session := sessionRow.session()
	filesystem, err := insertSessionFilesystemTx(ctx, executor, session)
	if err != nil {
		return Session{}, SessionThread{}, nil, EnvironmentWork{}, err
	}
	if err = insertFilestoreFixedRootsTx(ctx, executor, session, session.CreatedAt); err != nil {
		return Session{}, SessionThread{}, nil, EnvironmentWork{}, err
	}
	if err = NewSessionUsageMapper(executor).InsertZeroRollup(ctx, session.WorkspaceUUID, session.UUID); err != nil {
		return Session{}, SessionThread{}, nil, EnvironmentWork{}, err
	}

	input.Thread.SessionUUID = session.UUID
	input.Thread.SessionExternalID = session.ExternalID
	threadRow, err := threadMapper.Insert(ctx, sessionThreadWriteParameters(input.Thread))
	if err != nil {
		return Session{}, SessionThread{}, nil, EnvironmentWork{}, err
	}
	thread := threadRow.thread()

	if err = enforceSessionFileResourceCapacityTx(
		ctx,
		executor,
		session.WorkspaceUUID,
		session.ExternalID,
		sessionFileResourceCount(input.Resources),
	); err != nil {
		return Session{}, SessionThread{}, nil, EnvironmentWork{}, err
	}
	if sessionHasFileMount(input.Resources) {
		lockedFilesystem, lockErr := lockSessionFilestoreMutationTx(ctx, executor, session)
		if lockErr != nil {
			return Session{}, SessionThread{}, nil, EnvironmentWork{}, lockErr
		}
		if lockedFilesystem.UUID != filesystem.UUID {
			return Session{}, SessionThread{}, nil, EnvironmentWork{}, ErrPreconditionFailed
		}
		filesystem = lockedFilesystem
	}

	resources := make([]SessionResource, 0, len(input.Resources))
	for _, resourceInput := range input.Resources {
		resource := sessionResourceWithFileMount(resourceInput.Resource, resourceInput.FileMount)
		resource.SessionExternalID = session.ExternalID
		created, createErr := insertSessionResourceWithLockedSessionTx(ctx, executor, resource)
		if createErr != nil {
			return Session{}, SessionThread{}, nil, EnvironmentWork{}, createErr
		}
		if created, createErr = bindSessionFileResourceWithLockedFilesystemTx(
			ctx,
			executor,
			session,
			filesystem,
			created,
			resourceInput.FileMount,
		); createErr != nil {
			return Session{}, SessionThread{}, nil, EnvironmentWork{}, createErr
		}
		resources = append(resources, created)
	}

	var work EnvironmentWork
	if input.Work.UUID != "" {
		input.Work.SessionUUID = session.UUID
		workRow, workErr := workMapper.Insert(ctx, environmentWorkWriteParamsFrom(input.Work))
		if workErr != nil {
			return Session{}, SessionThread{}, nil, EnvironmentWork{}, workErr
		}
		work = workRow.work()
	}
	if input.IdentityBinding != nil {
		binding := *input.IdentityBinding
		identity, found, err := NewIdentityMapper(executor).LockIdentityForSession(ctx, session.WorkspaceUUID, binding.IdentityUUID)
		if err != nil {
			return Session{}, SessionThread{}, nil, EnvironmentWork{}, err
		}
		if !found || identity.OrganizationUUID != session.OrganizationUUID {
			return Session{}, SessionThread{}, nil, EnvironmentWork{}, ErrConsoleIdentityNotFound
		}
		if !identity.Enabled {
			return Session{}, SessionThread{}, nil, EnvironmentWork{}, ErrConsoleIdentityDisabled
		}
		binding.UUID = uuid.NewV4().String()
		binding.OrganizationUUID, binding.WorkspaceUUID = session.OrganizationUUID, session.WorkspaceUUID
		binding.SessionUUID, binding.SessionExternalID = session.UUID, session.ExternalID
		binding.AgentExternalID = session.AgentExternalID
		err = bindSessionIdentityTx(ctx, executor, binding)
		if err != nil {
			return Session{}, SessionThread{}, nil, EnvironmentWork{}, err
		}
	}
	return session, thread, resources, work, nil
}

// insertSessionResourceWithLockedSessionTx checks invariants and inserts a resource.
// The executor must belong to the transaction that either holds the owning
// Session row lock or has just inserted that Session.
func insertSessionResourceWithLockedSessionTx(
	ctx context.Context,
	executor yourbatis.Executor,
	resource SessionResource,
) (SessionResource, error) {
	if err := enforceSessionMemoryResourceInvariantsTx(ctx, executor, resource); err != nil {
		return SessionResource{}, err
	}
	mapper := NewSessionResourceMapper(executor)
	row, err := mapper.Insert(ctx, sessionResourceWriteParameters(resource))
	if err != nil {
		return SessionResource{}, mapNoRows(err)
	}
	created := row.resource()
	if resource.MemoryStore != nil && row.MemoryStoreUUID != nil {
		memoryStore := *resource.MemoryStore
		memoryStore.UUID = *row.MemoryStoreUUID
		created.MemoryStore = &memoryStore
	}
	return created, nil
}

func sessionWriteParameters(session Session) sessionWriteParams {
	return sessionWriteParams{
		RuntimeUserUUID:  nullableString(session.RuntimeUserUUID),
		ExecutionRuntime: session.ExecutionRuntime,
		UUID:             session.UUID, ExternalID: session.ExternalID,
		OrganizationUUID: session.OrganizationUUID, WorkspaceUUID: session.WorkspaceUUID,
		CreatedByAPIKeyUUID: nullableString(session.CreatedByAPIKeyUUID), EnvironmentUUID: session.EnvironmentUUID,
		EnvironmentExternalID: session.EnvironmentExternalID, AgentUUID: session.AgentUUID,
		AgentExternalID: session.AgentExternalID, AgentVersion: session.AgentVersion,
		AgentSnapshot: agentJSONArg(session.AgentSnapshot), DeploymentUUID: session.DeploymentUUID,
		DeploymentID: session.DeploymentID, Title: session.Title, Metadata: agentJSONArg(session.Metadata),
		VaultIDs: append(sessionVaultIDs{}, session.VaultIDs...), Status: session.Status,
		Budget: agentJSONArg(session.Budget),
		Usage:  agentJSONArg(session.Usage),
		Stats:  agentJSONArg(session.Stats), OutcomeEvaluations: agentJSONArg(session.OutcomeEvaluations),
		CreatedAt: session.CreatedAt,
	}
}

func sessionThreadWriteParameters(thread SessionThread) sessionThreadWriteParams {
	return sessionThreadWriteParams{
		UUID: thread.UUID, ExternalID: thread.ExternalID, OrganizationUUID: thread.OrganizationUUID,
		WorkspaceUUID: thread.WorkspaceUUID, SessionUUID: thread.SessionUUID,
		SessionExternalID: thread.SessionExternalID, ParentThreadUUID: thread.ParentThreadUUID,
		ParentThreadExternalID: thread.ParentThreadExternalID, AgentSnapshot: agentJSONArg(thread.AgentSnapshot),
		StatsInitialized: thread.StatsInitialized, UsageInitialized: thread.UsageInitialized,
		Status: thread.Status, Usage: agentJSONArg(thread.Usage), Stats: agentJSONArg(thread.Stats),
		CreatedAt: thread.CreatedAt,
	}
}

func sessionResourceWriteParameters(resource SessionResource) sessionResourceWriteParams {
	params := sessionResourceWriteParams{
		UUID: resource.UUID, ExternalID: resource.ExternalID, OrganizationUUID: resource.OrganizationUUID,
		WorkspaceUUID: resource.WorkspaceUUID, SessionExternalID: resource.SessionExternalID,
		ResourceType: resource.ResourceType, SecretPayload: agentJSONArg(resource.SecretPayload),
		CreatedAt: resource.CreatedAt,
	}
	if resource.File != nil {
		params.MountPath = &resource.File.MountPath
	}
	if resource.GitHubRepository != nil {
		params.GitHubURL = &resource.GitHubRepository.URL
		params.GitHubCheckout = sessionGitHubCheckout{Checkout: resource.GitHubRepository.Checkout}
		params.MountPath = &resource.GitHubRepository.MountPath
	}
	if resource.MemoryStore != nil {
		params.MemoryStoreID = &resource.MemoryStore.ExternalID
		params.MemoryAccess = resource.MemoryStore.Access
		params.MemoryDescription = resource.MemoryStore.Description
		params.MemoryInstructions = resource.MemoryStore.Instructions
		params.MountPath = resource.MemoryStore.MountPath
		params.MemoryName = resource.MemoryStore.Name
	}
	return params
}

func sessionResourceWithFileMount(resource SessionResource, mount *SessionFileMount) SessionResource {
	if mount == nil {
		return resource
	}
	resource.File = &SessionResourceFileReference{
		FileID:        mount.FileExternalID,
		NamespacePath: mount.Path,
		MountPath:     mount.MountPath,
		Ownership:     SessionResourceFileOwnershipReferenced,
	}
	return resource
}

func sessionEventWriteParameters(event SessionEvent) sessionEventWriteParams {
	var processedAt *time.Time
	if !event.ProcessedAt.IsZero() {
		processedAt = &event.ProcessedAt
	}
	assignThreadSeq := !event.skipThreadSeq && processedAt != nil && event.ThreadExternalID != nil && *event.ThreadExternalID != "" &&
		maevents.IsPublicSessionHistoryEvent(event.EventType)
	return sessionEventWriteParams{
		UUID: event.UUID, ExternalID: event.ExternalID, OrganizationUUID: event.OrganizationUUID,
		WorkspaceUUID: event.WorkspaceUUID, SessionUUID: event.SessionUUID,
		SessionExternalID: event.SessionExternalID, ThreadUUID: event.ThreadUUID,
		ThreadExternalID: event.ThreadExternalID, EventType: event.EventType,
		PayloadBlobUUID: event.PayloadBlobUUID, ToolUseID: event.ToolUseID,
		Payload: agentJSONArg(event.Payload), ProcessedAt: processedAt, CreatedAt: event.CreatedAt,
		AssignThreadSeq: assignThreadSeq,
	}
}

func sessionPageParameters(params ListSessionsPageParams) sessionPageMapperParams {
	descending := params.Order != "asc"
	if params.Cursor != nil && params.Cursor.Backward {
		descending = !descending
	}
	return sessionPageMapperParams{
		WorkspaceUUID: params.WorkspaceUUID, FetchLimit: params.Limit + 1,
		Cursor: params.Cursor, Descending: descending, IncludeArchived: params.IncludeArchived,
		AgentExternalID: params.AgentExternalID, AgentVersion: params.AgentVersion,
		DeploymentID: params.DeploymentID, MemoryStoreID: params.MemoryStoreID, Statuses: params.Statuses,
		CreatedAtGT: params.CreatedAtGT, CreatedAtGTE: params.CreatedAtGTE,
		CreatedAtLT: params.CreatedAtLT, CreatedAtLTE: params.CreatedAtLTE,
	}
}

func sessionEventPageParameters(params ListSessionEventsPageParams) sessionEventPageMapperParams {
	return sessionEventPageMapperParams{
		WorkspaceUUID: params.WorkspaceUUID, SessionExternalID: params.SessionExternalID,
		ThreadExternalID: params.ThreadExternalID, PrimaryOnly: params.PrimaryOnly,
		FetchLimit: params.Limit + 1, Descending: params.Order == "desc",
		Types: params.Types, CreatedAtGT: params.CreatedAtGT, CreatedAtGTE: params.CreatedAtGTE,
		CreatedAtLT: params.CreatedAtLT, CreatedAtLTE: params.CreatedAtLTE,
	}
}

func sessionsFromRows(rows []sessionRow) []Session {
	sessions := make([]Session, len(rows))
	for index := range rows {
		sessions[index] = rows[index].session()
	}
	return sessions
}

func sessionThreadsFromRows(rows []sessionThreadRow) []SessionThread {
	threads := make([]SessionThread, len(rows))
	for index := range rows {
		threads[index] = rows[index].thread()
	}
	return threads
}

func sessionResourcesFromRows(rows []sessionResourceRow) []SessionResource {
	resources := make([]SessionResource, len(rows))
	for index := range rows {
		resources[index] = rows[index].resource()
	}
	return resources
}

func sessionEventsFromRows(rows []sessionEventRow) []SessionEvent {
	events := make([]SessionEvent, len(rows))
	for index := range rows {
		events[index] = rows[index].event()
	}
	return events
}

func (r sessionRow) activityState() SessionActivityState {
	return SessionActivityState{
		ActiveThreads: r.ActivityActiveThreads,
		UnionMicros:   r.ActivityUnionMicros,
		SumMicros:     r.ActivitySumMicros,
		LastAt:        cloneTimePtr(r.ActivityLastAt),
	}
}

func (r sessionRow) session() Session {
	activity := r.activityState()
	usage := bytes.Clone(r.Usage)
	stats := bytes.Clone(r.Stats)
	if r.ActivityAsOf != nil {
		usage = overlayActiveSecondsJSON(r.Usage, activity.UnionSeconds(*r.ActivityAsOf))
		stats = overlayActiveSecondsJSON(r.Stats, activity.SumSeconds(*r.ActivityAsOf))
	}
	return Session{
		UUID: r.UUID, ExternalID: r.ExternalID, OrganizationUUID: r.OrganizationUUID,
		WorkspaceUUID: r.WorkspaceUUID, CreatedByAPIKeyUUID: stringFromNullable(r.CreatedByAPIKeyUUID),
		RuntimeUserUUID:  stringFromNullable(r.RuntimeUserUUID),
		ExecutionRuntime: r.ExecutionRuntime,
		EnvironmentUUID:  r.EnvironmentUUID, EnvironmentExternalID: r.EnvironmentExternalID,
		AgentUUID: r.AgentUUID, AgentExternalID: r.AgentExternalID, AgentVersion: r.AgentVersion,
		AgentSnapshot: bytes.Clone(r.AgentSnapshot), DeploymentUUID: r.DeploymentUUID,
		DeploymentID: r.DeploymentID, Title: r.Title, Metadata: bytes.Clone(r.Metadata),
		VaultIDs: append([]string{}, r.VaultIDs...), Status: r.Status,
		Budget: bytes.Clone(r.Budget), BudgetReachedAt: r.BudgetReachedAt, BudgetRemovedAt: r.BudgetRemovedAt,
		Usage: usage, Stats: stats,
		Activity: activity, RuntimeRunningSince: cloneTimePtr(r.RuntimeRunningSince),
		OutcomeEvaluations: bytes.Clone(r.OutcomeEvaluations), CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
		ArchivedAt: r.ArchivedAt, DeletedAt: r.DeletedAt,
	}
}

func (r sessionThreadRow) activityState() ThreadActivityState {
	return ThreadActivityState{
		RunningSince: cloneTimePtr(r.ActivityRunningSince),
		ClosedMicros: r.ActivityClosedMicros,
	}
}

func (r sessionThreadRow) thread() SessionThread {
	activity := r.activityState()
	usage := bytes.Clone(r.Usage)
	stats := bytes.Clone(r.Stats)
	if r.ActivityAsOf != nil {
		secs := activity.ActiveSeconds(*r.ActivityAsOf, r.Status, r.DeletedAt != nil)
		usage = overlayActiveSecondsJSON(r.Usage, secs)
		stats = overlayActiveSecondsJSON(r.Stats, secs)
	}
	return SessionThread{
		UUID: r.UUID, ExternalID: r.ExternalID, OrganizationUUID: r.OrganizationUUID,
		WorkspaceUUID: r.WorkspaceUUID, SessionUUID: r.SessionUUID, SessionExternalID: r.SessionExternalID,
		ParentThreadUUID: r.ParentThreadUUID, ParentThreadExternalID: r.ParentThreadExternalID,
		StatsInitialized: r.StatsInitialized, UsageInitialized: r.UsageInitialized,
		AgentSnapshot: bytes.Clone(r.AgentSnapshot), Status: r.Status, Usage: usage, Stats: stats,
		Activity:  activity,
		CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt, ArchivedAt: r.ArchivedAt, DeletedAt: r.DeletedAt,
	}
}

func (r sessionResourceRow) resource() SessionResource {
	resource := SessionResource{
		UUID: r.UUID, ExternalID: r.ExternalID, OrganizationUUID: r.OrganizationUUID,
		WorkspaceUUID: r.WorkspaceUUID, SessionUUID: r.SessionUUID, SessionExternalID: r.SessionExternalID,
		ResourceType: r.ResourceType, SecretPayload: bytes.Clone(r.SecretPayload),
		CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt, DeletedAt: r.DeletedAt,
	}
	if r.FileExternalID != nil && r.FilePath != nil && r.FileOwnership != nil && r.MountPath != nil {
		resource.File = &SessionResourceFileReference{
			FileID:        *r.FileExternalID,
			NamespacePath: *r.FilePath,
			MountPath:     *r.MountPath,
			Ownership:     SessionResourceFileOwnership(*r.FileOwnership),
		}
	}
	if r.GitHubURL != nil && r.MountPath != nil {
		resource.GitHubRepository = &SessionResourceGitHubRepository{
			URL:       *r.GitHubURL,
			MountPath: *r.MountPath,
			Checkout:  r.GitHubCheckout.Checkout,
		}
	}
	if r.MemoryStoreUUID != nil && r.MemoryStoreID != nil {
		resource.MemoryStore = &SessionResourceMemoryStore{
			UUID:         *r.MemoryStoreUUID,
			ExternalID:   *r.MemoryStoreID,
			Access:       r.MemoryAccess,
			Description:  r.MemoryDescription,
			Instructions: r.MemoryInstructions,
			MountPath:    r.MountPath,
			Name:         r.MemoryName,
		}
	}
	return resource
}

func (r sessionEventRow) event() SessionEvent {
	var processedAt time.Time
	if r.ProcessedAt != nil {
		processedAt = *r.ProcessedAt
	}
	return SessionEvent{
		WriteID: r.ID, ThreadSeq: r.ThreadSeq,
		UUID: r.UUID, ExternalID: r.ExternalID, OrganizationUUID: r.OrganizationUUID,
		WorkspaceUUID: r.WorkspaceUUID, SessionUUID: r.SessionUUID, SessionExternalID: r.SessionExternalID,
		ThreadUUID: r.ThreadUUID, ThreadExternalID: r.ThreadExternalID, EventType: r.EventType,
		PayloadBlobUUID: r.PayloadBlobUUID, ToolUseID: r.ToolUseID,
		Payload: bytes.Clone(r.Payload), ProcessedAt: processedAt, CreatedAt: r.CreatedAt, DeletedAt: r.DeletedAt,
	}
}

func (tx ManagedAgentActivationTx) LockSessionForEvents(
	ctx context.Context,
	workspaceUUID string,
	sessionExternalID string,
) (Session, error) {
	return lockSessionForEvents(ctx, tx.sessionMapper, workspaceUUID, sessionExternalID)
}

func lockSessionForEvents(ctx context.Context, mapper SessionMapper, workspaceUUID, sessionID string) (Session, error) {
	row, found, err := mapper.LockSessionForEvents(ctx, workspaceUUID, sessionID)
	if err != nil {
		return Session{}, err
	}
	if !found {
		return Session{}, ErrNotFound
	}
	return row.session(), nil
}
