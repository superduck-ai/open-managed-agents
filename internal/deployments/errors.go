package deployments

import (
	"errors"
	"fmt"

	"github.com/superduck-ai/open-managed-agents/internal/apperr"
	"github.com/superduck-ai/open-managed-agents/internal/billing"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
	"github.com/superduck-ai/open-managed-agents/internal/sessionresource"
)

var (
	errStoreNotConfigured         = errors.New("deployment store is not configured")
	errScheduleNoFutureOccurrence = errors.New("schedule.expression has no future occurrence")
)

func invalidRequest(err error) error {
	return apperr.New(apperr.InvalidArgument, err.Error(), err)
}

func budgetValidationError(err error) error {
	if errors.Is(err, billing.ErrModelNotBudgetable) {
		return apperr.NewWithCode(apperr.InvalidArgument, "model_not_budgetable", err.Error(), err)
	}
	return invalidRequest(err)
}

func internalError(message string, cause error) error {
	return apperr.New(apperr.Internal, message, cause)
}

func deploymentsContractRequired() error {
	return apperr.New(apperr.InvalidArgument, "Deployments API requires anthropic-version and anthropic-beta: "+managedAgentsBeta, nil)
}

func deploymentRunsContractRequired() error {
	return apperr.New(apperr.InvalidArgument, "Deployment Runs API requires anthropic-version and anthropic-beta: "+managedAgentsBeta, nil)
}

func deploymentRouteNotFound() error {
	return apperr.New(apperr.NotFound, "Not found", nil)
}

func deploymentAuthenticationRequired() error {
	return apperr.New(apperr.Unauthenticated, "Missing API key", nil)
}

func deploymentPermissionDenied() error {
	return apperr.New(apperr.PermissionDenied, "Credential cannot access deployments", nil)
}

func deploymentRunPermissionDenied() error {
	return apperr.New(apperr.PermissionDenied, "Credential cannot access deployment runs", nil)
}

func environmentLoadError(err error, environmentID string) error {
	if errors.Is(err, db.ErrNotFound) {
		return apperr.New(apperr.NotFound, "Environment not found: "+environmentID, err)
	}
	return internalError("Environment operation failed", fmt.Errorf("load environment %q: %w", environmentID, err))
}

func resourceBuildError(err error) error {
	if errors.Is(err, sessionresource.ErrGitTokenCrypto) {
		return internalError("Could not secure Git resource token", err)
	}
	var refErr resourceReferenceError
	if !errors.As(err, &refErr) {
		return invalidRequest(err)
	}
	if refErr.ResourceType == "file" && errors.Is(refErr.Err, db.ErrNotFound) {
		return apperr.New(apperr.NotFound, "File not found: "+refErr.ResourceID, err)
	}
	if refErr.ResourceType == "memory_store" && errors.Is(refErr.Err, db.ErrNotFound) {
		return apperr.New(apperr.NotFound, "Memory store not found: "+refErr.ResourceID, err)
	}
	if refErr.ResourceType == "memory_store" && errors.Is(refErr.Err, db.ErrInvalidState) {
		return apperr.New(apperr.InvalidArgument, "memory store must not be archived", err)
	}
	return internalError("Could not validate deployment resource", fmt.Errorf("validate %s resource %q: %w", refErr.ResourceType, refErr.ResourceID, refErr.Err))
}

func deploymentLoadError(err error, deploymentID string) error {
	if errors.Is(err, db.ErrNotFound) {
		return apperr.New(apperr.NotFound, "Deployment not found: "+deploymentID, err)
	}
	if errors.Is(err, db.ErrInvalidState) {
		return apperr.New(apperr.InvalidArgument, "deployment state does not allow this operation", err)
	}
	if errors.Is(err, db.ErrHarnessTurnQueueFull) {
		return apperr.New(apperr.RateLimited, fmt.Sprintf("Session already has %d queued turns", sessioncontract.HarnessMaxQueuedTurnsPerSession), err)
	}
	return internalError("Deployment operation failed", fmt.Errorf("load or mutate deployment %q: %w", deploymentID, err))
}

func deploymentRunLoadError(err error, runID string) error {
	if errors.Is(err, db.ErrNotFound) {
		return apperr.New(apperr.NotFound, "Deployment run not found: "+runID, err)
	}
	return internalError("Deployment run operation failed", fmt.Errorf("load deployment run %q: %w", runID, err))
}

func deploymentFileMountConflict(cause error) error {
	return apperr.New(apperr.Conflict, "File resource mount_path conflicts with the session filesystem", cause)
}

func scheduledDeploymentLimitExceeded() error {
	return apperr.New(
		apperr.InvalidArgument,
		fmt.Sprintf("an organization may have at most %d scheduled deployments", db.MaxScheduledDeploymentsPerOrganization),
		db.ErrLimitExceeded,
	)
}

type resourceReferenceError = sessionresource.ReferenceError
