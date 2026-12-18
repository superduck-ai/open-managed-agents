package deployments

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/secrets"
	localkeys "github.com/superduck-ai/open-managed-agents/internal/secrets/local"
	"github.com/superduck-ai/open-managed-agents/internal/sessionresource"
)

func TestSessionResourcesFromDeploymentRejectsInvalidSecrets(t *testing.T) {
	_, err := sessionResourcesFromDeployment("ses_test", db.Deployment{ResourceSecrets: json.RawMessage(`[]`)}, time.Time{}, nil)
	if err == nil {
		t.Fatal("sessionResourcesFromDeployment() error = nil")
	}
}

func TestSessionResourcesFromDeploymentRejectsNullResource(t *testing.T) {
	_, err := sessionResourcesFromDeployment("ses_test", db.Deployment{Resources: json.RawMessage(`[null]`)}, time.Time{}, nil)
	if err == nil {
		t.Fatal("sessionResourcesFromDeployment() error = nil")
	}
}

func TestNormalizeDeploymentResourcesRejectsGitURLWithoutSuffix(t *testing.T) {
	handler := &Handler{}
	request := httptest.NewRequest(http.MethodPost, "/v1/deployments", nil)
	for _, test := range []struct{ name, url string }{
		{name: "missing .git suffix", url: "https://github.com/example/repo"},
		{name: "trailing slash after .git", url: "https://github.com/example/repo.git/"},
	} {
		t.Run(test.name, func(t *testing.T) {
			resources := json.RawMessage(`[{"type":"github_repository","url":"` + test.url + `"}]`)
			if _, _, err := handler.normalizeResources(request, auth.Principal{}, resources, nil); err == nil || !strings.Contains(err.Error(), "ending in .git") {
				t.Fatalf("normalizeResources() error = %v, want .git suffix validation", err)
			}
		})
	}
}

func TestNormalizeDeploymentResourcesAcceptsGitURLWithSuffix(t *testing.T) {
	handler := &Handler{}
	request := httptest.NewRequest(http.MethodPost, "/v1/deployments", nil)
	resources := json.RawMessage(`[{"type":"github_repository","url":"https://github.com/example/repo.git"}]`)
	payload, _, err := handler.normalizeResources(request, auth.Principal{}, resources, nil)
	if err != nil {
		t.Fatalf("normalizeResources() error = %v", err)
	}
	var stored []deploymentResourcePayload
	if err := json.Unmarshal(payload, &stored); err != nil || len(stored) != 1 || stored[0].URL != "https://github.com/example/repo.git" {
		t.Fatalf("stored resources = %s, want exact .git URL", payload)
	}
}

func TestSessionResourcesFromDeploymentSnapshotsMemoryStores(t *testing.T) {
	resources, err := sessionResourcesFromDeployment("ses_test", db.Deployment{
		OrganizationUUID: "org",
		WorkspaceUUID:    "ws",
		Resources: json.RawMessage(`[
			{"type":"github_repository","url":"https://github.com/example/repo.git","mount_path":"/workspace/repo"},
			{"type":"memory_store","memory_store_id":"memstore_one","access":"read_only","instructions":"keep notes"}
		]`),
	}, time.Time{}, map[string]db.MemoryStore{
		"memstore_one": {
			ExternalID:  "memstore_one",
			Name:        "Product Docs-Draft!!",
			Description: "personal taste",
		},
	})
	if err != nil {
		t.Fatalf("sessionResourcesFromDeployment() error = %v", err)
	}
	if len(resources) != 2 {
		t.Fatalf("resources = %d, want 2", len(resources))
	}
	github := resources[0].Resource.GitHubRepository
	if github == nil || github.URL != "https://github.com/example/repo.git" || github.MountPath != "/workspace/repo" || resources[0].Resource.ExternalID == "" {
		t.Fatalf("github resource = %#v", resources[0].Resource)
	}
	memory := resources[1].Resource.MemoryStore
	if memory == nil || memory.ExternalID != "memstore_one" || memory.Access == nil || *memory.Access != "read_only" || memory.Instructions == nil || *memory.Instructions != "keep notes" || memory.Name == nil || *memory.Name != "Product Docs-Draft!!" || memory.Description == nil || *memory.Description != "personal taste" || memory.MountPath == nil || *memory.MountPath != "/mnt/memory/product-docs-draft" {
		t.Fatalf("memory resource = %#v", memory)
	}

}

