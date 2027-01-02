package environments

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/riverqueue/river"
)

const (
	prebuildPollInterval           = 5 * time.Second
	maxTemplateDistributionRetries = 3
	templateRetryBaseBackoff       = 15 * time.Second
)

type prebuildWorker struct {
	river.WorkerDefaults[prebuildJobArgs]
	service *Prebuilds
}

func (worker *prebuildWorker) Work(ctx context.Context, job *river.Job[prebuildJobArgs]) error {
	svc := worker.service
	task, err := decodePrebuildTask(job.JobRow)
	if err != nil {
		return err
	}
	// Detect replacement before polling the provider, including when status reads fail.
	if err := svc.saveCheckpoint(ctx, &task); err != nil {
		return err
	}
	if task.output.TemplateID != "" {
		return nil
	}
	if task.output.Submitting {
		svc.logger.WarnContext(ctx, "environment prebuild submission interrupted",
			"stage", task.stage(), "job_id", task.job.ID,
			"environment_id", task.job.Args.EnvironmentUUID, "workspace_id", task.job.Args.WorkspaceUUID)
		return errPrebuildSubmissionUnknown
	}
	if !svc.cfg.Enabled || job.Args.ProviderKey != svc.providerKey || time.Since(job.CreatedAt) > svc.cfg.Timeout {
		task.output.OutcomeUncertain = true
		task.output.Message = "Observation stopped: timeout or provider configuration changed. The remote job may still be running."
		if err := svc.saveCheckpoint(ctx, &task); err != nil {
			return err
		}
		return errors.New(task.output.Message)
	}
	if task.ref() == "" {
		if task.output.CancelRequested {
			return river.JobCancel(errors.New("Build cancelled before submission."))
		}
		return svc.submit(ctx, &task)
	}
	status, err := svc.readStatus(ctx, &task)
	if err != nil {
		return river.JobSnooze(prebuildPollInterval)
	}
	applyRemoteStatus(&task, status)
	if status.State == "failed" {
		if delay, ok := svc.prepareTemplateDistributionRetry(&task, status.Message); ok {
			if err := svc.saveCheckpoint(ctx, &task); err != nil {
				return err
			}
			if task.output.CancelRequested {
				return river.JobCancel(errors.New("Build stopped after the current stage failed."))
			}
			svc.logger.WarnContext(ctx, "environment prebuild template distribution failed transiently; retrying",
				"stage", task.stage(), "job_id", task.job.ID,
				"environment_id", task.job.Args.EnvironmentUUID, "workspace_id", task.job.Args.WorkspaceUUID,
				"retry_attempt", task.output.TemplateRetries, "max_retries", maxTemplateDistributionRetries,
				"backoff_ms", delay.Milliseconds())
			return river.JobSnooze(delay)
		}
		if err := svc.saveCheckpoint(ctx, &task); err != nil {
			return err
		}
		return errors.New("Remote build failed; inspect build logs.")
	}
	if err := svc.saveCheckpoint(ctx, &task); err != nil {
		return err
	}
	switch status.State {
	case "cancelled":
		return river.JobCancel(errors.New("Remote build cancelled."))
	case "succeeded":
		if task.output.CancelRequested {
			return river.JobCancel(errors.New("Build stopped after the current stage completed."))
		}
		if task.output.TemplateID != "" {
			return nil
		}
	default:
		if task.output.CancelRequested && !task.output.CancelSent {
			if err := svc.cancelRemote(ctx, task); err != nil {
				return river.JobSnooze(prebuildPollInterval)
			}
			task.output.CancelSent = true
			if err := svc.saveCheckpoint(ctx, &task); err != nil {
				return err
			}
		}
	}
	return river.JobSnooze(prebuildPollInterval)
}
func (svc *Prebuilds) submit(ctx context.Context, task *prebuildTask) error {
	// Commit the ambiguity guard before sending a non-idempotent remote request.
	task.output.Submitting = true
	if err := svc.saveCheckpoint(ctx, task); err != nil {
		return err
	}
	if task.output.CancelRequested {
		task.output.Submitting = false
		if err := svc.saveCheckpoint(ctx, task); err != nil {
			return err
		}
		return river.JobCancel(errors.New("Build cancelled before submission."))
	}
	var ref buildJobRef
	var err error
	if task.stage() == "image" {
		tag := task.job.Args.EnvironmentUUID + "-" + strconv.FormatInt(task.job.ID, 10)
		ref, err = svc.images.Start(ctx, imageBuildInput{Dockerfile: task.job.Args.Dockerfile, Repository: svc.cfg.Image.Repository(), Tag: tag})
	} else {
		input := svc.templateInput(templateResources{})
		if task.job.Args.Template != nil {
			input = *task.job.Args.Template
		}
		input.ImageRef = task.output.ImageRef
		ref, err = svc.templates.Start(ctx, input)
	}
	if err == nil && ref == "" {
		err = errPrebuildMissingBuildRef
	}
	if err != nil {
		return svc.recordSubmitFailure(ctx, task, err)
	}
	if task.stage() == "image" {
		task.output.ImageJobRef = ref
	} else {
		task.output.TemplateJobRef = ref
	}
	task.output.Submitting = false
	// Keep the returned remote reference in this worker until it is durable.
	// Snoozing after a failed write would reload only the older Submitting flag.
	superseded, err := persistSubmittedCheckpoint(ctx, func(writeCtx context.Context) (bool, error) {
		return svc.writeCheckpoint(writeCtx, task)
	})
	if err != nil {
		return river.JobSnooze(0)
	}
	if superseded {
		return svc.cancelSuperseded(ctx, *task)
	}
	return river.JobSnooze(prebuildPollInterval)
}

