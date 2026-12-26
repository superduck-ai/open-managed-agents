package harnesstranscript

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/storage"
	"golang.org/x/sync/singleflight"
)

const (
	Mount           = "/mnt/transcripts/compaction"
	maxViewBytes    = 16 << 20
	maxSegmentBytes = 5 << 20
)

type Document struct {
	Name      string
	Text      string
	CreatedAt time.Time
}

type View struct {
	service *Service
	cache   *lru.Cache[string, []Document]
	loads   singleflight.Group
	slots   chan struct{}
}

func NewView(database *db.DB, objects storage.ObjectStore) *View {
	cache, err := lru.New[string, []Document](4)
	if err != nil {
		panic(err)
	}
	return &View{service: &Service{database: database, objects: objects}, cache: cache, slots: make(chan struct{}, 2)}
}

func (v *View) Files(ctx context.Context, org, workspace, session string) ([]Document, error) {
	database := v.service.database
	ref := db.HarnessTurnRef{OrganizationUUID: org, WorkspaceUUID: workspace, SessionUUID: session, ThreadUUID: session}
	wm, err := database.HarnessConversation(db.HarnessTurnLease{Ref: ref}).LoadWatermark(ctx, cloudharness.ThreadID(session))
	if err != nil || wm.CheckpointSeq == 0 {
		return nil, err
	}
	key := fmt.Sprintf("%s/%s/%s/%d", org, workspace, session, wm.CheckpointSeq)
	if files, ok := v.cache.Get(key); ok {
		return files, nil
	}
	result := v.loads.DoChan(key, func() (any, error) {
		load, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		select {
		case v.slots <- struct{}{}:
			defer func() { <-v.slots }()
		case <-load.Done():
			return nil, load.Err()
		}
		s, ok, err := database.GetSessionByUUID(load, workspace, session)
		if err != nil {
			return nil, err
		}
		if !ok || s.OrganizationUUID != org || !SupportsView(s.AgentSnapshot) {
			return []Document(nil), nil
		}
		files, err := v.build(load, session, wm.CheckpointSeq)
		if err == nil {
			v.cache.Add(key, files)
		}
		return files, err
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case r := <-result:
		if r.Err != nil {
			return nil, r.Err
		}
		return r.Val.([]Document), nil
	}
}

func SupportsView(raw json.RawMessage) bool {
	var snapshot struct {
		Multiagent json.RawMessage `json:"multiagent"`
	}
	return json.Unmarshal(raw, &snapshot) == nil && (len(snapshot.Multiagent) == 0 || string(snapshot.Multiagent) == "null")
}

var errViewLimit = errors.New("compaction transcript exceeds view budget")

func (v *View) build(ctx context.Context, session string, through int64) ([]Document, error) {
	var entries []db.HarnessTranscriptEntry
	size := 0
	add := func(e db.HarnessTranscriptEntry) error {
		if e.Seq > through {
			return nil
		}
		size += len(e.Data)
		if size > 64<<20 || len(entries) >= 100000 {
			return errViewLimit
		}
		entries = append(entries, e)
		return nil
	}
	snap, err := v.service.database.LoadHarnessTranscriptSnapshot(ctx, session, session, exportBatchBytes, add)
	if err != nil {
		return nil, err
	}
	if !segmentsCoverRange(snap.Segments, snap.SealedThroughSeq) {
		return nil, ErrIntegrity
	}
	for _, seg := range snap.Segments {
		if seg.FromSeq > through {
			break
		}
		if seg.RawBytes > 64<<20 {
			return nil, errViewLimit
		}
		rows, err := v.service.readAndDecodeSegment(ctx, seg)
		if err != nil {
			return nil, err
		}
		for _, e := range rows {
			if err := add(e); err != nil {
				return nil, err
			}
		}
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Seq < entries[j].Seq })
	if int64(len(entries)) != through {
		return nil, ErrIntegrity
	}
	return renderView(entries)
}

type viewBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
	Name string `json:"name"`
	ID   string `json:"id"`
}

type viewMessage struct {
	Content []viewBlock `json:"content"`
	CallID  string      `json:"toolCallId"`
}

type viewEvent struct {
	Source struct {
		Kind string `json:"kind"`
	} `json:"source"`
	Content  []viewBlock                 `json:"content"`
	Message  viewMessage                 `json:"message"`
	Shadowed []int64                     `json:"shadowedSeqs"`
	Sources  []int64                     `json:"sourceEventSeqs"`
	Summary  []cloudharness.SummaryBlock `json:"summary"`
}

type viewTurn struct{ role, text string }

