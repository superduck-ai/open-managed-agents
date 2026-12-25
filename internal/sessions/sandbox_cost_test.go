package sessions

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
)

func TestWithSandboxCost(t *testing.T) {
	const stored = `{"list_cost":{"amount":"0.100000","currency":"USD"},"input_tokens":3}`
	cny := db.SandboxCost{Amount: "1.250000", Currency: "CNY", Provisional: true, AsOf: time.Date(2026, 12, 9, 8, 0, 0, 0, time.UTC)}
	cases := map[string]struct {
		costs []db.SandboxCost
		want  string
	}{
		"无费用时不变":      {want: stored},
		"多币种时省略":      {costs: []db.SandboxCost{cny, {Amount: "1.000000", Currency: "USD"}}, want: stored},
		"追加字段且保留其他用量": {costs: []db.SandboxCost{cny}, want: `{"input_tokens":3,"list_cost":{"amount":"0.100000","currency":"USD"},"sandbox_cost":{"amount":"1.250000","currency":"CNY","provisional":true,"as_of":"2026-12-09T08:00:00Z"}}`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got, err := withSandboxCost(json.RawMessage(stored), tc.costs); err != nil || string(got) != tc.want {
				t.Fatalf("usage = %s error = %v", got, err)
			}
		})
	}
	t.Run("用量无法解析时原样返回", func(t *testing.T) {
		if got, err := withSandboxCost(json.RawMessage(`[]`), []db.SandboxCost{cny}); err == nil || string(got) != `[]` {
			t.Fatalf("usage = %s error = %v", got, err)
		}
	})
}
