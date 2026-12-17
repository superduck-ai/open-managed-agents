package deployments

import (
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/riverqueue/river"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/eventpayload"
	"github.com/superduck-ai/open-managed-agents/internal/logging"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
	"github.com/superduck-ai/open-managed-agents/internal/storage"
	"github.com/superduck-ai/open-managed-agents/internal/webhooks"
	"github.com/superduck-ai/yourbatis"
)

// Store coordinates deployment writes and durable schedules in one transaction.
// Configure must be called before HTTP handlers or workers use it.
type CloudHarnessSessionInitializer interface {
	InitializeCloudHarnessSession(context.Context, db.Environment, db.Session) error
}

type CloudHarnessWaker interface {
	TriggerHarnessSessionWake(db.HarnessTurnRef)
	TriggerHarnessSessionTurnDispatch(db.HarnessTurnRef)
}

type Store struct {
	eventPayloads           *eventpayload.Store
	database                *db.DB
	client                  *river.Client[*sql.Tx]
	webhooks                webhookEnqueuer
	cloudHarnessEnabled     bool
	cloudHarnessInitializer CloudHarnessSessionInitializer
	cloudHarnessWaker       CloudHarnessWaker
	logger                  *slog.Logger
}

func NewStore(database *db.DB, logger *slog.Logger) *Store {
	return &Store{database: database, eventPayloads: eventpayload.New(database, nil), logger: logging.LoggerOrDefault(logger)}
}

// Configure binds the shared River client before HTTP handlers or workers start.
func (s *Store) Configure(client *river.Client[*sql.Tx]) {
	s.client = client
}

func (s *Store) transaction(ctx context.Context, fn func(*yourbatis.Tx) error) error {
	if s.client == nil {
		return errStoreNotConfigured
	}
	return s.database.DeploymentTransaction(ctx, fn)
}

func (s *Store) Create(ctx context.Context, deployment db.Deployment) (db.Deployment, error) {
	var created db.Deployment
	err := s.transaction(ctx, func(tx *yourbatis.Tx) error {
		var err error
		created, err = s.database.CreateDeploymentTx(ctx, tx, deployment)
		if err != nil || len(created.Schedule) == 0 {
			return err
		}
		return s.writeDeploymentScheduleTx(ctx, tx, created)
	})
	if err == nil {
		s.enqueueResource(ctx, created.WorkspaceUUID, created.ExternalID, created.CreatedAt, "deployment.created")
	}
	return created, err
}

func (s *Store) Update(ctx context.Context, workspaceUUID, externalID string, input db.UpdateDeploymentInput) (db.Deployment, error) {
	var updated db.Deployment
	var changed bool
	err := s.transaction(ctx, func(tx *yourbatis.Tx) error {
		var scheduleChanged bool
		var err error
		updated, changed, scheduleChanged, err = s.database.UpdateDeploymentTx(ctx, tx, workspaceUUID, externalID, input)
		if err != nil || !scheduleChanged {
			return err
		}
		return s.writeDeploymentScheduleTx(ctx, tx, updated)
	})
	if err == nil && changed {
		s.enqueueResource(ctx, updated.WorkspaceUUID, updated.ExternalID, updated.UpdatedAt, "deployment.updated")
	}
	return updated, err
}

func (s *Store) Pause(ctx context.Context, workspaceUUID, externalID string, pausedReason json.RawMessage) (db.Deployment, error) {
	var paused db.Deployment
	var changed bool
	err := s.transaction(ctx, func(tx *yourbatis.Tx) error {
		var err error
		paused, changed, err = s.database.PauseDeploymentTx(ctx, tx, workspaceUUID, externalID, pausedReason)
		if err != nil {
			return err
		}
		return s.deleteDeploymentScheduleTx(ctx, tx, paused.ExternalID)
	})
	if err == nil && changed {
		s.enqueueResource(ctx, paused.WorkspaceUUID, paused.ExternalID, paused.UpdatedAt, "deployment.paused")
	}
	return paused, err
}