// submitFailure is how a failed submission attempt must be reported. Definitive
// failures prove that no remote work started; every other failure leaves the
// remote outcome unknown.
type submitFailure struct {
	definitive bool
	status     int
	message    string
}

// classifySubmitFailure separates a provider rejection from a failure whose
// remote outcome cannot be proven. 4xx responses reject the request before the
// provider acts on it; transport loss, redirects, 5xx responses and missing
// references may follow an accepted submission.
func classifySubmitFailure(cause error) submitFailure {
	status, rejected := providerRejectionStatus(cause)
	if !rejected {
		return submitFailure{message: errPrebuildSubmissionUnknown.Error()}
	}
	return submitFailure{definitive: true, status: status, message: prebuildSubmissionRejectedMessage(status)}
}

// The ambiguity guard and the uncertainty flag must agree with the
// classification before the checkpoint is persisted: a rejection is a
// diagnosable failure, not an outcome the operator has to disambiguate against
// the provider.
func (failure submitFailure) apply(output *prebuildJobOutput) {
	output.Submitting = !failure.definitive
	output.OutcomeUncertain = !failure.definitive
	output.Message = failure.message
}

// recordSubmitFailure reports and persists the outcome of a failed submission
// attempt. A checkpoint write failure keeps the guard and snoozes the job, so
// the remote outcome is never discarded before it is recorded.
func (svc *Prebuilds) recordSubmitFailure(ctx context.Context, task *prebuildTask, cause error) error {
	failure := classifySubmitFailure(cause)
	failure.apply(&task.output)
	svc.logSubmitFailure(ctx, task, failure, cause)
	if err := svc.saveCheckpoint(ctx, task); err != nil {
		return err
	}
	if failure.definitive {
		return errors.Join(errPrebuildSubmissionRejected, cause)
	}
	return errors.Join(errPrebuildSubmissionUnknown, cause)
}

func (svc *Prebuilds) logSubmitFailure(ctx context.Context, task *prebuildTask, failure submitFailure, cause error) {
	attrs := []any{
		"stage", task.stage(), "job_id", task.job.ID,
		"environment_id", task.job.Args.EnvironmentUUID, "workspace_id", task.job.Args.WorkspaceUUID,
		"error", cause,
	}
	if failure.definitive {
		svc.logger.ErrorContext(ctx, "environment prebuild submission rejected", append(attrs, "status_code", failure.status)...)
		return
	}
	svc.logger.ErrorContext(ctx, "environment prebuild submission outcome unknown", attrs...)
}

const (
	checkpointShutdownGrace      = 5 * time.Second
	checkpointGraceRetryInterval = 250 * time.Millisecond
)

func (svc *Prebuilds) templateRetryDelay(attempt int) time.Duration {
	if svc.templateRetryBackoff != nil {
		return svc.templateRetryBackoff(attempt)
	}
	if attempt <= 1 {
		return templateRetryBaseBackoff
	}
	shift := min(attempt-1, 4)
	return templateRetryBaseBackoff << shift
}

