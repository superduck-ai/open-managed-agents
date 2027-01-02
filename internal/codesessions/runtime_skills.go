package codesessions

import (
	"context"
	"encoding/json"
	"net/http"
	"path"
	"strings"
	"sync"

	"github.com/go-chi/chi/v5"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/httpapi"
)

type SessionSkillReader interface {
	ReadSessionSkill(context.Context, string, string, string) ([]byte, error)
}

type runtimeSkillDocument struct {
	runtimeSkillConfig
	Document string `json:"document"`
}

func (s *Service) WithSessionSkills(reader SessionSkillReader) *Service {
	s.skillReader = reader
	return s
}

func (h *Handler) handleSessionSkills(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "code_session_id")
	if _, ok := h.sessionIngressAccessClaims(w, r, id, false); !ok {
		return
	}
	record, err := h.requireCodeSession(r.Context(), id)
	if err != nil {
		h.writeIngressLoadError(w, r, err)
		return
	}
	threadID := strings.TrimSpace(r.Header.Get(runtimeThreadHeader))
	snapshot, err := h.runtimeSkillSnapshot(r.Context(), record, threadID)
	if err != nil {
		h.errorAdapter.Write(w, r, runtimeSkillsFailure(err))
		return
	}
	documents, err := h.service.sessionSkillDocuments(r.Context(), record, snapshot, r.URL.Query().Get("directory"), threadID)
	if err != nil {
		h.errorAdapter.Write(w, r, runtimeSkillsFailure(err))
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	httpapi.WriteJSON(w, http.StatusOK, struct {
		Skills []runtimeSkillDocument `json:"skills"`
	}{documents})
}

func (h *Handler) runtimeSkillSnapshot(ctx context.Context, record db.CodeSession, threadID string) (json.RawMessage, error) {
	if threadID != "" {
		return h.loadMCPThreadSnapshot(ctx, record, threadID)
	}
	session, found, err := h.db.GetSessionCore(ctx, record.WorkspaceUUID, record.SessionExternalID)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, db.ErrNotFound
	}
	return session.AgentSnapshot, nil
}

func (s *Service) sessionSkillDocuments(ctx context.Context, record db.CodeSession, snapshot json.RawMessage, directory, threadID string) ([]runtimeSkillDocument, error) {
	var config struct {
		RuntimeSkills []runtimeSkillConfig   `json:"runtime_skills"`
		Directories   map[string]string      `json:"skill_directories"`
		Subagents     *RuntimeSubagentConfig `json:"subagents"`
	}
	var metadata struct {
		Config json.RawMessage `json:"config"`
	}
	if err := json.Unmarshal(record.Metadata, &metadata); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(metadata.Config, &config); err != nil {
		return nil, err
	}
	selected, err := selectRuntimeSkills(config.RuntimeSkills, config.Directories, snapshot, threadID == "" && config.Subagents == nil)
	if err != nil {
		return nil, err
	}
	if directory != "" {
		return s.loadSingleSkillDocument(ctx, record, selected, directory)
	}
	return s.loadSkillCatalogDocuments(ctx, record, selected)
}

func (s *Service) loadSingleSkillDocument(ctx context.Context, record db.CodeSession, selected []runtimeSkillConfig, directory string) ([]runtimeSkillDocument, error) {
	for _, skill := range selected {
		skillDirectory := path.Base(path.Dir(skill.Path))
		if directory != skillDirectory {
			continue
		}
		if s.skillReader == nil {
			return nil, errRuntimeSkillsUnavailable
		}
		data, err := s.skillReader.ReadSessionSkill(ctx, record.WorkspaceUUID, record.SessionExternalID, skillDirectory)
		if err != nil {
			return nil, err
		}
		return []runtimeSkillDocument{{skill, string(data)}}, nil
	}
	return nil, db.ErrNotFound
}

const (
	maxConcurrentSkillCatalogReads = 16
	maxCachedSkillFrontmatters     = 4096
)

type skillFrontmatterCacheKey struct {
	workspaceUUID     string
	sessionExternalID string
	directory         string
	version           string
}

type skillFrontmatterCache struct {
	mu      sync.RWMutex
	entries map[skillFrontmatterCacheKey]string
	order   []skillFrontmatterCacheKey
	next    int
	maxSize int
}

func (c *skillFrontmatterCache) load(key skillFrontmatterCacheKey) (string, bool) {
	c.mu.RLock()
	val, ok := c.entries[key]
	c.mu.RUnlock()
	return val, ok
}

func (c *skillFrontmatterCache) store(key skillFrontmatterCacheKey, value string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	limit := c.maxSize
	if limit <= 0 {
		limit = maxCachedSkillFrontmatters
	}
	if c.entries == nil {
		c.entries = make(map[skillFrontmatterCacheKey]string)
	}
	if _, exists := c.entries[key]; exists {
		c.entries[key] = value
		return
	}
	if len(c.order) < limit {
		c.order = append(c.order, key)
	} else {
		delete(c.entries, c.order[c.next])
		c.order[c.next] = key
		c.next = (c.next + 1) % limit
	}
	c.entries[key] = value
}

