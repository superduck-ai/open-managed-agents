package harnessworker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"sync"

	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/skill"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/skill/toolskill"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

const (
	maxHarnessSkillResponseBytes       = 16 << 20
	defaultSkillCatalogCacheMaxEntries = 256
)

type skillCatalogCache struct {
	mu      sync.Mutex
	maxSize int
	entries map[string][]skill.Summary
	order   []string
}

func newSkillCatalogCache(maxSize int) *skillCatalogCache {
	if maxSize <= 0 {
		maxSize = defaultSkillCatalogCacheMaxEntries
	}
	return &skillCatalogCache{
		maxSize: maxSize,
		entries: make(map[string][]skill.Summary),
	}
}

func (c *skillCatalogCache) get(key string) ([]skill.Summary, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	cached, ok := c.entries[key]
	if !ok {
		return nil, false
	}
	return slices.Clone(cached), true
}

func (c *skillCatalogCache) set(key string, summaries []skill.Summary) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.entries[key]; !exists {
		c.order = append(c.order, key)
	}
	c.entries[key] = slices.Clone(summaries)
	for len(c.order) > c.maxSize {
		oldest := c.order[0]
		c.order = c.order[1:]
		delete(c.entries, oldest)
	}
}

func skillCatalogCacheKey(claim db.HarnessTurnClaim, snapshot json.RawMessage) string {
	subagentID := ""
	if claim.Subagent != nil {
		subagentID = claim.Subagent.ExternalID
	}
	sum := sha256.Sum256(snapshot)
	encoded, _ := json.Marshal([4]string{
		claim.CodeSession.ExternalID,
		claim.Lease.Ref.EffectiveThreadUUID(),
		subagentID,
		hex.EncodeToString(sum[:]),
	})
	return string(encoded)
}

func (w *Worker) newSkillExtension() (cloudharness.Extension, error) {
	cache := newSkillCatalogCache(defaultSkillCatalogCacheMaxEntries)
	return toolskill.New(toolskill.Config{
		PreStepPriority:         skillsPreStepPriority,
		DisableToolRegistration: true,
		OnDiscoveryError: func(ctx context.Context, err error) {
			if w != nil && w.logger != nil {
				turnID := ""
				if scope, ok := stepScopeFromContext(ctx); ok {
					turnID = scope.claim.Lease.Ref.UUID
				}
				w.logger.WarnContext(ctx, "harness skill catalog discovery failed", "turn_id", turnID, "error", err)
			}
		},
		ResolveScope: func(ctx context.Context, req cloudharness.PreStepRequest) (toolskill.Scope, error) {
			scope, ok := stepScopeFromContext(ctx)
			if !ok || w == nil {
				return toolskill.Scope{Disabled: true}, nil
			}
			snapshot := scope.session.AgentSnapshot
			if scope.claim.Subagent != nil {
				snapshot = scope.claim.Subagent.AgentSnapshot
			}
			hasSkills, err := codesessions.AgentSnapshotHasSkills(snapshot)
			if err != nil {
				return toolskill.Scope{}, err
			}
			if !hasSkills {
				return toolskill.Scope{Disabled: true}, nil
			}
			cacheKey := skillCatalogCacheKey(scope.claim, snapshot)
			claim := scope.claim
			token := scope.token
			allowUser := claim.Subagent == nil && claim.Task.Kind == ""
			return toolskill.Scope{
				List: func(callCtx context.Context) (skill.CatalogSnapshot, error) {
					if cached, hit := cache.get(cacheKey); hit {
						return skill.CatalogSnapshot{
							Skills:   cached,
							Complete: true,
						}, nil
					}
					docs, err := w.fetchHarnessSkillDocuments(callCtx, claim, token, "")
					if err != nil {
						return skill.CatalogSnapshot{}, err
					}
					summaries, err := codesessions.ParseHarnessSkillCatalog(docs)
					if err != nil {
						return skill.CatalogSnapshot{}, err
					}
					cache.set(cacheKey, summaries)
					return skill.CatalogSnapshot{
						Skills:   summaries,
						Complete: true,
					}, nil
				},
				Load: func(callCtx context.Context, target skill.Summary) (*skill.Definition, error) {
					directory, err := codesessions.HarnessSkillDirectory(target.Path)
					if err != nil {
						return nil, err
					}
					docs, err := w.fetchHarnessSkillDocuments(callCtx, claim, token, directory)
					if err != nil {
						return nil, err
					}
					if len(docs) != 1 {
						return nil, nil
					}
					def, _, err := codesessions.ParseHarnessSkillDocument(docs[0])
					if err != nil {
						return nil, err
					}
					return &def, nil
				},
				AllowUserInvocation: &allowUser,
				HasPriorCompaction:  scope.summaryUpTo != nil,
				InjectionBaseID:     skillInjectionBaseID(claim, req.Inputs),
			}, nil
		},
	})
}

func (w *Worker) fetchHarnessSkillDocuments(ctx context.Context, claim db.HarnessTurnClaim, token string, directory string) ([]codesessions.HarnessSkillDocument, error) {
	endpoint, err := url.JoinPath(w.apiURL, "v2", "ccr-sessions", claim.CodeSession.ExternalID, "harness", "turns", claim.Lease.Ref.UUID, "skills")
	if err != nil {
		return nil, err
	}
	if directory != "" {
		endpoint += "?directory=" + url.QueryEscape(directory)
	}
	response, err := sendSandboxToolRequest(ctx, w.httpClient(), http.MethodGet, endpoint, token)
	if err != nil {
		return nil, err
	}
	defer closeHTTPResponseBody(response.Body)
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("harness skill gateway returned HTTP %d", response.StatusCode)
	}
	var payload codesessions.HarnessSkillCatalogResponse
	if err := json.NewDecoder(io.LimitReader(response.Body, maxHarnessSkillResponseBytes)).Decode(&payload); err != nil {
		return nil, err
	}
	return payload.Skills, nil
}

func skillInjectionBaseID(claim db.HarnessTurnClaim, inputs []cloudharness.StepInput) string {
	if len(inputs) > 0 && inputs[0].DedupID != "" {
		return inputs[0].DedupID
	}
	if claim.Task.UUID != "" {
		return claim.Task.UUID
	}
	return claim.Lease.Ref.UUID
}
