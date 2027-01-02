package environments

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/logging"
	"github.com/superduck-ai/yourbatis"
)

const PrebuildQueue = "environment_prebuild"

// River owns execution and retention; Environment owns the resulting template.
type Prebuilds struct {
	db                   *db.DB
	cfg                  config.EnvironmentPrebuildConfig
	packages             config.EnvironmentPackageConfig
	providerKey          string
	apiURL               string
	logger               *slog.Logger
	images               imageBuilder
	templates            templateBuilder
	client               *river.Client[*sql.Tx]
	checkpointWriter     func(context.Context, *prebuildTask) (bool, error)
	templateRetryBackoff func(int) time.Duration
}

func NewPrebuilds(database *db.DB, cfg config.Config, logger *slog.Logger) *Prebuilds {
	settings := cfg.EnvironmentPrebuilds
	apiURL := config.NormalizeEndpointURL(cfg.E2B.APIURL)
	return &Prebuilds{db: database, cfg: settings, packages: cfg.EnvironmentPackages, providerKey: prebuildProviderKey(cfg),
		apiURL:    apiURL,
		logger:    logging.LoggerOrDefault(logger),
		images:    &aliyunFlowImageBuilder{http: newBuildHTTP("x-yunxiao-token", settings.Image.Flow.Token), pipelineURL: settings.Image.Flow.PipelineURL},
		templates: &cubeSandboxTemplateBuilder{http: newBuildHTTP("Authorization", "Bearer "+cfg.E2B.APIKey), apiURL: apiURL, cfg: settings.Template}}
}
func (svc *Prebuilds) Register(workers *river.Workers) {
	river.AddWorker(workers, &prebuildWorker{service: svc})
}
func (svc *Prebuilds) Configure(client *river.Client[*sql.Tx]) { svc.client = client }

type prebuildJobArgs struct {
	WorkspaceUUID    string               `json:"workspace_uuid"`
	EnvironmentUUID  string               `json:"environment_uuid"`
	ProviderKey      string               `json:"provider_key"`
	Dockerfile       string               `json:"dockerfile"`
	BaseImage        string               `json:"base_image,omitempty"`
	ReusableImageRef string               `json:"reusable_image_ref,omitempty"`
	Template         *templateBuildInput  `json:"template,omitempty"`
	Packages         *environmentPackages `json:"packages,omitempty"`
}

func (prebuildJobArgs) Kind() string { return PrebuildQueue }
func (prebuildJobArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: PrebuildQueue, MaxAttempts: 1}
}

// Only remote checkpoints are stored in River's output, not a second job state machine.
type prebuildJobOutput struct {
	ImageJobRef      buildJobRef `json:"image_job_ref,omitempty"`
	TemplateJobRef   buildJobRef `json:"template_job_ref,omitempty"`
	ImageRef         string      `json:"image_ref,omitempty"`
	TemplateID       string      `json:"template_id,omitempty"`
	TemplateRetries  int         `json:"template_retries,omitempty"`
	Submitting       bool        `json:"submitting,omitempty"`
	OutcomeUncertain bool        `json:"unknown,omitempty"`
	CancelRequested  bool        `json:"cancel_requested,omitempty"`
	CancelSent       bool        `json:"cancel_sent,omitempty"`
	Message          string      `json:"message,omitempty"`
}
type prebuildTask struct {
	job                *river.Job[prebuildJobArgs]
	output             prebuildJobOutput
	failed             bool
	retiredTemplateRef buildJobRef
}

func (task prebuildTask) stage() string {
	if task.output.ImageRef != "" {
		return "template"
	}
	return "image"
}
func (task prebuildTask) ref() buildJobRef {
	if task.stage() == "image" {
		return task.output.ImageJobRef
	}
	return task.output.TemplateJobRef
}
func (task prebuildTask) state() string {
	if task.output.TemplateID != "" {
		return "ready"
	}
	if task.job == nil {
		return "failed"
	}
	switch task.job.State {
	case rivertype.JobStateCancelled:
		return "cancelled"
	case rivertype.JobStateDiscarded:
		if task.output.OutcomeUncertain || task.output.Submitting {
			return "unknown"
		}
		return "failed"
	}
	if task.output.Submitting {
		return "submitting"
	}
	if task.output.CancelRequested {
		return "canceling"
	}
	if task.ref() != "" || task.output.TemplateRetries > 0 {
		return "running"
	}
	return "queued"
}
func (task prebuildTask) active() bool {
	return task.job != nil && task.job.State != rivertype.JobStateCompleted && task.job.State != rivertype.JobStateCancelled && task.job.State != rivertype.JobStateDiscarded
}
func (svc *Prebuilds) capabilities(stage string) buildCapabilities {
	if stage == "image" {
		return svc.images.Capabilities()
	}
	return svc.templates.Capabilities()
}

