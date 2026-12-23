package config

import (
	"strings"
	"testing"
	"time"
)

func TestValidateRepositoryMounts(t *testing.T) {
	codeSession := CodeSessionConfig{UpstreamProxyMITMEnabled: true, JWTSigningPrivateKeyFile: "/keys/jwt.pem"}
	enabled := defaultRepositoryMounts()
	enabled.Enabled = true
	for name, test := range map[string]struct {
		edit func(*RepositoryMountsConfig, *CodeSessionConfig)
		want string
	}{
		"no address":  {func(m *RepositoryMountsConfig, _ *CodeSessionConfig) { m.BulkAddress = "" }, "bulk_address"},
		"short wait":  {func(m *RepositoryMountsConfig, _ *CodeSessionConfig) { m.Wait = time.Millisecond }, "wait"},
		"long wait":   {func(m *RepositoryMountsConfig, _ *CodeSessionConfig) { m.Wait = time.Hour }, "wait"},
		"no MITM":     {func(_ *RepositoryMountsConfig, c *CodeSessionConfig) { c.UpstreamProxyMITMEnabled = false }, "upstream_proxy_mitm_enabled"},
		"no key file": {func(_ *RepositoryMountsConfig, c *CodeSessionConfig) { c.JWTSigningPrivateKeyFile = "" }, "jwt_signing_private_key_file"},
	} {
		mounts, session := enabled, codeSession
		test.edit(&mounts, &session)
		if err := validateRepositoryMounts(mounts, session); err == nil || !strings.Contains(err.Error(), test.want) {
			t.Errorf("%s: error = %v, want %q", name, err, test.want)
		}
	}
	if err := validateRepositoryMounts(RepositoryMountsConfig{}, CodeSessionConfig{}); err != nil {
		t.Errorf("disabled mounts: %v", err)
	}
	if err := validateRepositoryMounts(enabled, codeSession); err != nil {
		t.Errorf("default mounts: %v", err)
	}
}
