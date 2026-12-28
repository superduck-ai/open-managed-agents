package llmproviders

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

func FuzzRuntimeModelsAgreeWithLookup(f *testing.F) {
	f.Add([]byte{1, 2, 4, 0, 0, 3, 1, 5, 2})
	f.Add([]byte{1, 3, 0, 0})
	f.Fuzz(func(t *testing.T, data []byte) {
		names := []string{"model", "p0/model", "p1/model", "vendor/model", "vendor/vendor/model", "second"}
		providers := make([]db.LLMProvider, 4)
		for i := range providers {
			providers[i] = db.LLMProvider{Slug: fmt.Sprintf("p%d", i), APIBackend: []string{Messages, Responses, ChatCompletions}[i%3]}
		}
		for i, value := range data[:min(len(data), 80)] {
			provider := &providers[i%len(providers)]
			id := names[int(value)%len(names)]
			if !slices.Contains(provider.Models.IDs(), id) {
				provider.Models = append(provider.Models, db.LLMModel{ID: id, ContextWindow: new(200000 + i)})
			}
		}
		catalog := NewCatalog(providers)
		expected := map[string]RuntimeModel{}
		for _, provider := range providers {
			for _, entry := range provider.Models {
				for _, id := range []string{entry.ID, QualifiedModelID(provider.Slug, entry.ID)} {
					ref, err := catalog.Lookup(id)
					if err == nil {
						index := slices.Index(ref.Provider.Models.IDs(), ref.UpstreamModelID)
						expected[id] = RuntimeModel{
							LLMModel:   ref.Provider.Models[index],
							APIBackend: ref.Provider.APIBackend,
							Efforts:    ResolveModelEffort(ref.UpstreamModelID, ref.Provider.APIBackend, nil).AllowedLevels(),
						}
					}
				}
			}
		}
		actual, err := catalog.RuntimeModels(nil)
		if err != nil || !reflect.DeepEqual(actual, expected) {
			t.Fatalf("目录索引和逐个查询的结果不同：%+v / %+v，%v", actual, expected, err)
		}
	})
}

func FuzzMergeDiscoveredModelsKeepsSavedValues(f *testing.F) {
	f.Add("ab", "bca", uint8(3))
	f.Add("ab", "bc", uint8(1))
	f.Add("", "aa", uint8(0))
	f.Fuzz(func(t *testing.T, saved, live string, limit uint8) {
		toModels := func(ids, source string) db.LLMModels {
			models := make(db.LLMModels, 0, len(ids))
			for i, id := range ids {
				models = append(models, db.LLMModel{ID: string(id), Name: source, MaxOutputTokens: new(i + 1)})
			}
			return models
		}
		saved, live = saved[:min(len(saved), 128)], live[:min(len(live), 128)]
		existing, incoming := toModels(saved, "saved"), toModels(live, "live")
		models := MergeModels(existing, incoming, int(limit))
		want := make([]rune, 0)
		for _, ids := range []string{saved, live} {
			for _, id := range ids {
				if !slices.Contains(want, id) && len(want) < int(limit) {
					want = append(want, id)
				}
			}
		}
		if len(models) != len(want) || !reflect.DeepEqual(models, MergeModels(models, incoming, int(limit))) {
			t.Fatalf("合并违反上限或幂等：%+v / %q", models, want)
		}
		for i, model := range models {
			source := "live"
			var wantOutput *int
			for _, entry := range slices.Backward(existing) {
				if entry.ID == string(want[i]) {
					source, wantOutput = "saved", entry.MaxOutputTokens
					break
				}
			}
			if wantOutput == nil {
				position := slices.IndexFunc(incoming, func(m db.LLMModel) bool { return m.ID == string(want[i]) })
				wantOutput = incoming[position].MaxOutputTokens
			}
			if model.ID != string(want[i]) || model.Name != source || model.MaxOutputTokens != wantOutput {
				t.Fatalf("模型顺序或来源错误：%+v / %q %s", model, want[i], source)
			}
		}
	})
}

func FuzzMappedCapabilitiesAreSafeAndIndependent(f *testing.F) {
	f.Add(200000, 32768, "text,image,audio,text", false)
	f.Add(200000, 200000, "audio", false)
	f.Add(200000, 250000, "text,image", false)
	f.Add(200000, 32768, "image", true)
	f.Add(-1, 32768, "", false)
	fields := config.ModelListFields{ContextWindow: "limits.window", MaxOutputTokens: "limits.output", InputModalities: "inputs"}
	f.Fuzz(func(t *testing.T, window, output int, rawInputs string, invalidOutput bool) {
		rawInputs = rawInputs[:min(len(rawInputs), 128)]
		inputs := strings.Split(rawInputs, ",")
		var rawOutput any = output
		if invalidOutput {
			rawOutput = fmt.Sprint(output)
		}
		body, err := json.Marshal(map[string]any{"data": []any{map[string]any{
			"id": "same", "limits": map[string]any{"window": window, "output": rawOutput}, "inputs": inputs,
		}, map[string]any{"id": "same", "limits": map[string]int{"window": 200}}}})
		if err != nil {
			t.Fatal(err)
		}
		models, err := parseUpstreamModels(body, fields)
		if err != nil || len(models) != 1 || models[0].ID != "same" {
			t.Fatalf("模型发现结果错误：%+v，%v", models, err)
		}
		model := models[0]
		if err := ValidateModelMetadata(model); err != nil {
			t.Fatal(err)
		}
		validWindow := window > 0 && window <= 9007199254740991
		validOutput := !invalidOutput && output > 0 && output <= 9007199254740991
		if (model.ContextWindow != nil) != validWindow || validWindow && *model.ContextWindow != window ||
			(model.MaxOutputTokens != nil) != validOutput || validOutput && *model.MaxOutputTokens != output {
			t.Fatalf("容量值错误：%+v", model)
		}
		for _, input := range []string{"text", "image"} {
			if slices.Contains(model.InputModalities, input) != slices.Contains(inputs, input) {
				t.Fatalf("输入类型错误：%v / %v", model.InputModalities, inputs)
			}
		}
		plain, err := parseUpstreamModels(body, config.ModelListFields{})
		if err != nil || len(plain) != 1 || !reflect.DeepEqual(plain[0], db.LLMModel{ID: "same"}) {
			t.Fatalf("未映射的响应带出了能力值：%+v，%v", plain, err)
		}
	})
}
