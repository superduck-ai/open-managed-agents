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
		_, err := loadSessionListResources(
			t.Context(),
			"ws-1",
			[]db.Session{{UUID: "sess-a", HasPublicResources: true}},
			func(context.Context, string, []string) (map[string][]db.SessionResource, error) {
				return nil, wantErr
			},
		)
		if !errors.Is(err, wantErr) {
			t.Fatalf("err = %v, want %v", err, wantErr)
		}
	})

	t.Run("skips batch fetch when entire page has no resource candidates", func(t *testing.T) {
		called := false
		got, err := loadSessionListResources(
			t.Context(),
			"ws-1",
			[]db.Session{
				{UUID: "sess-a", HasPublicResources: false},
				{UUID: "sess-b", HasPublicResources: false},
			},
			func(context.Context, string, []string) (map[string][]db.SessionResource, error) {
				called = true
				return nil, nil
			},
		)
		if err != nil || called || len(got) != 0 {
			t.Fatalf("got = (%+v, %v), called = %t", got, err, called)
		}
	})

	t.Run("queries full page when any session has resources so interleaved add and remove stays consistent", func(t *testing.T) {
		resources := map[string][]db.SessionResource{
			"sess-b": {{ExternalID: "sesrsc_b"}},
		}
		page := []db.Session{
			{UUID: "sess-a", HasPublicResources: false},
			{UUID: "sess-b", HasPublicResources: true},
		}
		resources["sess-a"] = []db.SessionResource{{ExternalID: "sesrsc_a"}}
		delete(resources, "sess-b")

		var queriedWorkspace string
		var queriedUUIDs []string
		got, err := loadSessionListResources(
			t.Context(),
			"ws-1",
			page,
			func(_ context.Context, ws string, uuids []string) (map[string][]db.SessionResource, error) {
				queriedWorkspace = ws
				queriedUUIDs = append([]string(nil), uuids...)
				out := make(map[string][]db.SessionResource, len(uuids))
				for _, id := range uuids {
					if items := resources[id]; len(items) > 0 {
						out[id] = items
					}
				}
				return out, nil
			},
		)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if queriedWorkspace != "ws-1" || !reflect.DeepEqual(queriedUUIDs, []string{"sess-a", "sess-b"}) {
			t.Fatalf("queried = (%q, %v), want (%q, [sess-a sess-b])", queriedWorkspace, queriedUUIDs, "ws-1")
		}
		if len(got["sess-a"]) != 1 || got["sess-a"][0].ExternalID != "sesrsc_a" || len(got["sess-b"]) != 0 {
			t.Fatalf("got = %+v, want sess-a=[sesrsc_a] and sess-b=[]", got)
		}
	})
}
