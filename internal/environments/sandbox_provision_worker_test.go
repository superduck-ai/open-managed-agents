package environments

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
)

func TestClassifySandboxProvisionErrorAndSanitization(t *testing.T) {
	permanentCases := []struct {
		name string
		err  error
	}{
		{name: "not_found", err: db.ErrNotFound},
		{name: "invalid_state", err: db.ErrInvalidState},
		{name: "template_not_ready", err: errEnvironmentTemplateNotReady},
		{name: "git_mitm", err: errGitResourcesRequireMITM},
		{name: "memory_snapshot", err: errMemorySnapshotInvalid},
		{name: "package_failed", err: errors.New("provision environment packages: status=failed category=registry manager=pip stage=install package_count=1 duration_ms=100 exit_code=1")},
		{name: "bad_config", err: errors.New("decode environment config: unexpected EOF")},
		{name: "http_403", err: errors.New("403 Forbidden")},
	}
	for _, tc := range permanentCases {
		retryable, msg := classifySandboxProvisionError(tc.err)
		if retryable || msg == "" {
			t.Fatalf("%s: got retryable=%t msg=%q, want non-retryable", tc.name, retryable, msg)
		}
	}

	retryableCases := []struct {
		name string
		err  error
	}{
		{name: "transient_timeout", err: errors.New("context deadline exceeded")},
		{name: "package_network", err: errors.New("provision environment packages: status=failed category=network manager=pip stage=install package_count=1 duration_ms=100 exit_code=1")},
		{name: "provider_503", err: errors.New("503 Service Unavailable")},
	}
	for _, tc := range retryableCases {
		retryable, msg := classifySandboxProvisionError(tc.err)
		if !retryable || msg == "" {
			t.Fatalf("%s: got retryable=%t msg=%q, want retryable", tc.name, retryable, msg)
		}
	}

	longErr := errors.New("line1\nline2\r" + strings.Repeat("x", 400))
	_, sanitized := classifySandboxProvisionError(longErr)
	if strings.ContainsAny(sanitized, "\r\n") {
		t.Fatalf("sanitized message contains newline: %q", sanitized)
	}
	if len(sanitized) > sandboxProvisionMaxErrorLen {
		t.Fatalf("sanitized length = %d, want <= %d", len(sanitized), sandboxProvisionMaxErrorLen)
	}
}

func TestSandboxProvisionBackoffSchedule(t *testing.T) {
	if got := sandboxProvisionBackoff(0); got != 2*time.Second {
		t.Fatalf("attempt 0 backoff = %s, want 2s", got)
	}
	if got := sandboxProvisionBackoff(1); got != 8*time.Second {
		t.Fatalf("attempt 1 backoff = %s, want 8s", got)
	}
	if got := sandboxProvisionBackoff(2); got != 8*time.Second {
		t.Fatalf("attempt 2 backoff = %s, want 8s", got)
	}
}
