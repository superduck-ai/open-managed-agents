package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/devinit"
)

func runControl(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 || isHelpArg(args[0]) {
		writeControlUsage(stdout)
		return nil
	}
	opts, help, err := parseControlArgs(args)
	if err != nil {
		writeControlUsage(stderr)
		return err
	}
	if help {
		writeControlUsage(stdout)
		return nil
	}
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	return devinit.RunControl(context.Background(), cwd, opts, stdout)
}

func parseControlArgs(args []string) (devinit.ControlOptions, bool, error) {
	var opts devinit.ControlOptions
	var positionals []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if isHelpArg(arg) {
			return opts, true, nil
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			positionals = append(positionals, strings.TrimSpace(arg))
			continue
		}
		next, err := consumeControlFlag(&opts, args, i)
		if err != nil {
			return opts, false, err
		}
		i = next
	}
	if err := applyControlPositionals(&opts, positionals); err != nil {
		return opts, false, err
	}
	return opts, false, validateControlOptions(opts)
}

func consumeControlFlag(opts *devinit.ControlOptions, args []string, index int) (int, error) {
	raw := args[index]
	name, inlineVal, hasInline := strings.Cut(strings.TrimLeft(raw, "-"), "=")
	readValue := func() (string, int, error) {
		if hasInline {
			return strings.TrimSpace(inlineVal), index, nil
		}
		if index+1 >= len(args) {
			return "", index, fmt.Errorf("flag --%s requires a value", name)
		}
		return strings.TrimSpace(args[index+1]), index + 1, nil
	}
	readPositiveInt := func() (int, int, error) {
		val, next, err := readValue()
		if err != nil {
			return 0, index, err
		}
		parsed, convErr := strconv.Atoi(val)
		if convErr != nil || parsed <= 0 {
			return 0, index, fmt.Errorf("invalid integer value %q for --%s", val, name)
		}
		return parsed, next, nil
	}
	switch name {
	case "json":
		opts.JSON = true
		return index, nil
	case "all":
		opts.All = true
		return index, nil
	case "reuse-build":
		opts.ReuseBuild = true
		return index, nil
	case "container-only":
		opts.ContainerOnly = true
		return index, nil
	case "worktree":
		val, next, err := readValue()
		opts.Worktree = val
		return next, err
	case "instance":
		val, next, err := readPositiveInt()
		opts.Instance = val
		return next, err
	case "pid":
		val, next, err := readPositiveInt()
		opts.PID = val
		return next, err
	case "port":
		val, next, err := readPositiveInt()
		opts.Port = val
		return next, err
	case "session", "session-id":
		val, next, err := readValue()
		opts.SessionID = val
		return next, err
	case "sandbox", "sandbox-id":
		val, next, err := readValue()
		opts.SandboxID = val
		return next, err
	case "service":
		val, next, err := readValue()
		opts.Service = val
		return next, err
	case "signal":
		val, next, err := readValue()
		opts.Signal = val
		opts.SignalExplicit = true
		return next, err
	case "call-id":
		val, next, err := readValue()
		opts.CallID = val
		return next, err
	case "count":
		val, next, err := readPositiveInt()
		opts.Count = val
		return next, err
	case "slug":
		val, next, err := readValue()
		opts.Slug = val
		return next, err
	case "base-url":
		val, next, err := readValue()
		opts.BaseURL = val
		return next, err
	case "model":
		val, next, err := readValue()
		opts.Model = val
		return next, err
	case "api-key":
		val, next, err := readValue()
		opts.APIKey = val
		return next, err
	case "backend":
		val, next, err := readValue()
		opts.Backend = val
		return next, err
	case "timeout":
		val, next, err := readValue()
		if err != nil {
			return index, err
		}
		dur, durErr := time.ParseDuration(val)
		if durErr != nil || dur <= 0 {
			return index, fmt.Errorf("invalid duration %q for --timeout", val)
		}
		opts.Timeout = dur
		return next, nil
	default:
		return index, fmt.Errorf("unknown flag %q", raw)
	}
}

