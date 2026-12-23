package config

import (
	"errors"
	"strings"
	"time"
)

const (
	defaultRepositoryMountCtlAddress  = "vsock:2:7420"
	defaultRepositoryMountBulkAddress = "vsock:2:7421"
	defaultRepositoryMountWait        = time.Minute
	maxRepositoryMountWait            = 2 * time.Minute
)

func defaultRepositoryMounts() RepositoryMountsConfig {
	return RepositoryMountsConfig{
		CtlAddress:  defaultRepositoryMountCtlAddress,
		BulkAddress: defaultRepositoryMountBulkAddress,
		Wait:        defaultRepositoryMountWait,
	}
}

func normalizeRepositoryMounts(mounts *RepositoryMountsConfig) {
	mounts.CtlAddress = strings.TrimSpace(mounts.CtlAddress)
	mounts.BulkAddress = strings.TrimSpace(mounts.BulkAddress)
}

func validateRepositoryMounts(mounts RepositoryMountsConfig, codeSession CodeSessionConfig) error {
	const prefix = "environment_runner.repository_mounts"
	if !mounts.Enabled {
		return nil
	}
	if mounts.CtlAddress == "" || mounts.BulkAddress == "" {
		return errors.New(prefix + ".ctl_address and " + prefix + ".bulk_address are required")
	}
	if mounts.Wait < time.Second || mounts.Wait > maxRepositoryMountWait {
		return errors.New(prefix + ".wait must be between 1s and 2m")
	}
	if !codeSession.UpstreamProxyMITMEnabled {
		return errors.New(prefix + " requires code_session.upstream_proxy_mitm_enabled")
	}
	if codeSession.JWTSigningPrivateKeyFile == "" {
		return errors.New(prefix + " requires code_session.jwt_signing_private_key_file")
	}
	return nil
}
