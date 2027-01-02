package environments

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/filestore"
	"github.com/superduck-ai/open-managed-agents/internal/sessionresource"
)

const (
	rcloneFilestorePath          = "/opt/rclone/rclone-filestore"
	rcloneConfigPath             = "/tmp/rclone-mount-config.json"
	rcloneStateDirectory         = "/tmp/rclone-mounts"
	rcloneCacheDirectory         = rcloneStateDirectory + "/cache"
	rcloneReadyPath              = rcloneStateDirectory + "/ready"
	rcloneRCSocketPath           = rcloneStateDirectory + "/rc.sock"
	rcloneVFSWriteBack           = "200ms"
	rcloneUploadsDestination     = "/mnt/session/uploads"
	rcloneSkillsDestination      = "/root/.claude/skills"
	rcloneReadyTimeout           = 20 * time.Second
	rcloneCommandGraceTimeout    = 5 * time.Second
	rcloneConfigCleanupTries     = 3
	rcloneWaitReadyTimeoutExit   = 124
	rcloneWaitCleanupFailureExit = 125
)

type rcloneMountConfig struct {
	CacheDurationSeconds float64 `json:"cache_duration_s"`
	AuthToken            string  `json:"auth_token"`
	Destination          string  `json:"destination"`
	DirectoryPermissions string  `json:"dir_perms"`
	FilePermissions      string  `json:"file_perms"`
	FilesystemID         string  `json:"filesystem_id"`
	GID                  int     `json:"gid"`
	Readonly             bool    `json:"readonly"`
	Source               string  `json:"source"`
	UID                  int     `json:"uid"`
	VFSCacheMaxSize      string  `json:"vfs_cache_max_size"`
	VFSCacheMode         string  `json:"vfs_cache_mode"`
}

type rcloneMultimountConfig struct {
	Mounts     []rcloneMountConfig `json:"mounts"`
	ReadyFile  string              `json:"ready_file"`
	ServiceURL string              `json:"service_url"`
	StateDir   string              `json:"state_dir"`
}

type rcloneFilestoreLaunch struct {
	ConfigPayload []byte
	MemoryMounts  []memoryRuntimeMount
}

// prepareRcloneFilestoreLaunch resolves the Session filesystem authority and
// builds the fixed rclone multimount configuration. Session resource writes
// maintain the filesystem namespace; sandbox startup does not reconcile it.
func (r *Runner) prepareRcloneFilestoreLaunch(
	ctx context.Context,
	session db.Session,
	sandboxUUID string,
	memoryMounts []memoryRuntimeMount,
) (rcloneFilestoreLaunch, error) {
	serviceURL := codeSessionSandboxAPIBaseURL(r.cfg)
	if serviceURL == "" {
		return rcloneFilestoreLaunch{}, errors.New("code_session.sandbox_api_base_url is required for managed-agent filestore")
	}
	scope, err := r.db.GetFilestoreTokenScopeForSessionIssue(ctx, session.WorkspaceUUID, session.ExternalID)
	if err != nil {
		return rcloneFilestoreLaunch{}, fmt.Errorf("resolve managed-agent filestore identity: %w", err)
	}
	identity := filestoreTokenIdentityFromScope(scope)
	identity.SandboxUUID = sandboxUUID
	readWriteToken, err := r.filestoreTokens.Issue(identity)
	if err != nil {
		return rcloneFilestoreLaunch{}, fmt.Errorf("issue managed-agent filestore read-write token: %w", err)
	}
	readonlyToken, err := r.filestoreTokens.IssueReadonly(identity)
	if err != nil {
		return rcloneFilestoreLaunch{}, fmt.Errorf("issue managed-agent filestore readonly token: %w", err)
	}
	configPayload, err := json.Marshal(buildRcloneMultimountConfig(scope.FilesystemExternalID, serviceURL, readWriteToken, readonlyToken, memoryMounts))
	if err != nil {
		return rcloneFilestoreLaunch{}, fmt.Errorf("encode managed-agent filestore config: %w", err)
	}
	return rcloneFilestoreLaunch{ConfigPayload: configPayload, MemoryMounts: memoryMounts}, nil
}

func filestoreTokenIdentityFromScope(scope db.FilestoreTokenScope) filestore.TokenIdentity {
	return filestore.TokenIdentity{
		Subject:                   scope.AccountExternalID,
		OrgUUID:                   scope.OrganizationUUID,
		AccountUUID:               scope.AccountUUID,
		WorkspaceUUID:             scope.WorkspaceUUID,
		WorkspaceTaggedID:         scope.WorkspaceExternalID,
		ResolvedWorkspaceTaggedID: scope.WorkspaceExternalID,
		FilesystemID:              scope.FilesystemExternalID,
		OrgTaints:                 append([]string(nil), scope.OrgTaints...),
		WorkspaceCMEKEnabled:      scope.WorkspaceCMEKEnabled,
	}
}

