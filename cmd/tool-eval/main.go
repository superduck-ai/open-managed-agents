package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/superduck-ai/open-managed-agents/internal/tooleval"
)

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string, out io.Writer) error {
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	switch {
	case len(args) == 1 && args[0] == "static":
		c, err := tooleval.Load()
		if err != nil {
			return err
		}
		return enc.Encode(c)
	case len(args) == 2 && args[0] == "export":
		cases := tooleval.Suite(args[1])
		if len(cases) == 0 {
			return errors.New("unknown suite")
		}
		return enc.Encode(struct {
			Cases []tooleval.Case `json:"cases"`
		}{cases})
	case len(args) == 4 && args[0] == "harbor":
		return exportHarbor(args[1], args[2], args[3])
	case len(args) == 3 && args[0] == "harbor-verify":
		return harborVerify(args[1], args[2], enc)
	case len(args) == 2 && args[0] == "fixture":
		return fixture(args[1])
	case len(args) == 2 && args[0] == "rewards":
		rewards, err := tooleval.Rewards(args[1])
		if err != nil {
			return err
		}
		return enc.Encode(rewards)
	case len(args) == 3 && args[0] == "verify":
		ok, err := verify(args[1], args[2])
		if err != nil {
			return err
		}
		reward := 0
		if ok {
			reward = 1
		}
		return enc.Encode(map[string]int{"reward": reward})
	case len(args) == 2 && args[0] == "score":
		report, err := score(args[1])
		if err != nil {
			return err
		}
		if err = enc.Encode(report); err != nil {
			return err
		}
		if report.Passed != len(report.Trials) {
			return errors.New("tool evaluation failed")
		}
		return nil
	case len(args) == 3 && args[0] == "compare":
		return compare(args[1], args[2], enc)
	}
	return errors.New("tool-eval static | export contract|recovery|understanding|selection|arguments|negative|task|smoke | fixture NEW_DIR | harbor CASE_ID LINUX_BINARY NEW_DIR | rewards DIR | verify CASE_ID AFTER_DIR | score TRIALS.json | compare BASE.json CANDIDATE.json")
}

func fixture(dir string) error {
	if err := os.Mkdir(dir, 0700); err != nil {
		return err
	}
	for name, data := range tooleval.Fixture() {
		file := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			return err
		}
		if err := os.WriteFile(file, []byte(data), 0600); err != nil {
			return err
		}
	}
	return nil
}

func lookup(id string) (tooleval.Case, error) {
	suite, _, _ := strings.Cut(id, "-")
	for _, c := range tooleval.Suite(suite) {
		if c.ID == id {
			return c, nil
		}
	}
	return tooleval.Case{}, errors.New("unknown evaluation case")
}

func verify(id, dir string) (bool, error) {
	c, err := lookup(id)
	if err != nil {
		return false, err
	}
	after, err := tooleval.Snapshot(dir)
	if err != nil {
		return false, err
	}
	return tooleval.Verify(tooleval.InitialTree(), after, c.Expected), nil
}

type trial struct {
	ID      string           `json:"id"`
	Runtime string           `json:"execution_runtime"`
	Events  []tooleval.Event `json:"events"`
	Answer  string           `json:"answer"`
	After   string           `json:"after,omitempty"`
	Tokens  int64            `json:"tokens"`
}

type entry struct {
	ID string `json:"id"`
	tooleval.Result
	Workspace *bool `json:"workspace,omitempty"`
}

type report struct {
	Digest string  `json:"catalog_digest"`
	Passed int     `json:"passed"`
	Tokens int64   `json:"tokens"`
	Calls  int     `json:"calls"`
	Trials []entry `json:"trials"`
}

func load[T any](file string) (T, error) {
	var value T
	data, err := os.ReadFile(file)
	if err != nil {
		return value, err
	}
	err = json.Unmarshal(data, &value)
	return value, err
}

func score(file string) (report, error) {
	var summary report
	trials, err := load[[]trial](file)
	if err != nil {
		return summary, err
	}
	if len(trials) == 0 {
		return summary, errors.New("empty trial set")
	}
	catalog, err := tooleval.Load()
	if err != nil {
		return summary, err
	}
	summary.Digest = catalog.Digest
	for i, t := range trials {
		e, err := evaluate(t)
		if err != nil {
			return summary, fmt.Errorf("trial %d: %w", i, err)
		}
		summary.Trials = append(summary.Trials, e)
		if e.Passed {
			summary.Passed++
		}
		summary.Tokens += t.Tokens
		summary.Calls += e.Calls
	}
	return summary, nil
}

func evaluate(t trial) (entry, error) {
	e := entry{ID: t.ID}
	if t.Runtime != "cloud_harness" || t.Tokens < 0 || t.Events == nil {
		return e, errors.New("invalid runtime or trial evidence")
	}
	c, err := lookup(t.ID)
	if err != nil {
		return e, err
	}
	raw, err := json.Marshal(c.Rule)
	if err != nil {
		return e, err
	}
	rule, _, err := tooleval.Parse(raw)
	if err != nil {
		return e, err
	}
	e.Result, err = rule.Score(t.Events, t.Answer)
	if err != nil {
		return e, err
	}
	if strings.HasPrefix(t.ID, "task-") || t.After != "" {
		if t.After == "" {
			return e, errors.New("task requires a workspace snapshot")
		}
		ok, err := verify(t.ID, t.After)
		if err != nil {
			return e, err
		}
		e.Workspace = &ok
		e.Passed = e.Passed && ok
	}
	return e, nil
}

func compare(base, candidate string, enc *json.Encoder) error {
	a, err := load[report](base)
	if err != nil {
		return err
	}
	b, err := load[report](candidate)
	if err != nil {
		return err
	}
	if len(a.Trials) == 0 || !slices.EqualFunc(a.Trials, b.Trials, func(x, y entry) bool { return x.ID != "" && x.ID == y.ID }) {
		return errors.New("expected same non-empty ordered trial IDs")
	}
	var improved, regressed []string
	for i, x := range a.Trials {
		y := b.Trials[i]
		if x.Passed && !y.Passed {
			regressed = append(regressed, x.ID)
		}
		if !x.Passed && y.Passed {
			improved = append(improved, x.ID)
		}
	}
	return enc.Encode(struct {
		Improved   []string `json:"improved"`
		Regressed  []string `json:"regressed"`
		TokenDelta int64    `json:"token_delta"`
		CallDelta  int      `json:"call_delta"`
	}{improved, regressed, b.Tokens - a.Tokens, b.Calls - a.Calls})
}
