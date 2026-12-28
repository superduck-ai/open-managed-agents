package agents

import (
	"errors"
	"fmt"
	"strings"

	"github.com/superduck-ai/open-managed-agents/internal/apperr"
	"github.com/superduck-ai/open-managed-agents/internal/llmproviders"
)

var errRosterInferenceGeoMismatch = errors.New("multiagent referenced agents must have the same inference_geo as the parent")
var errRosterAgentVersionNotFound = errors.New("multiagent referenced agent version not found")

var errInvalidAgentNameLength = errors.New("name must contain 1 to 256 characters")

var errInvalidInferenceGeo = errors.New("model.inference_geo must be us or global")

var errInvalidModelEffort = errors.New("model.effort must be low, medium, high, xhigh or max, as a string or an object with type")
var errUnsupportedModelEffort = errors.New("model.effort is not supported by this model")

func unsupportedModelEffortError(levels []string) error {
	if len(levels) == 0 {
		return errUnsupportedModelEffort
	}
	return fmt.Errorf("%w (supported values: %s)", errUnsupportedModelEffort, strings.Join(levels, ", "))
}

var errSessionSkillReadRequired = errors.New("session tools must enable read while effective skills are configured")

var errInvalidMCPServerName = errors.New("mcp_servers.name must contain 1 to 255 characters")
var errInvalidMCPToolsetServerName = errors.New("mcp_toolset.mcp_server_name must contain 1 to 255 characters")
var errNestedMultiagentReference = errors.New("multiagent referenced agent must not have multiagent configured")

func invalidRequest(err error) error {
	return apperr.New(apperr.InvalidArgument, err.Error(), err)
}

func agentMutationError(err error) error {
	var appErr *apperr.Error
	if errors.As(err, &appErr) {
		return err
	}
	return invalidRequest(err)
}

func configuredModelError(err error) error {
	if errors.Is(err, llmproviders.ErrNotConfigured) {
		return apperr.New(
			apperr.Unavailable,
			"This workspace has no LLM provider configured",
			err,
		)
	}
	return apperr.New(
		apperr.Internal,
		"Workspace model configuration is unavailable",
		err,
	)
}

func internalError(message string, cause error) error {
	return apperr.New(apperr.Internal, message, cause)
}

func agentRouteNotFound() error {
	return apperr.New(apperr.NotFound, "Not found", nil)
}

func agentAuthenticationRequired() error {
	return apperr.New(apperr.Unauthenticated, "Missing API key", nil)
}

func agentNotFound(agentID string, cause error) error {
	return apperr.New(apperr.NotFound, "Agent not found: "+agentID, cause)
}

func archivedAgentCannotBeUpdated(cause error) error {
	return apperr.New(apperr.InvalidArgument, "Archived agents cannot be updated", cause)
}

func agentVersionConflict(cause error) error {
	return apperr.New(apperr.Conflict, "Agent version does not match current version", cause)
}
