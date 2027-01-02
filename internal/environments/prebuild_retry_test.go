package environments

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/superduck-ai/open-managed-agents/internal/config"
)

type stubImageBuilder struct {
	mu     sync.Mutex
	starts int
	status imageBuildStatus
}

func (s *stubImageBuilder) Capabilities() buildCapabilities { return buildCapabilities{Cancel: true} }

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

func (s *stubImageBuilder) ReadLogs(context.Context, buildJobRef, string) (buildLogChunk, error) {
	return buildLogChunk{}, errPrebuildUnsupported
}

func (s *stubImageBuilder) Cancel(context.Context, buildJobRef) error { return nil }

type stubTemplateBuilder struct {
	mu           sync.Mutex
	starts       int
	seenImages   []string
	statusByRef  map[buildJobRef]templateBuildStatus
	startRefs    []buildJobRef
	cancelCalled bool
}

func (s *stubTemplateBuilder) Capabilities() buildCapabilities { return buildCapabilities{} }

func (s *stubTemplateBuilder) TemplateID(ref buildJobRef) (string, string) {
	var parsed cubeSandboxBuildRef
	if err := json.Unmarshal([]byte(ref), &parsed); err != nil {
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

func (s *stubTemplateBuilder) ReadLogs(context.Context, buildJobRef, string) (buildLogChunk, error) {
	return buildLogChunk{}, errPrebuildUnsupported
}

func (s *stubTemplateBuilder) Cancel(context.Context, buildJobRef) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cancelCalled = true
	return errPrebuildUnsupported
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
		JobRow: &rivertype.JobRow{
			ID:          id,
			CreatedAt:   time.Now().UTC(),
			EncodedArgs: encodedArgs,
			Metadata:    metadata,
		},
		Args: args,
	}
}

