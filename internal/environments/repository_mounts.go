package environments

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/gitlease"
	e2bruntime "github.com/superduck-ai/open-managed-agents/internal/runtime/e2bruntime"
)

const (
	repositoryMountDirectory      = "/var/lib/oma/repositories"
	repositoryMountImagePath      = repositoryMountDirectory + ".img"
	repositoryMountConfigPath     = repositoryMountDirectory + "/config.json"
	repositoryMountReadyPath      = repositoryMountDirectory + "/ready"
	repositoryMountExitedPath     = repositoryMountDirectory + "/exited"
	repositoryMountPIDPath        = repositoryMountDirectory + "/pid"
	repositoryMountLogPath        = repositoryMountDirectory + "/multimount.log"
	repositoryMountStateDirectory = repositoryMountDirectory + "/state"
	repositoryMountLeaseVariable  = "OMA_GIT_LEASE_"
	repositoryMountStatusMounted  = "mounted"
	repositoryMountPrepareTimeout = 20 * time.Second
	repositoryMountCleanupTimeout = 30 * time.Second
	repositoryMountReadyGrace     = 5 * time.Second
	repositoryMountPollsPerSecond = 20
	gitSHA1Length                 = 40
)

type repositoryMountConfig struct {
	GitURL      string                `json:"git_url"`
	GitRef      string                `json:"git_ref,omitempty"`
	Destination string                `json:"destination"`
	UID         uint32                `json:"uid"`
	GID         uint32                `json:"gid"`
	Gitcas      repositoryMountGitcas `json:"git_gitcas"`
}

type repositoryMountGitcas struct {
	CtlSocket  string `json:"ctl_socket"`
	BulkSocket string `json:"bulk_socket"`
	LeaseEnv   string `json:"lease_env"`
	Fallback   string `json:"fallback"`
	MountWait  string `json:"mount_wait"`
}

type repositoryMultimountConfig struct {
	Mounts    []repositoryMountConfig `json:"mounts"`
	ReadyFile string                  `json:"ready_file"`
	StateDir  string                  `json:"state_dir"`
}

type repositoryMountReady struct {
	Git []repositoryMountStatus `json:"git"`
}

type repositoryMountStatus struct {
	Index  int    `json:"index"`
	Status string `json:"status"`
	Code   string `json:"code"`
}

type repositoryMountOwner struct {
	uid uint32
	gid uint32
}

func (r *Runner) mountsRepositories(preparation *managedAgentLaunchPreparation) bool {
	return r.cfg.EnvironmentRunner.RepositoryMounts.Enabled && preparation != nil && len(preparation.Repositories) > 0
}

func (r *Runner) mountSessionRepositories(
	ctx, runtimeCtx context.Context,
	record db.EnvironmentSandbox,
	providerSandboxID string,
	preparation *managedAgentLaunchPreparation,
) error {
	repositories := mountableRepositories(preparation.Repositories)
	if len(repositories) == 0 {
		return nil
	}
	mounted, err := r.startRepositoryMounts(ctx, runtimeCtx, record, providerSandboxID, preparation.Session, repositories)
	if err == nil {
		err = preparation.useMountedRepositories(mounted)
	}
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	r.logger.WarnContext(ctx, "repository mounts unavailable, cloning instead", "session_id", preparation.Session.ExternalID, "error", err)
	if err := r.runSandboxCommand(ctx, providerSandboxID, repositoryMountCleanupCommand(repositories), repositoryMountCleanupTimeout); err != nil {
		return r.logManagedAgentRuntimeStageFailure(ctx, "repository_mount_cleanup", errRepositoryMountCleanup, err)
	}
	return nil
}

func (r *Runner) startRepositoryMounts(
	ctx, runtimeCtx context.Context,
	record db.EnvironmentSandbox,
	providerSandboxID string,
	session db.Session,
	repositories []runtimeRepository,
) (map[string]bool, error) {
	leases, err := r.issueRepositoryLeases(record, providerSandboxID, session, repositories)
	if err != nil {
		return nil, err
	}
	owner, err := r.prepareRepositoryMountDirectory(ctx, providerSandboxID)
	if err != nil {
		return nil, fmt.Errorf("prepare directory: %w", err)
	}
	settings := r.cfg.EnvironmentRunner.RepositoryMounts
	script, err := repositoryMountStartScript(settings, owner, repositories, leases)
	if err != nil {
		return nil, err
	}
	if err := r.provider.StartBackgroundCommand(runtimeCtx, providerSandboxID, "sh -s", script); err != nil {
		return nil, fmt.Errorf("start process: %w", err)
	}
	wait := settings.Wait + repositoryMountReadyGrace
	result, err := r.provider.RunCommand(ctx, providerSandboxID, e2bruntime.CommandRequest{
		Command: repositoryMountWaitCommand(wait),
		Timeout: wait + repositoryMountReadyGrace,
	})
	if err != nil {
		return nil, fmt.Errorf("wait for mounts: %w", err)
	}
	if result.ExitCode != 0 {
		return nil, fmt.Errorf("wait for mounts: exit code %d: %s", result.ExitCode, truncateSandboxCommandOutput(result.Stderr))
	}
	return r.readRepositoryMountStatus(ctx, session, repositories, result.Stdout)
}

