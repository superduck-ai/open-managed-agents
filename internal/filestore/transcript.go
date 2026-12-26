package filestore

import (
	"context"
	"io"
	"sort"
	"strings"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/harnesstranscript"
)

const transcriptRoot = "/transcripts"
const segmentDirectory = transcriptRoot + "/compaction"

type transcriptBackend struct {
	view interface {
		Files(context.Context, string, string, string) ([]harnesstranscript.Document, error)
	}
	persistent pathBackend
}

func (s *Service) WithTranscripts(view *harnesstranscript.View) *Service {
	s.paths.readOnly = append(s.paths.readOnly, transcriptBackend{view, s.paths.persistent})
	return s
}

func (b transcriptBackend) namespaceRoot() string { return segmentDirectory }
func (b transcriptBackend) containsPath(p string) bool {
	return p == segmentDirectory || strings.HasPrefix(p, segmentDirectory+"/")
}
func (b transcriptBackend) matchesRead(op readOperation, p string) bool {
	return b.containsPath(p) || op == readOperationListDirectory && p == transcriptRoot
}

func (b transcriptBackend) files(ctx context.Context, fs db.FilestoreFilesystem) ([]harnesstranscript.Document, *apiError) {
	docs, err := b.view.Files(ctx, fs.OrganizationUUID, fs.WorkspaceUUID, fs.SessionUUID)
	if err != nil {
		return nil, internalError("load compacted transcript", err)
	}
	return docs, nil
}

const transcriptMediaType = "text/markdown; charset=utf-8"

func transcriptEntry(fs db.FilestoreFilesystem, doc harnesstranscript.Document) entryPayload {
	if doc.Name == "" {
		return entryPayload{Directory: &directoryPayload{FilesystemID: fs.ExternalID, Path: segmentDirectory, CreatedAt: formatTimestamp(fs.CreatedAt)}}
	}
	return entryPayload{File: &filesystemFilePayload{FilesystemID: fs.ExternalID, Path: segmentDirectory + "/" + doc.Name, File: filePayload{
		CreatedAt: formatTimestamp(doc.CreatedAt), Size: protoInt64(len(doc.Text)), MediaType: transcriptMediaType, DetectedMimeType: transcriptMediaType, FilesystemID: fs.ExternalID,
	}}}
}

func (b transcriptBackend) listDirectory(ctx context.Context, p Principal, fs db.FilestoreFilesystem, req listDirectoryRequest, c directoryCursor, limit int) (listDirectoryResponse, *apiError) {
	var out listDirectoryResponse
	if req.Path != transcriptRoot && req.Path != segmentDirectory {
		return out, notFound("resource does not exist")
	}
	if req.Path == transcriptRoot && c.LastUUID != "" && c.LastUUID != "virtual" {
		return b.persistent.listDirectory(ctx, p, fs, req, c, limit)
	}
	docs, apiErr := b.files(ctx, fs)
	if apiErr != nil {
		return out, apiErr
	}
	if req.Path == transcriptRoot && len(docs) == 0 {
		return b.persistent.listDirectory(ctx, p, fs, req, c, limit)
	}
	if len(docs) == 0 {
		return out, notFound("resource does not exist")
	}
	out.Entries = []entryPayload{}
	var names []string
	byPath := make(map[string]harnesstranscript.Document)
	if req.Path == transcriptRoot {
		names = append(names, segmentDirectory)
	}
	if req.Path == segmentDirectory || req.Recursive {
		for _, d := range docs {
			key := segmentDirectory + "/" + d.Name
			names = append(names, key)
			byPath[key] = d
		}
	}
	sort.Strings(names)
	for _, name := range names {
		if name <= c.LastPath {
			continue
		}
		out.Entries = append(out.Entries, transcriptEntry(fs, byPath[name]))
		if len(out.Entries) == limit {
			var err error
			out.Cursor, err = encodeDirectoryCursor(directoryCursor{FilesystemID: req.FilesystemID, Path: req.Path, Recursive: req.Recursive, LastPath: name, LastUUID: "virtual"})
			if err != nil {
				return listDirectoryResponse{}, internalError("encode directory cursor", err)
			}
			return out, nil
		}
	}
	if req.Path == transcriptRoot {
		req.Cursor = ""
		page, apiErr := b.persistent.listDirectory(ctx, p, fs, req, directoryCursor{}, limit-len(out.Entries))
		if apiErr != nil {
			return out, apiErr
		}
		out.Entries = append(out.Entries, page.Entries...)
		out.Cursor = page.Cursor
	}
	return out, nil
}

func (b transcriptBackend) lookup(ctx context.Context, fs db.FilestoreFilesystem, p string) (harnesstranscript.Document, *apiError) {
	docs, apiErr := b.files(ctx, fs)
	if apiErr != nil {
		return harnesstranscript.Document{}, apiErr
	}
	if p == segmentDirectory && len(docs) > 0 {
		return harnesstranscript.Document{}, nil
	}
	for _, d := range docs {
		if p == segmentDirectory+"/"+d.Name {
			return d, nil
		}
	}
	return harnesstranscript.Document{}, notFound("resource does not exist")
}

func (b transcriptBackend) readMetadata(ctx context.Context, _ Principal, fs db.FilestoreFilesystem, p string) (entryPayload, *apiError) {
	doc, apiErr := b.lookup(ctx, fs, p)
	if apiErr != nil {
		return entryPayload{}, apiErr
	}
	return transcriptEntry(fs, doc), nil
}

func (b transcriptBackend) readFile(ctx context.Context, _ Principal, fs db.FilestoreFilesystem, req readFileRequest) (readFileResult, *apiError) {
	doc, apiErr := b.lookup(ctx, fs, req.Path)
	if apiErr != nil {
		return readFileResult{}, apiErr
	}
	if doc.Name == "" {
		return readFileResult{}, failedPrecondition("path is not a file")
	}
	r, size, apiErr := resolveReadRange(req.Range, int64(len(doc.Text)))
	if apiErr != nil {
		return readFileResult{}, apiErr
	}
	var start int64
	if r != nil {
		start = r.Offset
	}
	return readFileResult{Body: io.NopCloser(strings.NewReader(doc.Text[start : start+size])), Size: size, MediaType: transcriptMediaType}, nil
}