func (svc *Prebuilds) loadCurrentPrebuild(ctx context.Context, tx *yourbatis.Tx, env db.Environment) (prebuildTask, error) {
	if env.BuildJobID == nil {
		return prebuildTask{}, nil
	}
	if svc == nil || svc.client == nil {
		return prebuildTask{}, errPrebuildUnavailable
	}
	var row *rivertype.JobRow
	var err error
	if tx == nil {
		row, err = svc.client.JobGet(ctx, *env.BuildJobID)
	} else {
		row, err = svc.client.JobGetTx(ctx, tx.SQLTx(), *env.BuildJobID)
	}
	if errors.Is(err, river.ErrNotFound) {
		return prebuildTask{}, nil
	}
	if err != nil {
		return prebuildTask{}, err
	}
	if row.Kind != PrebuildQueue {
		return prebuildTask{}, errPrebuildConflict
	}
	task, err := decodePrebuildTask(row)
	if err != nil {
		return prebuildTask{}, err
	}
	if task.job.Args.WorkspaceUUID != env.WorkspaceUUID || task.job.Args.EnvironmentUUID != env.UUID {
		return prebuildTask{}, errPrebuildConflict
	}
	return task, nil
}
func decodePrebuildTask(row *rivertype.JobRow) (prebuildTask, error) {
	task := prebuildTask{job: &river.Job[prebuildJobArgs]{JobRow: row}}
	if err := json.Unmarshal(row.EncodedArgs, &task.job.Args); err != nil {
		return task, err
	}
	var metadata struct {
		Output prebuildJobOutput `json:"output"`
	}
	err := json.Unmarshal(row.Metadata, &metadata)
	task.output = metadata.Output
	if task.output.ImageRef == "" {
		if task.job.Args.ReusableImageRef != "" {
			task.output.ImageRef = task.job.Args.ReusableImageRef
		} else if task.job.Args.Dockerfile == "" {
			task.output.ImageRef = task.job.Args.BaseImage
		}
	}
	return task, err
}

// The environment update and job insertion commit together. Each job owns
// an immutable Dockerfile and a unique image tag, even for identical packages.
func (svc *Prebuilds) enqueue(ctx context.Context, tx *yourbatis.Tx, env *db.Environment, spec *environmentBuildSpec) error {
	return svc.enqueueWithReusableImage(ctx, tx, env, spec, "")
}

func (svc *Prebuilds) enqueueWithReusableImage(ctx context.Context, tx *yourbatis.Tx, env *db.Environment, spec *environmentBuildSpec, reusableImageRef string) error {
	if svc.client == nil {
		return errPrebuildUnavailable
	}
	template := svc.templateInput(spec.Resources)
	args := prebuildJobArgs{
		WorkspaceUUID:    env.WorkspaceUUID,
		EnvironmentUUID:  env.UUID,
		ProviderKey:      svc.providerKey,
		ReusableImageRef: reusableImageRef,
		Template:         &template,
		Packages:         resolvedPackagesArg(spec.Packages),
	}
	if spec.needsImage() {
		args.Dockerfile = templateDockerfile(svc.cfg.Image.BaseImage, spec, svc.packages)
	} else {
		args.BaseImage = svc.cfg.Image.BaseImage
	}
	result, err := svc.client.InsertTx(ctx, tx.SQLTx(), args, nil)
	if err != nil {
		return err
	}
	env.BuildJobID = &result.Job.ID
	if env.ResolvedBuildJobID == nil {
		env.ResolvedTemplate = ""
	}
	return nil
}

