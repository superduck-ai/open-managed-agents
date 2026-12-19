package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/harnesstranscript"
	"github.com/superduck-ai/open-managed-agents/internal/logging"
	"github.com/superduck-ai/open-managed-agents/internal/storage"
)

func main() {
	if err := run(os.Args[1:], os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "harness-transcript:", err)
		os.Exit(1)
	}
}

func run(args []string, stderr io.Writer) error {
	flags := flag.NewFlagSet("harness-transcript", flag.ContinueOnError)
	flags.SetOutput(stderr)
	session := flags.String("session", "", "session UUID")
	thread := flags.String("thread", "", "thread UUID")
	out := flags.String("out", "", "output file path")
	if err := flags.Parse(args); err != nil {
		return err
	}
	sessionUUID := strings.TrimSpace(*session)
	threadUUID := strings.TrimSpace(*thread)
	outPath := strings.TrimSpace(*out)
	for _, value := range []string{sessionUUID, threadUUID} {
		if _, err := uuid.Parse(value); err != nil {
			return errors.New("session and thread must be UUIDs")
		}
	}
	if outPath == "" {
		return errors.New("out is required")
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	logger := slog.New(logging.NewConsoleHandler(stderr, slog.LevelInfo)).With("component", "harness-transcript-cli")
	slog.SetDefault(logger)
	database, err := db.Open(context.Background(), cfg, logger)
	if err != nil {
		return err
	}
	defer database.Close()
	client, err := storage.New(cfg.Storage)
	if err != nil {
		return err
	}
	objects, err := client.ForBucket(cfg.Storage.S3.Bucket)
	if err != nil {
		return err
	}
	service, err := harnesstranscript.New(database, objects, cfg.HarnessTranscript, logger)
	if err != nil {
		return err
	}
	return writeExportAtomic(outPath, func(w io.Writer) error {
		return service.ExportThread(context.Background(), sessionUUID, threadUUID, w)
	})
}

func writeExportAtomic(outPath string, export func(io.Writer) error) error {
	tmp, err := os.CreateTemp(filepath.Dir(outPath), filepath.Base(outPath)+".partial-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	keep := false
	defer func() {
		if !keep {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
		}
	}()
	if err := export(tmp); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, outPath); err != nil {
		return err
	}
	keep = true
	return nil
}
