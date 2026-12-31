package sessions

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/db"
)

func TestLoadSessionListResources(t *testing.T) {
	t.Run("propagates fetch error", func(t *testing.T) {
		wantErr := errors.New("db failed")
		_, err := loadSessionListResources(t.Context(), "ws-1", []db.Session{{UUID: "sess-a", HasPublicResources: true}},
			func(context.Context, string, []string) (map[string][]db.SessionResource, error) { return nil, wantErr })
		if !errors.Is(err, wantErr) {
			t.Fatalf("err = %v, want %v", err, wantErr)
		}
	})
	t.Run("skips fetch when no session has resource candidates", func(t *testing.T) {
		called := false
		got, err := loadSessionListResources(t.Context(), "ws-1", []db.Session{{UUID: "sess-a"}, {UUID: "sess-b"}},
			func(context.Context, string, []string) (map[string][]db.SessionResource, error) {
				called = true
				return nil, nil
			})
		if err != nil || called || len(got) != 0 {
			t.Fatalf("got = (%+v, %v), called = %t", got, err, called)
		}
	})
	t.Run("queries full page on any candidate so interleaved add and remove stays consistent", func(t *testing.T) {
		resources := map[string][]db.SessionResource{"sess-a": {{ExternalID: "sesrsc_a"}}}
		page := []db.Session{{UUID: "sess-a", HasPublicResources: false}, {UUID: "sess-b", HasPublicResources: true}}
		var queriedWS string
		var queriedUUIDs []string
		got, err := loadSessionListResources(t.Context(), "ws-1", page, func(_ context.Context, ws string, uuids []string) (map[string][]db.SessionResource, error) {
			queriedWS, queriedUUIDs = ws, append([]string(nil), uuids...)
			out := make(map[string][]db.SessionResource, len(uuids))
			for _, id := range uuids {
				if items := resources[id]; len(items) > 0 {
					out[id] = items
				}
			}
			return out, nil
		})
		if err != nil || queriedWS != "ws-1" || !reflect.DeepEqual(queriedUUIDs, []string{"sess-a", "sess-b"}) || len(got["sess-a"]) != 1 || len(got["sess-b"]) != 0 {
			t.Fatalf("got=(%+v, %v) queried=(%q, %v)", got, err, queriedWS, queriedUUIDs)
		}
	})
}
