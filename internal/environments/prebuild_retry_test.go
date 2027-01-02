package environments

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

type stubImageBuilder struct {
	mu     sync.Mutex
	starts int
	status imageBuildStatus
}

func (*stubImageBuilder) Capabilities() buildCapabilities { return buildCapabilities{Cancel: true} }
func (*stubImageBuilder) ReadLogs(context.Context, buildJobRef, string) (buildLogChunk, error) {
	return buildLogChunk{}, errPrebuildUnsupported
}
func (*stubImageBuilder) Cancel(context.Context, buildJobRef) error { return nil }
func (s *stubImageBuilder) Start(context.Context, imageBuildInput) (buildJobRef, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.starts++
	return buildJobRef(`{"run":"img-1"}`), nil
}
func (s *stubImageBuilder) GetStatus(context.Context, buildJobRef) (imageBuildStatus, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.status, nil
}

type stubTemplateBuilder struct {
	mu          sync.Mutex
	starts      int
	seenImages  []string
	statusByRef map[buildJobRef]templateBuildStatus
	startRefs   []buildJobRef
}

func (*stubTemplateBuilder) Capabilities() buildCapabilities { return buildCapabilities{} }
func (*stubTemplateBuilder) ReadLogs(context.Context, buildJobRef, string) (buildLogChunk, error) {
	return buildLogChunk{}, errPrebuildUnsupported
}
func (*stubTemplateBuilder) Cancel(context.Context, buildJobRef) error { return errPrebuildUnsupported }
func (*stubTemplateBuilder) TemplateID(ref buildJobRef) (string, string) {
	var parsed cubeSandboxBuildRef
	if json.Unmarshal([]byte(ref), &parsed) != nil {
		return "", ""
	}
	return parsed.TemplateID, parsed.JobID
}
func (s *stubTemplateBuilder) Start(_ context.Context, input templateBuildInput) (buildJobRef, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	idx := s.starts
	s.starts++
	s.seenImages = append(s.seenImages, input.ImageRef)
	if idx < len(s.startRefs) {
		return s.startRefs[idx], nil
	}
	return encodeJobRef(cubeSandboxBuildRef{TemplateID: "tpl-fallback", JobID: "job-fallback"}), nil
}
func (s *stubTemplateBuilder) GetStatus(_ context.Context, ref buildJobRef) (templateBuildStatus, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if status, ok := s.statusByRef[ref]; ok {
		return status, nil
	}
	return templateBuildStatus{buildJobStatus: buildJobStatus{State: "running"}}, nil
}

func encodePrebuildJobRow(t *testing.T, id int64, args prebuildJobArgs, output prebuildJobOutput) *river.Job[prebuildJobArgs] {
	t.Helper()
	encodedArgs, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	metadata, err := json.Marshal(struct {
		Output prebuildJobOutput `json:"output"`
	}{Output: output})
	if err != nil {
		t.Fatal(err)
	}
	return &river.Job[prebuildJobArgs]{
		JobRow: &rivertype.JobRow{ID: id, CreatedAt: time.Now().UTC(), EncodedArgs: encodedArgs, Metadata: metadata},
		Args:   args,
	}
}

func newRetryTestWorker(images imageBuilder, templates templateBuilder, checkpoint func(context.Context, *prebuildTask) (bool, error)) *prebuildWorker {
	return &prebuildWorker{service: &Prebuilds{
		cfg:                  config.EnvironmentPrebuildConfig{Enabled: true, Timeout: time.Hour},
		providerKey:          "prov-1",
		logger:               slog.New(slog.DiscardHandler),
		images:               images,
		templates:            templates,
		checkpointWriter:     checkpoint,
		templateRetryBackoff: func(attempt int) time.Duration { return time.Duration(attempt) * time.Millisecond },
	}}
}

