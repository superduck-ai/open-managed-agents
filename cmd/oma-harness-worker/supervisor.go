package main

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/harnesssupervisor"
)

func superviseWorker(logger *slog.Logger) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	signals := make(chan os.Signal, 2)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(signals)
	cmd := exec.Command(exe, os.Args[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	child, err := harnesssupervisor.Start(cmd)
	if err != nil {
		return err
	}
	for {
		select {
		case sig := <-signals:
			_ = cmd.Process.Signal(sig)
		case <-child.Done():
			if cmd.ProcessState.Success() {
				return nil
			}
			exit := &exec.ExitError{ProcessState: cmd.ProcessState}
			if !child.Killed() {
				return exit
			}
			return errors.Join(exit, recoverWorker(logger, child))
		}
	}
}

func recoverWorker(logger *slog.Logger, child *harnesssupervisor.Child) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	database, err := db.OpenHarnessWorker(ctx, cfg, logger.With("component", "database"))
	if err != nil {
		return err
	}
	defer database.Close()
	count, err := child.Reclaim(ctx, database.AbandonUnstartedHarnessClaim)
	logger.InfoContext(ctx, "worker exit recovery finished", "reclaimed", count)
	return err
}
