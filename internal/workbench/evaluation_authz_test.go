package workbench

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

type authzWorkbenchTestStore struct {
	*fakeWorkbenchPersistenceStore
	orgUUID            string
	users              map[string]db.AdminUser
	workspaces         map[string]db.AdminWorkspace
	members            map[string]db.AdminWorkspaceMember
	revisions          map[string]WorkbenchRevisionRecord
	evaluations        map[string]WorkbenchEvaluationRecord
	evalWS             map[string]string
	listRevisionIDsErr error
}

func newAuthzWorkbenchTestStore(orgUUID string) *authzWorkbenchTestStore {
	return &authzWorkbenchTestStore{
		fakeWorkbenchPersistenceStore: &fakeWorkbenchPersistenceStore{prompts: map[string]WorkbenchPromptRecord{}},
		orgUUID:                       orgUUID,
		users:                         map[string]db.AdminUser{},
		workspaces:                    map[string]db.AdminWorkspace{},
		members:                       map[string]db.AdminWorkspaceMember{},
		revisions:                     map[string]WorkbenchRevisionRecord{},
		evaluations:                   map[string]WorkbenchEvaluationRecord{},
		evalWS:                        map[string]string{},
	}
}

func (s *authzWorkbenchTestStore) seedPrompt(record WorkbenchPromptRecord) {
	s.prompts[fakeWorkbenchPersistenceKey(record.OrgUUID, record.PromptUUID)] = record
}

func (s *authzWorkbenchTestStore) GetAdminUser(_ context.Context, orgUUID, userID string) (db.AdminUser, error) {
	if orgUUID != s.orgUUID {
		return db.AdminUser{}, db.ErrNotFound
	}
	user, ok := s.users[userID]
	if !ok {
		return db.AdminUser{}, db.ErrNotFound
	}
	return user, nil
}

func (s *authzWorkbenchTestStore) GetAdminWorkspace(_ context.Context, orgUUID, workspaceID string) (db.AdminWorkspace, error) {
	if orgUUID != s.orgUUID {
		return db.AdminWorkspace{}, db.ErrNotFound
	}
	for _, ws := range s.workspaces {
		if ws.UUID == workspaceID || ws.ExternalID == workspaceID || (workspaceID == "default" && ws.IsDefault) {
			return ws, nil
		}
	}
	return db.AdminWorkspace{}, db.ErrNotFound
}

func (s *authzWorkbenchTestStore) GetAdminWorkspaceMember(_ context.Context, orgUUID, workspaceExternalID, userExternalID string) (db.AdminWorkspaceMember, error) {
	if orgUUID != s.orgUUID {
		return db.AdminWorkspaceMember{}, db.ErrNotFound
	}
	member, ok := s.members[workspaceExternalID+"\x00"+userExternalID]
	if !ok {
		return db.AdminWorkspaceMember{}, db.ErrNotFound
	}
	return member, nil
}

func (s *authzWorkbenchTestStore) ListConsoleWorkspaces(_ context.Context, orgUUID string, _ bool) ([]ConsoleWorkspace, error) {
	if orgUUID != s.orgUUID {
		return nil, nil
	}
	out := make([]ConsoleWorkspace, 0, len(s.workspaces))
	for _, ws := range s.workspaces {
		out = append(out, ConsoleWorkspace{UUID: ws.UUID, ExternalID: ws.ExternalID, IsDefault: ws.IsDefault, Name: ws.Name})
	}
	return out, nil
}

func (s *authzWorkbenchTestStore) GetWorkbenchRevision(_ context.Context, orgUUID, promptUUID, revisionUUID string) (*WorkbenchRevisionRecord, error) {
	if orgUUID != s.orgUUID {
		return nil, ErrNotFound
	}
	rec, ok := s.revisions[revisionUUID]
	if !ok || rec.PromptUUID != promptUUID {
		return nil, ErrNotFound
	}
	return &rec, nil
}