func TestSessionResourcesFromDeploymentRejectsMalformedMemoryFields(t *testing.T) {
	stores := map[string]db.MemoryStore{
		"memstore_one": {ExternalID: "memstore_one", Name: "notes"},
	}
	for _, test := range []struct {
		name        string
		resource    string
		wantErr     error
		wantMessage string
	}{
		{
			name:     "access is not a string",
			resource: `{"type":"memory_store","memory_store_id":"memstore_one","access":7}`,
			wantErr:  sessionresource.ErrMemoryStoreAccess,
		},
		{
			name:     "access is an unknown value",
			resource: `{"type":"memory_store","memory_store_id":"memstore_one","access":"write"}`,
			wantErr:  sessionresource.ErrMemoryStoreAccess,
		},
		{
			name:        "memory_store_id is missing",
			resource:    `{"type":"memory_store","access":"read_only"}`,
			wantMessage: "memory_store_id",
		},
		{
			name:        "instructions is not a string",
			resource:    `{"type":"memory_store","memory_store_id":"memstore_one","instructions":7}`,
			wantMessage: "instructions",
		},
		{
			name:        "store was not loaded for snapshot",
			resource:    `{"type":"memory_store","memory_store_id":"memstore_missing"}`,
			wantMessage: "memory store not found",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := sessionResourcesFromDeployment("ses_test", db.Deployment{
				OrganizationUUID: "org",
				WorkspaceUUID:    "ws",
				Resources:        json.RawMessage("[" + test.resource + "]"),
			}, time.Time{}, stores)
			if err == nil {
				t.Fatal("sessionResourcesFromDeployment() error = nil, want rejection")
			}
			if test.wantErr != nil && !errors.Is(err, test.wantErr) {
				t.Fatalf("error = %v, want %v", err, test.wantErr)
			}
			if test.wantMessage != "" && !strings.Contains(err.Error(), test.wantMessage) {
				t.Fatalf("error = %v, want it to mention %q", err, test.wantMessage)
			}
		})
	}
}

func TestSessionResourcesFromDeploymentDefaultsAbsentMemoryAccess(t *testing.T) {
	resources, err := sessionResourcesFromDeployment("ses_test", db.Deployment{
		OrganizationUUID: "org",
		WorkspaceUUID:    "ws",
		Resources:        json.RawMessage(`[{"type":"memory_store","memory_store_id":"memstore_one"}]`),
	}, time.Time{}, map[string]db.MemoryStore{
		"memstore_one": {ExternalID: "memstore_one", Name: "notes"},
	})
	if err != nil {
		t.Fatalf("sessionResourcesFromDeployment() error = %v", err)
	}
	memory := resources[0].Resource.MemoryStore
	if memory == nil || memory.Access == nil || *memory.Access != "read_write" {
		t.Fatalf("memory = %#v", memory)
	}

}

func TestSessionResourcesFromDeploymentRejectsPlaintextToken(t *testing.T) {
	_, err := sessionResourcesFromDeployment("ses_test", db.Deployment{
		Resources:       json.RawMessage(`[{"type":"github_repository","url":"https://git.example.com/team/repo.git","mount_path":"/workspace/repo"}]`),
		ResourceSecrets: json.RawMessage(`{"0":{"authorization_token":"legacy"}}`),
	}, time.Time{}, nil)
	if err == nil {
		t.Fatal("plaintext token was copied into a session")
	}
}

