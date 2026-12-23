package environments

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/sessionresource"
	skillsapi "github.com/superduck-ai/open-managed-agents/internal/skills"
)

type managedAgentRuntimeResources struct {
	runtimeSkills     []skillsapi.RuntimeSkill
	workerTransport   string
	repositories      []runtimeRepository
	sources           []json.RawMessage
	workDir           string
	memoryMounts      []memoryRuntimeMount
	environmentConfig json.RawMessage
}

type gitRepositoryRuntimeSource struct {
	Type      string                   `json:"type"`
	GitInfo   gitRepositoryRuntimeInfo `json:"git_info"`
	MountPath string                   `json:"mount_path"`
}

type gitRepositoryRuntimeInfo struct {
	Type string `json:"type"`
	Repo string `json:"repo"`
	URL  string `json:"url"`
	Ref  string `json:"ref,omitempty"`
}

// resolveManagedAgentRuntimeResources excludes tokens; the outbound proxy injects credentials.
func resolveManagedAgentRuntimeResources(resources []db.SessionResource) (managedAgentRuntimeResources, error) {
	resolved := managedAgentRuntimeResources{
		sources: make([]json.RawMessage, 0, len(resources)),
		workDir: defaultEnvironmentWorkDir,
	}
	var workDirResource *db.SessionResource
	var gitSpecs []sessionresource.GitRepositorySpec
	for index := range resources {
		resource := &resources[index]
		switch resource.ResourceType {
		case sessionresource.GitRepositoryType:
			spec, err := sessionresource.StoredGitRepositorySpec(resource.GitHubRepository)
			if err != nil {
				return managedAgentRuntimeResources{}, fmt.Errorf("git resource %s: %w", resource.ExternalID, err)
			}
			gitSpecs = append(gitSpecs, spec)
			// Use the earliest attached repository, independent of query order.
			if workDirResource == nil || repositoryAttachedBefore(*resource, *workDirResource) {
				workDirResource = resource
				resolved.workDir = spec.MountPath
			}
			repository := runtimeRepository{ResourceExternalID: resource.ExternalID, Spec: spec}
			source, err := repository.source(repository.ref())
			if err != nil {
				return managedAgentRuntimeResources{}, err
			}
			resolved.repositories = append(resolved.repositories, repository)
			resolved.sources = append(resolved.sources, source)
		case sessionresource.MemoryStoreType:
			mount, ok := memoryRuntimeMountFromResource(resource.MemoryStore)
			if !ok {
				return managedAgentRuntimeResources{}, fmt.Errorf("memory resource %s: %w", resource.ExternalID, errMemorySnapshotInvalid)
			}
			resolved.memoryMounts = append(resolved.memoryMounts, mount)
		}
	}
	if err := sessionresource.ValidateGitRepositoryConflicts(gitSpecs); err != nil {
		return managedAgentRuntimeResources{}, err
	}
	return resolved, nil
}

type runtimeRepository struct {
	ResourceExternalID string
	Spec               sessionresource.GitRepositorySpec
}

// The EM wire contract uses the existing string ref. Preserve the
// public branch intent with a fully qualified ref to avoid tag ambiguity.
func (r runtimeRepository) ref() string {
	if r.Spec.Checkout == nil {
		return ""
	}
	if r.Spec.Checkout.Type == "branch" {
		return "refs/heads/" + r.Spec.Checkout.Name
	}
	return r.Spec.Checkout.SHA
}

func (r runtimeRepository) source(ref string) (json.RawMessage, error) {
	repositoryURL, err := url.Parse(r.Spec.URL)
	if err != nil {
		return nil, err
	}
	return json.Marshal(gitRepositoryRuntimeSource{
		Type: "git_repository",
		GitInfo: gitRepositoryRuntimeInfo{
			// URL-based resources use a generic Git type; signing requires it,
			// while EM uses the explicit URL to access the repository.
			Type: "git",
			Repo: strings.TrimPrefix(repositoryURL.Path, "/"), URL: r.Spec.URL, Ref: ref,
		},
		MountPath: r.Spec.MountPath,
	})
}

func repositoryAttachedBefore(candidate, current db.SessionResource) bool {
	if !candidate.CreatedAt.Equal(current.CreatedAt) {
		return candidate.CreatedAt.Before(current.CreatedAt)
	}
	if candidate.UUID != current.UUID {
		return candidate.UUID < current.UUID
	}
	return candidate.ExternalID < current.ExternalID
}
