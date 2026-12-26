package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/superduck-ai/open-managed-agents/internal/harnessmemory"
)

type record struct {
	Seq  int    `json:"entry_seq"`
	Kind string `json:"entry_kind"`
	Data string `json:"entry_data"`
}

type block struct {
	Type      string `json:"type"`
	ID        string `json:"id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
	Text      string `json:"text"`
}

type event struct {
	Source struct {
		Kind string `json:"kind"`
	} `json:"source"`
	Content []block `json:"content"`
	Message struct {
		Content []block `json:"content"`
		CallID  string  `json:"toolCallId"`
		Failed  *bool   `json:"isError"`
	} `json:"message"`
}

func (r *report) scan(name string, writer bool) error {
	f, err := os.Open(name)
	if err != nil {
		return errors.New("cannot open transcript")
	}
	defer f.Close()
	stats := &r.Reader
	if writer {
		stats = &r.Writers
	}
	pending := map[string]harnessmemory.Operation{}
	dec := json.NewDecoder(f)
	for i := 1; ; i++ {
		var rec record
		err := dec.Decode(&rec)
		if err == io.EOF && i > 1 {
			stats.Pending += len(pending)
			return nil
		}
		if err != nil || rec.Seq != i || rec.Kind == "" {
			return fmt.Errorf("invalid or incomplete export at record %d", i)
		}
		switch rec.Kind {
		case "turn_discarded":
			return errors.New("cannot attribute evidence across discarded turns")
		case "user/message", "assistant/message", "tool/result":
			var ev event
			if json.Unmarshal([]byte(rec.Data), &ev) != nil {
				return fmt.Errorf("invalid data at record %d", i)
			}
			if err := r.observe(rec.Kind, ev, writer, stats, pending); err != nil {
				return fmt.Errorf("record %d: %w", i, err)
			}
		}
	}
}

func (r *report) observe(kind string, ev event, writer bool, stats *counts, pending map[string]harnessmemory.Operation) error {
	switch kind {
	case "user/message":
		if writer && ev.Source.Kind == "user" {
			for _, b := range ev.Content {
				if b.Type == "text" {
					r.match(b.Text, func(e *evidence) { e.Source = true })
				}
			}
		}
	case "assistant/message":
		for _, b := range ev.Message.Content {
			if b.Type != "tool-call" {
				continue
			}
			if _, exists := pending[b.ID]; exists || b.ID == "" {
				return errors.New("ambiguous tool call")
			}
			if op, ok := harnessmemory.Parse(b.Name, json.RawMessage(b.Arguments)); ok {
				pending[b.ID] = op
			}
		}
	case "tool/result":
		op, ok := pending[ev.Message.CallID]
		if !ok {
			return nil
		}
		delete(pending, ev.Message.CallID)
		if ev.Message.Failed == nil {
			return errors.New("missing tool result status")
		}
		stats.count(op, *ev.Message.Failed)
		if *ev.Message.Failed {
			return nil
		}
		if writer && op.Stage == "write" {
			r.match(op.Written, func(e *evidence) { e.Written = true })
		}
		if !writer && op.ReturnsText {
			for _, b := range ev.Message.Content {
				if b.Type == "text" {
					r.match(b.Text, func(e *evidence) { e.Retrieved = true })
				}
			}
		}
	}
	return nil
}

func (c *counts) count(op harnessmemory.Operation, failed bool) {
	switch op.Stage {
	case "write":
		c.Writes++
	case "search":
		c.Searches++
	case "read":
		c.Reads++
	}
	if failed {
		c.Failed++
	}
}
