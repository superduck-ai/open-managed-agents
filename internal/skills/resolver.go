package skills

import (
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"strings"

	"github.com/superduck-ai/open-managed-agents/internal/db"
)

const MaxSessionSkills = 500

type runtimeSkillCatalog interface {
	GetSystemSkillVersion(context.Context, string, string) (db.SystemSkillVersion, error)
	GetLatestSkillVersion(context.Context, string, string) (db.SkillVersion, error)
	GetSkillVersion(context.Context, string, string, string) (db.SkillVersion, error)
}

type RuntimeResolver struct {
	db runtimeSkillCatalog
}

type RuntimeSkill struct {
	Source           string
	SkillID          string
	VersionUUID      string
	RequestedVersion string
	Version          string
	Directory        string
	ArchiveDirectory string
	Name             string
	Description      string
	S3Bucket         string
	S3Key            string
	SHA256           string
	SizeBytes        int64
}

type runtimeSkillRef struct {
	Type    string `json:"type"`
	SkillID string `json:"skill_id"`
	Version string `json:"version"`
}

type runtimeSkillSnapshot struct {
	Skills     []runtimeSkillRef `json:"skills"`
	Multiagent *struct {
		Type      string                  `json:"type"`
		Agents    []runtimeSkillAgent     `json:"agents,case:strict"`
		Subagents *runtimeSkillDelegation `json:"subagents,case:strict"`
		Workflows *runtimeSkillDelegation `json:"workflows,case:strict"`
	} `json:"multiagent,case:strict"`
}

func NewRuntimeResolver(database *db.DB) *RuntimeResolver {
	if database == nil {
		return &RuntimeResolver{}
	}
	return &RuntimeResolver{db: database}
}

func (r *RuntimeResolver) ResolveAgentSnapshot(ctx context.Context, workspaceUUID string, snapshot json.RawMessage) ([]RuntimeSkill, error) {
	if r == nil {
		return nil, nil
	}
	refs, err := runtimeSkillRefs(snapshot)
	if err != nil {
		return nil, err
	}
	if len(refs) == 0 {
		return nil, nil
	}

	resolved, refIndices, err := r.resolveUniqueRefs(ctx, workspaceUUID, refs)
	if err != nil {
		return nil, err
	}
	if err := validateRuntimeSkillScopes(snapshot, resolved, refIndices); err != nil {
		return nil, err
	}
	directoryCounts := map[string]int{}
	for _, skill := range resolved {
		directoryCounts[skill.Directory]++
	}
	used := map[string]bool{}
	for i := range resolved {
		skill := &resolved[i]
		if directoryCounts[skill.Directory] > 1 {
			skill.ArchiveDirectory = skill.Directory
			skill.Directory += "--" + skill.VersionUUID
		}
		if used[skill.Directory] {
			return nil, fmt.Errorf("resolved skill directory collision: %q", skill.Directory)
		}
		used[skill.Directory] = true
	}
	return resolved, nil
}

func runtimeSkillScopeRefs(snapshot json.RawMessage) ([][]runtimeSkillRef, error) {
	if len(snapshot) == 0 || strings.TrimSpace(string(snapshot)) == "null" {
		return nil, nil
	}
	var roster runtimeSkillSnapshot
	if err := jsonv2.Unmarshal(snapshot, &roster, jsonv2.MatchCaseInsensitiveNames(true), json.MatchCaseSensitiveDelimiter(true)); err != nil {
		return nil, fmt.Errorf("decode agent snapshot: %w", err)
	}
	groups := [][]runtimeSkillRef{roster.Skills}
	if roster.Multiagent != nil {
		children := roster.Multiagent.Agents
		if roster.Multiagent.Type == "multiagent_20261001" {
			children = nil
			for _, setting := range []*runtimeSkillDelegation{roster.Multiagent.Subagents, roster.Multiagent.Workflows} {
				if setting != nil && setting.Type == "enabled" {
					children = append(children, setting.PredefinedAgents...)
				}
			}
		}
		for _, child := range children {
			groups = append(groups, child.Skills)
		}
	}
	return groups, nil
}

func runtimeSkillRefs(snapshot json.RawMessage) ([]runtimeSkillRef, error) {
	groups, err := runtimeSkillScopeRefs(snapshot)
	if err != nil {
		return nil, err
	}
	refs := []runtimeSkillRef{}
	for _, group := range groups {
		refs = append(refs, group...)
	}
	for i, ref := range refs {
		if strings.TrimSpace(ref.Type) != "anthropic" && strings.TrimSpace(ref.Type) != "custom" {
			return nil, fmt.Errorf("skill %d type must be anthropic or custom", i)
		}
		if strings.TrimSpace(ref.SkillID) == "" {
			return nil, fmt.Errorf("skill %d id must be non-empty", i)
		}
	}
	return refs, nil
}

func (r *RuntimeResolver) resolveRef(ctx context.Context, workspaceUUID string, ref runtimeSkillRef) (RuntimeSkill, error) {
	switch ref.Type {
	case "anthropic":
		return r.resolveBuiltin(ctx, ref)
	case "custom":
		return r.resolveCustom(ctx, workspaceUUID, ref)
	default:
		return RuntimeSkill{}, fmt.Errorf("unsupported skill type %q", ref.Type)
	}
}

