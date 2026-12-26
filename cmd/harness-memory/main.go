package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
)

type evidence struct {
	Index     int    `json:"index"`
	Source    bool   `json:"source_match"`
	Written   bool   `json:"successful_write_match"`
	Retained  *bool  `json:"snapshot_match"`
	Retrieved bool   `json:"retrieval_match"`
	Stage     string `json:"stage"`
	terms     []string
}

type counts struct {
	Writes   int `json:"writes"`
	Searches int `json:"searches"`
	Reads    int `json:"reads"`
	Failed   int `json:"failed"`
	Pending  int `json:"pending"`
}

type report struct {
	Writers  counts     `json:"writers"`
	Reader   counts     `json:"reader"`
	Verdict  string     `json:"verdict"`
	Evidence []evidence `json:"evidence"`
}

func (e evidence) stage(verdict string) string {
	switch {
	case !e.Source:
		return "source_unmatched"
	case e.Retrieved && verdict == "fail":
		return "retrieved_with_wrong_answer"
	case e.Retrieved:
		return "retrieved"
	case e.Retained == nil:
		return "retention_unknown"
	case *e.Retained:
		return "retained_without_retrieval_match"
	case e.Written:
		return "written_without_snapshot_match"
	default:
		return "no_write_or_snapshot_match"
	}
}

func (r *report) match(text string, apply func(*evidence)) {
	text = strings.ToLower(text)
	for i := range r.Evidence {
		for _, term := range r.Evidence[i].terms {
			if strings.Contains(text, term) {
				apply(&r.Evidence[i])
				break
			}
		}
	}
}

func (r *report) snapshot(name string) error {
	raw, err := os.ReadFile(name)
	var documents []string
	if err != nil || json.Unmarshal(raw, &documents) != nil || documents == nil {
		return errors.New("expected a snapshot array of document strings")
	}
	for i := range r.Evidence {
		r.Evidence[i].Retained = new(bool)
	}
	for _, s := range documents {
		r.match(s, func(e *evidence) { *e.Retained = true })
	}
	return nil
}

func main() {
	if err := run(os.Args[1:], os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string, in io.Reader, out io.Writer) error {
	f := flag.NewFlagSet("harness-memory", flag.ContinueOnError)
	var writers []string
	f.Func("writer", "writer transcript JSONL (repeatable)", func(s string) error { writers = append(writers, s); return nil })
	reader := f.String("reader", "", "answer transcript JSONL")
	snapshot := f.String("snapshot", "", "pre-answer memory contents as a JSON string array")
	verdict := f.String("verdict", "unknown", "pass, fail or unknown")
	if err := f.Parse(args); err != nil {
		return err
	}
	if f.NArg() != 0 || len(writers) == 0 || *reader == "" || (*verdict != "unknown" && *verdict != "pass" && *verdict != "fail") {
		return errors.New("expected -writer FILE ... -reader FILE [-snapshot FILE] [-verdict pass|fail|unknown] and evidence groups on stdin")
	}
	r := report{Verdict: *verdict}
	if err := r.loadTerms(in); err != nil {
		return err
	}
	for _, name := range writers {
		if err := r.scan(name, true); err != nil {
			return fmt.Errorf("writer: %w", err)
		}
	}
	if *snapshot != "" {
		if err := r.snapshot(*snapshot); err != nil {
			return err
		}
	}
	if err := r.scan(*reader, false); err != nil {
		return fmt.Errorf("reader: %w", err)
	}
	for i, e := range r.Evidence {
		r.Evidence[i].Stage = e.stage(*verdict)
	}
	return json.NewEncoder(out).Encode(r)
}

func (r *report) loadTerms(in io.Reader) error {
	var groups [][]string
	dec := json.NewDecoder(in)
	if dec.Decode(&groups) != nil || len(groups) == 0 || dec.Decode(new(json.RawMessage)) != io.EOF {
		return errors.New("expected a JSON array of evidence groups")
	}
	for i, terms := range groups {
		if len(terms) == 0 {
			return errors.New("empty evidence group")
		}
		for j, t := range terms {
			terms[j] = strings.ToLower(strings.TrimSpace(t))
			if terms[j] == "" {
				return errors.New("empty evidence term")
			}
		}
		r.Evidence = append(r.Evidence, evidence{Index: i + 1, terms: terms})
	}
	return nil
}
