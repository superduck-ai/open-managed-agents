package vaults

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/logging"
	"github.com/superduck-ai/open-managed-agents/internal/networkpolicy"
	"github.com/superduck-ai/open-managed-agents/internal/secrets"
)

// egressSubstitution is one Opaque Placeholder → secret replacement scoped to
// Injection Location. Host matching is resolved before this value is built.
type egressSubstitution struct {
	placeholder string
	secretValue string
	header      bool
	body        bool
}

// applyEgressSubstitutions rewrites an already snapshotted request. Matching
// and replacement use the same bounded body bytes. Header and body each get
// one pass from the original text so a secret that equals another credential's
// placeholder is not substituted again.
func applyEgressSubstitutions(req *http.Request, body []byte, substitutions []egressSubstitution) {
	if len(substitutions) == 0 {
		return
	}
	if headerReplacer := substitutionReplacer(substitutions, true); headerReplacer != nil {
		for key, values := range req.Header {
			for i, value := range values {
				req.Header[key][i] = headerReplacer.Replace(value)
			}
		}
	}
	if bodyReplacer := substitutionReplacer(substitutions, false); bodyReplacer != nil && len(body) > 0 {
		body = []byte(bodyReplacer.Replace(string(body)))
	}
	if len(body) > 0 {
		restoreRequestBody(req, body)
	}
}

func substitutionReplacer(substitutions []egressSubstitution, header bool) *strings.Replacer {
	pairs := make([]string, 0, len(substitutions)*2)
	for _, rule := range substitutions {
		enabled := rule.body
		if header {
			enabled = rule.header
		}
		if !enabled {
			continue
		}
		pairs = append(pairs, rule.placeholder, rule.secretValue)
	}
	if len(pairs) == 0 {
		return nil
	}
	return strings.NewReplacer(pairs...)
}

// requestNeedsPlaceholder reports whether placeholder appears in locations the
// credential enables. Used so Open is only attempted when substitution would apply.
func requestNeedsPlaceholder(req *http.Request, body []byte, placeholder string, location credentialInjectionLocation) bool {
	if location.Header {
		for _, values := range req.Header {
			for _, value := range values {
				if strings.Contains(value, placeholder) {
					return true
				}
			}
		}
	}
	return location.Body && strings.Contains(string(body), placeholder)
}

// envSecretOpener opens environment_variable secrets with per-request dedupe.
// Shared by Egress Secret Substitution and Git Smart HTTP Authorization.
type envSecretOpener interface {
	openBoundSecret(ctx context.Context, opened map[string]string, item environmentCredential) (string, error)
}

// EgressSubstitutor performs Egress Secret Substitution for environment_variable
// credentials. Git Smart HTTP Authorization is owned by MITMEgress, not this type.
type EgressSubstitutor struct {
	store       credentialStore
	secretSvc   *secrets.Service
	logger      *slog.Logger
	oauthTokens *envOAuthTokenResolver
}

func newEgressSubstitutor(store credentialStore, secretSvc *secrets.Service, logger *slog.Logger) *EgressSubstitutor {
	return &EgressSubstitutor{
		store:     store,
		secretSvc: secretSvc,
		logger:    logging.LoggerOrDefault(logger),
	}
}

func (s *EgressSubstitutor) setEnvOAuthTokens(tokens *envOAuthTokenResolver) {
	if s == nil {
		return
	}
	s.oauthTokens = tokens
}

// SubstituteEnvSecrets loads session credentials then rewrites Opaque Placeholders.
// Prefer MITMEgress.Prepare in production; this seam remains for env-only tests.
func (s *EgressSubstitutor) SubstituteEnvSecrets(
	ctx context.Context,
	codeSessionExternalID string,
	organizationUUID string,
	workspaceUUID string,
	req *http.Request,
	targetHost string,
	targetPort string,
) error {
	host, port := normalizeEgressHostPort(targetHost, targetPort)
	credentials, err := s.loadCredentials(ctx, codeSessionExternalID, organizationUUID, workspaceUUID)
	if err != nil {
		return err
	}
	if len(credentials) == 0 {
		return nil
	}
	return s.applyEnvSubstitutions(ctx, req, host, port, credentials, make(map[string]string))
}