func (s *Store) Unpause(ctx context.Context, workspaceUUID, externalID string) (db.Deployment, error) {
	var unpaused db.Deployment
	var changed bool
	err := s.transaction(ctx, func(tx *yourbatis.Tx) error {
		var err error
		unpaused, changed, err = s.database.UnpauseDeploymentTx(ctx, tx, workspaceUUID, externalID)
		if err != nil || !changed {
			return err
		}
		return s.writeDeploymentScheduleTx(ctx, tx, unpaused)
	})
	if err == nil && changed {
		s.enqueueResource(ctx, unpaused.WorkspaceUUID, unpaused.ExternalID, unpaused.UpdatedAt, "deployment.unpaused")
	}
	return unpaused, err
}

func (s *Store) Archive(ctx context.Context, workspaceUUID, externalID string) (db.Deployment, error) {
	var archived db.Deployment
	var changed bool
	err := s.transaction(ctx, func(tx *yourbatis.Tx) error {
		var err error
		archived, changed, err = s.database.ArchiveDeploymentTx(ctx, tx, workspaceUUID, externalID)
		if err != nil {
			return err
		}
		return s.deleteDeploymentScheduleTx(ctx, tx, archived.ExternalID)
	})
	if err == nil && changed {
		s.enqueueResource(ctx, archived.WorkspaceUUID, archived.ExternalID, *archived.ArchivedAt, "deployment.archived")
	}
	return archived, err
}

func (s *Store) ApplyScheduledOccurrence(ctx context.Context, input db.ApplyScheduledOccurrenceInput) error {
	prepared, err := s.eventPayloads.PreparePublic(ctx, input.Deployment.OrganizationUUID, input.Deployment.WorkspaceUUID, input.Events)
	if err != nil {
		return err
	}
	input.Events = prepared
	var run db.DeploymentRun
	err = s.transaction(ctx, func(tx *yourbatis.Tx) error {
		var err error
		run, err = s.database.ApplyScheduledOccurrenceTx(ctx, tx, input)
		if err != nil {
			return err
		}
		if input.ArchiveDeployment || len(input.AutoPauseReason) > 0 {
			return s.deleteDeploymentScheduleTx(ctx, tx, input.Deployment.ExternalID)
		}
		return nil
	})
	if err == nil {
		occurredAt := time.Now().UTC()
		ctx, cancel := context.WithTimeout(ctx, webhooks.EnqueueTimeout)
		defer cancel()
		s.enqueueScheduledRun(ctx, run, occurredAt)
		switch {
		case input.ArchiveDeployment:
			s.enqueueResource(ctx, input.Deployment.WorkspaceUUID, input.Deployment.ExternalID, occurredAt, "deployment.archived")
		case len(input.AutoPauseReason) > 0:
			s.enqueueResource(ctx, input.Deployment.WorkspaceUUID, input.Deployment.ExternalID, occurredAt, "deployment.paused")
		}
		if !input.ArchiveDeployment && input.Session != nil {
			s.enqueueSessionCreated(ctx, input.Session.Session)
			s.activateCloudHarnessSession(ctx, input.Session.Session, len(input.Events) > 0)
		}
	}
	return err
}

