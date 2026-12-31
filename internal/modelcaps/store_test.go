package modelcaps

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

func TestDecodeCatalogRejectsInvalidCatalogs(t *testing.T) {
	cases := map[string]string{
		"version":                `{"version":2,"models":[]}`,
		"missing models":         `{"version":1}`,
		"unknown member":         `{"version":1,"models":[{"id":"a","max_tokens":1}]}`,
		"empty id":               `{"version":1,"models":[{"id":""}]}`,
		"padded id":              `{"version":1,"models":[{"id":" a"}]}`,
		"duplicate id":           `{"version":1,"models":[{"id":"a"},{"id":"a"}]}`,
		"zero context":           `{"version":1,"models":[{"id":"a","context_window":0}]}`,
		"negative output":        `{"version":1,"models":[{"id":"a","max_output_tokens":-1}]}`,
		"unsafe integer":         `{"version":1,"models":[{"id":"a","context_window":9007199254740992}]}`,
		"output without context": `{"version":1,"models":[{"id":"a","max_output_tokens":4096}]}`,
		"output not below":       `{"version":1,"models":[{"id":"a","context_window":1000,"max_output_tokens":1000}]}`,
		"empty modalities":       `{"version":1,"models":[{"id":"a","input_modalities":[]}]}`,
		"unknown modality":       `{"version":1,"models":[{"id":"a","input_modalities":["audio"]}]}`,
		"duplicate modality":     `{"version":1,"models":[{"id":"a","input_modalities":["text","text"]}]}`,
		"malformed json":         `{"version":1,"models":[`,
		"string token limits":    `{"version":1,"models":[{"id":"a","context_window":"1000"}]}`,
		"null context":           `{"version":1,"models":[{"id":"a","context_window":null}]}`,
		"null output":            `{"version":1,"models":[{"id":"a","max_output_tokens":null}]}`,
		"null modalities":        `{"version":1,"models":[{"id":"a","input_modalities":null}]}`,
		"empty efforts":          `{"version":1,"models":[{"id":"a","efforts":{}}]}`,
		"array efforts":          `{"version":1,"models":[{"id":"a","efforts":["low"]}]}`,
		"unknown backend":        `{"version":1,"models":[{"id":"a","efforts":{"completions":["low"]}}]}`,
		"empty effort list":      `{"version":1,"models":[{"id":"a","efforts":{"messages":[]}}]}`,
		"unknown effort":         `{"version":1,"models":[{"id":"a","efforts":{"messages":["turbo"]}}]}`,
		"duplicate effort":       `{"version":1,"models":[{"id":"a","efforts":{"messages":["low","low"]}}]}`,
		"null efforts":           `{"version":1,"models":[{"id":"a","efforts":null}]}`,
		"null effort level":      `{"version":1,"models":[{"id":"a","efforts":{"messages":null}}]}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := decodeCatalog([]byte(body)); err == nil {
				t.Fatal("decodeCatalog() error = nil")
			}
		})
	}
}

func TestDecodeCatalogAcceptsPartialEntries(t *testing.T) {
	models, err := decodeCatalog([]byte(`{"version":1,"models":[{"id":"a","context_window":64000},{"id":"b","input_modalities":["image","text"]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(models) != 2 || *models[0].ContextWindow != 64000 || models[0].MaxOutputTokens != nil || len(models[1].InputModalities) != 2 {
		t.Fatalf("models = %#v", models)
	}
}

func TestNewStoreFailsForMissingOrInvalidFile(t *testing.T) {
	directory := t.TempDir()
	if _, err := NewStore(filepath.Join(directory, "missing.json"), nil); err == nil {
		t.Fatal("missing file error = nil")
	}
	invalid := writeCatalog(t, directory, `{"version":1,"models":[{"id":"a","context_window":-1}]}`)
	if _, err := NewStore(invalid, nil); err == nil {
		t.Fatal("invalid file error = nil")
	}
}

func TestReloadKeepsLastValidCatalogOnFailure(t *testing.T) {
	directory := t.TempDir()
	path := writeCatalog(t, directory, `{"version":1,"models":[{"id":"gateway-model","context_window":64000}]}`)
	store, err := NewStore(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	writeCatalog(t, directory, `{"version":1,"models":[{"id":"gateway-model","context_window":0}]}`)
	if _, err := store.reload(); err == nil {
		t.Fatal("invalid reload error = nil")
	}
	assertContextWindow(t, store, "gateway-model", 64000)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := store.reload(); err == nil {
		t.Fatal("missing reload error = nil")
	}
	assertContextWindow(t, store, "gateway-model", 64000)
}

func TestReloadKeepsLastValidCatalogWhenUpdatedToNull(t *testing.T) {
	directory := t.TempDir()
	path := writeCatalog(t, directory, `{"version":1,"models":[{"id":"gateway-model","context_window":64000}]}`)
	store, err := NewStore(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	writeCatalog(t, directory, `{"version":1,"models":[{"id":"gateway-model","context_window":null}]}`)
	if _, err := store.reload(); err == nil {
		t.Fatal("null reload error = nil")
	}
	assertContextWindow(t, store, "gateway-model", 64000)
}

func TestReloadAppliesUpdatedFile(t *testing.T) {
	directory := t.TempDir()
	path := writeCatalog(t, directory, `{"version":1,"models":[{"id":"gateway-model","context_window":64000}]}`)
	store, err := NewStore(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if changed, err := store.reload(); err != nil || changed {
		t.Fatalf("unchanged reload = %v, %v", changed, err)
	}
	writeCatalog(t, directory, `{"version":1,"models":[{"id":"gateway-model","context_window":128000}]}`)
	if changed, err := store.reload(); err != nil || !changed {
		t.Fatalf("changed reload = %v, %v", changed, err)
	}
	assertContextWindow(t, store, "gateway-model", 128000)
}

func TestUnconfiguredStoreHasNoCapabilities(t *testing.T) {
	store, err := NewStore("", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := store.Lookup("glm-5.3"); ok {
		t.Fatal("unconfigured lookup ok = true")
	}
	if models := store.Models(); len(models) != 0 {
		t.Fatalf("models = %v", models)
	}
	store.Start(t.Context())()
	var missing *Store
	if _, ok := missing.Lookup("glm-5.3"); ok || len(missing.Models()) != 0 {
		t.Fatal("nil store returned capabilities")
	}
	missing.Start(t.Context())()
}

func TestExampleCatalogIsValid(t *testing.T) {
	store, err := NewStore(filepath.Join("..", "..", "config", "model-capabilities.example.json"), nil)
	if err != nil {
		t.Fatal(err)
	}
	capabilities, ok := store.Lookup("glm-5.3")
	if !ok || *capabilities.ContextWindow != 1000000 || *capabilities.MaxOutputTokens != 131072 || strings.Join(capabilities.InputModalities, ",") != "text" {
		t.Fatalf("glm-5.3 = %#v, %v", capabilities, ok)
	}
	if _, ok := store.Lookup("glm/glm-5.3"); ok {
		t.Fatal("qualified model IDs must not match")
	}
}

func TestLookupReturnsIndependentCopies(t *testing.T) {
	path := writeCatalog(t, t.TempDir(), `{"version":1,"models":[{"id":"vision","context_window":64000,"input_modalities":["text","image"],"efforts":{"messages":["low"]}}]}`)
	store, err := NewStore(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	first, _ := store.Lookup("vision")
	*first.ContextWindow = 1
	first.InputModalities[0] = "changed"
	first.Efforts.Messages[0] = "changed"
	listed := store.Models()
	*listed[0].ContextWindow = 2
	assertContextWindow(t, store, "vision", 64000)
	second, _ := store.Lookup("vision")
	if second.InputModalities[0] != "text" || second.Efforts.Messages[0] != "low" {
		t.Fatalf("copy = %#v", second)
	}
	efforts := store.EffortsFor("vision", "messages")
	efforts[0] = "changed"
	if got := store.EffortsFor("vision", "messages"); len(got) != 1 || got[0] != "low" {
		t.Fatalf("EffortsFor mutated = %#v", got)
	}
	if got := store.EffortsFor("vision", "responses"); got != nil {
		t.Fatalf("missing backend efforts = %#v", got)
	}
	if got := store.EffortsFor("vision-ptu", "messages"); got != nil {
		t.Fatalf("unlisted model efforts = %#v", got)
	}
	var nilStore *Store
	if got := nilStore.EffortsFor("vision", "messages"); got != nil {
		t.Fatalf("nil store efforts = %#v", got)
	}
	all := AllEffortLevels()
	all[0] = "mutated"
	if got := strings.Join(AllEffortLevels(), ","); got != "low,medium,high,xhigh,max" {
		t.Fatalf("AllEffortLevels() = %s", got)
	}
	if ValidEffortLevel("turbo") || !ValidEffortLevel("high") {
		t.Fatal("ValidEffortLevel mismatch")
	}
}

func writeCatalog(t *testing.T, directory, body string) string {
	t.Helper()
	path := filepath.Join(directory, "model-capabilities.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func assertContextWindow(t *testing.T, store *Store, modelID string, want int) {
	t.Helper()
	capabilities, ok := store.Lookup(modelID)
	if !ok || capabilities.ContextWindow == nil || *capabilities.ContextWindow != want {
		t.Fatalf("%s context window = %#v, %v; want %d", modelID, capabilities.ContextWindow, ok, want)
	}
}

func TestCapacityDemandAfterManualDefaults(t *testing.T) {
	window := Capabilities{ContextWindow: new(200000)}
	both := Capabilities{ContextWindow: new(200000), MaxOutputTokens: new(32000)}
	for _, tc := range []struct {
		missing Missing
		manual  Capabilities
		want    bool
	}{
		{Missing{}, Capabilities{}, false},
		{Missing{Inputs: true}, Capabilities{}, false},
		{Missing{Window: true}, window, false},
		{Missing{Output: true}, window, true},
		{Missing{Window: true, Output: true}, window, true},
		{Missing{Window: true, Output: true, Inputs: true}, both, false},
		{Missing{Window: true}, Capabilities{}, true},
	} {
		if tc.missing.needsCapacity(tc.manual) != tc.want {
			t.Errorf("missing %+v, manual %+v, want %t", tc.missing, tc.manual, tc.want)
		}
	}
}

func TestSnapshotPinsSingleVersionUnderConcurrentReload(t *testing.T) {
	dir := t.TempDir()
	versionA := `{"version":1,"models":[
		{"id":"model-a","context_window":100000,"max_output_tokens":8192,"efforts":{"messages":["low"]}},
		{"id":"model-b","context_window":100000,"max_output_tokens":8192,"efforts":{"messages":["low"]}}
	]}`
	versionB := `{"version":1,"models":[
		{"id":"model-a","context_window":200000,"max_output_tokens":16384,"efforts":{"messages":["high"]}},
		{"id":"model-b","context_window":200000,"max_output_tokens":16384,"efforts":{"messages":["high"]}}
	]}`
	path := writeCatalog(t, dir, versionA)
	store, err := NewStore(path, nil)
	if err != nil {
		t.Fatal(err)
	}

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
			_, _ = store.reload()
		}
	}()

	missing := Missing{Window: true, Output: true, Inputs: true}
	for range 200 {
		snap := store.Snapshot()
		capA := snap.ForModel("model-a", missing)
		effA := snap.EffortsFor("model-a", "messages")
		capB := snap.ForModel("model-b", missing)
		effB := snap.EffortsFor("model-b", "messages")
		if capA.ContextWindow == nil || capB.ContextWindow == nil {
			close(done)
			writer.Wait()
			t.Fatalf("missing capacity: a=%+v b=%+v", capA, capB)
		}
		isA := *capA.ContextWindow == 100000 && slices.Equal(effA, []string{"low"}) &&
			*capB.ContextWindow == 100000 && slices.Equal(effB, []string{"low"})
		isB := *capA.ContextWindow == 200000 && slices.Equal(effA, []string{"high"}) &&
			*capB.ContextWindow == 200000 && slices.Equal(effB, []string{"high"})
		if !isA && !isB {
			close(done)
			writer.Wait()
			t.Fatalf("mixed snapshot read: a=(%d,%v) b=(%d,%v)", *capA.ContextWindow, effA, *capB.ContextWindow, effB)
		}
	}
	close(done)
	writer.Wait()
}