func TestPrebuildTransientDistributionFailureClassifier(t *testing.T) {
	for _, tc := range []struct {
		name, message string
		want          bool
	}{
		{"empty", "", false},
		{"package error", "apt-get install failed: unable to locate package nonexistent", false},
		{"script exit", "init_script exited with status 1", false},
		{"unauthorized", "pull failed: 401 unauthorized: connection reset by peer", false},
		{"forbidden", "403 forbidden accessing image", false},
		{"manifest unknown", "manifest unknown: tag not found", false},
		{"invalid config", "invalid writableLayerSize parameter", false},
		{"quota exceeded", "quota exceeded while creating template", false},
		{"substring thereof", "failed to apply portion thereof", false},
		{"connection reset", "artifact distribution failed: read tcp 10.0.0.2:443: connection reset by peer", true},
		{"unexpected eof", "artifact distribution failed: unexpected EOF", true},
		{"read eof", "artifact distribution failed: read: EOF", true},
		{"broken pipe", "stream write failed: broken pipe", true},
		{"io timeout", "dial tcp 10.0.0.5:443: i/o timeout", true},
		{"upstream 503", "registry proxy returned HTTP 503 service unavailable", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := isRetryableTemplateDistributionFailure(tc.message); got != tc.want {
				t.Fatalf("isRetryableTemplateDistributionFailure(%q) = %t, want %t", tc.message, got, tc.want)
			}
		})
	}
}

func TestPrebuildWorkerConfigErrorFailsFastWithoutRetry(t *testing.T) {
	args := prebuildJobArgs{WorkspaceUUID: "ws-1", EnvironmentUUID: "env-1", ProviderKey: "prov-1", Dockerfile: "FROM base"}
	t.Run("image stage package failure fails fast", func(t *testing.T) {
		images := &stubImageBuilder{status: imageBuildStatus{buildJobStatus: buildJobStatus{State: "failed", Message: "apt-get failed: connection reset by peer"}}}
		templates := &stubTemplateBuilder{}
		var persisted prebuildJobOutput
		worker := newRetryTestWorker(images, templates, func(_ context.Context, task *prebuildTask) (bool, error) {
			persisted = task.output
			return false, nil
		})
		err := worker.Work(context.Background(), encodePrebuildJobRow(t, 10, args, prebuildJobOutput{ImageJobRef: `{"run":"img-1"}`}))
		var snoozeErr *river.JobSnoozeError
		var cancelErr *river.JobCancelError
		if err == nil || errors.As(err, &snoozeErr) || errors.As(err, &cancelErr) || persisted.TemplateRetries != 0 || templates.starts != 0 {
			t.Fatalf("image failure = %v persisted=%+v templateStarts=%d", err, persisted, templates.starts)
		}
	})
	t.Run("template stage config error fails fast", func(t *testing.T) {
		ref1 := encodeJobRef(cubeSandboxBuildRef{TemplateID: "tpl-bad", JobID: "job-bad"})
		templates := &stubTemplateBuilder{startRefs: []buildJobRef{ref1}, statusByRef: map[buildJobRef]templateBuildStatus{
			ref1: {buildJobStatus: buildJobStatus{State: "failed", Message: "403 forbidden: manifest unknown"}},
		}}
		var persisted prebuildJobOutput
		worker := newRetryTestWorker(&stubImageBuilder{}, templates, func(_ context.Context, task *prebuildTask) (bool, error) {
			persisted = task.output
			return false, nil
		})
		err := worker.Work(context.Background(), encodePrebuildJobRow(t, 11, args, prebuildJobOutput{ImageRef: "registry/img:11", TemplateJobRef: ref1}))
		var snoozeErr *river.JobSnoozeError
		if err == nil || errors.As(err, &snoozeErr) || persisted.TemplateRetries != 0 || persisted.TemplateJobRef != ref1 {
			t.Fatalf("config error = %v persisted=%+v", err, persisted)
		}
	})
}

