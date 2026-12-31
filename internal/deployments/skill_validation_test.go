package deployments

import (
	"errors"
	"fmt"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/apperr"
	skillsapi "github.com/superduck-ai/open-managed-agents/internal/skills"
)

func TestMapSkillReferenceValidationError(t *testing.T) {
	invalidCause := fmt.Errorf("%w: session may contain at most 500 unique skills", skillsapi.ErrInvalidSkillReference)
	var invalidErr *apperr.Error
	if !errors.As(mapSkillReferenceValidationError(invalidCause), &invalidErr) {
		t.Fatal("expected application error")
	}
	if invalidErr.Kind != apperr.InvalidArgument || invalidErr.PublicMessage != invalidCause.Error() {
		t.Fatalf("error = %+v, want InvalidArgument %q", invalidErr, invalidCause.Error())
	}

	var internalErr *apperr.Error
	if !errors.As(mapSkillReferenceValidationError(errors.New("database unavailable")), &internalErr) {
		t.Fatal("expected application error")
	}
	if internalErr.Kind != apperr.Internal || internalErr.PublicMessage != "Could not validate Deployment Skill references" {
		t.Fatalf("error = %+v, want Internal", internalErr)
	}
}

func TestAgentResolveErrorPreservesAppErrorKind(t *testing.T) {
	internalCause := mapSkillReferenceValidationError(errors.New("database unavailable"))
	var appErr *apperr.Error
	if !errors.As(agentResolveError(internalCause), &appErr) || appErr.Kind != apperr.Internal {
		t.Fatalf("error = %#v, want Internal", appErr)
	}

	plainCause := errors.New("agent not found")
	var plainErr *apperr.Error
	if !errors.As(agentResolveError(plainCause), &plainErr) || plainErr.Kind != apperr.InvalidArgument || plainErr.PublicMessage != "agent not found" {
		t.Fatalf("error = %#v, want InvalidArgument", plainErr)
	}
}