func (r *Runner) issueRepositoryLeases(record db.EnvironmentSandbox, providerSandboxID string, session db.Session, repositories []runtimeRepository) ([]string, error) {
	leases := make([]string, len(repositories))
	for i, repository := range repositories {
		lease, err := r.gitLeases.Issue(gitlease.Grant{
			OrganizationUUID:   record.OrganizationUUID,
			WorkspaceUUID:      record.WorkspaceUUID,
			SessionExternalID:  session.ExternalID,
			SandboxUUID:        record.UUID,
			ProviderSandboxID:  providerSandboxID,
			ResourceExternalID: repository.ResourceExternalID,
			RepositoryURL:      repository.Spec.URL,
		})
		if err != nil {
			return nil, fmt.Errorf("issue lease: %w", err)
		}
		leases[i] = lease
	}
	return leases, nil
}

func (r *Runner) prepareRepositoryMountDirectory(ctx context.Context, sandboxID string) (repositoryMountOwner, error) {
	result, err := r.provider.RunCommand(ctx, sandboxID, e2bruntime.CommandRequest{
		Command: repositoryMountPrepareCommand(),
		Timeout: repositoryMountPrepareTimeout,
	})
	if err != nil {
		return repositoryMountOwner{}, err
	}
	if result.ExitCode != 0 {
		return repositoryMountOwner{}, fmt.Errorf("exit code %d: %s", result.ExitCode, truncateSandboxCommandOutput(result.Stderr))
	}
	return parseRepositoryMountOwner(string(result.Stdout))
}

func (r *Runner) readRepositoryMountStatus(ctx context.Context, session db.Session, repositories []runtimeRepository, raw []byte) (map[string]bool, error) {
	var ready repositoryMountReady
	if err := json.Unmarshal(raw, &ready); err != nil {
		return nil, fmt.Errorf("decode mount status: %w", err)
	}
	mounted := make(map[string]bool, len(repositories))
	for _, status := range ready.Git {
		if status.Index < 0 || status.Index >= len(repositories) {
			return nil, errRepositoryMountStatus
		}
		repository := repositories[status.Index]
		if status.Status == repositoryMountStatusMounted {
			mounted[repository.ResourceExternalID] = true
			continue
		}
		r.logger.WarnContext(ctx, "repository not mounted, cloning instead",
			"session_id", session.ExternalID,
			"resource_id", repository.ResourceExternalID,
			"status", status.Status,
			"code", status.Code,
		)
	}
	if len(mounted) == 0 {
		return nil, errRepositoryMountNone
	}
	return mounted, nil
}

func (p *managedAgentLaunchPreparation) useMountedRepositories(mounted map[string]bool) error {
	sources := make([]json.RawMessage, 0, len(p.Repositories))
	for _, repository := range p.Repositories {
		ref := repository.ref()
		if mounted[repository.ResourceExternalID] {
			ref = strings.TrimPrefix(ref, "refs/heads/")
		}
		source, err := repository.source(ref)
		if err != nil {
			return err
		}
		sources = append(sources, source)
	}
	fields := map[string]json.RawMessage{}
	if err := json.Unmarshal(p.SessionConfig, &fields); err != nil {
		return err
	}
	encoded, err := json.Marshal(sources)
	if err != nil {
		return err
	}
	fields["sources"] = encoded
	managerConfig, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	p.RuntimeSources, p.ManagerConfig = sources, managerConfig
	return nil
}

func (p *managedAgentLaunchPreparation) managerSessionConfig() json.RawMessage {
	if len(p.ManagerConfig) > 0 {
		return p.ManagerConfig
	}
	return p.SessionConfig
}

func mountableRepositories(repositories []runtimeRepository) []runtimeRepository {
	mountable := make([]runtimeRepository, 0, len(repositories))
	for _, repository := range repositories {
		checkout := repository.Spec.Checkout
		if checkout != nil && checkout.Type == "commit" && len(checkout.SHA) != gitSHA1Length {
			continue
		}
		mountable = append(mountable, repository)
	}
	return mountable
}

func parseRepositoryMountOwner(output string) (repositoryMountOwner, error) {
	fields := strings.Fields(output)
	if len(fields) != 2 {
		return repositoryMountOwner{}, errRepositoryMountOwner
	}
	uid, uidErr := strconv.ParseUint(fields[0], 10, 32)
	gid, gidErr := strconv.ParseUint(fields[1], 10, 32)
	if err := errors.Join(uidErr, gidErr); err != nil {
		return repositoryMountOwner{}, errors.Join(errRepositoryMountOwner, err)
	}
	return repositoryMountOwner{uid: uint32(uid), gid: uint32(gid)}, nil
}

