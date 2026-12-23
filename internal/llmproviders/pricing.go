package llmproviders

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/billing"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/pricing"
)

const NarrowsSlug = "narrows"

type CatalogLoader func(context.Context, string, string) (Catalog, error)

type catalogContextKey struct{}

type scopedCatalog struct {
	organizationUUID string
	catalog          Catalog
}

func WithCatalog(ctx context.Context, organizationUUID string, catalog Catalog) context.Context {
	if organizationUUID == "" || len(catalog.providers) == 0 {
		return ctx
	}
	return context.WithValue(ctx, catalogContextKey{}, scopedCatalog{
		organizationUUID: organizationUUID,
		catalog:          catalog,
	})
}

func catalogFromContext(ctx context.Context, organizationUUID string) (Catalog, bool) {
	if ctx == nil || organizationUUID == "" {
		return Catalog{}, false
	}
	scoped, ok := ctx.Value(catalogContextKey{}).(scopedCatalog)
	if !ok || scoped.organizationUUID != organizationUUID {
		return Catalog{}, false
	}
	return scoped.catalog, true
}

func BillingCalculator(load CatalogLoader, prices *pricing.Store) *billing.Calculator {
	return billing.NewScopedCalculator(func(ctx context.Context, org, workspace string, requested []string) (map[string]billing.ModelPrice, error) {
		catalog, ok := catalogFromContext(ctx, org)
		if !ok {
			var err error
			catalog, err = load(ctx, org, workspace)
			if err != nil && !errors.Is(err, ErrNotConfigured) {
				return nil, err
			}
		}
		return providerPrices(catalog, prices, requested), nil
	})
}

func providerPrices(catalog Catalog, prices *pricing.Store, requested []string) map[string]billing.ModelPrice {
	models := make(map[string]billing.ModelPrice)
	now := time.Now().UTC()
	providers := catalog.providers

	for _, provider := range providers {
		source := priceSource(provider)
		for _, model := range provider.Models.IDs() {
			qualified := QualifiedModelID(provider.Slug, model)
			if len(requested) > 0 && !slices.Contains(requested, qualified) && !slices.Contains(requested, model) {
				continue
			}
			price := prices.Lookup(source, model)
			if price == nil {
				continue
			}
			price.ProviderUUID = provider.UUID
			price.PricedAt = now
			models[qualified] = *price
		}
	}
	for _, provider := range providers {
		for _, model := range provider.Models.IDs() {
			selected, err := catalog.Lookup(model)
			if err != nil {
				continue
			}
			if price, ok := models[selected.QualifiedModelID()]; ok {
				if _, exact := models[model]; !exact {
					models[model] = price
				}
			}
		}
	}
	return models
}

func priceSource(provider db.LLMProvider) string {
	if provider.Slug == NarrowsSlug || provider.Slug == DefaultSlug {
		return "narrows"
	}
	if provider.Slug == OrganizationSlug {
		endpoint, err := url.Parse(provider.BaseURL)
		if err == nil && strings.EqualFold(endpoint.Hostname(), "narrows-gateway.test.seewo.com") {
			return "narrows"
		}
	}
	return "openrouter"
}