func (e viewEvent) turn(kind string, tools map[string]string) viewTurn {
	var role string
	blocks := e.Message.Content
	switch kind {
	case "user/message":
		if e.Source.Kind != "user" {
			return viewTurn{}
		}
		role = "User"
		blocks = e.Content
	case "assistant/message":
		role = "Assistant"
	case "tool/result":
		name, ok := tools[e.Message.CallID]
		if !ok {
			return viewTurn{}
		}
		role = "Tool " + name
	default:
		return viewTurn{}
	}
	var lines []string
	for _, b := range blocks {
		if b.Type == "text" {
			lines = append(lines, b.Text)
		}
		if kind == "assistant/message" && b.ID != "" {
			switch strings.ToLower(b.Name) {
			case "bash", "read", "write", "edit", "glob", "grep":
				tools[b.ID] = b.Name
				lines = append(lines, "Tool call: "+b.Name)
			}
		}
	}
	return viewTurn{role, strings.Join(lines, "\n")}
}

func renderView(entries []db.HarnessTranscriptEntry) ([]Document, error) {
	discarded := map[string]bool{}
	for i, e := range entries {
		if e.Seq != int64(i+1) {
			return nil, ErrIntegrity
		}
		if e.Kind == "turn_discarded" {
			var d cloudharness.TurnDiscardedPayload
			if json.Unmarshal([]byte(e.Data), &d) != nil || d.TurnUUID == "" {
				return nil, ErrIntegrity
			}
			discarded[d.TurnUUID] = true
		}
	}
	turns := map[int64]viewTurn{}
	tools := map[string]string{}
	summaries := map[int64]viewEvent{}
	var files []Document
	var index strings.Builder
	index.WriteString("# Compacted conversation\n\n| File | Messages | Bytes | Keywords | Summary excerpt |\n|---|---:|---:|---|---|\n")
	size := 0
	for _, entry := range entries {
		if entry.TurnUUID != nil && discarded[*entry.TurnUUID] {
			continue
		}
		switch entry.Kind {
		case "user/message", "assistant/message", "tool/result", "compaction/summary":
		default:
			continue
		}
		var e viewEvent
		if err := json.Unmarshal([]byte(entry.Data), &e); err != nil {
			return nil, err
		}
		if entry.Kind == "compaction/summary" {
			summaries[entry.Seq] = e
			continue
		}
		if e.Source.Kind != "compact-checkpoint" {
			if t := e.turn(entry.Kind, tools); t.text != "" {
				turns[entry.Seq] = t
			}
			continue
		}
		for _, seq := range e.Sources {
			summary, ok := summaries[seq]
			if !ok {
				continue
			}
			delete(summaries, seq)
			doc := renderSegment(len(files)+1, summary, turns, entry.CreatedAt, &index)
			if doc.Text == "" {
				continue
			}
			size += len(doc.Text)
			if size+index.Len() > maxViewBytes {
				return nil, errViewLimit
			}
			files = append(files, doc)
		}
	}
	if len(files) == 0 {
		return nil, nil
	}
	return append(files, Document{"INDEX.md", index.String(), files[len(files)-1].CreatedAt}), nil
}

func renderSegment(number int, summary viewEvent, turns map[int64]viewTurn, at time.Time, index *strings.Builder) Document {
	name := fmt.Sprintf("segment_%03d.md", number)
	var parts []string
	for _, b := range summary.Summary {
		if b.Type == "text" {
			parts = append(parts, b.Text)
		}
	}
	text := strings.Join(parts, "\n")
	var body strings.Builder
	fmt.Fprintf(&body, "# Segment %03d\n\n## Summary\n\n%.32768s\n\n## Conversation\n", number, text)
	count, users, assistants, results := 0, 0, 0, 0
	truncated := false
	for _, seq := range summary.Shadowed {
		t, ok := turns[seq]
		if !ok {
			continue
		}
		delete(turns, seq)
		header := fmt.Sprintf("\n### %s (seq %d)\n\n", t.role, seq)
		if body.Len()+len(header)+len(t.text)+64 > maxSegmentBytes {
			truncated = true
			fmt.Fprintf(&body, "\n[TRUNCATED at %d bytes]\n", maxSegmentBytes)
			break
		}
		switch t.role {
		case "User":
			users++
		case "Assistant":
			assistants++
		default:
			results++
		}
		body.WriteString(header)
		body.WriteString(t.text)
		body.WriteByte('\n')
		count++
	}
	if count == 0 && !truncated {
		return Document{}
	}
	if body.Len()+96 <= maxSegmentBytes {
		fmt.Fprintf(&body, "\n## Statistics\n\nUser: %d, assistant: %d, tool results: %d\n", users, assistants, results)
	}
	excerpt := strings.ReplaceAll(strings.Join(strings.Fields(text), " "), "|", " ")
	fmt.Fprintf(index, "| %s | %d | %d | %.256s | %.160s |\n", name, count, body.Len(), summaryKeywords(text), excerpt)
	return Document{name, body.String(), at}
}