// ArchiveAgent commits the root agent, its deployments, and schedule deletions together.
func (s *Store) ArchiveAgent(ctx context.Context, workspaceUUID, externalID string) (db.Agent, bool, error) {
	var archived db.Agent
	var changed bool
	var archivedDeployments []db.DeploymentSchedule
	err := s.transaction(ctx, func(tx *yourbatis.Tx) error {
		var err error
		archived, changed, err = s.database.ArchiveAgentTx(ctx, tx, workspaceUUID, externalID)
		if err != nil {
			return err
		}
		archivedDeployments, err = s.database.ArchiveDeploymentsByRootAgentTx(ctx, tx, workspaceUUID, externalID)
		if err != nil {
			return err
		}
		for _, deployment := range archivedDeployments {
			if len(deployment.Schedule) == 0 {
				continue
			}
			if err := s.deleteDeploymentScheduleTx(ctx, tx, deployment.ExternalID); err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil {
		occurredAt := time.Now().UTC()
		ctx, cancel := context.WithTimeout(ctx, webhooks.EnqueueTimeout)
		defer cancel()
		for _, deployment := range archivedDeployments {
			if ctx.Err() != nil {
				break
			}
			s.enqueueResource(ctx, deployment.WorkspaceUUID, deployment.ExternalID, occurredAt, "deployment.archived")
		}
	}
	return archived, changed && err == nil, err
}

func (s *Store) WithEventPayloadStorage(objects storage.ObjectStore) *Store {
	s.eventPayloads = eventpayload.New(s.database, objects)
	return s
}

func (s *Store) WithCloudHarness(enabled bool, initializer CloudHarnessSessionInitializer, waker CloudHarnessWaker) *Store {
	s.cloudHarnessEnabled = enabled
	s.cloudHarnessInitializer = initializer
	s.cloudHarnessWaker = waker
	return s
}

func (s *Store) applyCloudHarnessExecution(ctx context.Context, deployment db.Deployment, prepared *preparedDeploymentExecution) {
	if s == nil || !s.cloudHarnessEnabled || prepared == nil {
		return
	}
	env, err := s.database.GetEnvironment(ctx, deployment.WorkspaceUUID, deployment.EnvironmentExternalID)
	if err != nil {
		return
	}
	var cfg struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(env.Config, &cfg); err != nil || cfg.Type != "cloud" {
		return
	}
	prepared.Session.Session.ExecutionRuntime = sessioncontract.CloudHarnessRuntime
	if s.cloudHarnessInitializer != nil {
		prepared.Session.Work = db.EnvironmentWork{}
	}
}

func (s *Store) activateCloudHarnessSession(ctx context.Context, session db.Session, hasInitialEvents bool) {
	if s == nil || session.ExecutionRuntime != sessioncontract.CloudHarnessRuntime {
		return
	}
	if s.cloudHarnessInitializer != nil {
		env, err := s.database.GetEnvironment(ctx, session.WorkspaceUUID, session.EnvironmentExternalID)
		if err != nil {
			s.logger.WarnContext(ctx, "deployment cloud harness environment lookup failed", "session_id", session.ExternalID, "error", err)
		} else if err := s.cloudHarnessInitializer.InitializeCloudHarnessSession(ctx, env, session); err != nil {
			s.logger.WarnContext(ctx, "deployment cloud harness session initialization failed", "session_id", session.ExternalID, "error", err)
		}
	}
	if hasInitialEvents && s.cloudHarnessWaker != nil {
		scope := db.HarnessTurnRef{
			OrganizationUUID: session.OrganizationUUID,
			WorkspaceUUID:    session.WorkspaceUUID,
			SessionUUID:      session.UUID,
		}
		s.cloudHarnessWaker.TriggerHarnessSessionWake(scope)
		s.cloudHarnessWaker.TriggerHarnessSessionTurnDispatch(scope)
	}
}

func (s *Store) CreateManualRunFailure(
	ctx context.Context,
	deployment db.Deployment,
	run db.DeploymentRun,
	autoPauseReason json.RawMessage,
) (db.DeploymentRun, error) {
	var created db.DeploymentRun
	err := s.transaction(ctx, func(tx *yourbatis.Tx) error {
		var err error
		created, err = s.database.CreateDeploymentRunFailureTx(ctx, tx, deployment, run, autoPauseReason)
		if err != nil {
			return err
		}
		if len(autoPauseReason) > 0 {
			return s.deleteDeploymentScheduleTx(ctx, tx, deployment.ExternalID)
		}
		return nil
	})
	if err == nil && len(autoPauseReason) > 0 {
		s.enqueueResource(ctx, deployment.WorkspaceUUID, deployment.ExternalID, run.CreatedAt, "deployment.paused")
	}
	return created, err
}

func (s *Store) CreateManualRun(ctx context.Context, input db.CreateManualDeploymentRunInput) (db.DeploymentRun, db.Session, db.SessionThread, []db.SessionEvent, error) {
	original := input.Events
	prepared, err := s.eventPayloads.PreparePublic(ctx, input.Session.Session.OrganizationUUID, input.Session.Session.WorkspaceUUID, original)
	if err != nil {
		return db.DeploymentRun{}, db.Session{}, db.SessionThread{}, nil, err
	}
	input.Events = prepared
	run, session, thread, events, err := s.database.CreateManualDeploymentRun(ctx, input)
	if err != nil {
		return run, session, thread, nil, err
	}
	s.enqueueSessionCreated(ctx, session)
	s.activateCloudHarnessSession(ctx, session, len(events) > 0)
	events, err = eventpayload.RestoreCreatedPublic(events, original)
	return run, session, thread, events, err
}