func (s *EgressSubstitutor) loadCredentials(
	ctx context.Context,
	codeSessionExternalID string,
	organizationUUID string,
	workspaceUUID string,
) ([]db.VaultCredential, error) {
	if s == nil || s.store == nil {
		return nil, substitutionRejected(errCredentialStoreUnavailable)
	}
	scope, err := s.store.GetCodeSessionCredentialScope(ctx, codeSessionExternalID, organizationUUID, workspaceUUID)
	if err != nil {
		return nil, substitutionRejected(err)
	}
	if len(scope.VaultIDs) == 0 {
		return nil, nil
	}
	credentials, err := s.store.ListActiveVaultCredentialsForVaultIDs(ctx, workspaceUUID, scope.VaultIDs)
	if err != nil {
		return nil, substitutionRejected(err)
	}
	return SelectCredentialBindings(scope, credentials), nil
}

func (s *EgressSubstitutor) applyEnvSubstitutions(
	ctx context.Context,
	req *http.Request,
	host string,
	port string,
	credentials []db.VaultCredential,
	opened map[string]string,
) error {
	body, substitutions, err := s.planEnvSubstitutions(ctx, req, host, port, credentials, opened)
	if err != nil {
		return err
	}
	envNames, err := environmentSecretNames(credentials)
	if err != nil {
		return substitutionRejected(err)
	}
	oauthSubstitutions, err := s.planEnvOAuthSubstitutions(ctx, req, host, port, credentials, envNames)
	if err != nil {
		return err
	}
	substitutions = append(substitutions, oauthSubstitutions...)
	applyEgressSubstitutions(req, body, substitutions)
	return nil
}

func environmentSecretNames(credentials []db.VaultCredential) (map[string]struct{}, error) {
	_, bound, err := uniqueEnvironmentCredentials(credentials)
	if err != nil {
		return nil, err
	}
	names := make(map[string]struct{}, len(bound))
	for _, item := range bound {
		names[item.value.SecretName] = struct{}{}
	}
	return names, nil
}

func (s *EgressSubstitutor) planEnvOAuthSubstitutions(
	ctx context.Context,
	req *http.Request,
	host string,
	port string,
	credentials []db.VaultCredential,
	envNames map[string]struct{},
) ([]egressSubstitution, error) {
	_, bound, err := uniqueEnvOAuthCredentials(credentials)
	if err != nil {
		return nil, substitutionRejected(err)
	}
	out := make([]egressSubstitution, 0)
	for _, item := range bound {
		if _, conflict := envNames[item.value.SecretName]; conflict {
			continue
		}
		covers, err := credentialNetworkingCoversHost(item.value.Networking, host, port)
		if err != nil {
			return nil, substitutionRejected(err)
		}
		if !covers {
			continue
		}
		if !requestNeedsPlaceholder(req, nil, item.value.Placeholder, item.value.InjectionLocation) {
			continue
		}
		if s.oauthTokens == nil {
			return nil, substitutionRejected(errEnvOAuthRefreshUnavailable)
		}
		token, err := s.oauthTokens.resolve(ctx, &item.row)
		if err != nil {
			s.logger.WarnContext(ctx, "resolve env oauth credential failed",
				"credential_id", item.row.ExternalID,
				"error", err,
			)
			if errors.Is(err, ErrEnvOAuthReauthorizationRequired) {
				return nil, &EnvOAuthAuthorizationRequiredError{
					ProviderKey:       item.value.Provider,
					SecretName:        item.value.SecretName,
					VaultID:           item.row.VaultExternalID,
					CredentialID:      item.row.ExternalID,
					CredentialVersion: item.row.SecretVersion,
					Reason:            "reauthorization_required",
					Cause:             err,
				}
			}
			return nil, substitutionRejected(err)
		}
		latest, err := decodeEnvOAuthCredentialAuth(item.row.Auth)
		if err != nil {
			return nil, substitutionRejected(err)
		}
		covers, err = credentialNetworkingCoversHost(latest.Networking, host, port)
		if err != nil {
			return nil, substitutionRejected(err)
		}
		if !covers {
			continue
		}
		out = append(out, egressSubstitution{
			placeholder: latest.Placeholder,
			secretValue: token,
			header:      latest.InjectionLocation.Header,
			body:        latest.InjectionLocation.Body,
		})
	}
	return out, nil
}

