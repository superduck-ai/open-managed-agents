package codesessions

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/db"
)

func TestHarnessMemoryDefaults(t *testing.T) {
	const catalog = "<attached_memory_stores><store><access>read_only</access><instructions>Use only ledger.txt</instructions></store></attached_memory_stores>"
	const tools = `{"tools":[{"type":"agent_toolset_20260401","default_config":{"enabled":false},"configs":[{"name":"read","enabled":true}]}]}`
	for _, tc := range []struct {
		name, stores, snapshot string
		want                   bool
	}{
		{"no mount", " ", tools, false},
		{"no tools", catalog, `{"tools":[]}`, false},
		{"attached", catalog, tools, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			claim := db.HarnessTurnClaim{CodeSession: db.CodeSession{Metadata: json.RawMessage(`{"config":{"memory_catalog_prompt":"` + tc.stores + `"}}`)}}
			_, layers, err := HarnessModelPromptConfiguration(claim, json.RawMessage(tc.snapshot))
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(layers.Platform, "## Memory defaults") != tc.want {
				t.Fatalf("unexpected memory defaults in %s", layers.Platform)
			}
			if tc.stores == catalog && (!strings.Contains(layers.Session, catalog) || strings.Contains(layers.Platform, "ledger.txt")) {
				t.Fatal("store guidance must remain in the session layer")
			}
			for _, part := range []string{
				"store instructions take precedence", "suitable read_write mount", "100 KiB",
				"every distinct option or example", "check the note against the source",
				"Separate observations from interpretation", "event dates", "plans", "related terms",
				"most recent applicable user statement unless corrected or retracted",
				"Distinguish reported facts from verified facts",
			} {
				if strings.Contains(layers.Platform, part) != tc.want {
					t.Errorf("unexpected memory guidance %q for %s", part, tc.name)
				}
			}
		})
	}
}
