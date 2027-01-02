package tunnels

import (
	"context"
	"errors"
	"fmt"

	"github.com/superduck-ai/open-managed-agents/internal/apperr"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/secrets"
)

const (
	NotForwardedHeader  = "X-Oma-Mcp-Not-Forwarded"
	OAuthRequiredHeader = "X-Oma-Mcp-OAuth-Required"
)

var (
	errPayloadStorageUnavailable = errors.New("tunnels: payload storage unavailable")
	errPayloadReferenceInvalid   = errors.New("tunnels: invalid payload reference")
	errPayloadSizeMismatch       = errors.New("tunnels: payload size mismatch")
	errPayloadDigestMismatch     = errors.New("tunnels: payload digest mismatch")
	errCommandStorageFull        = errors.New("tunnels: command storage is full")
	errRequestBindingExists      = errors.New("tunnels: request binding already exists")
	errPollLimitInvalid          = errors.New("tunnels: poll limit must be positive")
	ErrPayloadLimit              = errors.New("tunnels: payload limit exceeded")
	ErrChannelLimit              = errors.New("tunnels: channel limit exceeded")
	ErrChannelInvalid            = errors.New("tunnels: channel is invalid")
	ErrRequestNotFound           = errors.New("tunnels: request not found")
	ErrResponseMismatch          = errors.New("tunnels: response binding mismatch")
	ErrRequestExpired            = errors.New("tunnels: request expired")
	ErrResponseGone              = errors.New("tunnels: response waiter unavailable")
	ErrResponseBackpressure      = errors.New("tunnels: response buffer is full")
)

func connectorResponseError(err error) error {
	switch {
	case errors.Is(err, ErrRequestNotFound), errors.Is(err, ErrResponseMismatch), errors.Is(err, ErrRequestExpired), errors.Is(err, ErrResponseGone):
		return connectorRequestNotFound()
	case errors.Is(err, ErrResponseBackpressure):
		return apperr.New(apperr.RateLimited, "Tunnel response buffer is full", err)
	default:
		return unavailable("Tunnel broker is unavailable", err)
	}
}

func invalidRequest(err error) error {
	return apperr.New(apperr.InvalidArgument, err.Error(), err)
}

func betaRequired() error {
	return apperr.New(
		apperr.InvalidArgument,
		"Tunnels API requires anthropic-beta: "+currentBeta,
		nil,
	)
}

func missingAPIKey() error {
	return apperr.New(apperr.Unauthenticated, "API key authentication required", nil)
}

func invalidConnectorCredential() error {
	return apperr.New(apperr.Unauthenticated, "Invalid tunnel token", nil)
}

func connectorRequestNotFound() error {
	return apperr.New(apperr.NotFound, "Tunnel request not found", nil)
}

func unavailable(message string, cause error) error {
	return apperr.New(apperr.Unavailable, message, cause)
}

func ingressQueueError(err error) error {
	switch {
	case errors.Is(err, errCommandStorageFull), errors.Is(err, ErrPayloadLimit):
		return apperr.New(apperr.RateLimited, "Tunnel request capacity exceeded", err)
	default:
		return unavailable("Tunnel broker is unavailable", err)
	}
}

func ingressResponseError(err error) error {
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, ErrRequestExpired):
		return apperr.New(apperr.Timeout, "Tunnel request timed out", err)
	case errors.Is(err, context.Canceled), errors.Is(err, ErrResponseGone):
		return apperr.New(apperr.Unavailable, "Tunnel request was canceled", err)
	default:
		return unavailable("Tunnel broker is unavailable", err)
	}
}

func apperrRequestTooLarge(message string, cause error) error {
	return apperr.New(apperr.RequestTooLarge, message, cause)
}

func routeNotFound() error {
	return apperr.New(apperr.NotFound, "Not found", nil)
}

func tunnelNotFound(tunnelID string, cause error) error {
	return apperr.New(apperr.NotFound, "Tunnel not found: "+tunnelID, cause)
}

func certificateNotFound(certificateID string, cause error) error {
	return apperr.New(apperr.NotFound, "Tunnel certificate not found: "+certificateID, cause)
}

func archivedTunnel(tunnelID string) error {
	return apperr.New(apperr.InvalidArgument, "Tunnel is archived: "+tunnelID, nil)
}

func tunnelSecretError(message string, cause error) error {
	if errors.Is(cause, secrets.ErrKeyManagementUnavailable) {
		appErr := apperr.New(apperr.Unavailable, "Key management service is temporarily unavailable; retry shortly", cause)
		appErr.Code = "kms_unavailable"
		return appErr
	}
	return internalError(message, cause)
}

func internalError(message string, cause error) error {
	return apperr.New(apperr.Internal, message, cause)
}

func mapTunnelLookupError(err error, tunnelID, operation string) error {
	var appError *apperr.Error
	if errors.As(err, &appError) {
		return appError
	}
	switch {
	case errors.Is(err, db.ErrNotFound):
		return tunnelNotFound(tunnelID, err)
	case errors.Is(err, db.ErrInvalidState):
		return apperr.New(
			apperr.Conflict,
			"Tunnel changed concurrently; reload and try again",
			fmt.Errorf("%s tunnel %q: %w", operation, tunnelID, err),
		)
	}
	return internalError("Could not "+operation+" tunnel", fmt.Errorf("%s tunnel %q: %w", operation, tunnelID, err))
}

func mapCertificateLookupError(err error, certificateID, operation string) error {
	if errors.Is(err, db.ErrNotFound) {
		return certificateNotFound(certificateID, err)
	}
	return internalError(
		"Could not "+operation+" tunnel certificate",
		fmt.Errorf("%s tunnel certificate %q: %w", operation, certificateID, err),
	)
}

func probePaginationError() error {
	return unavailable("Tunnel MCP tool list exceeds pagination limits", errors.New("tool count, page count, or cursor cycle limit exceeded"))
}

func probeToolsResponseError(err error) error {
	return unavailable("Tunnel MCP tools/list failed", err)
}