func (svc *Prebuilds) reusableImageRefForRetry(env db.Environment, previous prebuildTask, spec *environmentBuildSpec) string {
	if previous.job == nil || spec == nil || !spec.needsImage() {
		return ""
	}
	if previous.job.Args.WorkspaceUUID != env.WorkspaceUUID || previous.job.Args.EnvironmentUUID != env.UUID {
		return ""
	}
	if previous.job.Args.ProviderKey != svc.providerKey || previous.output.ImageRef == "" || previous.output.TemplateID != "" {
		return ""
	}
	if previous.job.Args.Dockerfile != templateDockerfile(svc.cfg.Image.BaseImage, spec, svc.packages) {
		return ""
	}
	return previous.output.ImageRef
}

func (svc *Prebuilds) reconcilePrebuild(ctx context.Context, tx *yourbatis.Tx, current *db.Environment, next *db.Environment) error {
	spec, err := decodeEnvironmentBuildSpec(next.Config)
	if err != nil {
		return err
	}
	var active db.Environment
	if current != nil {
		active = withLegacyResolution(*current)
		previous, err := decodeEnvironmentBuildSpec(current.Config)
		if err == nil && sameBuildSpec(previous, spec) {
			next.BuildJobID = current.BuildJobID
			if current.BuildJobID != nil || active.ResolvedBuildJobID != nil {
				copyResolution(next, active)
			}
			return nil
		}
	}
	next.BuildJobID = nil
	next.ResolvedBuildJobID, next.ResolvedPackages = nil, nil
	enabled := svc != nil && svc.cfg.Enabled
	if active.ResolvedBuildJobID != nil && spec != nil && next.ArchivedAt == nil && enabled {
		copyResolution(next, active)
	}
	if spec == nil || next.ArchivedAt != nil || !enabled {
		return nil
	}
	return svc.enqueue(ctx, tx, next, spec)
}

// During a rolling deployment an older instance binds a finished build by writing only
// resolved_template. Treat that row as the current build and record its provenance.
func withLegacyResolution(env db.Environment) db.Environment {
	if env.BuildJobID == nil || env.ResolvedTemplate == "" || env.ResolvedBuildJobID != nil {
		return env
	}
	env.ResolvedBuildJobID = env.BuildJobID
	if packages, err := decodeEnvironmentPackages(env.Config); err == nil {
		env.ResolvedPackages, _ = encodePackagesSnapshot(packages)
	}
	return env
}

func resolvedPackagesArg(packages *environmentPackages) *environmentPackages {
	if packages == nil {
		return emptyPackages()
	}
	return packages
}

func copyResolution(next *db.Environment, active db.Environment) {
	next.ResolvedTemplate = active.ResolvedTemplate
	next.ResolvedBuildJobID = active.ResolvedBuildJobID
	next.ResolvedPackages = active.ResolvedPackages
}

// The environment row serializes API mutations and worker checkpoints. A stale
// job cannot overwrite a new configuration, retry, or cancellation.
func (svc *Prebuilds) saveCheckpoint(ctx context.Context, task *prebuildTask) error {
	superseded, err := svc.writeCheckpoint(ctx, task)
	if err != nil {
		return river.JobSnooze(prebuildPollInterval)
	}
	if superseded {
		return svc.cancelSuperseded(ctx, *task)
	}
	return nil
}

func (svc *Prebuilds) writeCheckpoint(ctx context.Context, task *prebuildTask) (bool, error) {
	if svc.checkpointWriter != nil {
		return svc.checkpointWriter(ctx, task)
	}
	return svc.persistCheckpoint(ctx, task)
}