func (s *authzWorkbenchTestStore) GetWorkbenchRevisionWorkspaceUUID(_ context.Context, orgUUID, revisionUUID string) (string, error) {
	if orgUUID != s.orgUUID {
		return "", ErrNotFound
	}
	rev, ok := s.revisions[revisionUUID]
	if !ok {
		return "", ErrNotFound
	}
	prompt, ok := s.prompts[fakeWorkbenchPersistenceKey(orgUUID, rev.PromptUUID)]
	if !ok {
		return "", ErrNotFound
	}
	return prompt.WorkspaceUUID, nil
}

func (s *authzWorkbenchTestStore) ListWorkbenchEvaluationRevisionIDs(_ context.Context, orgUUID, workspaceUUID, promptUUID string) ([]string, error) {
	if s.listRevisionIDsErr != nil {
		return nil, s.listRevisionIDsErr
	}
	if orgUUID != s.orgUUID || promptUUID == "" {
		return nil, nil
	}
	seen := map[string]bool{}
	var ids []string
	for _, eval := range s.evaluations {
		rev, ok := s.revisions[eval.RevisionUUID]
		if !ok {
			continue
		}
		prompt, ok := s.prompts[fakeWorkbenchPersistenceKey(orgUUID, rev.PromptUUID)]
		if !ok || prompt.WorkspaceUUID != workspaceUUID || prompt.PromptUUID != promptUUID {
			continue
		}
		if !seen[eval.RevisionUUID] {
			seen[eval.RevisionUUID] = true
			ids = append(ids, eval.RevisionUUID)
		}
	}
	return ids, nil
}

func (s *authzWorkbenchTestStore) GetWorkbenchEvaluationWorkspaceUUID(_ context.Context, orgUUID, evaluationUUID string) (string, error) {
	if orgUUID != s.orgUUID {
		return "", ErrNotFound
	}
	ws, ok := s.evalWS[evaluationUUID]
	if !ok {
		return "", ErrNotFound
	}
	return ws, nil
}

func (s *authzWorkbenchTestStore) ListWorkbenchEvaluations(_ context.Context, orgUUID, workspaceUUID, revisionUUID string) ([]WorkbenchEvaluationRecord, error) {
	if orgUUID != s.orgUUID {
		return nil, nil
	}
	var out []WorkbenchEvaluationRecord
	for _, eval := range s.evaluations {
		if eval.RevisionUUID == revisionUUID && s.evalWS[eval.EvaluationUUID] == workspaceUUID {
			out = append(out, eval)
		}
	}
	return out, nil
}

func (s *authzWorkbenchTestStore) GetWorkbenchEvaluation(_ context.Context, orgUUID, workspaceUUID, evaluationUUID string) (*WorkbenchEvaluationRecord, error) {
	if orgUUID != s.orgUUID {
		return nil, ErrNotFound
	}
	eval, ok := s.evaluations[evaluationUUID]
	if !ok || s.evalWS[evaluationUUID] != workspaceUUID {
		return nil, ErrNotFound
	}
	return &eval, nil
}

func (s *authzWorkbenchTestStore) UpsertWorkbenchEvaluation(_ context.Context, workspaceUUID string, record WorkbenchEvaluationRecord) error {
	if existingWS, exists := s.evalWS[record.EvaluationUUID]; exists && existingWS != workspaceUUID {
		return ErrNotFound
	}
	revWS, err := s.GetWorkbenchRevisionWorkspaceUUID(context.Background(), record.OrgUUID, record.RevisionUUID)
	if err != nil || revWS != workspaceUUID {
		return ErrNotFound
	}
	s.evaluations[record.EvaluationUUID] = record
	s.evalWS[record.EvaluationUUID] = workspaceUUID
	return nil
}

func (s *authzWorkbenchTestStore) DeleteWorkbenchEvaluation(_ context.Context, orgUUID, workspaceUUID, evaluationUUID string) (*WorkbenchEvaluationRecord, error) {
	if orgUUID != s.orgUUID {
		return nil, ErrNotFound
	}
	eval, ok := s.evaluations[evaluationUUID]
	if !ok || s.evalWS[evaluationUUID] != workspaceUUID {
		return nil, ErrNotFound
	}
	delete(s.evaluations, evaluationUUID)
	delete(s.evalWS, evaluationUUID)
	return &eval, nil
}