// buildRcloneMultimountConfig 把 sandbox 内五个固定挂载点映射到同一个
// filestore filesystem：outputs 读写，其余目录按最小权限原则只读挂载。
// 有 memory store 时追加 source=/memory/{slug} → destination=/mnt/memory/{slug}。
func buildRcloneMultimountConfig(filesystemID, serviceURL, readWriteToken, readonlyToken string, memoryMounts []memoryRuntimeMount) rcloneMultimountConfig {
	mount := func(source, destination string, cacheSeconds float64, readonly bool, token string) rcloneMountConfig {
		return rcloneMountConfig{
			CacheDurationSeconds: cacheSeconds,
			AuthToken:            token,
			Destination:          destination,
			DirectoryPermissions: "0755",
			FilePermissions:      "0644",
			FilesystemID:         filesystemID,
			GID:                  1000,
			Readonly:             readonly,
			Source:               source,
			UID:                  999,
			VFSCacheMaxSize:      "1G",
			VFSCacheMode:         "full",
		}
	}
	uploadsMount := mount("/uploads", rcloneUploadsDestination, 1, true, readonlyToken)
	uploadsMount.VFSCacheMode = "writes"
	mounts := []rcloneMountConfig{
		mount("/outputs", rcloneOutputsDestination, 3600, false, readWriteToken),
		uploadsMount,
		mount("/transcripts", "/mnt/transcripts", 10, true, readonlyToken),
		mount("/tool_results", "/mnt/user-data/tool_results", 3, true, readonlyToken),
		mount("/skills", rcloneSkillsDestination, 60, true, readonlyToken),
	}
	for _, item := range memoryMounts {
		readonly := item.Access == sessionresource.MemoryAccessReadOnly
		token := readWriteToken
		if readonly {
			token = readonlyToken
		}
		memoryMount := mount(
			memoryFilestoreSource(item.Slug),
			item.MountPath,
			memoryRcloneCacheSeconds,
			readonly,
			token,
		)
		memoryMount.VFSCacheMode = "writes"
		mounts = append(mounts, memoryMount)
	}
	return rcloneMultimountConfig{
		Mounts:     mounts,
		ReadyFile:  rcloneReadyPath,
		ServiceURL: strings.TrimRight(strings.TrimSpace(serviceURL), "/"),
		StateDir:   rcloneStateDirectory,
	}
}

func rcloneStartCommand() string {
	return "mkdir -p -m 0700 " + shellQuote(rcloneStateDirectory) +
		" && chmod 0700 " + shellQuote(rcloneStateDirectory) +
		" && rm -f " + shellQuote(rcloneRCSocketPath) +
		" && chmod 0600 " + shellQuote(rcloneConfigPath) +
		" && RCLONE_CACHE_DIR=" + shellQuote(rcloneCacheDirectory) +
		" RCLONE_VFS_WRITE_BACK=" + rcloneVFSWriteBack + " " +
		shellQuote(rcloneFilestorePath) + " multimount --config " + shellQuote(rcloneConfigPath) +
		" --rc --rc-addr " + shellQuote("unix://"+rcloneRCSocketPath) + " --rc-no-auth"
}

func rcloneConfigCleanupCommand() string {
	return "rm -f " + shellQuote(rcloneConfigPath)
}

func rcloneWaitAndCleanupCommand(timeout time.Duration) string {
	const (
		initialSleepMS = 55
		fastPollCount  = 20
		fastPollStepMS = 5
		slowPollStepMS = 10
	)
	remainingMS := int(timeout/time.Millisecond) - initialSleepMS
	maxChecks := fastPollCount
	if remainingMS > fastPollCount*fastPollStepMS {
		maxChecks += (remainingMS - fastPollCount*fastPollStepMS + slowPollStepMS - 1) / slowPollStepMS
	}
	return fmt.Sprintf(
		"if [ ! -f %s ]; then sleep 0.055; fi; i=0; while [ ! -f %s ]; do i=$((i+1)); if [ \"$i\" -gt %d ]; then exit %d; fi; if [ \"$i\" -le %d ]; then sleep 0.005; else sleep 0.01; fi; done; rm -f %s || exit %d",
		shellQuote(rcloneReadyPath),
		shellQuote(rcloneReadyPath),
		maxChecks,
		rcloneWaitReadyTimeoutExit,
		fastPollCount,
		shellQuote(rcloneConfigPath),
		rcloneWaitCleanupFailureExit,
	)
}
