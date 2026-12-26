package filestore

import (
	"context"
	"io"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/harnesstranscript"
)

type fixtureView struct{}

func (fixtureView) Files(_ context.Context, org, workspace, session string) ([]harnesstranscript.Document, error) {
	if org != "org" || workspace != "ws" || session != "s" {
		return nil, nil
	}
	return []harnesstranscript.Document{{Name: "segment_001.md", Text: "a123b"}, {Name: "INDEX.md", Text: "header"}}, nil
}

func TestTranscriptBackend(t *testing.T) {
	ctx := t.Context()
	fs := db.FilestoreFilesystem{OrganizationUUID: "org", WorkspaceUUID: "ws", SessionUUID: "s", ExternalID: "fs"}
	b := transcriptBackend{view: fixtureView{}}
	router := pathRouter{readOnly: []readOnlyPathBackend{b}}
	file := segmentDirectory + "/segment_001.md"
	if router.authorizeMutation(file) == nil || router.authorizeMutation(segmentDirectory) == nil || router.authorizeMutation(segmentDirectory+"-other") != nil {
		t.Fatal("namespace boundary")
	}
	if _, err := b.readMetadata(ctx, Principal{}, db.FilestoreFilesystem{}, file); err == nil {
		t.Fatal("cross-session access")
	}
	if _, err := b.readFile(ctx, Principal{}, fs, readFileRequest{Path: segmentDirectory}); err == nil {
		t.Fatal("directory read")
	}
	req := listDirectoryRequest{Path: segmentDirectory, FilesystemID: "fs"}
	page, apiErr := b.listDirectory(ctx, Principal{}, fs, req, directoryCursor{}, 1)
	if apiErr != nil || len(page.Entries) != 1 || page.Entries[0].File.Path != segmentDirectory+"/INDEX.md" {
		t.Fatal("index missing")
	}
	c, err := decodeDirectoryCursor(page.Cursor, "fs", segmentDirectory, false)
	if err != nil {
		t.Fatal(err)
	}
	page, apiErr = b.listDirectory(ctx, Principal{}, fs, req, c, 2)
	if apiErr != nil || len(page.Entries) != 1 || page.Entries[0].File.Path != file || page.Cursor != "" {
		t.Fatal("bad pagination")
	}
	r, apiErr := b.readFile(ctx, Principal{}, fs, readFileRequest{Path: file, Range: &readFileRange{Offset: 1, Length: 3}})
	if apiErr != nil {
		t.Fatal(apiErr)
	}
	defer r.Body.Close()
	data, err := io.ReadAll(r.Body)
	if err != nil || string(data) != "123" || r.Size != 3 {
		t.Fatal("bad range")
	}
}