func TestWorkbenchEvaluationRoutesEnforceWorkspaceAuthorization(t *testing.T) {
	const (
		orgUUID      = "11111111-1111-4111-8111-111111111111"
		wsAUUID      = "22222222-2222-4222-8222-222222222221"
		wsBUUID      = "22222222-2222-4222-8222-222222222222"
		memberUUID   = "33333333-3333-4333-8333-333333333331"
		adminUUID    = "33333333-3333-4333-8333-333333333332"
		promptA      = "prompt-ws-a"
		promptB      = "prompt-ws-b"
		revA         = "rev-ws-a"
		revB         = "rev-ws-b-secret"
		evalA        = "eval-ws-a"
		evalB        = "eval-ws-b-secret"
		secretGolden = "CONFIDENTIAL-GOLDEN-ANSWER-WS-B"
	)

	store := newAuthzWorkbenchTestStore(orgUUID)
	store.users["user_member"] = db.AdminUser{UUID: memberUUID, ExternalID: "user_member", OrganizationUUID: orgUUID, Role: "user"}
	store.users["user_admin"] = db.AdminUser{UUID: adminUUID, ExternalID: "user_admin", OrganizationUUID: orgUUID, Role: "admin"}
	store.workspaces[wsAUUID] = db.AdminWorkspace{UUID: wsAUUID, ExternalID: "wrkspc_a", OrganizationUUID: orgUUID, Name: "Workspace A", IsDefault: true}
	store.workspaces[wsBUUID] = db.AdminWorkspace{UUID: wsBUUID, ExternalID: "wrkspc_b", OrganizationUUID: orgUUID, Name: "Restricted B", IsDefault: false}
	store.seedPrompt(WorkbenchPromptRecord{OrgUUID: orgUUID, PromptUUID: promptA, WorkspaceUUID: wsAUUID, WorkspaceDisplayID: "wrkspc_a", Name: "Prompt A"})
	store.seedPrompt(WorkbenchPromptRecord{OrgUUID: orgUUID, PromptUUID: promptB, WorkspaceUUID: wsBUUID, WorkspaceDisplayID: "wrkspc_b", Name: "Prompt B"})
	store.revisions[revA] = WorkbenchRevisionRecord{OrgUUID: orgUUID, PromptUUID: promptA, RevisionUUID: revA, Payload: map[string]any{"id": revA}}
	store.revisions[revB] = WorkbenchRevisionRecord{OrgUUID: orgUUID, PromptUUID: promptB, RevisionUUID: revB, Payload: map[string]any{"id": revB}}
	store.evaluations[evalA] = WorkbenchEvaluationRecord{
		OrgUUID: orgUUID, RevisionUUID: revA, EvaluationUUID: evalA,
		Payload: map[string]any{"id": evalA, "revision_id": revA, "golden_answer": "ws-a-answer"},
	}
	store.evalWS[evalA] = wsAUUID
	store.evaluations[evalB] = WorkbenchEvaluationRecord{
		OrgUUID: orgUUID, RevisionUUID: revB, EvaluationUUID: evalB,
		Payload: map[string]any{"id": evalB, "revision_id": revB, "golden_answer": secretGolden},
	}
	store.evalWS[evalB] = wsBUUID

	router := chi.NewRouter()
	router.Route("/api/organizations/{orgUuid}", func(r chi.Router) {
		newWorkbenchHandler(store, nil, nil).registerRoutes(r)
	})

	memberPrincipal := auth.Principal{
		UserUUID: memberUUID, UserExternalID: "user_member",
		OrganizationUUID: orgUUID, WorkspaceUUID: wsAUUID, WorkspaceExternalID: "wrkspc_a",
		WorkspaceAccess: auth.WorkspaceAccess{OrganizationRole: "user", Role: "workspace_user"},
	}
	adminPrincipal := auth.Principal{
		UserUUID: adminUUID, UserExternalID: "user_admin",
		OrganizationUUID: orgUUID, WorkspaceUUID: wsAUUID, WorkspaceExternalID: "wrkspc_a",
		WorkspaceAccess: auth.WorkspaceAccess{OrganizationRole: "admin", Role: "workspace_admin"},
	}
	send := func(principal auth.Principal, method, suffix, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/api/organizations/"+orgUUID+suffix, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Workspace-ID", "wrkspc_a")
		req = req.WithContext(auth.WithPrincipal(req.Context(), principal))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	t.Run("non-member is denied on all 8 evaluation routes for restricted workspace", func(t *testing.T) {
		attacks := []struct {
			name   string
			method string
			path   string
			body   string
		}{
			{"list", http.MethodGet, "/workbench/revisions/" + revB + "/evaluations/list", ""},
			{"create", http.MethodPost, "/workbench/revisions/" + revB + "/evaluations/create", `{"golden_answer":"injected"}`},
			{"save_completion", http.MethodPost, "/workbench/evaluations/" + evalB + "/save_completion", `{"completion_text":"tampered"}`},
			{"update_variables", http.MethodPost, "/workbench/evaluations/" + evalB + "/update_variables", `{"variable_values":{"x":"tampered"}}`},
			{"update_golden_answer", http.MethodPost, "/workbench/evaluations/" + evalB + "/update_golden_answer", `{"golden_answer":"tampered"}`},
			{"update_rating", http.MethodPost, "/workbench/evaluations/" + evalB + "/update_rating", `{"rating":1}`},
			{"post_delete", http.MethodPost, "/workbench/evaluations/" + evalB + "/delete", `{}`},
			{"delete", http.MethodDelete, "/workbench/evaluations/" + evalB, ""},
		}
		for _, attack := range attacks {
			t.Run(attack.name, func(t *testing.T) {
				rec := send(memberPrincipal, attack.method, attack.path, attack.body)
				if rec.Code != http.StatusForbidden {
					t.Fatalf("%s %s = %d, want 403: %s", attack.method, attack.path, rec.Code, rec.Body.String())
				}
				if strings.Contains(rec.Body.String(), secretGolden) {
					t.Fatalf("restricted golden answer leaked in response: %s", rec.Body.String())
				}
			})
		}
		preserved, ok := store.evaluations[evalB]
		if !ok || preserved.Payload["golden_answer"] != secretGolden {
			t.Fatalf("restricted workspace evaluation was modified or deleted: %+v", preserved)
		}
	})

	t.Run("unknown revision and evaluation fail closed", func(t *testing.T) {
		for _, tc := range []struct{ method, path string }{
			{http.MethodGet, "/workbench/revisions/rev-nonexistent/evaluations/list"},
			{http.MethodPost, "/workbench/revisions/rev-nonexistent/evaluations/create"},
			{http.MethodPost, "/workbench/evaluations/eval-nonexistent/update_rating"},
			{http.MethodDelete, "/workbench/evaluations/eval-nonexistent"},
		} {
			rec := send(memberPrincipal, tc.method, tc.path, `{}`)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("%s %s = %d, want 403", tc.method, tc.path, rec.Code)
			}
		}
	})

	t.Run("prompt revisions endpoint returns store error instead of local fallback", func(t *testing.T) {
		store.listRevisionIDsErr = errors.New("db unavailable")
		defer func() { store.listRevisionIDsErr = nil }()
		rec := send(memberPrincipal, http.MethodGet, "/workbench/prompts/"+promptA+"/revisions", "")
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("failing store status = %d, want 500: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("prompt revisions endpoint does not leak restricted workspace revision IDs", func(t *testing.T) {
		rec := send(memberPrincipal, http.MethodGet, "/workbench/prompts/"+promptA+"/revisions", "")
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), revB) {
			t.Fatalf("revisions response leaked restricted workspace revision ID %q: %s", revB, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), revA) {
			t.Fatalf("revisions response missing authorized revision ID %q: %s", revA, rec.Body.String())
		}
	})

	t.Run("authorized member accesses own workspace evaluations cleanly", func(t *testing.T) {
		listRec := send(memberPrincipal, http.MethodGet, "/workbench/revisions/"+revA+"/evaluations/list", "")
		if listRec.Code != http.StatusOK || !strings.Contains(listRec.Body.String(), evalA) {
			t.Fatalf("own workspace list = %d: %s", listRec.Code, listRec.Body.String())
		}
		createRec := send(memberPrincipal, http.MethodPost, "/workbench/revisions/"+revA+"/evaluations/create", `{"golden_answer":"created-in-a"}`)
		if createRec.Code != http.StatusOK {
			t.Fatalf("own workspace create = %d: %s", createRec.Code, createRec.Body.String())
		}
		var created map[string]any
		if err := json.Unmarshal(createRec.Body.Bytes(), &created); err != nil {
			t.Fatal(err)
		}
		createdID, _ := created["id"].(string)
		updateRec := send(memberPrincipal, http.MethodPost, "/workbench/evaluations/"+createdID+"/update_rating", `{"rating":5}`)
		if updateRec.Code != http.StatusOK {
			t.Fatalf("own workspace update = %d: %s", updateRec.Code, updateRec.Body.String())
		}
		deleteRec := send(memberPrincipal, http.MethodDelete, "/workbench/evaluations/"+createdID, "")
		if deleteRec.Code != http.StatusOK {
			t.Fatalf("own workspace delete = %d: %s", deleteRec.Code, deleteRec.Body.String())
		}
	})

	t.Run("org admin accesses restricted workspace evaluations cleanly", func(t *testing.T) {
		rec := send(adminPrincipal, http.MethodGet, "/workbench/revisions/"+revB+"/evaluations/list", "")
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), secretGolden) {
			t.Fatalf("admin list restricted = %d: %s", rec.Code, rec.Body.String())
		}
	})
}

