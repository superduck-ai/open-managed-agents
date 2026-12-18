package main

import (
	"os"
	"testing"
)

func TestResolveAutoMemoryLimit(t *testing.T) {
	noEnv := func(string) (string, bool) { return "", false }
	noFiles := func(string) ([]byte, error) { return nil, os.ErrNotExist }

	t.Run("explicit GOMEMLIMIT disables auto limit", func(t *testing.T) {
		for _, val := range []string{"64MiB", "off"} {
			env := func(key string) (string, bool) {
				if key == "GOMEMLIMIT" {
					return val, true
				}
				return "", false
			}
			limit, source, ok := resolveAutoMemoryLimit(env, noFiles)
			if ok || limit != 0 || source != "" {
				t.Fatalf("val=%q: got (%d, %q, %t), want (0, \"\", false)", val, limit, source, ok)
			}
		}
	})

	t.Run("whitespace GOMEMLIMIT falls back to default", func(t *testing.T) {
		env := func(key string) (string, bool) {
			if key == "GOMEMLIMIT" {
				return "   ", true
			}
			return "", false
		}
		limit, source, ok := resolveAutoMemoryLimit(env, noFiles)
		if !ok || source != "default" || limit != defaultWorkerMemoryLimit {
			t.Fatalf("got (%d, %q, %t), want (%d, \"default\", true)", limit, source, ok, defaultWorkerMemoryLimit)
		}
	})

	t.Run("cgroup v2 finite limit uses 80 percent", func(t *testing.T) {
		const containerBytes int64 = 512 << 20
		read := func(path string) ([]byte, error) {
			if path == cgroupV2MemoryMaxPath {
				return []byte("536870912\n"), nil
			}
			return nil, os.ErrNotExist
		}
		limit, source, ok := resolveAutoMemoryLimit(noEnv, read)
		want := containerBytes * 4 / 5
		if !ok || source != "cgroup" || limit != want {
			t.Fatalf("got (%d, %q, %t), want (%d, \"cgroup\", true)", limit, source, ok, want)
		}
	})

	t.Run("cgroup v2 max falls back to cgroup v1 finite limit", func(t *testing.T) {
		const containerBytes int64 = 256 << 20
		read := func(path string) ([]byte, error) {
			switch path {
			case cgroupV2MemoryMaxPath:
				return []byte("max\n"), nil
			case cgroupV1MemoryLimitPath:
				return []byte("268435456\n"), nil
			default:
				return nil, os.ErrNotExist
			}
		}
		limit, source, ok := resolveAutoMemoryLimit(noEnv, read)
		want := containerBytes * 4 / 5
		if !ok || source != "cgroup" || limit != want {
			t.Fatalf("got (%d, %q, %t), want (%d, \"cgroup\", true)", limit, source, ok, want)
		}
	})

	t.Run("cgroup v1 huge sentinel falls back to default", func(t *testing.T) {
		read := func(path string) ([]byte, error) {
			if path == cgroupV1MemoryLimitPath {
				return []byte("9223372036854771712\n"), nil
			}
			return nil, os.ErrNotExist
		}
		limit, source, ok := resolveAutoMemoryLimit(noEnv, read)
		if !ok || source != "default" || limit != defaultWorkerMemoryLimit {
			t.Fatalf("got (%d, %q, %t), want (%d, \"default\", true)", limit, source, ok, defaultWorkerMemoryLimit)
		}
	})

	t.Run("missing cgroup files fall back to default", func(t *testing.T) {
		limit, source, ok := resolveAutoMemoryLimit(noEnv, noFiles)
		if !ok || source != "default" || limit != defaultWorkerMemoryLimit {
			t.Fatalf("got (%d, %q, %t), want (%d, \"default\", true)", limit, source, ok, defaultWorkerMemoryLimit)
		}
	})
}
