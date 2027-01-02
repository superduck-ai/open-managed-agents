package workbench

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
)

func TestDeletePromptLocalCachePreservesSiblingEvaluationsAndQueue(t *testing.T) {
	orgUUID := "org-delete-isolation-test"
	makeReq := func() *http.Request {
		r := httptest.NewRequest(http.MethodDelete, "/api/organizations/"+orgUUID+"/prompts/prompt_a", nil)
		rctx := chi.NewRouteContext()
		rctx.URLParams.Add("orgUuid", orgUUID)
		return r.WithContext(context.WithValue(r.Context(), chi.RouteCtxKey, rctx))
	}

	req := makeReq()
	h := &workbenchHandler{}

	workbenchLocalRevisions.Store(workbenchRevisionStoreKey(req, "prompt_a", "rev_a"), map[string]any{"uuid": "rev_a"})
	workbenchLocalRevisions.Store(workbenchRevisionStoreKey(req, "prompt_b", "rev_b"), map[string]any{"uuid": "rev_b"})
	workbenchLocalLatestRevisionIDs.Store(workbenchPromptStoreKey(req, "prompt_a"), "rev_a")
	workbenchLocalLatestRevisionIDs.Store(workbenchPromptStoreKey(req, "prompt_b"), "rev_b")
	if err := h.storeEvaluation(req, map[string]any{"id": "eval_a", "revision_id": "rev_a", "rating": 1}); err != nil {
		t.Fatal(err)
	}
	if err := h.storeEvaluation(req, map[string]any{"id": "eval_b", "revision_id": "rev_b", "rating": 5}); err != nil {
		t.Fatal(err)
	}
	workbenchLocalGeneratedTestCases.Store(workbenchGeneratedTestCaseStoreKey(req), []map[string]any{{"query": "keep"}})
	t.Cleanup(func() {
		workbenchDeleteMapStringPrefix(&workbenchLocalRevisions, orgUUID+"\x00")
		workbenchDeleteMapStringPrefix(&workbenchLocalLatestRevisionIDs, orgUUID+"\x00")
		workbenchDeleteMapStringPrefix(&workbenchLocalDeletedPrompts, orgUUID+"\x00")
		workbenchDeleteMapStringPrefix(&workbenchLocalEvaluations, orgUUID+"\x00")
		workbenchLocalGeneratedTestCases.Delete(workbenchGeneratedTestCaseStoreKey(req))
	})

	if err := h.deletePrompt(req, "prompt_a"); err != nil {
		t.Fatalf("deletePrompt(prompt_a): %v", err)
	}

	if evalsA := h.storedEvaluationMaps(req, "rev_a"); len(evalsA) != 0 {
		t.Fatalf("deleted prompt_a cached evaluations = %+v, want empty", evalsA)
	}
	evalsB := h.storedEvaluationMaps(req, "rev_b")
	if len(evalsB) != 1 || evalsB[0]["id"] != "eval_b" {
		t.Fatalf("sibling prompt_b cached evaluations = %+v, want [eval_b]", evalsB)
	}
	if _, ok := workbenchLocalGeneratedTestCases.Load(workbenchGeneratedTestCaseStoreKey(req)); !ok {
		t.Fatal("deleting prompt_a cleared org-wide generated test case cache")
	}
}