func (svc *Prebuilds) persistCheckpoint(ctx context.Context, task *prebuildTask) (bool, error) {
	superseded := false
	err := svc.db.EnvironmentTransaction(ctx, func(tx *yourbatis.Tx) error {
		env, found, err := svc.db.LockEnvironmentByUUIDIncludingDeletedTx(ctx, tx, task.job.Args.WorkspaceUUID, task.job.Args.EnvironmentUUID)
		if err != nil {
			return err
		}
		superseded = prebuildSuperseded(env, found, task.job.ID)
		row, err := svc.client.JobGetTx(ctx, tx.SQLTx(), task.job.ID)
		if err != nil {
			return err
		}
		current, err := decodePrebuildTask(row)
		if err != nil {
			return err
		}
		task.output.CancelRequested = task.output.CancelRequested || current.output.CancelRequested || superseded
		if task.output.CancelRequested {
			task.output.TemplateID = ""
		}
		// Retain even a superseded job's remote reference so failed cancellation
		// can be retried after a submission races with an environment update.
		if _, err = svc.client.JobUpdateTx(ctx, tx.SQLTx(), task.job.ID, &river.JobUpdateParams{Output: task.output}); err != nil {
			return err
		}
		if task.output.TemplateID != "" {
			var packages json.RawMessage
			if task.job.Args.Packages != nil {
				if packages, err = encodePackagesSnapshot(task.job.Args.Packages); err != nil {
					return err
				}
			}
			if err := svc.db.ResolveEnvironmentPrebuildTx(ctx, tx, env.WorkspaceUUID, env.UUID, task.job.ID, task.output.TemplateID, packages); err != nil {
				return err
			}
		}
		return svc.recordCheckpointTemplate(ctx, tx, env, found, *task)
	})
	return superseded, err
}

func (svc *Prebuilds) StartOrRetryPrebuild(ctx context.Context, env db.Environment) error {
	return svc.withLockedEnvironment(ctx, env, func(tx *yourbatis.Tx, current db.Environment) error {
		if environmentTemplateSource(current) == templateSourceCurrent {
			return nil
		}
		task, err := svc.loadCurrentPrebuild(ctx, tx, current)
		if err != nil {
			return err
		}
		if task.active() {
			return nil
		}
		spec, err := decodeEnvironmentBuildSpec(current.Config)
		if err != nil {
			return err
		}
		if spec == nil {
			return errPrebuildConflict
		}
		previousBuildJobID := current.BuildJobID
		reusableImageRef := svc.reusableImageRefForRetry(current, task, spec)
		if err := svc.enqueueWithReusableImage(ctx, tx, &current, spec, reusableImageRef); err != nil {
			return err
		}
		current.UpdatedAt = time.Now().UTC()
		if _, _, err = svc.db.UpdateEnvironmentTx(ctx, tx, current); err != nil {
			return err
		}
		return svc.releaseSupersededBuild(ctx, tx, current, previousBuildJobID, current.UpdatedAt)
	})
}

func (svc *Prebuilds) CancelPrebuild(ctx context.Context, env db.Environment, jobID int64) error {
	return svc.withLockedEnvironment(ctx, env, func(tx *yourbatis.Tx, current db.Environment) error {
		task, err := svc.loadCurrentPrebuild(ctx, tx, current)
		if err != nil {
			return err
		}
		if task.job == nil || task.job.ID != jobID || !task.active() || task.output.Submitting || task.output.TemplateID != "" {
			return errPrebuildConflict
		}
		if task.job.Args.ProviderKey != svc.providerKey {
			return errPrebuildUnavailable
		}
		if task.ref() != "" && !svc.capabilities(task.stage()).Cancel {
			return errPrebuildUnsupported
		}
		task.output.CancelRequested = true
		_, err = svc.client.JobUpdateTx(ctx, tx.SQLTx(), task.job.ID, &river.JobUpdateParams{Output: task.output})
		return err
	})
}

func (svc *Prebuilds) withLockedEnvironment(ctx context.Context, env db.Environment, apply func(*yourbatis.Tx, db.Environment) error) error {
	if svc == nil || !svc.cfg.Enabled {
		return errPrebuildUnavailable
	}
	return svc.db.EnvironmentTransaction(ctx, func(tx *yourbatis.Tx) error {
		current, found, err := svc.db.LockEnvironmentByUUIDTx(ctx, tx, env.WorkspaceUUID, env.UUID)
		if err != nil {
			return err
		}
		if !found {
			return db.ErrNotFound
		}
		if current.ArchivedAt != nil {
			return errPrebuildConflict
		}
		return apply(tx, current)
	})
}

func (svc *Prebuilds) readLogs(ctx context.Context, task prebuildTask, stage, cursor string) (buildLogChunk, error) {
	if task.job == nil || !svc.cfg.Enabled || task.job.Args.ProviderKey != svc.providerKey {
		return buildLogChunk{}, errPrebuildUnavailable
	}
	if stage == "image" {
		if task.output.ImageJobRef == "" {
			return buildLogChunk{}, errPrebuildStageNotStarted
		}
		return svc.images.ReadLogs(ctx, task.output.ImageJobRef, cursor)
	}
	if task.output.TemplateJobRef == "" {
		return buildLogChunk{}, errPrebuildStageNotStarted
	}
	return svc.templates.ReadLogs(ctx, task.output.TemplateJobRef, cursor)
}

