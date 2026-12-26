package codesessions

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"path"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/harnesstranscript"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

func (s *Service) WithTranscripts(view *harnesstranscript.View) *Service {
	s.transcripts = view
	return s
}

type transcriptQuery struct {
	File        string `json:"file_path"`
	Path        string `json:"path"`
	Pattern     string `json:"pattern"`
	Include     string `json:"include"`
	Mode        string `json:"output_mode"`
	Start       int    `json:"start_line"`
	End         *int   `json:"end_line"`
	Limit       *int   `json:"head_limit"`
	Offset      int    `json:"offset"`
	Numbers     *bool  `json:"-n"`
	Insensitive bool   `json:"-i"`
}

func parseTranscriptQuery(name string, args json.RawMessage) (transcriptQuery, bool) {
	var q transcriptQuery
	decoder := json.NewDecoder(bytes.NewReader(args))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&q) != nil {
		return q, false
	}
	switch name {
	case "read":
		q.Path = q.File
	case "glob", "grep":
		if q.Pattern == "" || len(q.Pattern) > 2048 || strings.ContainsAny(q.Include, "{}!") {
			return q, false
		}
		if name == "glob" {
			if strings.HasPrefix(q.Pattern, harnesstranscript.Mount+"/") && q.Path == "" {
				q.Path = harnesstranscript.Mount
				q.Pattern = strings.TrimPrefix(q.Pattern, q.Path+"/")
			}
			q.Pattern = strings.TrimPrefix(q.Pattern, "**/")
			if strings.ContainsAny(q.Pattern, "/{}!") {
				return q, false
			}
		}
	default:
		return q, false
	}
	q.Path = strings.TrimSuffix(q.Path, "/")
	return q, path.Clean(q.Path) == q.Path && (q.Path == harnesstranscript.Mount || strings.HasPrefix(q.Path, harnesstranscript.Mount+"/"))
}

func (s *Service) transcriptTool(ctx context.Context, item db.HarnessToolExecution, name string) (sessioncontract.HarnessToolResult, bool) {
	t := item.Turn
	if s.transcripts == nil || t.EffectiveThreadUUID() != t.SessionUUID {
		return sessioncontract.HarnessToolResult{}, false
	}
	q, ok := parseTranscriptQuery(name, item.Arguments)
	if !ok {
		return sessioncontract.HarnessToolResult{}, false
	}
	start := time.Now()
	files, err := s.transcripts.Files(ctx, t.OrganizationUUID, t.WorkspaceUUID, t.SessionUUID)
	if err != nil {
		return transcriptFailure("Transcript unavailable."), true
	}
	result, ok := q.run(ctx, name, files)
	s.logger.InfoContext(ctx, "compaction transcript lookup", "session_uuid", t.SessionUUID, "tool", name, "elapsed_us", time.Since(start).Microseconds(), "result_bytes", len(result.Text), "handled", ok)
	return result, ok
}

func transcriptFailure(msg string) sessioncontract.HarnessToolResult {
	return sessioncontract.HarnessToolResult{Text: msg, Failed: true}
}

type transcriptOutput struct {
	strings.Builder
	skip, remaining int
}

func (o *transcriptOutput) line(prefix, line string) bool {
	if o.skip > 0 {
		o.skip--
		return true
	}
	if o.remaining <= 0 {
		return false
	}
	o.remaining--
	room := 32000 - o.Len() - len(prefix)
	if room < 0 {
		return false
	}
	o.WriteString(prefix)
	if len(line) > room {
		for room > 0 && !utf8.RuneStart(line[room]) {
			room--
		}
		o.WriteString(line[:room])
		o.WriteString("\n[truncated; narrow your query]")
		return false
	}
	o.WriteString(line)
	o.WriteByte('\n')
	return o.remaining > 0
}

func (q transcriptQuery) run(ctx context.Context, name string, files []harnesstranscript.Document) (sessioncontract.HarnessToolResult, bool) {
	if q.Start < 0 || q.Offset < 0 || q.End != nil && *q.End <= q.Start || q.Limit != nil && *q.Limit < 0 {
		return transcriptFailure("Invalid range."), true
	}
	o := &transcriptOutput{skip: q.Offset, remaining: 250}
	if q.Limit != nil {
		o.remaining = *q.Limit
	}
	if name == "glob" || o.remaining == 0 {
		o.remaining = 1 << 30
	}
	if name == "read" {
		o.remaining = 2000
		if q.End != nil {
			o.remaining = min(o.remaining, *q.End-q.Start)
		}
	}
	var re *regexp.Regexp
	if name == "grep" {
		if q.Insensitive {
			q.Pattern = "(?i)" + q.Pattern
		}
		var err error
		re, err = regexp.Compile(q.Pattern)
		if err != nil {
			return sessioncontract.HarnessToolResult{}, false
		}
	}
	found := false
	for _, doc := range files {
		p := harnesstranscript.Mount + "/" + doc.Name
		if p != q.Path && (q.Path != harnesstranscript.Mount || name == "read") {
			continue
		}
		found = true
		if !q.scan(ctx, o, name, p, doc, re) {
			break
		}
	}
	if ctx.Err() != nil {
		return transcriptFailure("Search canceled."), true
	}
	if !found {
		return transcriptFailure("Transcript file not found."), true
	}
	if o.Len() == 0 && name != "read" {
		return sessioncontract.HarnessToolResult{Text: "No matches found."}, true
	}
	return sessioncontract.HarnessToolResult{Text: o.String()}, true
}

func (q transcriptQuery) scan(ctx context.Context, o *transcriptOutput, name, p string, doc harnesstranscript.Document, re *regexp.Regexp) bool {
	if name == "glob" {
		match, _ := path.Match(q.Pattern, doc.Name)
		return !match || o.line("", p)
	}
	if q.Include != "" {
		if match, _ := path.Match(q.Include, doc.Name); !match {
			return true
		}
	}
	num, count := 0, 0
	for line := range strings.SplitSeq(strings.TrimSuffix(doc.Text, "\n"), "\n") {
		if ctx.Err() != nil {
			return false
		}
		num++
		if name == "read" {
			if num > q.Start && !o.line(fmt.Sprintf("%d\t", num), line) {
				return false
			}
			continue
		}
		if !re.MatchString(line) {
			continue
		}
		count++
		switch q.Mode {
		case "content":
			prefix := p + ":"
			if q.Numbers == nil || *q.Numbers {
				prefix = fmt.Sprintf("%s:%d:", p, num)
			}
			if !o.line(prefix, line) {
				return false
			}
		case "count":
		default:
			return o.line("", p)
		}
	}
	if count > 0 && q.Mode == "count" {
		return o.line(p+":", fmt.Sprint(count))
	}
	return true
}
