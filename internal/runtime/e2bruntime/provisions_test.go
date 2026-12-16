package e2bruntime

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

func TestVisitProvisionSandboxes(t *testing.T) {
	record := db.EnvironmentSandbox{WorkspaceUUID: uuid.NewString(), UUID: uuid.NewString()}
	provision := uuid.NewString()
	original := Resolution{Metadata: map[string]string{"environment_id": "env"}}
	tagged := original.WithProvision(record, provision)
	if original.Metadata[provisionMarker] != "" || tagged.Metadata["environment_id"] != "env" {
		t.Fatal("metadata overwritten")
	}
	type entry struct {
		ID       string            `json:"sandboxID"`
		Metadata map[string]string `json:"metadata"`
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		if r.Method != "GET" || r.URL.Path != "/v2/sandboxes" || query.Get("metadata") != provisionMarker+"=v1" || !slices.Equal(query["state"], []string{"running", "paused"}) || r.Header.Get("Authorization") != "Bearer test-token" {
			t.Errorf("incorrect provider query %s", r.URL)
		}
		page := []entry{{"paused", tagged.Metadata}}
		if query.Get("nextToken") == "" {
			w.Header().Set("x-next-token", "next")
			page = []entry{{"untagged", original.Metadata}, {"invalid", map[string]string{provisionMarker: "v1"}}, {"running", tagged.Metadata}}
		}
		if err := json.NewEncoder(w).Encode(page); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	provider := NewProvider(config.E2BConfig{APIKey: "e2b_0000000000000000000000000000000000000000", APIURL: server.URL, AccessToken: "test-token", RequestTimeout: time.Second})
	failed := errors.New("kill failed")
	var ids []string
	err := provider.VisitProvisionSandboxes(t.Context(), func(c db.HarnessSandboxCreation) error {
		if c.WorkspaceUUID != record.WorkspaceUUID || c.SandboxUUID != record.UUID || c.ProvisionUUID != provision {
			t.Fatalf("wrong correlation %+v", c)
		}
		ids = append(ids, c.ProviderSandboxID)
		if c.ProviderSandboxID == "running" {
			return failed
		}
		return nil
	})
	if !errors.Is(err, failed) || !slices.Equal(ids, []string{"running", "paused"}) {
		t.Fatalf("visited %v, err %v", ids, err)
	}
}

func TestProvisionDiscoveryAfterClientRestart(t *testing.T) {
	record := db.EnvironmentSandbox{WorkspaceUUID: uuid.NewString(), UUID: uuid.NewString()}
	provision := uuid.NewString()
	type sandboxPayload struct {
		ID       string            `json:"sandboxID"`
		Metadata map[string]string `json:"metadata"`
		State    string            `json:"state"`
		Version  string            `json:"envdVersion"`
	}
	created := make(chan sandboxPayload, 1)
	var deleted atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "POST /sandboxes":
			var body sandboxPayload
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
				w.WriteHeader(400)
				return
			}
			body.ID = "sbx-orphan"
			body.Version = "0.5.0"
			created <- body
			if err := json.NewEncoder(w).Encode(body); err != nil {
				t.Error(err)
			}
		case "GET /v2/sandboxes":
			select {
			case body := <-created:
				body.State = "paused"
				if err := json.NewEncoder(w).Encode([]sandboxPayload{body}); err != nil {
					t.Error(err)
				}
			default:
				t.Error("missing create")
				w.WriteHeader(400)
			}
		case "DELETE /sandboxes/sbx-orphan":
			deleted.Store(true)
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	cfg := config.E2BConfig{APIKey: "e2b_0000000000000000000000000000000000000000", APIURL: server.URL, RequestTimeout: 5 * time.Second}
	resolution := Resolution{Template: "base"}.WithProvision(record, provision)
	if _, err := NewProvider(cfg).Create(t.Context(), db.Environment{}, nil, resolution); err != nil {
		t.Fatal(err)
	}
	restarted := NewProvider(cfg)
	err := restarted.VisitProvisionSandboxes(t.Context(), func(c db.HarnessSandboxCreation) error {
		if c.WorkspaceUUID != record.WorkspaceUUID || c.SandboxUUID != record.UUID || c.ProvisionUUID != provision {
			t.Fatal("incorrect creation identity")
		}
		return restarted.Kill(t.Context(), c.ProviderSandboxID)
	})
	if err != nil || !deleted.Load() {
		t.Fatalf("cleanup after restart = %t %v", deleted.Load(), err)
	}
}