func templateDockerfile(base string, spec *environmentBuildSpec, sources config.EnvironmentPackageConfig) string {
	packages := spec.Packages
	if packages == nil {
		packages = emptyPackages()
	}
	dockerfile := packageDockerfile(base, packages, sources)
	initScript := spec.InitScript
	if persist := packageSourcePersistScript(sources); persist != "" {
		encoded, _ := json.Marshal([]string{"sh", "-c", persist})
		dockerfile += "RUN " + string(encoded) + "\n"
		initScript = "[ ! -f " + packageSourceProfile + " ] || . " + packageSourceProfile + "\n" + initScript
	}
	if spec.InitScript == "" {
		return dockerfile
	}
	encoded, _ := json.Marshal([]string{"bash", "-eo", "pipefail", "-c", initScript})
	return dockerfile + "RUN " + string(encoded) + "\n"
}

func (svc *Prebuilds) templateInput(resources templateResources) templateBuildInput {
	settings := svc.cfg.Template
	input := templateBuildInput{CPU: settings.CPU, Memory: settings.Memory, DiskSize: settings.DiskSize}
	if resources.CPU > 0 {
		input.CPU = resources.CPU
	}
	if resources.Memory > 0 {
		input.Memory = resources.Memory
	}
	if resources.Disk > 0 {
		input.DiskSize = strconv.FormatUint(uint64(resources.Disk), 10) + "G"
	}
	return input
}

func packageDockerfile(base string, packages *environmentPackages, sources config.EnvironmentPackageConfig) string {
	var output strings.Builder
	fmt.Fprintf(&output, "FROM --platform=linux/amd64 %s\nUSER root\nWORKDIR /home/user\n", base)
	run := func(command []string) {
		encoded, _ := json.Marshal(command)
		output.WriteString("RUN ")
		output.Write(encoded)
		output.WriteByte('\n')
	}
	if sources.APT.MirrorURL != "" {
		run(aptMirrorBuildCommand(sources.APT.MirrorURL))
	}
	batch := func(prefix, specs []string) {
		if len(specs) > 0 {
			run(append(prefix, specs...))
		}
	}
	batch([]string{"sh", "-c", `apt-get update && exec apt-get install -y -- "$@"`, "apt-get"}, packages.APT)
	cargoCommand := []string{"cargo", "install"}
	if len(sources.Cargo.Registries) > 0 {
		prelude := packageSourcePrelude(config.EnvironmentPackageConfig{Cargo: sources.Cargo})
		cargoCommand = append([]string{"sh", "-c", prelude + `"$@"`, "cargo-install"}, cargoCommand...)
	}
	batch(cargoCommand, packages.Cargo)
	gemCommand := []string{"gem", "install"}
	if len(sources.Gem.Sources) > 0 {
		gemCommand = append(gemCommand, "--clear-sources")
	}
	for _, source := range sources.Gem.Sources {
		gemCommand = append(gemCommand, "--source", source)
	}
	batch(gemCommand, packages.Gem)
	for _, spec := range packages.Go {
		run(packageInstallEnvironment("GOPROXY", sources.Go.Proxy, []string{"go", "install", spec}))
	}
	npmCommand := append([]string{"npm", "install", "--global"}, sources.NPM.Options()...)
	batch(append(npmCommand, "--"), packages.NPM)
	batch(packageInstallEnvironment("PIP_INDEX_URL", sources.PIP.IndexURL, []string{"pip", "install"}), packages.PIP)
	return output.String()
}

func packageInstallEnvironment(key, value string, command []string) []string {
	if value == "" {
		return command
	}
	return append([]string{"env", key + "=" + value}, command...)
}

func samePackages(previous, next *environmentPackages) bool {
	if previous == nil || next == nil {
		return previous == next
	}
	other := next.specsByManager()
	for i, manager := range previous.specsByManager() {
		if !slices.Equal(sortedSpecs(*manager.specs), sortedSpecs(*other[i].specs)) {
			return false
		}
	}
	return true
}