func repositoryMountPrepareCommand() string {
	directory := shellQuote(repositoryMountDirectory)
	image := shellQuote(repositoryMountImagePath)
	return strings.Join([]string{
		"set -eu",
		"umask 077",
		"mkdir -p " + directory,
		"if [ \"$(stat -f -c %T " + directory + ")\" = overlayfs ]; then",
		"size=$(df --output=avail -k " + directory + " | tail -n 1 | tr -d ' ')",
		"truncate -s \"${size}K\" " + image,
		"mkfs.ext4 -q -F -m 0 -O ^has_journal -E lazy_itable_init=1,root_owner=$(id -u):$(id -g) " + image + " >&2",
		"mount -o loop,noatime,discard " + image + " " + directory,
		"fi",
		"printf '%s %s\\n' \"$(id -u)\" \"$(id -g)\"",
	}, "\n")
}

func repositoryMountStartScript(settings config.RepositoryMountsConfig, owner repositoryMountOwner, repositories []runtimeRepository, leases []string) ([]byte, error) {
	mounts := make([]repositoryMountConfig, 0, len(repositories))
	lines := []string{"set -u", "umask 022"}
	for i, repository := range repositories {
		leaseVariable := repositoryMountLeaseVariable + strconv.Itoa(i)
		lines = append(lines, "export "+leaseVariable+"="+shellQuote(leases[i]))
		mounts = append(mounts, repositoryMountConfig{
			GitURL:      repository.Spec.URL,
			GitRef:      repository.ref(),
			Destination: repository.Spec.MountPath,
			UID:         owner.uid,
			GID:         owner.gid,
			Gitcas: repositoryMountGitcas{
				CtlSocket:  settings.CtlAddress,
				BulkSocket: settings.BulkAddress,
				LeaseEnv:   leaseVariable,
				Fallback:   "fail",
				MountWait:  settings.Wait.String(),
			},
		})
	}
	payload, err := json.Marshal(repositoryMultimountConfig{
		Mounts:    mounts,
		ReadyFile: repositoryMountReadyPath,
		StateDir:  repositoryMountStateDirectory,
	})
	if err != nil {
		return nil, fmt.Errorf("encode repository mount config: %w", err)
	}
	lines = append(lines,
		"rm -f "+shellQuote(repositoryMountReadyPath)+" "+shellQuote(repositoryMountExitedPath)+" "+shellQuote(repositoryMountPIDPath),
		"printf '%s' "+shellQuote(string(payload))+" > "+shellQuote(repositoryMountConfigPath),
		shellQuote(rcloneFilestorePath)+" multimount --config "+shellQuote(repositoryMountConfigPath)+
			" > "+shellQuote(repositoryMountLogPath)+" 2>&1 < /dev/null &",
		"echo $! > "+shellQuote(repositoryMountPIDPath),
		"wait $!",
		"echo $? > "+shellQuote(repositoryMountExitedPath),
	)
	return []byte(strings.Join(lines, "\n") + "\n"), nil
}

func repositoryMountWaitCommand(wait time.Duration) string {
	polls := int(wait.Seconds()) * repositoryMountPollsPerSecond
	return strings.Join([]string{
		"i=0",
		"while [ $i -lt " + strconv.Itoa(polls) + " ]; do",
		"if [ -f " + shellQuote(repositoryMountReadyPath) + " ]; then cat " + shellQuote(repositoryMountReadyPath) + "; exit 0; fi",
		"if [ -f " + shellQuote(repositoryMountExitedPath) + " ]; then tail -n 5 " + shellQuote(repositoryMountLogPath) + " >&2; exit 3; fi",
		"i=$((i+1))",
		"sleep 0.05",
		"done",
		"echo 'repository mounts are not ready' >&2",
		"exit 4",
	}, "\n")
}

func repositoryMountCleanupCommand(repositories []runtimeRepository) string {
	lines := []string{
		"pid=$(cat " + shellQuote(repositoryMountPIDPath) + " 2>/dev/null || true)",
		"if [ -n \"$pid\" ]; then",
		"kill -TERM \"$pid\" 2>/dev/null",
		"i=0",
		"while kill -0 \"$pid\" 2>/dev/null && [ $i -lt 200 ]; do i=$((i+1)); sleep 0.05; done",
		"kill -KILL \"$pid\" 2>/dev/null",
		"fi",
		"status=0",
	}
	image := shellQuote(repositoryMountImagePath)
	directory := shellQuote(repositoryMountDirectory)
	for _, repository := range repositories {
		destination := shellQuote(repository.Spec.MountPath)
		lines = append(lines,
			"while mountpoint -q "+destination+"; do umount -l "+destination+" || break; done",
			"if mountpoint -q "+destination+"; then status=1; fi",
		)
	}
	lines = append(lines,
		"if [ -f "+image+" ]; then",
		"if mountpoint -q "+directory+"; then umount -l "+directory+"; fi",
		"rm -f "+image,
		"fi",
		"exit $status",
	)
	return strings.Join(lines, "\n")
}