func (svc *Prebuilds) prepareTemplateDistributionRetry(task *prebuildTask, message string) (time.Duration, bool) {
	if task.stage() != "template" || task.output.ImageRef == "" || task.output.TemplateJobRef == "" {
		return 0, false
	}
	if task.output.CancelRequested || task.output.TemplateRetries >= maxTemplateDistributionRetries {
		return 0, false
	}
	if !isRetryableTemplateDistributionFailure(message) {
		return 0, false
	}
	nextAttempt := task.output.TemplateRetries + 1
	delay := svc.templateRetryDelay(nextAttempt)
	if svc.cfg.Timeout > 0 && time.Since(task.job.CreatedAt)+delay > svc.cfg.Timeout {
		return 0, false
	}
	task.retiredTemplateRef = task.output.TemplateJobRef
	task.output.TemplateJobRef = ""
	task.output.TemplateRetries = nextAttempt
	task.failed = false
	task.output.Message = fmt.Sprintf(
		"Template distribution failed transiently (attempt %d/%d); retrying with built image.",
		nextAttempt,
		maxTemplateDistributionRetries,
	)
	return delay, true
}

func isRetryableTemplateDistributionFailure(message string) bool {
	lower := strings.ToLower(message)
	if lower == "" {
		return false
	}
	for _, permanent := range []string{
		"unauthorized",
		"forbidden",
		"manifest unknown",
		"not found",
		"bad request",
		"invalid ",
		"denied",
		"quota",
		"limit exceeded",
		"400 ",
		"401 ",
		"403 ",
		"404 ",
		"409 ",
		"422 ",
	} {
		if strings.Contains(lower, permanent) {
			return false
		}
	}
	for _, transient := range []string{
		"connection reset by peer",
		"broken pipe",
		"unexpected eof",
		": eof",
		"i/o timeout",
		"tls handshake timeout",
		"context deadline exceeded",
		"connection refused",
		"connection timed out",
		"client connection lost",
		"temporary failure in name resolution",
		"bad gateway",
		"service unavailable",
		"gateway timeout",
		"status 502",
		"status 503",
		"status 504",
		"http 502",
		"http 503",
		"http 504",
	} {
		if strings.Contains(lower, transient) {
			return true
		}
	}
	return false
}

func applyRemoteStatus(task *prebuildTask, status buildJobStatus) {
	task.output.Message = status.Message
	task.failed = status.State == "failed"
	task.output.CancelRequested = task.output.CancelRequested || status.State == "cancelled"
}

func persistSubmittedCheckpoint(ctx context.Context, write func(context.Context) (bool, error)) (bool, error) {
	if ctx.Err() == nil {
		superseded, err := retryCheckpointWrite(ctx, prebuildPollInterval, func() (bool, error) { return write(ctx) })
		if err == nil || ctx.Err() == nil {
			return superseded, err
		}
	}
	graceCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), checkpointShutdownGrace)
	defer cancel()
	return retryCheckpointWrite(graceCtx, checkpointGraceRetryInterval, func() (bool, error) { return write(graceCtx) })
}

func retryCheckpointWrite(ctx context.Context, delay time.Duration, write func() (bool, error)) (bool, error) {
	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		superseded, err := write()
		if err == nil {
			return superseded, nil
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(delay):
		}
	}
}

func (svc *Prebuilds) readStatus(ctx context.Context, task *prebuildTask) (buildJobStatus, error) {
	if task.stage() == "image" {
		status, err := svc.images.GetStatus(ctx, task.output.ImageJobRef)
		if err == nil && status.State == "succeeded" {
			if status.ImageRef == "" {
				return buildJobStatus{}, errPrebuildMissingOutput
			}
			task.output.ImageRef = status.ImageRef
		}
		return status.buildJobStatus, err
	}
	status, err := svc.templates.GetStatus(ctx, task.output.TemplateJobRef)
	if err == nil && status.State == "succeeded" {
		if status.TemplateID == "" {
			return buildJobStatus{}, errPrebuildMissingOutput
		}
		task.output.TemplateID = status.TemplateID
	}
	return status.buildJobStatus, err
}
func (svc *Prebuilds) cancelRemote(ctx context.Context, task prebuildTask) error {
	if task.stage() == "image" {
		return svc.images.Cancel(ctx, task.ref())
	}
	return svc.templates.Cancel(ctx, task.ref())
}

func (svc *Prebuilds) cancelSuperseded(ctx context.Context, task prebuildTask) error {
	if task.ref() != "" && task.job.Args.ProviderKey == svc.providerKey && svc.capabilities(task.stage()).Cancel {
		status, err := svc.readStatus(ctx, &task)
		if err != nil || (status.State != "succeeded" && status.State != "failed" && status.State != "cancelled") {
			if err := svc.cancelRemote(ctx, task); err != nil {
				if time.Since(task.job.CreatedAt) > svc.cfg.Timeout {
					return river.JobCancel(errors.Join(errPrebuildSuperseded, err))
				}
				return river.JobSnooze(prebuildPollInterval)
			}
		}
	}
	return river.JobCancel(errPrebuildSuperseded)
}
