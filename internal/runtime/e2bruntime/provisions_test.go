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
	var states []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		stateValues := query["state"]
		if r.Method != "GET" || r.URL.Path != "/v2/sandboxes" || query.Get("metadata") != provisionMarker+"=v1" || len(stateValues) != 1 || r.Header.Get("Authorization") != "Bearer test-token" {
			t.Errorf("incorrect provider query %s", r.URL)
		}
		state := query.Get("state")
		states = append(states, state)
		var page []entry
		switch state {
		case "running":
			if query.Get("nextToken") == "" {
				w.Header().Set("x-next-token", "next")
				page = []entry{{"untagged", original.Metadata}, {"invalid", map[string]string{provisionMarker: "v1"}}, {"running", tagged.Metadata}}
			} else {
				page = []entry{{"transitioning", tagged.Metadata}}
			}
		case "paused":
			page = []entry{{"transitioning", tagged.Metadata}, {"paused", tagged.Metadata}}
		default:
			t.Errorf("unexpected state %q", state)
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
	if !errors.Is(err, failed) || !slices.Equal(ids, []string{"running", "transitioning", "paused"}) || !slices.Equal(states, []string{"running", "running", "paused"}) {
		t.Fatalf("visited %v, states %v, err %v", ids, states, err)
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
	var created atomic.Pointer[sandboxPayload]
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
			created.Store(&body)
			if err := json.NewEncoder(w).Encode(body); err != nil {
				t.Error(err)
			}
		case "GET /v2/sandboxes":
			stateValues := r.URL.Query()["state"]
			if len(stateValues) != 1 {
				t.Errorf("expected single state query param, got %v", stateValues)
				w.WriteHeader(400)
				return
			}
			saved := created.Load()
			if saved == nil {
				t.Error("missing create")
				w.WriteHeader(400)
				return
			}
			switch stateValues[0] {
			case "running":
				if err := json.NewEncoder(w).Encode([]sandboxPayload{}); err != nil {
					t.Error(err)
				}
			case "paused":
				body := *saved
				body.State = "paused"
				if err := json.NewEncoder(w).Encode([]sandboxPayload{body}); err != nil {
					t.Error(err)
				}
			default:
				t.Errorf("unexpected state %q", stateValues[0])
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
