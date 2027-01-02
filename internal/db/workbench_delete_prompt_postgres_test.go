//go:build integration

package db

import (
	"os"
	"reflect"
	"testing"
	"uuid"

	"github.com/superduck-ai/open-managed-agents/internal/platform"
	"github.com/superduck-ai/yourbatis"
)

func TestDeleteWorkbenchPromptPreservesSiblingsPostgres(t *testing.T) {
	databaseURL := os.Getenv("TEST_MIGRATION_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("TEST_MIGRATION_DATABASE_URL is not set")
	}
	ctx, database, provider := newIsolatedMigrationTestDatabase(t, databaseURL)
	if _, err := provider.Up(ctx); err != nil {
		t.Fatal(err)
	}
	storeDB := &DB{mapperDB: yourbatis.NewDB(database, yourbatis.DialectPostgres)}

	orgA := uuid.NewV4().String()
	orgB := uuid.NewV4().String()
	ws1 := uuid.NewV4().String()
	ws2 := uuid.NewV4().String()
	wsOther := uuid.NewV4().String()

	type promptFixture struct {
		orgUUID      string
		wsUUID       string
		wsDisplayID  string
		promptUUID   string
		revisionUUID string
		evalUUID     string
		kvKey        string
		kvValue      string
		evalScore    float64
	}
	fixtures := []promptFixture{
		{orgA, ws1, "ws_1", "prompt_a", "rev_a", "eval_a", "model", "model-a", 1},
		{orgA, ws2, "ws_2", "prompt_b", "rev_b", "eval_b", "model", "model-b", 5},
		{orgB, wsOther, "ws_other", "prompt_c", "rev_c", "eval_c", "model", "model-c", 3},
	}
	for _, fx := range fixtures {
		rev := fx.revisionUUID
		if _, err := storeDB.UpsertWorkbenchPrompt(ctx, platform.WorkbenchPromptRecord{
			OrgUUID:            fx.orgUUID,
			PromptUUID:         fx.promptUUID,
			WorkspaceUUID:      fx.wsUUID,
			WorkspaceDisplayID: fx.wsDisplayID,
			Name:               fx.promptUUID,
			LatestRevisionUUID: &rev,
		}); err != nil {
			t.Fatal(err)
		}
		if err := storeDB.UpsertWorkbenchRevision(ctx, platform.WorkbenchRevisionRecord{
			OrgUUID:      fx.orgUUID,
			PromptUUID:   fx.promptUUID,
			RevisionUUID: fx.revisionUUID,
			Payload:      map[string]any{"prompt": fx.promptUUID},
		}); err != nil {
			t.Fatal(err)
		}
		if err := storeDB.UpsertWorkbenchKV(ctx, platform.WorkbenchKVRecord{
			OrgUUID:    fx.orgUUID,
			PromptUUID: fx.promptUUID,
			Key:        fx.kvKey,
			Value:      fx.kvValue,
		}); err != nil {
			t.Fatal(err)
		}
		if err := storeDB.UpsertWorkbenchEvaluation(ctx, platform.WorkbenchEvaluationRecord{
			OrgUUID:        fx.orgUUID,
			RevisionUUID:   fx.revisionUUID,
			EvaluationUUID: fx.evalUUID,
			Payload:        map[string]any{"id": fx.evalUUID, "revision_id": fx.revisionUUID, "rating": fx.evalScore},
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := storeDB.AppendWorkbenchGeneratedTestCase(ctx, orgA, map[string]any{"query": "keep-org-a"}); err != nil {
		t.Fatal(err)
	}
	if err := storeDB.AppendWorkbenchGeneratedTestCase(ctx, orgB, map[string]any{"query": "keep-org-b"}); err != nil {
		t.Fatal(err)
	}

	if err := storeDB.DeleteWorkbenchPromptState(ctx, orgA, "prompt_missing", ws1, "ws_1"); err != nil {
		t.Fatalf("delete missing prompt: %v", err)
	}
	if _, err := storeDB.GetWorkbenchPrompt(ctx, orgA, "prompt_missing"); err != platform.ErrNotFound {
		t.Fatalf("deleting missing prompt created tombstone: err = %v", err)
	}

	if err := storeDB.DeleteWorkbenchPromptState(ctx, orgA, "prompt_a", ws1, "ws_1"); err != nil {
		t.Fatalf("delete prompt_a: %v", err)
	}
	if err := storeDB.DeleteWorkbenchPromptState(ctx, orgA, "prompt_a", ws1, "ws_1"); err != nil {
		t.Fatalf("repeat delete prompt_a: %v", err)
	}

	if evalsA, err := storeDB.ListWorkbenchEvaluations(ctx, orgA, "rev_a"); err != nil || len(evalsA) != 0 {
		t.Fatalf("deleted prompt_a evaluations = %+v, err = %v; want empty", evalsA, err)
	}
	if _, err := storeDB.GetWorkbenchRevision(ctx, orgA, "prompt_a", "rev_a"); err != platform.ErrNotFound {
		t.Fatalf("deleted prompt_a revision err = %v, want ErrNotFound", err)
	}
	if _, err := storeDB.GetWorkbenchKV(ctx, orgA, "prompt_a", "model"); err != platform.ErrNotFound {
		t.Fatalf("deleted prompt_a KV err = %v, want ErrNotFound", err)
	}

	for _, surviving := range fixtures[1:] {
		evals, err := storeDB.ListWorkbenchEvaluations(ctx, surviving.orgUUID, surviving.revisionUUID)
		if err != nil || len(evals) != 1 {
			t.Fatalf("sibling %s evaluations = %+v, err = %v; want 1 preserved", surviving.promptUUID, evals, err)
		}
		wantPayload := map[string]any{"id": surviving.evalUUID, "revision_id": surviving.revisionUUID, "rating": surviving.evalScore}
		if !reflect.DeepEqual(evals[0].Payload, wantPayload) {
			t.Fatalf("sibling %s payload = %#v, want %#v", surviving.promptUUID, evals[0].Payload, wantPayload)
		}
		kv, err := storeDB.GetWorkbenchKV(ctx, surviving.orgUUID, surviving.promptUUID, surviving.kvKey)
		if err != nil || kv.Value != surviving.kvValue {
			t.Fatalf("sibling %s KV = %+v, err = %v", surviving.promptUUID, kv, err)
		}
	}

	consumedA, ok, err := storeDB.TakeWorkbenchGeneratedTestCase(ctx, orgA, map[string]any{"query": ""})
	if err != nil || !ok || consumedA["query"] != "keep-org-a" {
		t.Fatalf("orgA generated test case lost: %+v, ok=%v, err=%v", consumedA, ok, err)
	}
	consumedB, ok, err := storeDB.TakeWorkbenchGeneratedTestCase(ctx, orgB, map[string]any{"query": ""})
	if err != nil || !ok || consumedB["query"] != "keep-org-b" {
		t.Fatalf("orgB generated test case lost: %+v, ok=%v, err=%v", consumedB, ok, err)
	}
}