func TestSessionResourcesFromDeploymentCopiesEncryptedToken(t *testing.T) {
	serviceProvider, err := localkeys.New(localkeys.KeyMaterial{KEK: make([]byte, 32)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	service := secrets.NewService(serviceProvider)
	binding := secrets.ResourceBinding{OrganizationUUID: "org", WorkspaceUUID: "ws"}
	encrypted, err := sessionresource.EncryptGitToken(context.Background(), service, binding, "git-token")
	if err != nil {
		t.Fatal(err)
	}
	deployment := db.Deployment{
		OrganizationUUID: "org", WorkspaceUUID: "ws",
		Resources:       json.RawMessage(`[{"type":"github_repository","url":"https://git.example.com/team/repo.git","mount_path":"/workspace/repo"}]`),
		ResourceSecrets: append(append([]byte(`{"0":`), encrypted...), '}'),
	}
	for _, sessionID := range []string{"ses_one", "ses_two"} {
		resources, err := sessionResourcesFromDeployment(sessionID, deployment, time.Time{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(resources) != 1 {
			t.Fatalf("resource count=%d", len(resources))
		}
		resource := resources[0].Resource
		if resource.SessionExternalID != sessionID || string(resource.SecretPayload) != string(encrypted) {
			t.Fatal("deployment did not copy the encrypted token into the requested session")
		}
		token, err := sessionresource.DecryptGitToken(context.Background(), service, binding, resource.SecretPayload)
		if err != nil || token != "git-token" {
			t.Fatalf("copied token could not be opened: %v", err)
		}
	}
}

func TestDeploymentResponseUsesEmptyDescription(t *testing.T) {
	response, err := json.Marshal(deploymentResponse{})
	if err != nil || !strings.Contains(string(response), `"description":""`) {
		t.Fatalf("deployment response = %s, error = %v", response, err)
	}
}

func TestDeploymentRunResponseBuildsOfficialTriggerContext(t *testing.T) {
	manual, err := responseFromRun(db.DeploymentRun{TriggerType: "manual"})
	if err != nil {
		t.Fatalf("responseFromRun(manual): %v", err)
	}
	if manual.TriggerContext.Type != "manual" || manual.TriggerContext.ScheduledAt != "" {
		t.Fatalf("manual trigger context = %+v", manual.TriggerContext)
	}

	scheduledAt := time.Date(2026, time.August, 6, 14, 20, 0, 0, time.UTC)
	scheduled, err := responseFromRun(db.DeploymentRun{TriggerType: "schedule", ScheduledAt: &scheduledAt})
	if err != nil {
		t.Fatalf("responseFromRun(schedule): %v", err)
	}
	if scheduled.TriggerContext.Type != "schedule" || scheduled.TriggerContext.ScheduledAt != "2026-08-06T14:20:00Z" {
		t.Fatalf("schedule trigger context = %+v", scheduled.TriggerContext)
	}
}

func TestScheduleResponseKeepsInvalidStoredCron(t *testing.T) {
	response := scheduleResponse(
		json.RawMessage(`{"type":"cron","expression":"bad","timezone":"UTC"}`),
		nil,
		time.Now(),
		false,
	)
	if response == nil || response.Expression != "bad" || len(response.UpcomingRunsAt) != 0 {
		t.Fatalf("scheduleResponse() = %+v", response)
	}
}

func TestDeploymentResponseShowsUpcomingRunsWhilePaused(t *testing.T) {
	response, err := responseFromDeployment(db.Deployment{
		ExternalID: "deployment_test",
		Status:     "paused",
		Schedule:   json.RawMessage(`{"type":"cron","expression":"0 9 * * *","timezone":"UTC"}`),
	}, time.Date(2026, time.August, 19, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("responseFromDeployment() error = %v", err)
	}
	if response.Schedule == nil || len(response.Schedule.UpcomingRunsAt) != upcomingRunCount {
		t.Fatalf("paused upcoming_runs_at = %#v", response.Schedule)
	}
	if response.Schedule.UpcomingRunsAt[0] != "2026-08-19T09:00:00Z" {
		t.Fatalf("paused upcoming_runs_at[0] = %q", response.Schedule.UpcomingRunsAt[0])
	}
}

func TestDeploymentResourcesResponse(t *testing.T) {
	t.Run("rejects invalid stored resources", func(t *testing.T) {
		if _, err := deploymentResourcesResponse(json.RawMessage(`{"type":"file"}`)); err == nil {
			t.Fatal("deploymentResourcesResponse() error = nil")
		}
	})

	t.Run("removes internal and write-only fields", func(t *testing.T) {
		response, err := deploymentResourcesResponse(json.RawMessage(`[
			{"type":"file","file_id":"file_default","source":"/uploads","mount_path":"/file_default","_oma_mount_path_defaulted":true},
			{"type":"github_repository","url":"https://github.com/example/repo.git","authorization_token":"secret"}
		]`))
		if err != nil {
			t.Fatalf("deploymentResourcesResponse() error = %v", err)
		}
		if strings.Contains(string(response), "source") || strings.Contains(string(response), "authorization_token") || strings.Contains(string(response), deploymentMountPathDefaulted) {
			t.Fatalf("response leaks internal fields: %s", response)
		}
	})

	t.Run("maps every file mount path into the uploads namespace", func(t *testing.T) {
		response, err := deploymentResourcesResponse(json.RawMessage(`[
			{"type":"file","file_id":"file_default","source":"/uploads","mount_path":"/file_default","_oma_mount_path_defaulted":true},
			{"type":"file","file_id":"file_explicit","source":"/uploads","mount_path":"/file_explicit","_oma_mount_path_defaulted":false},
			{"type":"file","file_id":"file_legacy_explicit","source":"/uploads","mount_path":"/file_legacy_explicit"}
		]`))
		if err != nil {
			t.Fatalf("deploymentResourcesResponse() error = %v", err)
		}
		if !strings.Contains(string(response), `"mount_path":"/uploads/file_default"`) {
			t.Fatalf("default mount path is not public: %s", response)
		}
		if !strings.Contains(string(response), `"mount_path":"/uploads/file_explicit"`) {
			t.Fatalf("explicit mount path is not mapped into uploads: %s", response)
		}
		if !strings.Contains(string(response), `"mount_path":"/uploads/file_legacy_explicit"`) {
			t.Fatalf("unmarked mount path is not mapped into uploads: %s", response)
		}
	})
}

func TestPatchDeploymentMetadata(t *testing.T) {
	t.Run("rejects top-level null", func(t *testing.T) {
		if _, err := patchDeploymentMetadata(json.RawMessage(`{"old":"value"}`), json.RawMessage(`null`)); err == nil {
			t.Fatal("patchDeploymentMetadata() error = nil")
		}
	})

	t.Run("rejects non-string values", func(t *testing.T) {
		if _, err := patchDeploymentMetadata(json.RawMessage(`{"old":"value"}`), json.RawMessage(`{"new":1}`)); err == nil {
			t.Fatal("patchDeploymentMetadata() error = nil")
		}
	})

	t.Run("upserts empty strings and deletes only null values", func(t *testing.T) {
		patched, err := patchDeploymentMetadata(
			json.RawMessage(`{"delete":"value","keep":"value"}`),
			json.RawMessage(`{"delete":null,"empty":""}`),
		)
		if err != nil {
			t.Fatalf("patchDeploymentMetadata() error = %v", err)
		}
		if strings.Contains(string(patched), `"delete"`) || !strings.Contains(string(patched), `"empty":""`) || !strings.Contains(string(patched), `"keep":"value"`) {
			t.Fatalf("patched metadata = %s", patched)
		}
	})
}

func TestNormalizeInitialEvents(t *testing.T) {
	tests := []struct {
		name string
		raw  string
	}{
		{
			name: "standalone system message",
			raw:  `[{"type":"system.message","content":[{"type":"text","text":"context"}]}]`,
		},
		{
			name: "duplicate system messages",
			raw:  `[{"type":"user.message","content":[{"type":"text","text":"first"}]},{"type":"system.message","content":[{"type":"text","text":"context"}]},{"type":"system.message","content":[{"type":"text","text":"duplicate"}]}]`,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if _, err := normalizeInitialEvents(json.RawMessage(test.raw)); err == nil {
				t.Fatal("normalizeInitialEvents() error = nil")
			}
		})
	}

	for _, tc := range []struct {
		name string
		raw  string
	}{
		{
			name: "system message before user message",
			raw:  `[{"type":"system.message","content":[{"type":"text","text":"context"}]},{"type":"user.message","content":[{"type":"text","text":"hello"}]}]`,
		},
		{
			name: "final system message after user message",
			raw:  `[{"type":"user.message","content":[{"type":"text","text":"hello"}]},{"type":"system.message","content":[{"type":"text","text":"context"}]}]`,
		},
		{
			name: "system message between user messages",
			raw:  `[{"type":"user.message","content":[{"type":"text","text":"first"}]},{"type":"system.message","content":[{"type":"text","text":"context"}]},{"type":"user.message","content":[{"type":"text","text":"second"}]}]`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := normalizeInitialEvents(json.RawMessage(tc.raw)); err != nil {
				t.Fatalf("normalizeInitialEvents() error = %v", err)
			}
		})
	}
}

func TestDeploymentAPIContractAcceptsValidAnthropicVersions(t *testing.T) {
	for _, tc := range []struct {
		name    string
		version string
		beta    string
		want    bool
	}{
		{name: "2023-06-01", version: "2023-06-01", beta: managedAgentsBeta, want: true},
		{name: "2026-10-21", version: "2026-10-21", beta: managedAgentsBeta, want: true},
		{name: "missing version", version: "", beta: managedAgentsBeta, want: false},
		{name: "malformed version", version: "not-a-date", beta: managedAgentsBeta, want: false},
		{name: "missing beta", version: "2026-10-21", beta: "", want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodGet, "/v1/deployments", nil)
			if err != nil {
				t.Fatal(err)
			}
			if tc.version != "" {
				req.Header.Set("anthropic-version", tc.version)
			}
			if tc.beta != "" {
				req.Header.Set("anthropic-beta", tc.beta)
			}
			if got := deploymentAPIContractEnabled(req); got != tc.want {
				t.Fatalf("deploymentAPIContractEnabled() = %t, want %t", got, tc.want)
			}
		})
	}
}