func TestPrebuildWorkerSupersededConfigAbortsRetry(t *testing.T) {
	ref1 := encodeJobRef(cubeSandboxBuildRef{TemplateID: "tpl-stale", JobID: "job-stale"})
	templates := &stubTemplateBuilder{startRefs: []buildJobRef{ref1}, statusByRef: map[buildJobRef]templateBuildStatus{
		ref1: {buildJobStatus: buildJobStatus{State: "failed", Message: "artifact distribution failed: read: connection reset by peer"}},
	}}
	var retired []buildJobRef
	var persisted prebuildJobOutput
	checkpointCalls, supersedeOnCall := 0, 0
	worker := newRetryTestWorker(&stubImageBuilder{}, templates, func(_ context.Context, task *prebuildTask) (bool, error) {
		checkpointCalls++
		if task.retiredTemplateRef != "" {
			retired = append(retired, task.retiredTemplateRef)
		}
		persisted = task.output
		return supersedeOnCall > 0 && checkpointCalls >= supersedeOnCall, nil
	})
	args := prebuildJobArgs{WorkspaceUUID: "ws-1", EnvironmentUUID: "env-1", ProviderKey: "prov-1", Dockerfile: "FROM base"}

	t.Run("superseded during distribution failure aborts retry", func(t *testing.T) {
		checkpointCalls, supersedeOnCall, retired = 0, 2, nil
		err := worker.Work(context.Background(), encodePrebuildJobRow(t, 12, args, prebuildJobOutput{ImageRef: "registry/img:12", TemplateJobRef: ref1}))
		var cancelErr *river.JobCancelError
		if !errors.As(err, &cancelErr) || !errors.Is(err, errPrebuildSuperseded) || len(retired) != 1 || retired[0] != ref1 {
			t.Fatalf("superseded error = %v retired=%v", err, retired)
		}
	})
	t.Run("superseded while snoozing aborts before resubmit", func(t *testing.T) {
		checkpointCalls, supersedeOnCall = 0, 1
		beforeStarts := templates.starts
		err := worker.Work(context.Background(), encodePrebuildJobRow(t, 13, args, prebuildJobOutput{ImageRef: "registry/img:13", TemplateRetries: 1}))
		var cancelErr *river.JobCancelError
		if !errors.As(err, &cancelErr) || !errors.Is(err, errPrebuildSuperseded) || templates.starts != beforeStarts || persisted.TemplateID != "" {
			t.Fatalf("superseded before resubmit = %v starts=%d output=%+v", err, templates.starts, persisted)
		}
	})
}

func TestPrebuildWorkerTemplateDistributionRetryReusesImageAndBoundsAttempts(t *testing.T) {
	ref1 := encodeJobRef(cubeSandboxBuildRef{TemplateID: "tpl-1", JobID: "job-1"})
	ref2 := encodeJobRef(cubeSandboxBuildRef{TemplateID: "tpl-2", JobID: "job-2"})
	images := &stubImageBuilder{status: imageBuildStatus{buildJobStatus: buildJobStatus{State: "succeeded"}, ImageRef: "registry.example/team/env:42"}}
	templates := &stubTemplateBuilder{startRefs: []buildJobRef{ref1, ref2}, statusByRef: map[buildJobRef]templateBuildStatus{
		ref1: {buildJobStatus: buildJobStatus{State: "failed", Message: "artifact distribution failed: read tcp 10.1.2.3:443: connection reset by peer"}},
		ref2: {buildJobStatus: buildJobStatus{State: "succeeded"}, TemplateID: "tpl-2"},
	}}
	var persisted prebuildJobOutput
	var retired []buildJobRef
	worker := newRetryTestWorker(images, templates, func(_ context.Context, task *prebuildTask) (bool, error) {
		if task.retiredTemplateRef != "" {
			retired = append(retired, task.retiredTemplateRef)
		}
		persisted = task.output
		return false, nil
	})
	args := prebuildJobArgs{WorkspaceUUID: "ws-1", EnvironmentUUID: "env-1", ProviderKey: "prov-1", Dockerfile: "FROM base\nRUN apt-get install -y jq"}
	for step := range 10 {
		err := worker.Work(context.Background(), encodePrebuildJobRow(t, 42, args, persisted))
		if err == nil {
			break
		}
		var snoozeErr *river.JobSnoozeError
		if !errors.As(err, &snoozeErr) {
			t.Fatalf("step %d unexpected error: %v", step, err)
		}
	}
	if persisted.TemplateID != "tpl-2" || persisted.TemplateRetries != 1 || images.starts != 1 || templates.starts != 2 || len(retired) != 1 || retired[0] != ref1 {
		t.Fatalf("final=%+v images=%d templates=%d retired=%v", persisted, images.starts, templates.starts, retired)
	}
	if len(templates.seenImages) != 2 || templates.seenImages[0] != "registry.example/team/env:42" || templates.seenImages[1] != "registry.example/team/env:42" {
		t.Fatalf("seenImages = %v", templates.seenImages)
	}

	t.Run("bounded retry exhaustion fails cleanly", func(t *testing.T) {
		refs := []buildJobRef{
			encodeJobRef(cubeSandboxBuildRef{TemplateID: "tpl-e1", JobID: "j-e1"}),
			encodeJobRef(cubeSandboxBuildRef{TemplateID: "tpl-e2", JobID: "j-e2"}),
			encodeJobRef(cubeSandboxBuildRef{TemplateID: "tpl-e3", JobID: "j-e3"}),
			encodeJobRef(cubeSandboxBuildRef{TemplateID: "tpl-e4", JobID: "j-e4"}),
		}
		statusByRef := make(map[buildJobRef]templateBuildStatus, len(refs))
		for _, r := range refs {
			statusByRef[r] = templateBuildStatus{buildJobStatus: buildJobStatus{State: "failed", Message: "artifact distribution failed: connection reset by peer"}}
		}
		exhaustTemplates := &stubTemplateBuilder{startRefs: refs, statusByRef: statusByRef}
		exhaustOutput := prebuildJobOutput{ImageRef: "registry.example/team/env:99"}
		retiredCount := 0
		exhaustWorker := newRetryTestWorker(&stubImageBuilder{}, exhaustTemplates, func(_ context.Context, task *prebuildTask) (bool, error) {
			if task.retiredTemplateRef != "" {
				retiredCount++
			}
			exhaustOutput = task.output
			return false, nil
		})
		var finalErr error
		for range 12 {
			finalErr = exhaustWorker.Work(context.Background(), encodePrebuildJobRow(t, 99, args, exhaustOutput))
			var snoozeErr *river.JobSnoozeError
			if !errors.As(finalErr, &snoozeErr) {
				break
			}
		}
		if finalErr == nil || exhaustTemplates.starts != maxTemplateDistributionRetries+1 || exhaustOutput.TemplateRetries != maxTemplateDistributionRetries || retiredCount != maxTemplateDistributionRetries {
			t.Fatalf("exhaust err=%v starts=%d retries=%d retired=%d", finalErr, exhaustTemplates.starts, exhaustOutput.TemplateRetries, retiredCount)
		}
	})
}

