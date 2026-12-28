package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/runtime/e2bruntime"
	"github.com/superduck-ai/open-managed-agents/internal/tooleval"
)

func pack() (string, error) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, text := range tooleval.Fixture() {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0666, Size: int64(len(text))}); err != nil {
			return "", err
		}
		if _, err := tw.Write([]byte(text)); err != nil {
			return "", err
		}
	}
	if err := tw.Close(); err != nil {
		return "", err
	}
	if err := gz.Close(); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(buf.Bytes()), nil
}

func (c *client) command(ctx context.Context, id, cmd string) (string, error) {
	out, err := c.provider.RunCommand(ctx, id, e2bruntime.CommandRequest{Command: cmd, Timeout: 20 * time.Second})
	if err != nil {
		return "", fmt.Errorf("sandbox exec %w", err)
	}
	if out.ExitCode != 0 {
		return "", fmt.Errorf("sandbox command exit %d", out.ExitCode)
	}
	return string(out.Stdout), nil
}

func (c *client) prepare(ctx context.Context, id string) (string, error) {
	events, err := c.turn(ctx, id, "沙箱初始化。只调用一次 Bash 执行 printf READY，然后只回答 READY。后续是独立任务。")
	if err != nil {
		return "", fmt.Errorf("warmup: %w", err)
	}
	ran := false
	for _, e := range events {
		if e.Type == "agent.tool_result" && !e.Failed {
			ran = true
		}
	}
	if !ran {
		return "", errors.New("warmup no successful tool")
	}
	code, err := c.db.GetCodeSessionBySessionExternalID(ctx, c.workspace, id)
	if err != nil {
		return "", err
	}
	sbx, err := c.db.GetResumableEnvironmentSandboxForCodeSession(ctx, code.ExternalID)
	if err != nil {
		return "", err
	}
	if sbx.ProviderSandboxID == nil {
		return "", errors.New("missing sandbox")
	}
	key := *sbx.ProviderSandboxID
	data, err := pack()
	if err != nil {
		return "", err
	}
	_, err = c.command(ctx, key, "set -e; umask 000; mkdir /tmp/oma-eval; cd /tmp/oma-eval; printf %s "+data+" | base64 -d | tar xzf -")
	return key, err
}

func (c *client) tree(ctx context.Context, key string) (tooleval.Tree, error) {
	raw, err := c.command(ctx, key, `set -e; cd /tmp/oma-eval; test -z "$(find . ! -type f ! -type d -print -quit)"; find . -type f -exec sha256sum {} +`)
	if err != nil {
		return nil, err
	}
	tree := tooleval.Tree{}
	for line := range strings.SplitSeq(raw, "\n") {
		if line == "" {
			continue
		}
		digest, name, ok := strings.Cut(line, "  ./")
		data, err := hex.DecodeString(digest)
		if !ok || err != nil || len(data) != 32 {
			return nil, errors.New("bad sandbox manifest")
		}
		tree[name] = [32]byte(data)
	}
	if len(tree) == 0 {
		return nil, errors.New("empty sandbox manifest")
	}
	return tree, nil
}