func TestPrebuildTransientDistributionFailureClassifier(t *testing.T) {
	for _, tc := range []struct {
		name    string
		message string
		want    bool
	}{
		{"empty message", "", false},
		{"invalid package error", "apt-get install failed: unable to locate package nonexistent", false},
		{"script exit error", "init_script exited with status 1", false},
		{"unauthorized registry", "pull failed: 401 unauthorized: connection reset by peer", false},
		{"forbidden registry", "403 forbidden accessing image", false},
		{"manifest unknown", "manifest unknown: tag not found", false},
		{"invalid disk config", "invalid writableLayerSize parameter", false},
		{"connection reset during distribution", "artifact distribution failed: read tcp 10.0.0.2:443: connection reset by peer", true},
		{"unexpected eof", "artifact distribution failed: unexpected EOF", true},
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
	t.Run("image stage package failure fails fast", func(t *testing.T) {
		images := &stubImageBuilder{status: imageBuildStatus{
			buildJobStatus: buildJobStatus{State: "failed", Message: "apt-get failed: connection reset by peer"},
		}}
		templates := &stubTemplateBuilder{}
		var persisted prebuildJobOutput
		svc := &Prebuilds{
			cfg:         config.EnvironmentPrebuildConfig{Enabled: true, Timeout: time.Hour},
			providerKey: "prov-1",
			logger:      slog.New(slog.DiscardHandler),
			images:      images,
			templates:   templates,
			checkpointWriter: func(_ context.Context, task *prebuildTask) (bool, error) {
				persisted = task.output
				return false, nil
			},
		}
		worker := &prebuildWorker{service: svc}
		args := prebuildJobArgs{WorkspaceUUID: "ws-1", EnvironmentUUID: "env-1", ProviderKey: "prov-1", Dockerfile: "FROM base"}
		job := encodePrebuildJobRow(t, 10, args, prebuildJobOutput{ImageJobRef: `{"run":"img-1"}`})
		err := worker.Work(context.Background(), job)
		var snoozeErr *river.JobSnoozeError
		var cancelErr *river.JobCancelError
		if err == nil || errors.As(err, &snoozeErr) || errors.As(err, &cancelErr) {
			t.Fatalf("image failure error = %v, want terminal non-retried failure", err)
		}
		if persisted.TemplateRetries != 0 || templates.starts != 0 {
			t.Fatalf("unexpected retry state: persisted=%+v templateStarts=%d", persisted, templates.starts)
		}
	})

	t.Run("template stage config error fails fast", func(t *testing.T) {
		ref1 := encodeJobRef(cubeSandboxBuildRef{TemplateID: "tpl-bad", JobID: "job-bad"})
		templates := &stubTemplateBuilder{
			startRefs: []buildJobRef{ref1},
			statusByRef: map[buildJobRef]templateBuildStatus{
				ref1: {buildJobStatus: buildJobStatus{State: "failed", Message: "403 forbidden: manifest unknown"}},
			},
		}
		var persisted prebuildJobOutput
		svc := &Prebuilds{
			cfg:         config.EnvironmentPrebuildConfig{Enabled: true, Timeout: time.Hour},
			providerKey: "prov-1",
			logger:      slog.New(slog.DiscardHandler),
			images:      &stubImageBuilder{},
			templates:   templates,
			checkpointWriter: func(_ context.Context, task *prebuildTask) (bool, error) {
				persisted = task.output
				return false, nil
			},
		}
		worker := &prebuildWorker{service: svc}
		args := prebuildJobArgs{WorkspaceUUID: "ws-1", EnvironmentUUID: "env-1", ProviderKey: "prov-1", Dockerfile: "FROM base"}
		job := encodePrebuildJobRow(t, 11, args, prebuildJobOutput{ImageRef: "registry/img:11", TemplateJobRef: ref1})
		err := worker.Work(context.Background(), job)
		var snoozeErr *river.JobSnoozeError
		if err == nil || errors.As(err, &snoozeErr) {
			t.Fatalf("config error = %v, want immediate terminal failure", err)
		}
		if persisted.TemplateRetries != 0 || persisted.TemplateJobRef != ref1 {
			t.Fatalf("config error mutated retry state: %+v", persisted)
		}
	})
}

func TestPrebuildWorkerSupersededConfigAbortsRetry(t *testing.T) {
	ref1 := encodeJobRef(cubeSandboxBuildRef{TemplateID: "tpl-stale", JobID: "job-stale"})
	templates := &stubTemplateBuilder{
		startRefs: []buildJobRef{ref1},
		statusByRef: map[buildJobRef]templateBuildStatus{
			ref1: {buildJobStatus: buildJobStatus{State: "failed", Message: "artifact distribution failed: read: connection reset by peer"}},
		},
	}
	var retiredRefs []buildJobRef
	var persisted prebuildJobOutput
	var checkpointCalls int
	supersedeOnCall := 0
	svc := &Prebuilds{
		cfg:         config.EnvironmentPrebuildConfig{Enabled: true, Timeout: time.Hour},
		providerKey: "prov-1",
		logger:      slog.New(slog.DiscardHandler),
		images:      &stubImageBuilder{},
		templates:   templates,
		checkpointWriter: func(_ context.Context, task *prebuildTask) (bool, error) {
			checkpointCalls++
			if task.retiredTemplateRef != "" {
				retiredRefs = append(retiredRefs, task.retiredTemplateRef)
			}
			persisted = task.output
			return supersedeOnCall > 0 && checkpointCalls >= supersedeOnCall, nil
		},
		templateRetryBackoff: func(int) time.Duration { return time.Millisecond },
	}
	worker := &prebuildWorker{service: svc}
	args := prebuildJobArgs{WorkspaceUUID: "ws-1", EnvironmentUUID: "env-1", ProviderKey: "prov-1", Dockerfile: "FROM base"}

	t.Run("superseded during distribution failure aborts retry", func(t *testing.T) {
		checkpointCalls = 0
		supersedeOnCall = 2
		retiredRefs = nil
		job := encodePrebuildJobRow(t, 12, args, prebuildJobOutput{ImageRef: "registry/img:12", TemplateJobRef: ref1})
		err := worker.Work(context.Background(), job)
		var cancelErr *river.JobCancelError
		if !errors.As(err, &cancelErr) || !errors.Is(err, errPrebuildSuperseded) {
			t.Fatalf("superseded error = %v, want cancel with errPrebuildSuperseded", err)
		}
		if len(retiredRefs) != 1 || retiredRefs[0] != ref1 {
			t.Fatalf("retiredRefs = %v, want [%s]", retiredRefs, ref1)
		}
	})

	t.Run("superseded while snoozing before resubmit aborts without calling templates.Start", func(t *testing.T) {
		checkpointCalls = 0
		supersedeOnCall = 1
		beforeStarts := templates.starts
		job := encodePrebuildJobRow(t, 13, args, prebuildJobOutput{ImageRef: "registry/img:13", TemplateRetries: 1})
		err := worker.Work(context.Background(), job)
		var cancelErr *river.JobCancelError
		if !errors.As(err, &cancelErr) || !errors.Is(err, errPrebuildSuperseded) {
			t.Fatalf("superseded before resubmit = %v, want cancel with errPrebuildSuperseded", err)
		}
		if templates.starts != beforeStarts || persisted.TemplateID != "" {
			t.Fatalf("stale config submitted template: starts=%d output=%+v", templates.starts, persisted)
		}
	})
}

func TestPrebuildWorkerTemplateDistributionRetryReusesImageAndBoundsAttempts(t *testing.T) {
	ref1 := encodeJobRef(cubeSandboxBuildRef{TemplateID: "tpl-1", JobID: "job-1"})
	ref2 := encodeJobRef(cubeSandboxBuildRef{TemplateID: "tpl-2", JobID: "job-2"})
	images := &stubImageBuilder{status: imageBuildStatus{
		buildJobStatus: buildJobStatus{State: "succeeded"},
		ImageRef:       "registry.example/team/env:42",
	}}
	templates := &stubTemplateBuilder{
		startRefs: []buildJobRef{ref1, ref2},
		statusByRef: map[buildJobRef]templateBuildStatus{
			ref1: {buildJobStatus: buildJobStatus{State: "failed", Message: "artifact distribution failed: read tcp 10.1.2.3:443: connection reset by peer"}},
			ref2: {buildJobStatus: buildJobStatus{State: "succeeded"}, TemplateID: "tpl-2"},
		},
	}
	var mu sync.Mutex
	var persisted prebuildJobOutput
	var retired []buildJobRef
	svc := &Prebuilds{
		cfg:         config.EnvironmentPrebuildConfig{Enabled: true, Timeout: time.Hour},
		providerKey: "prov-1",
		logger:      slog.New(slog.DiscardHandler),
		images:      images,
		templates:   templates,
		checkpointWriter: func(_ context.Context, task *prebuildTask) (bool, error) {
			mu.Lock()
			defer mu.Unlock()
			if task.retiredTemplateRef != "" {
				retired = append(retired, task.retiredTemplateRef)
			}
			persisted = task.output
			return false, nil
		},
		templateRetryBackoff: func(attempt int) time.Duration { return time.Duration(attempt) * time.Millisecond },
	}
	worker := &prebuildWorker{service: svc}
	args := prebuildJobArgs{WorkspaceUUID: "ws-1", EnvironmentUUID: "env-1", ProviderKey: "prov-1", Dockerfile: "FROM base\nRUN apt-get install -y jq"}

	for step := range 10 {
		job := encodePrebuildJobRow(t, 42, args, persisted)
		err := worker.Work(context.Background(), job)
		if err == nil {
			break
		}
		var snoozeErr *river.JobSnoozeError
		if !errors.As(err, &snoozeErr) {
			t.Fatalf("step %d unexpected error: %v", step, err)
		}
	}
	if persisted.TemplateID != "tpl-2" || persisted.TemplateRetries != 1 {
		t.Fatalf("final output = %+v, want tpl-2 after 1 retry", persisted)
	}
	if images.starts != 1 {
		t.Fatalf("image builds = %d, want 1 (must reuse built image)", images.starts)
	}
	if templates.starts != 2 || len(templates.seenImages) != 2 || templates.seenImages[0] != "registry.example/team/env:42" || templates.seenImages[1] != "registry.example/team/env:42" {
		t.Fatalf("template starts = %d images = %v, want 2 reusing registry.example/team/env:42", templates.starts, templates.seenImages)
	}
	if len(retired) != 1 || retired[0] != ref1 {
		t.Fatalf("retired templates = %v, want [%s]", retired, ref1)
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
		var retiredCount atomic.Int32
		exhaustSvc := &Prebuilds{
			cfg:         config.EnvironmentPrebuildConfig{Enabled: true, Timeout: time.Hour},
			providerKey: "prov-1",
			logger:      slog.New(slog.DiscardHandler),
			images:      &stubImageBuilder{},
			templates:   exhaustTemplates,
			checkpointWriter: func(_ context.Context, task *prebuildTask) (bool, error) {
				if task.retiredTemplateRef != "" {
					retiredCount.Add(1)
				}
				exhaustOutput = task.output
				return false, nil
			},
			templateRetryBackoff: func(int) time.Duration { return time.Millisecond },
		}
		exhaustWorker := &prebuildWorker{service: exhaustSvc}
		var finalErr error
		for range 12 {
			job := encodePrebuildJobRow(t, 99, args, exhaustOutput)
			finalErr = exhaustWorker.Work(context.Background(), job)
			var snoozeErr *river.JobSnoozeError
			if !errors.As(finalErr, &snoozeErr) {
				break
			}
		}
		if finalErr == nil {
			t.Fatal("expected terminal error after exhausting retries")
		}
		if exhaustTemplates.starts != maxTemplateDistributionRetries+1 {
			t.Fatalf("template starts = %d, want %d", exhaustTemplates.starts, maxTemplateDistributionRetries+1)
		}
		if exhaustOutput.TemplateRetries != maxTemplateDistributionRetries || retiredCount.Load() != maxTemplateDistributionRetries {
			t.Fatalf("retries = %d retired = %d, want %d", exhaustOutput.TemplateRetries, retiredCount.Load(), maxTemplateDistributionRetries)
		}
	})
}

