package environments

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/gorilla/websocket"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/runtime/e2bruntime"
)

const (
	terminalModeTemplate    = "template"
	terminalModeLive        = "live"
	terminalTicketTTL       = time.Minute
	terminalMaxTickets      = 256
	terminalLiveStepTimeout = 10 * time.Minute
)

type terminalTicket struct {
	workspaceUUID string
	environmentID string
	owner         string
	mode          string
	fresh         bool
	config        json.RawMessage
	expiresAt     time.Time
}

type terminalSessionSpec struct {
	owner string
	mode  string
	fresh bool
	env   db.Environment
}

type livePackageStep struct {
	label   string
	command string
}

func (t *Terminals) issueTicket(workspaceUUID, environmentID, owner, mode string, fresh bool, configRaw json.RawMessage) string {
	var raw [24]byte
	_, _ = rand.Read(raw[:])
	id := hex.EncodeToString(raw[:])
	now := time.Now()
	t.mu.Lock()
	defer t.mu.Unlock()
	t.pruneTicketsLocked(now)
	if len(t.tickets) >= terminalMaxTickets {
		var oldestID string
		var oldestAt time.Time
		for key, item := range t.tickets {
			if oldestID == "" || item.expiresAt.Before(oldestAt) {
				oldestID = key
				oldestAt = item.expiresAt
			}
		}
		if oldestID != "" {
			delete(t.tickets, oldestID)
		}
	}
	t.tickets[id] = terminalTicket{
		workspaceUUID: workspaceUUID,
		environmentID: environmentID,
		owner:         owner,
		mode:          mode,
		fresh:         fresh,
		config:        configRaw,
		expiresAt:     now.Add(terminalTicketTTL),
	}
	return id
}

func (t *Terminals) consumeTicket(id, workspaceUUID, environmentID, owner string) (terminalTicket, bool) {
	now := time.Now()
	t.mu.Lock()
	defer t.mu.Unlock()
	t.pruneTicketsLocked(now)
	ticket, ok := t.tickets[id]
	if !ok {
		return terminalTicket{}, false
	}
	if ticket.workspaceUUID != workspaceUUID || ticket.environmentID != environmentID || ticket.owner != owner {
		return terminalTicket{}, false
	}
	delete(t.tickets, id)
	return ticket, true
}

func (t *Terminals) pruneTicketsLocked(now time.Time) {
	for key, ticket := range t.tickets {
		if now.After(ticket.expiresAt) {
			delete(t.tickets, key)
		}
	}
}

func (t *Terminals) prepareLive(ctx context.Context, env db.Environment, out *terminalConnection, end context.CancelCauseFunc) (terminalPrepared, error) {
	r := t.runner
	baseEnv := env
	baseEnv.BuildJobID = nil
	baseEnv.ResolvedBuildJobID = nil
	baseEnv.ResolvedTemplate = ""
	baseEnv.ResolvedPackages = nil
	resolution, _, err := r.resolveEnvironmentSandbox(baseEnv, nil)
	if err != nil {
		return terminalPrepared{}, fmt.Errorf("resolve sandbox: %w", err)
	}
	resolution.Timeout = t.cfg.MaxDuration
	resolution.KillOnTimeout = true
	resolution.Metadata["oma_purpose"] = "terminal"
	out.status(terminalModeLive, "creating", resolution.Template, "default", "")
	sandbox, err := r.provider.Create(ctx, baseEnv, nil, resolution)
	if err != nil {
		return terminalPrepared{}, fmt.Errorf("create sandbox: %w", err)
	}
	prepared := terminalPrepared{
		sandboxID:      sandbox.ID,
		template:       resolution.Template,
		templateSource: "default",
		envs:           resolution.Envs,
		configDigest:   terminalConfigDigest(env.Config),
		expiresAt:      time.Now().Add(t.cfg.MaxDuration),
	}
	out.status(terminalModeLive, "configuring", resolution.Template, "default", sandbox.ID)
	r.persistPackageSources(ctx, sandbox.ID)
	spec, err := decodeEnvironmentBuildSpec(env.Config)
	if err != nil {
		return prepared, fmt.Errorf("decode build spec: %w", err)
	}
	if spec != nil {
		t.runLiveBuildSpec(ctx, sandbox.ID, resolution.Template, env, spec, resolution.Envs, out)
		if ctx.Err() != nil {
			return prepared, context.Cause(ctx)
		}
	} else {
		t.printEnvironmentSummary(ctx, sandbox.ID, env, out)
	}
	out.status(terminalModeLive, "opening", resolution.Template, "default", sandbox.ID)
	size := out.currentSize()
	pty, err := t.pty.OpenPTY(ctx, sandbox.ID, e2bruntime.PTYRequest{
		Cols:    size.Cols,
		Rows:    size.Rows,
		Timeout: t.cfg.MaxDuration,
		Envs:    resolution.Envs,
		OnData:  terminalOutput(out, end),
	})
	if err != nil {
		return prepared, fmt.Errorf("open shell: %w", err)
	}
	out.setAttached()
	if latest := out.currentSize(); latest != size {
		_ = pty.Resize(ctx, latest.Cols, latest.Rows)
	}
	out.status(terminalModeLive, "ready", resolution.Template, "default", sandbox.ID)
	prepared.pty = pty
	return prepared, nil
}