func (s *Service) loadSkillCatalogDocuments(ctx context.Context, record db.CodeSession, selected []runtimeSkillConfig) ([]runtimeSkillDocument, error) {
	documents := make([]runtimeSkillDocument, len(selected))
	type uncachedSkill struct {
		index     int
		skill     runtimeSkillConfig
		directory string
		cacheKey  skillFrontmatterCacheKey
	}
	var uncached []uncachedSkill
	for i, skill := range selected {
		if skill.Frontmatter != "" {
			documents[i] = runtimeSkillDocument{skill, skill.Frontmatter}
			continue
		}
		skillDirectory := path.Base(path.Dir(skill.Path))
		cacheKey := skillFrontmatterCacheKey{
			workspaceUUID:     record.WorkspaceUUID,
			sessionExternalID: record.SessionExternalID,
			directory:         skillDirectory,
			version:           skill.Version,
		}
		if cached, ok := s.skillFrontmatterCache.load(cacheKey); ok {
			documents[i] = runtimeSkillDocument{skill, cached}
			continue
		}
		uncached = append(uncached, uncachedSkill{index: i, skill: skill, directory: skillDirectory, cacheKey: cacheKey})
	}
	if len(uncached) == 0 {
		return documents, nil
	}
	if s.skillReader == nil {
		return nil, errRuntimeSkillsUnavailable
	}
	if len(uncached) == 1 {
		item := uncached[0]
		doc, err := s.readCachedSkillFrontmatter(ctx, record, item.directory, item.cacheKey)
		if err != nil {
			return nil, err
		}
		documents[item.index] = runtimeSkillDocument{item.skill, doc}
		return documents, nil
	}
	readCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	workers := min(maxConcurrentSkillCatalogReads, len(uncached))
	jobs := make(chan uncachedSkill, len(uncached))
	for _, item := range uncached {
		jobs <- item
	}
	close(jobs)
	var firstErr error
	var errOnce sync.Once
	var wg sync.WaitGroup
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			for item := range jobs {
				if readCtx.Err() != nil {
					return
				}
				doc, err := s.readCachedSkillFrontmatter(readCtx, record, item.directory, item.cacheKey)
				if err != nil {
					errOnce.Do(func() {
						firstErr = err
						cancel()
					})
					return
				}
				documents[item.index] = runtimeSkillDocument{item.skill, doc}
			}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	return documents, nil
}

func (s *Service) readCachedSkillFrontmatter(ctx context.Context, record db.CodeSession, directory string, cacheKey skillFrontmatterCacheKey) (string, error) {
	data, err := s.skillReader.ReadSessionSkill(ctx, record.WorkspaceUUID, record.SessionExternalID, directory)
	if err != nil {
		return "", err
	}
	document, err := skillFrontmatter(string(data))
	if err != nil {
		return "", err
	}
	s.skillFrontmatterCache.store(cacheKey, document)
	return document, nil
}

func selectRuntimeSkills(skills []runtimeSkillConfig, directories map[string]string, snapshot json.RawMessage, allowLegacyRoot bool) ([]runtimeSkillConfig, error) {
	var agent struct {
		Skills []struct {
			Type    string `json:"type"`
			SkillID string `json:"skill_id"`
			Version string `json:"version"`
		} `json:"skills"`
	}
	if err := json.Unmarshal(snapshot, &agent); err != nil {
		return nil, err
	}
	if allowLegacyRoot && directories == nil && len(agent.Skills) > 0 && len(agent.Skills) == len(skills) {
		return skills, nil
	}
	allowed := make(map[string]bool, len(agent.Skills))
	for _, ref := range agent.Skills {
		version := ref.Version
		if version == "" {
			version = "latest"
		}
		directory := directories[ref.Type+":"+ref.SkillID+":"+version]
		if directory == "" {
			return nil, errRuntimeSkillDirectory
		}
		allowed[directory] = true
	}
	selected := make([]runtimeSkillConfig, 0, len(allowed))
	for _, skill := range skills {
		if allowed[path.Base(path.Dir(skill.Path))] {
			selected = append(selected, skill)
		}
	}
	if len(selected) != len(allowed) {
		return nil, errRuntimeSkillDirectory
	}
	return selected, nil
}

func skillFrontmatter(document string) (string, error) {
	text := strings.ReplaceAll(document, "\r\n", "\n")
	if !strings.HasPrefix(text, "---\n") {
		return "", nil
	}
	lines := strings.SplitAfter(text[4:], "\n")
	end := 4
	for _, line := range lines {
		end += len(line)
		if strings.TrimSuffix(line, "\n") == "---" {
			return text[:end], nil
		}
	}
	return "", errRuntimeSkillFrontmatter
}
