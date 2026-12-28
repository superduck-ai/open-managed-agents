package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/tooleval"
)

type record struct {
	ID        string           `json:"id"`
	Model     string           `json:"model"`
	Session   string           `json:"session"`
	Sandbox   string           `json:"sandbox"`
	Runtime   string           `json:"execution_runtime"`
	Events    []tooleval.Event `json:"events"`
	Answer    string           `json:"answer"`
	Tokens    int64            `json:"tokens"`
	Duration  int64            `json:"duration_ms"`
	Workspace bool             `json:"workspace"`
	Error     string           `json:"error,omitempty"`
	Reclaimed bool             `json:"reclaimed"`
	Archived  bool             `json:"archived"`
	tooleval.Result
}

func (r *record) extract(events []message) {
	r.Events = []tooleval.Event{}
	for _, e := range events {
		switch e.Type {
		case "span.model_request_end":
			r.Tokens += e.Usage.Input + e.Usage.Output + e.Usage.Cache + e.Usage.Write
		case "agent.message":
			var blocks []struct {
				Text string `json:"text"`
			}
			if json.Unmarshal(e.Content, &blocks) == nil {
				var parts []string
				for _, block := range blocks {
					parts = append(parts, block.Text)
				}
				r.Answer = strings.TrimSpace(strings.Join(parts, "\n"))
			}
		case "agent.tool_use", "agent.tool_result", "agent.custom_tool_use", "agent.mcp_tool_use":
			if e.Type == "agent.tool_result" {
				e.Empty = tooleval.EmptyResult(e.Content)
			}
			r.Events = append(r.Events, e.Event)
		}
	}
}

func (c *client) attempt(ctx context.Context, item tooleval.Case, r *record) error {
	ctx, cancel := context.WithTimeout(ctx, 130*time.Second)
	defer cancel()
	session, err := c.call(ctx, "sessions", map[string]string{"agent": c.agent, "environment_id": c.env, "title": "Tool baseline " + item.ID, "execution_runtime": "cloud_harness"})
	if err != nil {
		return err
	}
	r.Session = session.ID
	r.Runtime = session.Runtime
	defer func() {
		r.Archived = c.archive("sessions", session.ID) == nil
		if r.Archived && r.Sandbox != "" {
			r.Reclaimed = c.reclaimed(r.Sandbox)
		}
	}()
	if session.Runtime != "cloud_harness" {
		return errors.New("runtime mismatch")
	}
	key, err := c.prepare(ctx, session.ID)
	if err != nil {
		return err
	}
	r.Sandbox = key
	start := time.Now()
	events, err := c.turn(ctx, session.ID, item.Query)
	r.Duration = time.Since(start).Milliseconds()
	if err != nil {
		return err
	}
	r.extract(events)
	tree, err := c.tree(ctx, key)
	if err != nil {
		return err
	}
	r.Workspace = tooleval.Verify(tooleval.InitialTree(), tree, item.Expected)
	raw, err := json.Marshal(item.Rule)
	if err != nil {
		return err
	}
	rule, _, err := tooleval.Parse(raw)
	if err != nil {
		return err
	}
	r.Result, err = rule.Score(r.Events, r.Answer)
	r.Passed = r.Passed && r.Workspace
	return err
}

func (c *client) reclaimed(id string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for ctx.Err() == nil {
		req, err := http.NewRequestWithContext(ctx, "GET", c.e2bURL+"/sandboxes/"+id, nil)
		if err != nil {
			return false
		}
		req.Header.Set("X-API-Key", c.e2bKey)
		res, err := c.http.Do(req)
		if err != nil {
			return false
		}
		res.Body.Close()
		if res.StatusCode == 404 {
			return true
		}
		time.Sleep(500 * time.Millisecond)
	}
	return false
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
func run() (err error) {
	if len(os.Args) == 3 && os.Args[1] == "report" {
		return report(os.Args[2])
	}
	profile := flag.String("profile", "smoke", "suite")
	dir := flag.String("dir", "", "output directory")
	port := flag.Int("port", 0, "bound local API port")
	model := flag.String("model", "default/deepseek/deepseek-flash", "model ID")
	jobs := flag.Int("jobs", 1, "parallel sessions")
	filter := flag.String("filter", "", "case ID suffix")
	limit := flag.Int("limit", 0, "case limit")
	flag.Parse()
	if *jobs < 1 || *jobs > 12 || *port <= 0 || *dir == "" {
		return errors.New("invalid baseline settings")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err = os.MkdirAll(*dir, 0700); err != nil {
		return err
	}
	var cases []tooleval.Case
	for p := range strings.SplitSeq(*profile, ",") {
		rows := tooleval.Suite(p)
		if len(rows) == 0 {
			return errors.New("invalid suite")
		}
		for _, item := range rows {
			if !strings.HasSuffix(item.ID, *filter) {
				continue
			}
			if _, e := os.Stat(filepath.Join(*dir, item.ID+".json")); os.IsNotExist(e) {
				cases = append(cases, item)
			}
		}
	}
	if *limit > 0 && *limit < len(cases) {
		cases = cases[:*limit]
	}
	if len(cases) == 0 {
		return nil
	}
	c, err := open(ctx, *port)
	if err != nil {
		return err
	}
	defer c.db.Close()
	defer func() { err = errors.Join(err, c.archive("agents", c.agent), c.archive("environments", c.env)) }()
	if err = c.setup(ctx, *model); err != nil {
		return err
	}
	return c.trials(ctx, cases, *jobs, *dir, *model)
}
func (c *client) trials(ctx context.Context, cases []tooleval.Case, jobs int, dir, model string) error {
	queue := make(chan tooleval.Case, len(cases))
	for _, item := range cases {
		queue <- item
	}
	close(queue)
	var group sync.WaitGroup
	failures := make(chan error, len(cases))
	for range jobs {
		group.Go(func() {
			for item := range queue {
				if ctx.Err() != nil {
					return
				}
				r := record{ID: item.ID, Model: model}
				if e := c.attempt(ctx, item, &r); e != nil {
					r.Error = e.Error()
				}
				data, e := json.MarshalIndent(r, "", "  ")
				if e == nil {
					e = os.WriteFile(filepath.Join(dir, item.ID+".json"), data, 0600)
				}
				fmt.Printf("%s passed=%t archived=%t ms=%d calls=%d tokens=%d err=%s\n", item.ID, r.Passed, r.Archived, r.Duration, r.Calls, r.Tokens, r.Error)
				if e != nil || r.Error != "" || !r.Archived || !r.Reclaimed {
					failures <- fmt.Errorf("%s: incomplete trial", item.ID)
				}
			}
		})
	}
	group.Wait()
	close(failures)
	return errors.Join(ctx.Err(), <-failures)
}