func applyControlPositionals(opts *devinit.ControlOptions, positionals []string) error {
	if len(positionals) == 0 {
		return fmt.Errorf("missing control resource (status, server, worker, tool-worker, sandbox, or infra)")
	}
	opts.Resource = positionals[0]
	if opts.Resource == "status" {
		if len(positionals) > 1 {
			return fmt.Errorf("status takes no positional arguments")
		}
		opts.Action = "status"
		return nil
	}
	if len(positionals) < 2 {
		return fmt.Errorf("missing action for %s", opts.Resource)
	}
	opts.Action = positionals[1]
	if len(positionals) == 2 {
		return nil
	}
	if len(positionals) > 3 {
		return fmt.Errorf("too many positional arguments: %v", positionals[2:])
	}
	third := positionals[2]
	switch opts.Resource {
	case "server", "worker", "tool-worker":
		if third == "all" {
			opts.All = true
			return nil
		}
		inst, err := strconv.Atoi(third)
		if err != nil || inst <= 0 {
			return fmt.Errorf("invalid %s replica %q (expected 1, 2, 3, or all)", opts.Resource, third)
		}
		opts.Instance = inst
		return nil
	case "sandbox":
		if third == "all" {
			opts.All = true
			return nil
		}
		opts.SandboxID = third
		return nil
	case "infra":
		opts.Service = third
		return nil
	default:
		return fmt.Errorf("unknown control resource %q", opts.Resource)
	}
}

func validateControlOptions(opts devinit.ControlOptions) error {
	switch opts.Resource {
	case "status":
		return nil
	case "server":
		switch opts.Action {
		case "kill", "stop", "start", "restart":
			return nil
		default:
			return fmt.Errorf("unsupported server action %q (expected kill, stop, start, or restart)", opts.Action)
		}
	case "worker", "tool-worker":
		switch opts.Action {
		case "kill", "crash", "stop", "start", "restart":
			return nil
		default:
			return fmt.Errorf("unsupported %s action %q (expected kill, crash, stop, start, or restart)", opts.Resource, opts.Action)
		}
	case "sandbox":
		switch opts.Action {
		case "list", "kill", "pause", "unpause", "duplicate-execute":
			return nil
		default:
			return fmt.Errorf("unsupported sandbox action %q (expected list, kill, pause, unpause, or duplicate-execute)", opts.Action)
		}
	case "llm-provider":
		switch opts.Action {
		case "upsert", "delete":
			return nil
		default:
			return fmt.Errorf("unsupported llm-provider action %q (expected upsert or delete)", opts.Action)
		}
	case "infra":
		switch opts.Action {
		case "stop", "start", "restart", "kill":
			if opts.Service == "" {
				return fmt.Errorf("infra %s requires a service name", opts.Action)
			}
			return nil
		default:
			return fmt.Errorf("unsupported infra action %q (expected stop, start, restart, or kill)", opts.Action)
		}
	default:
		return fmt.Errorf("unknown control resource %q", opts.Resource)
	}
}

func isHelpArg(arg string) bool {
	return arg == "-h" || arg == "--help" || arg == "help"
}

func writeControlUsage(out io.Writer) {
	fmt.Fprintln(out, "usage:")
	fmt.Fprintln(out, "  dev-init ctl status [--worktree PATH] [--json]")
	fmt.Fprintln(out, "  dev-init ctl server <kill|stop|start|restart> [1|2|3|all] [--instance N] [--port P] [--pid PID] [--all] [--signal KILL|TERM] [--reuse-build] [--json]")
	fmt.Fprintln(out, "  dev-init ctl worker <kill|stop|start|restart> [1|2|3|all] [--instance N] [--session SESN_ID] [--pid PID] [--all] [--signal KILL|TERM] [--reuse-build] [--json]")
	fmt.Fprintln(out, "  dev-init ctl tool-worker <kill|stop|start|restart> [1|all] [--instance N] [--pid PID] [--all] [--signal KILL|TERM] [--reuse-build] [--json]")
	fmt.Fprintln(out, "  dev-init ctl sandbox <list|kill|pause|unpause|duplicate-execute> [SBX_ID|all] [--sandbox SBX_ID] [--session SESN_ID] [--call-id ID] [--count N] [--all] [--container-only] [--signal KILL|TERM] [--json]")
	fmt.Fprintln(out, "  dev-init ctl llm-provider <upsert|delete> --slug SLUG [--base-url URL] [--model ID] [--api-key KEY] [--backend messages] [--json]")
	fmt.Fprintln(out, "  dev-init ctl infra <stop|start|restart|kill> <caddy|e2b-local|nats|nats-2|nats-3|redis|minio|postgres> [--signal KILL|TERM] [--json]")
}
