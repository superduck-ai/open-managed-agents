package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/superduck-ai/open-managed-agents/internal/tooleval"
)

const harborTemplate = `schema_version = "1.1"

[task]
name = "oma/%s"
description = "OMA sandbox tools"
authors = []
keywords = ["tools"]

[verifier]
timeout_sec = 60.0

[agent]
timeout_sec = 120.0

[environment]
build_timeout_sec = 600.0
cpus = 1
memory_mb = 2048
storage_mb = 10240
`

func harborCase(id string) (tooleval.Case, error) {
	c, err := lookup(id)
	if err != nil || !strings.HasPrefix(id, "task-") {
		return c, errors.New("Harbor requires a task case")
	}
	if c.Expected == nil {
		c.Query += " 请将答案写入 /tmp/oma-eval/answer.txt，不加换行，保留原文件。"
		c.Expected = map[string]string{"answer.txt": c.Rule.Answer}
	}
	return c, nil
}

func exportHarbor(id, binary, dir string) error {
	c, err := harborCase(id)
	if err != nil {
		return err
	}
	program, err := os.ReadFile(binary)
	if err != nil {
		return err
	}
	if len(program) < 4 || string(program[:4]) != "\x7fELF" {
		return errors.New("expected a Linux build of tool-eval")
	}
	if err = os.Mkdir(dir, 0755); err != nil {
		return err
	}
	for _, sub := range []string{"environment", "tests"} {
		if err = os.Mkdir(filepath.Join(dir, sub), 0755); err != nil {
			return err
		}
	}
	if err = fixture(filepath.Join(dir, "environment", "fixture")); err != nil {
		return err
	}
	for name, content := range map[string]string{
		"instruction.md":         c.Query + "\n",
		"task.toml":              fmt.Sprintf(harborTemplate, id),
		"environment/Dockerfile": "FROM debian:bookworm-slim\nRUN apt-get update && apt-get install -y --no-install-recommends ripgrep && rm -rf /var/lib/apt/lists/*\nCOPY fixture /tmp/oma-eval\nWORKDIR /tmp/oma-eval\n",
		"tests/test.sh":          fmt.Sprintf("set -eu\n/tests/tool-eval harbor-verify %s /tmp/oma-eval > /logs/verifier/reward.json\n", id),
	} {
		if err = os.WriteFile(filepath.Join(dir, name), []byte(content), 0755); err != nil {
			return err
		}
	}
	return os.WriteFile(filepath.Join(dir, "tests", "tool-eval"), program, 0755)
}

func harborVerify(id, dir string, enc *json.Encoder) error {
	c, err := harborCase(id)
	if err != nil {
		return err
	}
	tree, err := tooleval.Snapshot(dir)
	if err != nil {
		return err
	}
	reward := 0
	if tooleval.Verify(tooleval.InitialTree(), tree, c.Expected) {
		reward = 1
	}
	return enc.Encode(map[string]int{"reward": reward})
}
