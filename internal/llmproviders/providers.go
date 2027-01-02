package llmproviders

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/networkpolicy"
	"github.com/superduck-ai/open-managed-agents/internal/secrets"
)

var (
	ErrNotConfigured      = errors.New("organization has no LLM provider configured")
	ErrModelNotConfigured = errors.New("model is not configured for this organization")
	ErrAmbiguousModel     = errors.New("model is configured by more than one provider")
	ErrInvalidBaseURL     = config.ErrInvalidLLMBaseURL
	ErrUnsafeBaseURL      = config.ErrUnsafeLLMBaseURL
)

const secretScope = "llm_provider"

type Upstream struct {
	APIBackend       string
	BaseURL          string
	APIKey           string
	ModelID          string
	QualifiedModelID string
}

type AmbiguousModelError struct {
	ModelID    string
	Candidates []string
}

func (e *AmbiguousModelError) Error() string {
	return fmt.Sprintf(
		"model %q is configured by more than one provider; use one of: %s",
		e.ModelID,
		strings.Join(e.Candidates, ", "),
	)
}

func (e *AmbiguousModelError) Is(target error) bool {
	return target == ErrAmbiguousModel
}

type Catalog struct {
	providers []db.LLMProvider
}

type CatalogModel struct {
	Provider        db.LLMProvider
	UpstreamModelID string
}

func (m CatalogModel) QualifiedModelID() string {
	return QualifiedModelID(m.Provider.Slug, m.UpstreamModelID)
}

func NewCatalog(providers []db.LLMProvider) Catalog {
	return Catalog{providers: providers}
}

func LoadCatalog(ctx context.Context, database *db.DB, organizationUUID string) (Catalog, error) {
	if database == nil {
		return Catalog{}, ErrNotConfigured
	}
	providers, err := database.ListLLMProviders(ctx, organizationUUID)
	if err != nil {
		return Catalog{}, err
	}
	catalog := Catalog{providers: providers}
	if len(providers) == 0 {
		return Catalog{}, ErrNotConfigured
	}
	return catalog, nil
}

func (c Catalog) ModelIDs() []string {
	models := make([]string, 0)
	for _, provider := range c.providers {
		for _, modelID := range provider.Models.IDs() {
			models = append(models, QualifiedModelID(provider.Slug, modelID))
		}
	}
	return models
}

func (c Catalog) Lookup(modelID string) (CatalogModel, error) {
	if slug, upstreamModelID, ok := ParseModelRef(modelID); ok {
		for _, provider := range c.providers {
			if provider.Slug == slug && slices.Contains(provider.Models.IDs(), upstreamModelID) {
				return CatalogModel{Provider: provider, UpstreamModelID: upstreamModelID}, nil
			}
		}
	}
	matches := []CatalogModel{}
	for _, provider := range c.providers {
		if slices.Contains(provider.Models.IDs(), modelID) {
			matches = append(matches, CatalogModel{Provider: provider, UpstreamModelID: modelID})
		}
	}
	if len(matches) == 1 {
		return matches[0], nil
	}
	if len(matches) > 1 {
		candidates := make([]string, 0, len(matches))
		for _, match := range matches {
			candidates = append(candidates, match.QualifiedModelID())
		}
		return CatalogModel{}, &AmbiguousModelError{ModelID: modelID, Candidates: candidates}
	}
	return CatalogModel{}, ErrModelNotConfigured
}

func Resolve(
	ctx context.Context,
	database *db.DB,
	secretService *secrets.Service,
	organizationUUID, modelID string,
) (Upstream, error) {
	if secretService == nil {
		return Upstream{}, ErrNotConfigured
	}
	catalog, err := LoadCatalog(ctx, database, organizationUUID)
	if err != nil {
		return Upstream{}, err
	}
	selected, err := catalog.Lookup(modelID)
	if err != nil {
		return Upstream{}, err
	}
	provider := selected.Provider
	if provider.SecretEnvelope == nil {
		return Upstream{}, fmt.Errorf("open LLM provider API key: %w", db.ErrIncompleteLLMProviderSecret)
	}
	plaintext, err := secretService.Open(ctx, SecretBinding(provider), *provider.SecretEnvelope)
	if err != nil {
		return Upstream{}, fmt.Errorf("open LLM provider API key: %w", err)
	}
	defer clear(plaintext)
	return Upstream{
		APIBackend:       provider.APIBackend,
		BaseURL:          provider.BaseURL,
		APIKey:           string(plaintext),
		ModelID:          selected.UpstreamModelID,
		QualifiedModelID: selected.QualifiedModelID(),
	}, nil
}

func ListModelIDs(ctx context.Context, database *db.DB, organizationUUID string) ([]string, error) {
	catalog, err := LoadCatalog(ctx, database, organizationUUID)
	if err != nil {
		return nil, err
	}
	return catalog.ModelIDs(), nil
}

func LookupConfiguredModel(ctx context.Context, database *db.DB, organizationUUID, modelID string) (CatalogModel, error) {
	catalog, err := LoadCatalog(ctx, database, organizationUUID)
	if err != nil {
		return CatalogModel{}, err
	}
	return catalog.Lookup(modelID)
}

func SecretBinding(provider db.LLMProvider) secrets.Binding {
	workspaceUUID := provider.SecretWorkspaceUUID
	if workspaceUUID == "" {
		workspaceUUID = db.OrganizationLLMProviderSecretWorkspace
	}
	return secrets.Binding{
		OrganizationUUID:     provider.OrganizationUUID,
		WorkspaceUUID:        workspaceUUID,
		VaultExternalID:      secretScope,
		CredentialExternalID: provider.ExternalID,
	}
}

func ValidateBaseURL(rawURL string) (string, error) {
	parsed, err := config.ParseLLMProviderURL(rawURL)
	if err != nil {
		return "", err
	}
	return parsed.String(), nil
}

func Endpoint(baseURL, path, rawQuery string) (string, error) {
	parsed, err := config.ParseLLMProviderBaseURL(baseURL)
	if err != nil {
		return "", err
	}
	parsed.Path += "/" + strings.TrimLeft(path, "/")
	parsed.RawQuery = rawQuery
	return parsed.String(), nil
}

func NewHTTPClient(timeout time.Duration) *http.Client {
	return NewHTTPClientWithConfig(timeout, config.LLMProvidersConfig{})
}

func NewHTTPClientWithConfig(timeout time.Duration, cfg config.LLMProvidersConfig) *http.Client {
	dialer := networkpolicy.NewPublicDialer(cfg.AllowInsecure)
	if !cfg.AllowInsecure && len(cfg.AllowedPrivateHosts) > 0 {
		if policy, err := networkpolicy.NewPrivateNetworkPolicy(cfg.AllowedPrivateHosts); err == nil {
			dialer.PrivatePolicy = policy
		}
	}
	dialTimeout := 30 * time.Second
	if timeout > 0 && timeout < dialTimeout {
		dialTimeout = timeout
	}
	transport := networkpolicy.NewPublicTransport(context.Background(), dialer.DialContext, dialTimeout, 32)
	transport.MaxIdleConns = 100
	transport.MaxConnsPerHost = 0
	return &http.Client{
		Transport: transport,
		Timeout:   timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}