func TestPrebuildReusableImageRefOnManualRetry(t *testing.T) {
	cfg := config.EnvironmentPrebuildConfig{Enabled: true, Image: config.ImageBuildConfig{BaseImage: "registry/base@sha256:pinned"}}
	svc := &Prebuilds{cfg: cfg, providerKey: "prov-1"}
	env := db.Environment{WorkspaceUUID: "ws-1", UUID: "env-1"}
	spec := &environmentBuildSpec{Packages: &environmentPackages{APT: []string{"jq"}}}
	dockerfile := templateDockerfile(cfg.Image.BaseImage, spec, config.EnvironmentPackageConfig{})
	matching := prebuildTask{
		job:    &river.Job[prebuildJobArgs]{Args: prebuildJobArgs{WorkspaceUUID: "ws-1", EnvironmentUUID: "env-1", ProviderKey: "prov-1", Dockerfile: dockerfile}},
		output: prebuildJobOutput{ImageRef: "registry/built:1"},
	}
	if got := svc.reusableImageRefForRetry(env, matching, spec); got != "registry/built:1" {
		t.Fatalf("matching = %q, want registry/built:1", got)
	}
	if got := svc.reusableImageRefForRetry(env, matching, &environmentBuildSpec{Packages: &environmentPackages{APT: []string{"jq", "curl"}}}); got != "" {
		t.Fatalf("changed spec = %q, want empty", got)
	}
	if got := svc.reusableImageRefForRetry(db.Environment{WorkspaceUUID: "ws-2", UUID: "env-1"}, matching, spec); got != "" {
		t.Fatalf("cross-workspace = %q, want empty", got)
	}
	otherProvider := matching
	otherProvider.job = &river.Job[prebuildJobArgs]{Args: prebuildJobArgs{WorkspaceUUID: "ws-1", EnvironmentUUID: "env-1", ProviderKey: "prov-2", Dockerfile: dockerfile}}
	if got := svc.reusableImageRefForRetry(env, otherProvider, spec); got != "" {
		t.Fatalf("changed provider = %q, want empty", got)
	}
	decoded, err := decodePrebuildTask(encodePrebuildJobRow(t, 50, prebuildJobArgs{ProviderKey: "prov-1", Dockerfile: dockerfile, ReusableImageRef: "registry/built:1"}, prebuildJobOutput{}).JobRow)
	if err != nil || decoded.stage() != "template" || decoded.output.ImageRef != "registry/built:1" {
		t.Fatalf("decoded = (%q, %q, %v)", decoded.stage(), decoded.output.ImageRef, err)
	}
}