func TestPrebuildReusableImageRefOnManualRetry(t *testing.T) {
	cfg := config.EnvironmentPrebuildConfig{
		Enabled: true,
		Image:   config.ImageBuildConfig{BaseImage: "registry/base@sha256:pinned"},
	}
	svc := &Prebuilds{cfg: cfg, providerKey: "prov-1"}
	spec := &environmentBuildSpec{Packages: &environmentPackages{APT: []string{"jq"}}}
	dockerfile := templateDockerfile(cfg.Image.BaseImage, spec, config.EnvironmentPackageConfig{})

	matching := prebuildTask{
		job: &river.Job[prebuildJobArgs]{
			Args: prebuildJobArgs{ProviderKey: "prov-1", Dockerfile: dockerfile},
		},
		output: prebuildJobOutput{ImageRef: "registry/built:1"},
	}
	if got := svc.reusableImageRefForRetry(matching, spec); got != "registry/built:1" {
		t.Fatalf("reusableImageRefForRetry(matching) = %q, want registry/built:1", got)
	}
	changedSpec := &environmentBuildSpec{Packages: &environmentPackages{APT: []string{"jq", "curl"}}}
	if got := svc.reusableImageRefForRetry(matching, changedSpec); got != "" {
		t.Fatalf("reusableImageRefForRetry(changed spec) = %q, want empty", got)
	}
	changedProvider := matching
	changedProvider.job = &river.Job[prebuildJobArgs]{Args: prebuildJobArgs{ProviderKey: "prov-2", Dockerfile: dockerfile}}
	if got := svc.reusableImageRefForRetry(changedProvider, spec); got != "" {
		t.Fatalf("reusableImageRefForRetry(changed provider) = %q, want empty", got)
	}
	decoded, err := decodePrebuildTask(encodePrebuildJobRow(t, 50, prebuildJobArgs{
		ProviderKey:      "prov-1",
		Dockerfile:       dockerfile,
		ReusableImageRef: "registry/built:1",
	}, prebuildJobOutput{}).JobRow)
	if err != nil || decoded.stage() != "template" || decoded.output.ImageRef != "registry/built:1" {
		t.Fatalf("decoded reusable image task = (%q, %q, %v)", decoded.stage(), decoded.output.ImageRef, err)
	}
}
