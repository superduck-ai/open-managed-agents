package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
)

const root = "tmp/harness-bench"

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, os.Args[1:])
	cancel()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func lock(path string) (*os.File, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		file.Close()
		return nil, err
	}
	return file, nil
}

func newStack(id string) (*stack, error) {
	dir, err := filepath.Abs(filepath.Join(root, id, "private"))
	return &stack{dir: dir, project: "oma-bench-" + id, children: make(map[int]*process)}, err
}

func collect(ctx context.Context) error {
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.IsDir() || !regexp.MustCompile("^[a-f0-9]{32}$").MatchString(entry.Name()) {
			continue
		}
		s, err := newStack(entry.Name())
		if err != nil {
			return err
		}
		if err = collectStack(ctx, s); err != nil {
			return err
		}
	}
	return nil
}

func collectStack(ctx context.Context, s *stack) error {
	dir := filepath.Dir(s.dir)
	l, err := lock(filepath.Join(dir, "lock"))
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return nil
	}
	if err != nil {
		return err
	}
	defer l.Close()
	mark, err := os.ReadFile(filepath.Join(s.dir, "owner"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || string(mark) != s.project {
		return errors.New("invalid ownership marker")
	}
	paths, err := filepath.Glob(s.dir + "/*.pid")
	if err != nil {
		return err
	}
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		pid, err := strconv.Atoi(string(data))
		if err != nil || pid <= 1 {
			return errors.New("invalid child pid")
		}
		if syscall.Kill(pid, 0) == syscall.ESRCH {
			continue
		}
		line, err := exec.CommandContext(ctx, "ps", "-p", string(data), "-o", "command=").Output()
		if err != nil || !strings.HasPrefix(strings.TrimSpace(string(line)), s.dir+"/oma-") {
			return errors.New("child identity mismatch")
		}
		if err = syscall.Kill(pid, syscall.SIGKILL); err != nil {
			return err
		}
	}
	return s.cleanup()
}

func run(ctx context.Context, args []string) (err error) {
	if len(args) == 0 {
		return errors.New("usage: harness-bench doctor | run | replay | gc")
	}
	if args[0] == "gc" {
		return collect(ctx)
	}
	plans, err := parse(args)
	if err != nil {
		return err
	}
	id := strings.ReplaceAll(uuid.NewString(), "-", "")
	s, err := newStack(id)
	if err != nil {
		return err
	}
	dir := filepath.Dir(s.dir)
	if err = os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	l, err := lock(filepath.Join(dir, "lock"))
	if err != nil {
		return err
	}
	defer l.Close()
	if err = os.Mkdir(s.dir, 0700); err != nil {
		return err
	}
	if err = os.WriteFile(filepath.Join(s.dir, "owner"), []byte(s.project), 0600); err != nil {
		return err
	}
	fmt.Println(dir)
	started := time.Now()
	defer func() {
		clean := s.cleanup()
		err = errors.Join(err, clean)
		err = errors.Join(err, report(dir, plans, time.Since(started), err, clean))
	}()
	if plans.Profile == "release" && plans.Shards > 1 && plans.ShardIndex < 0 {
		s.shardedParent = true
		if err = runShardedRelease(ctx, s, plans); err != nil {
			return err
		}
		return plans.validate()
	}
	if err = execute(ctx, s, plans); err != nil {
		return err
	}
	return plans.validate()
}
