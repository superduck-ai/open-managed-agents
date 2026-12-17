package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/pooltrace"
)

func wireExperiment(strategy string) bool { return pooltrace.WireMode(strategy) }

func runtimeExperiment(strategy string) bool { return pooltrace.RuntimeMode(strategy) }

func (b *bench) runtimeWindow(p *localityReport) error {
	if !runtimeExperiment(b.strategy) {
		return nil
	}
	period := time.Second * time.Duration(p.Sessions) / time.Duration(p.Rate)
	w := pooltrace.RuntimeWindow{From: p.Start.Add(period + time.Second).UnixNano(), Until: p.Start.Add(period * time.Duration(p.Rounds-1)).UnixNano()}
	return writeJSON(filepath.Join(b.dir, pooltrace.RuntimeFile), w)
}

func instrumentNATS(src string) (string, error) {
	const msg = "type Msg struct {"
	const queue = "if sub.pHead == nil {"
	if strings.Count(src, msg) != 1 || strings.Count(src, queue) != 1 {
		return "", errors.New("ambiguous NATS async queue probes")
	}
	src = strings.Replace(src, msg, msg+"\n BenchQueuedNS int64 `json:\"-\"`", 1)
	return strings.Replace(src, queue, "m.BenchQueuedNS=time.Now().UnixNano()\n"+queue, 1), nil
}

func (s *stack) buildArguments(ctx context.Context, overlay string) ([]string, error) {
	args := []string{"build", "-overlay", overlay, "-o", s.dir + "/"}
	if runtimeExperiment(s.strategy) {
		file, err := s.runtimeNATS(ctx)
		if err != nil {
			return nil, err
		}
		args = append(args, "-modfile", file)
	}
	return append(args, "./cmd/oma-server", "./cmd/oma-harness-worker", "./cmd/oma-tool-worker"), nil
}

func (s *stack) runtimeNATS(ctx context.Context) (string, error) {
	const module = "github.com/nats-io/nats.go"
	dir, err := exec.CommandContext(ctx, "go", "list", "-m", "-f", "{{.Dir}}", module).Output()
	if err != nil {
		return "", err
	}
	root := strings.TrimSpace(string(dir))
	if !filepath.IsAbs(root) {
		return "", errors.New("missing local NATS source")
	}
	dest := filepath.Join(s.dir, "nats-client")
	if err = os.CopyFS(dest, os.DirFS(root)); err != nil {
		return "", err
	}
	path := filepath.Join(dest, "nats.go")
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	src, err := instrumentNATS(string(raw))
	if err != nil {
		return "", err
	}
	if err = os.WriteFile(path, []byte(src), 0600); err != nil {
		return "", err
	}
	for _, ext := range []string{".mod", ".sum"} {
		data, e := os.ReadFile("go" + ext)
		if e != nil {
			return "", e
		}
		if e = os.WriteFile(filepath.Join(s.dir, "runtime"+ext), data, 0600); e != nil {
			return "", e
		}
	}
	file := filepath.Join(s.dir, "runtime.mod")
	cmd := exec.CommandContext(ctx, "go", "mod", "edit", "-modfile", file, "-replace", module+"="+dest)
	cmd.Stderr = os.Stderr
	return file, cmd.Run()
}