func TestWorkbenchLocalRevisionFallbackFiltersByPrompt(t *testing.T) {
	const (
		orgUUID = "44444444-4444-4444-8444-444444444444"
		wsUUID  = "55555555-5555-4555-8555-555555555555"
		prompt1 = "local-prompt-1"
		prompt2 = "local-prompt-2"
	)
	router := chi.NewRouter()
	router.Route("/api/organizations/{orgUuid}", func(r chi.Router) {
		newWorkbenchHandler(nil, nil, nil).registerRoutes(r)
	})
	principal := auth.Principal{
		OrganizationUUID: orgUUID, WorkspaceUUID: wsUUID, WorkspaceExternalID: "wrkspc_local",
		WorkspaceAccess: auth.WorkspaceAccess{OrganizationRole: "user", Role: "workspace_user"},
	}
	send := func(method, suffix, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/api/organizations/"+orgUUID+suffix, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(auth.WithPrincipal(req.Context(), principal))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	createRevAndEval := func(promptID, label string) string {
		revRec := send(http.MethodPost, "/workbench/prompts/"+promptID+"/revisions", `{"system":"`+label+`"}`)
		if revRec.Code != http.StatusOK {
			t.Fatalf("create revision %s = %d: %s", promptID, revRec.Code, revRec.Body.String())
		}
		var rev map[string]any
		if err := json.Unmarshal(revRec.Body.Bytes(), &rev); err != nil {
			t.Fatal(err)
		}
		revID, _ := rev["id"].(string)
		evalRec := send(http.MethodPost, "/workbench/revisions/"+revID+"/evaluations/create", `{"golden_answer":"`+label+`"}`)
		if evalRec.Code != http.StatusOK {
			t.Fatalf("create eval %s = %d: %s", promptID, evalRec.Code, evalRec.Body.String())
		}
		return revID
	}

	rev1 := createRevAndEval(prompt1, "p1")
	rev2 := createRevAndEval(prompt2, "p2")

	list1 := send(http.MethodGet, "/workbench/prompts/"+prompt1+"/revisions", "")
	if list1.Code != http.StatusOK {
		t.Fatalf("list prompt1 revisions = %d: %s", list1.Code, list1.Body.String())
	}
	if !strings.Contains(list1.Body.String(), rev1) {
		t.Fatalf("prompt1 revisions missing %q: %s", rev1, list1.Body.String())
	}
	if strings.Contains(list1.Body.String(), rev2) {
		t.Fatalf("prompt1 local fallback leaked prompt2 revision %q: %s", rev2, list1.Body.String())
	}
}