func sortedSpecs(specs []string) []string {
	sorted := slices.Clone(specs)
	slices.Sort(sorted)
	return sorted
}

func prebuildProviderKey(cfg config.Config) string {
	settings := cfg.EnvironmentPrebuilds
	var packageSources *config.EnvironmentPackageConfig
	if !cfg.EnvironmentPackages.Empty() {
		packageSources = &cfg.EnvironmentPackages
	}
	// Credentials may rotate; endpoints and pipeline identities may not silently move jobs.
	// omitempty keeps absent and empty network lists equivalent, as in provider requests.
	data, _ := json.Marshal(struct {
		PipelineURL        string                           `json:"pipeline_url"`
		Repository         string                           `json:"repository"`
		APIURL             string                           `json:"api_url"`
		DiskSize           string                           `json:"disk_size"`
		CPU                uint32                           `json:"cpu"`
		Memory             uint32                           `json:"memory"`
		DNSServers         []string                         `json:"dns_servers,omitempty"`
		AllowOutboundCIDRs []string                         `json:"allow_outbound_cidrs,omitempty"`
		DenyOutboundCIDRs  []string                         `json:"deny_outbound_cidrs,omitempty"`
		AllowInternet      bool                             `json:"allow_internet"`
		InjectEgressCA     bool                             `json:"inject_egress_ca"`
		PackageSources     *config.EnvironmentPackageConfig `json:"package_sources,omitempty"`
		ExposedPorts       []int                            `json:"exposed_ports"`
		ProbePort          int                              `json:"probe_port"`
	}{
		PipelineURL: settings.Image.Flow.PipelineURL, Repository: settings.Image.Repository(),
		APIURL:   cfg.E2B.APIURL,
		DiskSize: settings.Template.DiskSize, CPU: settings.Template.CPU, Memory: settings.Template.Memory,
		DNSServers: settings.Template.Network.DNSServers, AllowOutboundCIDRs: settings.Template.Network.AllowOutboundCIDRs,
		DenyOutboundCIDRs: settings.Template.Network.DenyOutboundCIDRs,
		AllowInternet:     settings.Template.Network.AllowInternet, InjectEgressCA: settings.Template.Network.InjectEgressCA,
		PackageSources: packageSources, ExposedPorts: settings.Template.ExposedPorts, ProbePort: settings.Template.ProbePort,
	})

	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

type templateSource string

const (
	templateSourceCurrent  templateSource = "current"
	templateSourcePrevious templateSource = "previous"
	templateSourceDefault  templateSource = "default"
)

type templateFallback string

const (
	templateFallbackNotBuilt        templateFallback = "not_built"
	templateFallbackPackagesChanged templateFallback = "packages_changed"
	templateFallbackPackagesUnknown templateFallback = "packages_unknown"
)

type templateChoice struct {
	source   templateSource
	fallback templateFallback
	template string
}

func environmentTemplateSource(env db.Environment) templateSource {
	env = withLegacyResolution(env)
	switch {
	case env.ResolvedTemplate == "" || env.ResolvedBuildJobID == nil:
		return templateSourceDefault
	case env.BuildJobID != nil && *env.ResolvedBuildJobID == *env.BuildJobID:
		return templateSourceCurrent
	default:
		return templateSourcePrevious
	}
}

func chooseEnvironmentTemplate(env db.Environment) templateChoice {
	switch source := environmentTemplateSource(env); {
	case source == templateSourcePrevious:
		return choosePreviousTemplate(env)
	case source == templateSourceDefault && env.BuildJobID != nil:
		return templateChoice{source: source, fallback: templateFallbackNotBuilt, template: env.ResolvedTemplate}
	default:
		return templateChoice{source: source, template: env.ResolvedTemplate}
	}
}

func choosePreviousTemplate(env db.Environment) templateChoice {
	built, known := decodePackagesSnapshot(env.ResolvedPackages)
	if !known {
		return templateChoice{source: templateSourceDefault, fallback: templateFallbackPackagesUnknown}
	}
	packages, err := decodeEnvironmentPackages(env.Config)
	if err != nil || !samePackages(built, packages) {
		return templateChoice{source: templateSourceDefault, fallback: templateFallbackPackagesChanged}
	}
	return templateChoice{source: templateSourcePrevious, template: env.ResolvedTemplate}
}