func (t *Terminals) runLiveBuildSpec(ctx context.Context, sandboxID, template string, env db.Environment, spec *environmentBuildSpec, envs map[string]string, out *terminalConnection) {
	if !spec.Resources.empty() {
		out.print("\x1b[2mCustom resources apply when building a formal template.\x1b[0m")
	}
	ok := true
	if len(spec.Runtimes) > 0 {
		out.status(terminalModeLive, "installing", template, "default", sandboxID)
		cmd := runtimeLiveCommand(spec.Runtimes, t.runner.cfg.EnvironmentPackages)
		ok = t.runLiveStep(ctx, sandboxID, "Installing runtimes", cmd, nil, out)
	}
	if ok && spec.Packages != nil {
		out.status(terminalModeLive, "installing", template, "default", sandboxID)
		for _, step := range livePackageSteps(spec.Packages, t.runner.cfg.EnvironmentPackages) {
			if !t.runLiveStep(ctx, sandboxID, step.label, step.command, nil, out) {
				ok = false
				break
			}
		}
	}
	if ok && spec.InitScript != "" {
		out.status(terminalModeLive, "installing", template, "default", sandboxID)
		cmd := liveInitScriptCommand(spec.InitScript)
		ok = t.runLiveStep(ctx, sandboxID, "Running init script", cmd, envs, out)
	}
	if ctx.Err() != nil {
		return
	}
	t.printEnvironmentSummary(ctx, sandboxID, env, out)
	if ok {
		out.print("\r\n\x1b[32mEnvironment ready.\x1b[0m\r\n")
		return
	}
	out.print("\r\n\x1b[33mSetup failed. Interactive shell opened for debugging.\x1b[0m\r\n")
}

func (t *Terminals) runLiveStep(ctx context.Context, sandboxID, title, command string, envs map[string]string, out *terminalConnection) bool {
	out.print("\r\n\x1b[36m▸ %s\x1b[0m", title)
	streamed := false
	emit := func(chunk []byte) {
		if len(chunk) == 0 {
			return
		}
		streamed = true
		out.send(websocket.BinaryMessage, normalizeTerminalNewlines(chunk))
	}
	result, err := t.runner.provider.RunCommand(ctx, sandboxID, e2bruntime.CommandRequest{
		Command:  command,
		Timeout:  terminalLiveStepTimeout,
		Envs:     envs,
		OnStdout: emit,
		OnStderr: emit,
	})
	if ctx.Err() != nil {
		return false
	}
	if !streamed {
		if len(result.Stdout) > 0 {
			emit(result.Stdout)
		}
		if len(result.Stderr) > 0 {
			emit(result.Stderr)
		}
	}
	if err != nil {
		out.fail(fmt.Errorf("%s failed: %w", title, err))
		return false
	}
	if result.ExitCode != 0 {
		out.fail(fmt.Errorf("%s exited with code %d", title, result.ExitCode))
		return false
	}
	return true
}

func normalizeTerminalNewlines(chunk []byte) []byte {
	chunk = bytes.ReplaceAll(chunk, []byte("\r\n"), []byte("\n"))
	return bytes.ReplaceAll(chunk, []byte("\n"), []byte("\r\n"))
}

func liveProfilePrefix() string {
	return "[ ! -f " + packageSourceProfile + " ] || . " + packageSourceProfile + "; " +
		"[ ! -f " + runtimeProfile + " ] || . " + runtimeProfile + "; "
}

func liveInitScriptCommand(script string) string {
	return "cd /home/user && " + liveProfilePrefix() + "bash -eo pipefail -c " + shellQuote(script)
}

func quoteArgs(args []string) string {
	quoted := make([]string, len(args))
	for i, arg := range args {
		quoted[i] = shellQuote(arg)
	}
	return strings.Join(quoted, " ")
}

func livePackageSteps(packages *environmentPackages, sources config.EnvironmentPackageConfig) []livePackageStep {
	prefix := liveProfilePrefix()
	var steps []livePackageStep
	add := func(label string, args []string) {
		steps = append(steps, livePackageStep{label: label, command: prefix + quoteArgs(args)})
	}
	if len(packages.APT) > 0 {
		add("Installing apt packages", append([]string{"sh", "-c", `apt-get update && exec apt-get install -y -- "$@"`, "apt-get"}, packages.APT...))
	}
	if len(packages.Cargo) > 0 {
		add("Installing cargo packages", append([]string{"cargo", "install"}, packages.Cargo...))
	}
	if len(packages.Gem) > 0 {
		cmd := []string{"gem", "install"}
		if len(sources.Gem.Sources) > 0 {
			cmd = append(cmd, "--clear-sources")
		}
		for _, source := range sources.Gem.Sources {
			cmd = append(cmd, "--source", source)
		}
		add("Installing gem packages", append(cmd, packages.Gem...))
	}
	if len(packages.Go) > 0 {
		var cmds []string
		for _, spec := range packages.Go {
			cmds = append(cmds, quoteArgs(packageInstallEnvironment("GOPROXY", sources.Go.Proxy, []string{"go", "install", spec})))
		}
		steps = append(steps, livePackageStep{label: "Installing go packages", command: prefix + strings.Join(cmds, " && ")})
	}
	if len(packages.NPM) > 0 {
		cmd := append([]string{"npm", "install", "--global"}, sources.NPM.Options()...)
		add("Installing npm packages", append(append(cmd, "--"), packages.NPM...))
	}
	if len(packages.PIP) > 0 {
		add("Installing pip packages", append(packageInstallEnvironment("PIP_INDEX_URL", sources.PIP.IndexURL, []string{"pip", "install"}), packages.PIP...))
	}
	return steps
}
