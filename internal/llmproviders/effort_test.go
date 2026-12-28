package llmproviders

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/modelcaps"
)

func TestResolveModelEffortUnknownAndExactMatching(t *testing.T) {
	store := newTestCapabilitiesStore(t, `{"version":1,"models":[
		{"id":"glm-5.3","efforts":{"messages":["low","high"],"chat_completions":["max"]}},
		{"id":"gpt-6.3-astra","efforts":{"responses":["low","medium"]}}
	]}`)
	allLevels := []string{"low", "medium", "high", "xhigh", "max"}

	cases := []struct {
		name    string
		store   *modelcaps.Store
		modelID string
		backend string
	}{
		{name: "uncataloged model", store: store, modelID: "gpt-6.3-astra-ptu", backend: Responses},
		{name: "suffix not stripped", store: store, modelID: "glm-5.3-ptu", backend: Messages},
		{name: "date not stripped", store: store, modelID: "glm-5.3-20260401", backend: Messages},
		{name: "prefix not stripped", store: store, modelID: "pro/glm-5.3", backend: Messages},
		{name: "missing backend column does not borrow", store: store, modelID: "glm-5.3", backend: Responses},
		{name: "missing backend on other model", store: store, modelID: "gpt-6.3-astra", backend: ChatCompletions},
		{name: "invalid backend", store: store, modelID: "glm-5.3", backend: "invalid"},
		{name: "nil store", store: nil, modelID: "glm-5.3", backend: Messages},
		{name: "unconfigured empty store", store: newTestCapabilitiesStore(t, ""), modelID: "glm-5.3", backend: Messages},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ResolveModelEffort(tc.modelID, tc.backend, tc.store)
			if got.Status != EffortStatusUnknown || got.Levels != nil {
				t.Fatalf("ResolveModelEffort(%q, %q) = %#v, want unknown with nil levels", tc.modelID, tc.backend, got)
			}
			if !slices.Equal(got.AllowedLevels(), allLevels) {
				t.Fatalf("AllowedLevels() = %v, want %v", got.AllowedLevels(), allLevels)
			}
			if got.Allows("turbo") {
				t.Fatal("Allows(turbo) = true")
			}
			for _, level := range append([]string{""}, allLevels...) {
				if !got.Allows(level) {
					t.Fatalf("Allows(%q) = false", level)
				}
			}
			encoded, err := json.Marshal(got)
			if err != nil {
				t.Fatal(err)
			}
			if string(encoded) != `{"status":"unknown"}` {
				t.Fatalf("json = %s, want {\"status\":\"unknown\"}", encoded)
			}
		})
	}
}

func TestResolveModelEffortSupportedExactCatalogEntry(t *testing.T) {
	store := newTestCapabilitiesStore(t, `{"version":1,"models":[
		{"id":"glm-5.3","efforts":{"messages":["low","high"],"chat_completions":["max"]}}
	]}`)

	got := ResolveModelEffort("glm-5.3", Messages, store)
	if got.Status != EffortStatusSupported || !slices.Equal(got.Levels, []string{"low", "high"}) {
		t.Fatalf("ResolveModelEffort() = %#v", got)
	}
	allowed := got.AllowedLevels()
	if !slices.Equal(allowed, []string{"low", "high"}) {
		t.Fatalf("AllowedLevels() = %v", allowed)
	}
	allowed[0] = "mutated"
	if !slices.Equal(got.Levels, []string{"low", "high"}) {
		t.Fatalf("Levels mutated = %v", got.Levels)
	}
	if !got.Allows("") || !got.Allows("low") || !got.Allows("high") {
		t.Fatal("supported levels rejected")
	}
	for _, level := range []string{"medium", "xhigh", "max", "turbo"} {
		if got.Allows(level) {
			t.Fatalf("unsupported level %q allowed", level)
		}
	}
	encoded, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if string(encoded) != `{"status":"supported","levels":["low","high"]}` {
		t.Fatalf("json = %s", encoded)
	}
}

func TestRuntimeModelsPinsSingleCapabilitiesSnapshotUnderHotReload(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "model-capabilities.json")
	versionA := `{"version":1,"models":[
		{"id":"model-a","context_window":100000,"max_output_tokens":8192,"efforts":{"messages":["low"]}},
		{"id":"model-b","context_window":100000,"max_output_tokens":8192,"efforts":{"messages":["low"]}}
	]}`
	versionB := `{"version":1,"models":[
		{"id":"model-a","context_window":200000,"max_output_tokens":16384,"efforts":{"messages":["high"]}},
		{"id":"model-b","context_window":200000,"max_output_tokens":16384,"efforts":{"messages":["high"]}}
	]}`
	if err := os.WriteFile(path, []byte(versionA), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := modelcaps.NewStore(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	catalog := NewCatalog([]db.LLMProvider{
		{Slug: "pro", APIBackend: Messages, Models: db.LLMModels{{ID: "model-a"}, {ID: "model-b"}}},
	})

	done := make(chan struct{})
	var writer sync.WaitGroup
	writer.Add(1)
	go func() {
		defer writer.Done()
		for i := 0; ; i++ {
			select {
			case <-done:
				return
			default:
			}
			body := versionA
			if i%2 == 1 {
				body = versionB
			}
			tmp := filepath.Join(dir, "tmp.json")
			if writeErr := os.WriteFile(tmp, []byte(body), 0o600); writeErr != nil {
				continue
			}
			if renameErr := os.Rename(tmp, path); renameErr != nil {
				continue
			}
			_, _ = store.Reload()
		}
	}()

	for range 200 {
		models, runtimeErr := catalog.RuntimeModels(store)
		if runtimeErr != nil {
			close(done)
			writer.Wait()
			t.Fatal(runtimeErr)
		}
		a := models["pro/model-a"]
		b := models["pro/model-b"]
		if a.ContextWindow == nil || b.ContextWindow == nil {
			close(done)
			writer.Wait()
			t.Fatalf("missing capacity: a=%+v b=%+v", a, b)
		}
		isA := *a.ContextWindow == 100000 && slices.Equal(a.Efforts, []string{"low"}) &&
			*b.ContextWindow == 100000 && slices.Equal(b.Efforts, []string{"low"})
		isB := *a.ContextWindow == 200000 && slices.Equal(a.Efforts, []string{"high"}) &&
			*b.ContextWindow == 200000 && slices.Equal(b.Efforts, []string{"high"})
		if !isA && !isB {
			close(done)
			writer.Wait()
			t.Fatalf("mixed snapshot read across hot reload: a=(%d,%v) b=(%d,%v)", *a.ContextWindow, a.Efforts, *b.ContextWindow, b.Efforts)
		}
	}
	close(done)
	writer.Wait()
}
