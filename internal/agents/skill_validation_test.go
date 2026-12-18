package agents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/apperr"
	skillsapi "github.com/superduck-ai/open-managed-agents/internal/skills"
)

type stubSkillSnapshotValidator struct {
	err error
}

func (s stubSkillSnapshotValidator) ValidateAgentSnapshot(_ context.Context, _ string, snapshot json.RawMessage) error {
	if s.err != nil {
		return s.err
	}
	var parsed struct {
		Skills []struct {
			Type    string `json:"type"`
			SkillID string `json:"skill_id"`
		} `json:"skills"`
	}
	if err := json.Unmarshal(snapshot, &parsed); err != nil {
		return err
	}
	for _, skill := range parsed.Skills {
		if skill.Type == "anthropic" && skill.SkillID == "skill_custom_1" {
			return fmt.Errorf("%w: built-in skill not found: %s", skillsapi.ErrInvalidSkillReference, skill.SkillID)
		}
		if skill.Type == "custom" && skill.SkillID == "xlsx" {
			return fmt.Errorf("%w: custom skill latest version not found: %s", skillsapi.ErrInvalidSkillReference, skill.SkillID)
		}
	}
	return nil
}

func TestValidateSkillRefsMapsInvalidReferenceAndInternalErrors(t *testing.T) {
	if err := validateSkillRefs(context.Background(), stubSkillSnapshotValidator{}, "wrkspc_1", json.RawMessage(`[]`)); err != nil {
		t.Fatalf("empty skills rejected: %v", err)
	}
	for _, raw := range []string{
		`[{"skill_id":"skill_custom_1","type":"anthropic","version":"latest"}]`,
		`[{"skill_id":"xlsx","type":"custom","version":"latest"}]`,
	} {
		err := validateSkillRefs(context.Background(), stubSkillSnapshotValidator{}, "wrkspc_1", json.RawMessage(raw))
		var appErr *apperr.Error
		if !errors.As(err, &appErr) || appErr.Kind != apperr.InvalidArgument {
			t.Fatalf("skills %s err = %v, want InvalidArgument", raw, err)
		}
	}
	err := validateSkillRefs(context.Background(), stubSkillSnapshotValidator{err: errors.New("db down")}, "wrkspc_1", json.RawMessage(`[{"skill_id":"skill_1","type":"custom","version":"latest"}]`))
	var appErr *apperr.Error
	if !errors.As(err, &appErr) || appErr.Kind != apperr.Internal {
		t.Fatalf("db failure err = %v, want Internal", err)
	}
}
