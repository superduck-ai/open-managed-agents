package codesessions

import (
	"context"
	"encoding/json"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/db"
)

type atomicSkillReaderFixture struct {
	reads atomic.Int64
}

func (f *atomicSkillReaderFixture) ReadSessionSkill(_ context.Context, _, _, directory string) ([]byte, error) {
	f.reads.Add(1)
	return []byte(fmt.Sprintf("---\nname: %s\ndescription: Skill %s\n---\nPRIVATE BODY FOR %s\n", directory, directory, directory)), nil
}

func build20SkillsFixture(withFrontmatter bool) (db.CodeSession, json.RawMessage) {
	skills := make([]runtimeSkillConfig, 20)
	dirs := make(map[string]string, 20)
	refs := make([]map[string]string, 20)
	for i := range 20 {
		dir := fmt.Sprintf("skill-%02d", i)
		cfg := runtimeSkillConfig{
			Name:        dir,
			Description: fmt.Sprintf("Skill %02d", i),
			Version:     "v1",
			Path:        "/root/.claude/skills/" + dir + "/SKILL.md",
		}
		if withFrontmatter {
			cfg.Frontmatter = fmt.Sprintf("---\nname: %s\ndescription: Skill %02d\n---\n", dir, i)
		}
		skills[i] = cfg
		dirs["custom:"+dir+":v1"] = dir
		refs[i] = map[string]string{"type": "custom", "skill_id": dir, "version": "v1"}
	}
	meta, _ := json.Marshal(map[string]any{
		"config": map[string]any{
			"runtime_skills":    skills,
			"skill_directories": dirs,
		},
	})
	snapshot, _ := json.Marshal(map[string]any{"skills": refs})
	return db.CodeSession{WorkspaceUUID: "ws_1", SessionExternalID: "sess_1", Metadata: meta}, snapshot
}

func TestToolSearchSkillCatalogCacheAndParallelRead(t *testing.T) {
	reader := &atomicSkillReaderFixture{}
	service := &Service{skillReader: reader}

	prePopRecord, snapshot := build20SkillsFixture(true)
	prePopDocs, err := service.sessionSkillDocuments(t.Context(), prePopRecord, snapshot, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(prePopDocs) != 20 || reader.reads.Load() != 0 {
		t.Fatalf("pre-populated frontmatter caused %d reads, want 0", reader.reads.Load())
	}

	coldRecord, _ := build20SkillsFixture(false)
	docsFirst, err := service.sessionSkillDocuments(t.Context(), coldRecord, snapshot, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(docsFirst) != 20 || reader.reads.Load() != 20 {
		t.Fatalf("first cold list: len=%d reads=%d", len(docsFirst), reader.reads.Load())
	}
	for i, doc := range docsFirst {
		wantName := fmt.Sprintf("skill-%02d", i)
		if doc.Name != wantName {
			t.Fatalf("order broken at %d: got %q want %q", i, doc.Name, wantName)
		}
	}

	docsSecond, err := service.sessionSkillDocuments(t.Context(), coldRecord, snapshot, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(docsSecond) != 20 || reader.reads.Load() != 20 {
		t.Fatalf("cached second list triggered extra reads: total=%d, want 20", reader.reads.Load())
	}
}

func BenchmarkHandleSessionSkills20(b *testing.B) {
	reader := &atomicSkillReaderFixture{}
	service := &Service{skillReader: reader}
	record, snapshot := build20SkillsFixture(false)
	if _, err := service.sessionSkillDocuments(b.Context(), record, snapshot, "", ""); err != nil {
		b.Fatal(err)
	}
	before := reader.reads.Load()
	b.ResetTimer()
	for b.Loop() {
		docs, err := service.sessionSkillDocuments(b.Context(), record, snapshot, "", "")
		if err != nil || len(docs) != 20 {
			b.Fatalf("unexpected result: len=%d err=%v", len(docs), err)
		}
	}
	b.StopTimer()
	if reader.reads.Load() != before {
		b.Fatalf("warm skill catalog triggered %d storage reads, want 0", reader.reads.Load()-before)
	}
}
