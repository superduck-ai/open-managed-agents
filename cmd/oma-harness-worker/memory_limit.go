package main

import (
	"log/slog"
	"os"
	"runtime/debug"
	"strconv"
	"strings"
)

const (
	defaultWorkerMemoryLimit int64 = 384 << 20
	minAutoMemoryLimit       int64 = 32 << 20
	maxFiniteCgroupMemory    int64 = 1 << 50
	cgroupV2MemoryMaxPath          = "/sys/fs/cgroup/memory.max"
	cgroupV1MemoryLimitPath        = "/sys/fs/cgroup/memory/memory.limit_in_bytes"
)

func configureWorkerMemoryLimit(logger *slog.Logger) {
	limit, source, ok := resolveAutoMemoryLimit(os.LookupEnv, os.ReadFile)
	if !ok {
		return
	}
	debug.SetMemoryLimit(limit)
	if logger != nil {
		logger.Info("configured worker memory limit", "memory_limit_bytes", limit, "source", source)
	}
}

func resolveAutoMemoryLimit(
	envLookup func(string) (string, bool),
	readFile func(string) ([]byte, error),
) (int64, string, bool) {
	if raw, ok := envLookup("GOMEMLIMIT"); ok && strings.TrimSpace(raw) != "" {
		return 0, "", false
	}
	if cg, ok := readCgroupMemoryLimit(readFile); ok {
		limit := cg * 4 / 5
		if cg >= minAutoMemoryLimit && limit < minAutoMemoryLimit {
			limit = minAutoMemoryLimit
		}
		if limit > 0 {
			return limit, "cgroup", true
		}
	}
	return defaultWorkerMemoryLimit, "default", true
}

func readCgroupMemoryLimit(readFile func(string) ([]byte, error)) (int64, bool) {
	for _, path := range []string{cgroupV2MemoryMaxPath, cgroupV1MemoryLimitPath} {
		data, err := readFile(path)
		if err != nil {
			continue
		}
		text := strings.TrimSpace(string(data))
		if text == "" || text == "max" {
			continue
		}
		val, err := strconv.ParseInt(text, 10, 64)
		if err != nil || val <= 0 || val >= maxFiniteCgroupMemory {
			continue
		}
		return val, true
	}
	return 0, false
}