func (s *EgressSubstitutor) planEnvSubstitutions(
	ctx context.Context,
	req *http.Request,
	host string,
	port string,
	credentials []db.VaultCredential,
	opened map[string]string,
) ([]byte, []egressSubstitution, error) {
	_, bound, err := uniqueEnvironmentCredentials(credentials)
	if err != nil {
		return nil, nil, substitutionRejected(err)
	}
	out := make([]egressSubstitution, 0)
	var body []byte
	bodyLoaded := false
	for _, item := range bound {
		covers, err := credentialNetworkingCoversHost(item.value.Networking, host, port)
		if err != nil {
			return nil, nil, substitutionRejected(err)
		}
		if !covers {
			continue
		}
		if item.value.InjectionLocation.Body && !bodyLoaded {
			body, err = snapshotRequestBody(req)
			if err != nil {
				return nil, nil, substitutionRejected(fmt.Errorf("environment variable body substitution: %w", err))
			}
			bodyLoaded = true
		}
		if !requestNeedsPlaceholder(req, body, item.value.Placeholder, item.value.InjectionLocation) {
			continue
		}
		secret, err := s.openBoundSecret(ctx, opened, item)
		if err != nil {
			return nil, nil, err
		}
		out = append(out, egressSubstitution{
			placeholder: item.value.Placeholder,
			secretValue: secret,
			header:      item.value.InjectionLocation.Header,
			body:        item.value.InjectionLocation.Body,
		})
	}
	return body, out, nil
}

func (s *EgressSubstitutor) openBoundSecret(ctx context.Context, opened map[string]string, item environmentCredential) (string, error) {
	if secret, ok := opened[item.row.ExternalID]; ok {
		return secret, nil
	}
	secret, err := s.openEnvironmentSecret(ctx, &item.row)
	if err != nil {
		s.logger.WarnContext(ctx, "open environment variable credential failed",
			"credential_id", item.row.ExternalID,
			"auth_type", item.row.AuthType,
			"error", err,
		)
		return "", substitutionRejected(err)
	}
	opened[item.row.ExternalID] = secret
	return secret, nil
}

// credentialNetworkingCoversHost reports whether Credential Networking allows
// Egress Secret Substitution or Git Smart HTTP Authorization for host:port.
func credentialNetworkingCoversHost(networking credentialAuthNetworking, host, port string) (bool, error) {
	if networking.Type == "unrestricted" {
		return true, nil
	}
	if networking.Type != "limited" || networking.AllowedHosts == nil {
		return false, nil
	}
	return networkpolicy.AllowsHost(*networking.AllowedHosts, host, port)
}

func (s *EgressSubstitutor) openEnvironmentSecret(ctx context.Context, credential *db.VaultCredential) (string, error) {
	plaintext, err := openCredentialSecret(ctx, s.secretSvc, *credential)
	if err != nil {
		return "", err
	}
	defer clear(plaintext)

	secret, err := decodeEnvironmentVariableCredentialSecret(plaintext)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(secret.SecretValue) == "" {
		return "", errors.New("environment_variable secret_value is empty")
	}
	return secret.SecretValue, nil
}

func normalizeEgressHostPort(host, port string) (string, string) {
	host = strings.TrimSpace(host)
	port = strings.TrimSpace(port)
	if port == "" {
		port = "443"
	}
	return host, port
}
