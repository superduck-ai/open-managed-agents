package codesessions

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/filestore"
)

func TestResolveDirectFilestorePath(t *testing.T) {
	cases := []struct {
		raw      string
		wantPath string
		wantRO   bool
		wantOK   bool
	}{
		{"/mnt/user-data/outputs/joke.txt", "/outputs/joke.txt", false, true},
		{"/mnt/session/outputs/nested/report.md", "/outputs/nested/report.md", false, true},
		{"/mnt/session/uploads/input.csv", "/uploads/input.csv", true, true},
		{"/mnt/user-data/outputs", "", false, false},
		{"/mnt/user-data/outputs/", "", false, false},
		{"/mnt/user-data/outputs/../secret", "", false, false},
		{"/home/user/main.go", "", false, false},
		{"/mnt/memory/store/note.md", "", false, false},
		{"relative/joke.txt", "", false, false},
		{"/mnt/user-data/outputs/a\x00b", "", false, false},
	}
	for _, tc := range cases {
		gotPath, gotRO, gotOK := resolveDirectFilestorePath(tc.raw)
		if gotPath != tc.wantPath || gotRO != tc.wantRO || gotOK != tc.wantOK {
			t.Fatalf("resolveDirectFilestorePath(%q) = (%q, %v, %v), want (%q, %v, %v)", tc.raw, gotPath, gotRO, gotOK, tc.wantPath, tc.wantRO, tc.wantOK)
		}
	}
}

type memoryDirectFilestore struct {
	files map[string][]byte
}

func (m *memoryDirectFilestore) ReadSessionFile(_ context.Context, target filestore.SessionFileTarget, maxBytes int64) ([]byte, error) {
	data, ok := m.files[target.Path]
	if !ok {
		return nil, db.ErrNotFound
	}
	if maxBytes > 0 && int64(len(data)) > maxBytes {
		return nil, db.ErrLimitExceeded
	}
	return append([]byte(nil), data...), nil
}

func (m *memoryDirectFilestore) WriteSessionFile(_ context.Context, target filestore.SessionFileTarget, content []byte) error {
	if m.files == nil {
		m.files = make(map[string][]byte)
	}
	m.files[target.Path] = append([]byte(nil), content...)
	return nil
}

func TestDirectFilestoreWriteReadEditExecution(t *testing.T) {
	store := &memoryDirectFilestore{
		files: map[string][]byte{
			"/uploads/note.txt": []byte("alpha\nbeta\ngamma\n"),
		},
	}
	handler := &Handler{service: &Service{sessionFiles: store}}
	targetOut := filestore.SessionFileTarget{OrganizationUUID: "org-1", WorkspaceUUID: "ws-1", SessionExternalID: "sesn-1", Path: "/outputs/joke.txt"}

	state, payload, handled, err := handler.execDirectFilestoreWrite(context.Background(), targetOut, directFilestoreToolInput{
		FilePath: "/mnt/user-data/outputs/joke.txt",
		Content:  "line1\nline2\n",
	}, false)
	if err != nil || !handled || state != "succeeded" {
		t.Fatalf("write = (%q, %v, %v)", state, handled, err)
	}
	if string(store.files["/outputs/joke.txt"]) != "line1\nline2\n" {
		t.Fatalf("stored content = %q", string(store.files["/outputs/joke.txt"]))
	}
	var res directFilestoreToolResult
	if err := json.Unmarshal(payload, &res); err != nil || res.IsError || !strings.Contains(res.Content[0].Text, "successfully") {
		t.Fatalf("unexpected write payload: %s %v", string(payload), err)
	}

	state, payload, handled, err = handler.execDirectFilestoreRead(context.Background(), targetOut, directFilestoreToolInput{
		FilePath: "/mnt/user-data/outputs/joke.txt",
		Offset:   2,
		Limit:    1,
	})
	if err != nil || !handled || state != "succeeded" {
		t.Fatalf("read = (%q, %v, %v)", state, handled, err)
	}
	if err := json.Unmarshal(payload, &res); err != nil || res.IsError || res.Content[0].Text != "2\tline2" {
		t.Fatalf("unexpected read payload: %s %v", string(payload), err)
	}

	state, payload, handled, err = handler.execDirectFilestoreEdit(context.Background(), targetOut, directFilestoreToolInput{
		FilePath:  "/mnt/user-data/outputs/joke.txt",
		OldString: "line2",
		NewString: "line2-edited",
	}, false)
	if err != nil || !handled || state != "succeeded" {
		t.Fatalf("edit = (%q, %v, %v)", state, handled, err)
	}
	if err := json.Unmarshal(payload, &res); err != nil || res.IsError || !strings.Contains(res.Content[0].Text, "successfully") {
		t.Fatalf("unexpected edit payload: %s %v", string(payload), err)
	}
	if string(store.files["/outputs/joke.txt"]) != "line1\nline2-edited\n" {
		t.Fatalf("edited content = %q", string(store.files["/outputs/joke.txt"]))
	}

	targetRO := filestore.SessionFileTarget{OrganizationUUID: "org-1", WorkspaceUUID: "ws-1", SessionExternalID: "sesn-1", Path: "/uploads/note.txt"}
	state, payload, handled, err = handler.execDirectFilestoreWrite(context.Background(), targetRO, directFilestoreToolInput{
		FilePath: "/mnt/session/uploads/note.txt",
		Content:  "overwrite",
	}, true)
	if err != nil || !handled || state != "failed" {
		t.Fatalf("readonly write = (%q, %v, %v)", state, handled, err)
	}
	if err := json.Unmarshal(payload, &res); err != nil || !res.IsError {
		t.Fatalf("expected isError=true for readonly write: %s %v", string(payload), err)
	}
}