func (r *RuntimeResolver) resolveBuiltin(ctx context.Context, ref runtimeSkillRef) (RuntimeSkill, error) {
	if r.db == nil {
		return RuntimeSkill{}, errors.New("built-in skill resolver is unavailable")
	}
	record, err := r.db.GetSystemSkillVersion(ctx, ref.SkillID, ref.Version)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			if ref.Version == "latest" {
				return RuntimeSkill{}, fmt.Errorf("%w: built-in skill not found: %s", ErrInvalidSkillReference, ref.SkillID)
			}
			return RuntimeSkill{}, fmt.Errorf("%w: built-in skill version not found: %s@%s", ErrInvalidSkillReference, ref.SkillID, ref.Version)
		}
		return RuntimeSkill{}, err
	}
	return RuntimeSkill{
		Source:           "anthropic",
		SkillID:          record.SkillExternalID,
		VersionUUID:      record.UUID,
		RequestedVersion: ref.Version,
		Version:          record.Version,
		Directory:        record.Directory,
		Name:             firstNonEmpty(record.Name, record.Directory, record.SkillExternalID),
		Description:      record.Description,
		S3Bucket:         record.S3Bucket,
		S3Key:            record.S3Key,
		SHA256:           record.SHA256,
		SizeBytes:        record.SizeBytes,
	}, nil
}

func (r *RuntimeResolver) resolveCustom(ctx context.Context, workspaceUUID string, ref runtimeSkillRef) (RuntimeSkill, error) {
	if r.db == nil {
		return RuntimeSkill{}, errors.New("custom skill resolver is unavailable")
	}
	var record db.SkillVersion
	var err error
	if ref.Version == "latest" {
		record, err = r.db.GetLatestSkillVersion(ctx, workspaceUUID, ref.SkillID)
	} else {
		record, err = r.db.GetSkillVersion(ctx, workspaceUUID, ref.SkillID, ref.Version)
	}
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			if ref.Version == "latest" {
				return RuntimeSkill{}, fmt.Errorf("%w: custom skill latest version not found: %s", ErrInvalidSkillReference, ref.SkillID)
			}
			return RuntimeSkill{}, fmt.Errorf("%w: custom skill version not found: %s@%s", ErrInvalidSkillReference, ref.SkillID, ref.Version)
		}
		return RuntimeSkill{}, err
	}
	return RuntimeSkill{
		Source:           "custom",
		SkillID:          ref.SkillID,
		VersionUUID:      record.UUID,
		RequestedVersion: ref.Version,
		Version:          record.Version,
		Directory:        record.Directory,
		Name:             record.Name,
		Description:      record.Description,
		S3Bucket:         record.S3Bucket,
		S3Key:            record.S3Key,
		SHA256:           record.SHA256,
		SizeBytes:        record.SizeBytes,
	}, nil
}

type runtimeSkillAgent struct {
	Skills []runtimeSkillRef `json:"skills"`
}

type runtimeSkillDelegation struct {
	Type             string              `json:"type"`
	PredefinedAgents []runtimeSkillAgent `json:"predefined_agents,case:strict"`
}

func (r *RuntimeResolver) ValidateAgentSnapshot(ctx context.Context, workspaceUUID string, snapshot json.RawMessage) error {
	refs, err := runtimeSkillRefs(snapshot)
	if err != nil {
		return err
	}
	if len(refs) == 0 {
		return nil
	}
	_, _, err = r.resolveUniqueRefs(ctx, workspaceUUID, refs)
	return err
}

func (r *RuntimeResolver) resolveUniqueRefs(ctx context.Context, workspaceUUID string, refs []runtimeSkillRef) ([]RuntimeSkill, map[string]int, error) {
	resolved := make([]RuntimeSkill, 0, min(len(refs), MaxSessionSkills))
	seenRefs := map[string]struct{}{}
	seenResolved := map[string]int{}
	refIndices := map[string]int{}
	for _, ref := range refs {
		ref.Type = strings.TrimSpace(ref.Type)
		ref.SkillID = strings.TrimSpace(ref.SkillID)
		ref.Version = firstNonEmpty(ref.Version, "latest")
		refKey := ref.Type + "\x00" + ref.SkillID + "\x00" + ref.Version
		if _, ok := seenRefs[refKey]; ok {
			continue
		}
		seenRefs[refKey] = struct{}{}

		skill, err := r.resolveRef(ctx, workspaceUUID, ref)
		if err != nil {
			return nil, nil, err
		}
		resolvedKey := skill.Source + "\x00" + skill.SkillID + "\x00" + skill.Version
		if index, ok := seenResolved[resolvedKey]; ok {
			refIndices[refKey] = index
			if ref.Version == "latest" {
				resolved[index].RequestedVersion = "latest"
			}
			continue
		}
		if len(resolved) >= MaxSessionSkills {
			return nil, nil, fmt.Errorf("%w: session may contain at most %d unique skills", ErrInvalidSkillReference, MaxSessionSkills)
		}
		refIndices[refKey] = len(resolved)
		seenResolved[resolvedKey] = len(resolved)
		resolved = append(resolved, skill)
	}
	return resolved, refIndices, nil
}

func validateRuntimeSkillScopes(snapshot json.RawMessage, resolved []RuntimeSkill, indices map[string]int) error {
	if len(resolved) == 0 {
		return nil
	}
	groups, err := runtimeSkillScopeRefs(snapshot)
	if err != nil {
		return err
	}
	for _, group := range groups {
		dirs := map[string]int{}
		for _, ref := range group {
			key := strings.TrimSpace(ref.Type) + "\x00" + strings.TrimSpace(ref.SkillID) + "\x00" + firstNonEmpty(ref.Version, "latest")
			index, ok := indices[key]
			if !ok {
				return errors.New("resolved Skill reference missing from scope")
			}
			dir := resolved[index].Directory
			if previous, exists := dirs[dir]; exists && previous != index {
				return fmt.Errorf("skill install directory %q is used by multiple skills in one Agent", dir)
			}
			dirs[dir] = index
		}
	}
	return nil
}
