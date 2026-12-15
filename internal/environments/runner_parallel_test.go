package environments

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/telemetry/telemetrytest"
)

func TestRunnerParallelStagesRunConcurrently(t *testing.T) {
	recorder := telemetrytest.SpanRecorder(t)
	ctx, run := startSandboxRun(t.Context(), db.EnvironmentWork{SessionExternalID: "session"}, runnerTriggerLazyMCP)
	start := len(recorder.Ended())
	var started sync.WaitGroup
	started.Add(2)
	release := make(chan struct{})
	stage := func(context.Context) error {
		started.Done()
		<-release
		return nil
	}
	done := make(chan error, 1)
	go func() {
		done <- run.parallel(ctx, []runnerStage{{name: "manager_install", run: stage}, {name: "filestore", run: stage}})
	}()
	started.Wait()
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	run.end(ctx, nil)
	names := map[string]bool{}
	for _, span := range recorder.Ended()[start:] {
		names[span.Name()] = true
		if span.Name() != "oma.runner.run" && span.Parent().SpanID() != run.span.SpanContext().SpanID() {
			t.Fatalf("%s parent mismatch", span.Name())
		}
	}
	for _, name := range []string{"oma.runner.prepare", "oma.runner.manager_install", "oma.runner.filestore", "oma.runner.run"} {
		if !names[name] {
			t.Fatalf("missing span %s in %v", name, names)
		}
	}
}

func TestRunnerParallelStagesCancelSiblingsAndReportFailedStage(t *testing.T) {
	ctx, run := startSandboxRun(t.Context(), db.EnvironmentWork{SessionExternalID: "session"}, runnerTriggerLazyMCP)
	failure := errors.New("manager install failed")
	siblingStarted := make(chan struct{})
	var siblingErr error
	err := run.parallel(ctx, []runnerStage{
		{name: "filestore", run: func(ctx context.Context) error {
			close(siblingStarted)
			<-ctx.Done()
			siblingErr = ctx.Err()
			return siblingErr
		}},
		{name: "manager_install", run: func(context.Context) error {
			<-siblingStarted
			return failure
		}},
	})
	if !errors.Is(err, failure) {
		t.Fatalf("error = %v", err)
	}
	if !errors.Is(siblingErr, context.Canceled) {
		t.Fatalf("sibling error = %v", siblingErr)
	}
	if run.stage != "manager_install" {
		t.Fatalf("failed stage = %q", run.stage)
	}
	if ctx.Err() != nil {
		t.Fatal("parallel stages canceled the caller context")
	}
	run.end(ctx, err)
}
