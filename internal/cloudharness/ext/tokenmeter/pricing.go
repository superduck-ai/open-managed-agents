package tokenmeter

import (
	"context"
	"errors"
	"fmt"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
)

var ErrImagePricingMismatch = errors.New("token meter: route image pricing occurrence count mismatch")

type ImagePrice struct {
	VisualTokens int64
	Text         string
}

type ImageRequestPricing interface {
	PriceImages(images []ImageOccurrence) ([]ImagePrice, error)
}

type ImageRequestPricingFunc func(images []ImageOccurrence) ([]ImagePrice, error)

func (fn ImageRequestPricingFunc) PriceImages(images []ImageOccurrence) ([]ImagePrice, error) {
	return fn(images)
}

type FileRequestTextFunc func(file FileOccurrence) string

type RouteTarget struct {
	Provider   string
	Model      string
	APIBackend string
}

type RoutePricing struct {
	Images   ImageRequestPricing
	FileText FileRequestTextFunc
}

type RoutePricingResolver func(ctx context.Context, target RouteTarget) RoutePricing

type NodeMeasurement struct {
	Tokens          int64
	HeuristicTokens int64
}

type PricedSurface struct {
	SystemTokens  int64
	SurfaceTokens int64
	Nodes         []NodeMeasurement
}

func PriceSurface(prompt harness.AssembledPrompt, history []harness.Message, pricing RoutePricing) (PricedSurface, error) {
	return priceSurfaceWithExtra(prompt, history, nil, pricing)
}

func priceSurfaceWithExtra(prompt harness.AssembledPrompt, history []harness.Message, extra harness.Message, pricing RoutePricing) (PricedSurface, error) {
	systemTokens := EstimateSystemPrompt(prompt.System, prompt.RuntimeReminder)
	totalLen := len(history)
	if extra != nil {
		totalLen++
	}
	analyzed := make([]analyzedNode, totalLen)
	var allImages []ImageOccurrence
	hasFiles := false
	collect := func(i int, msg harness.Message) {
		node := analyzeMessage(msg)
		analyzed[i] = node
		if pricing.Images != nil && len(node.images) > 0 {
			allImages = append(allImages, node.images...)
		}
		if pricing.FileText != nil && len(node.files) > 0 {
			hasFiles = true
		}
	}
	for i, msg := range history {
		collect(i, msg)
	}
	if extra != nil {
		collect(len(history), extra)
	}
	if (pricing.Images == nil || len(allImages) == 0) && !hasFiles {
		nodes := make([]NodeMeasurement, len(analyzed))
		surfaceTokens := systemTokens
		for i, node := range analyzed {
			nodes[i] = NodeMeasurement{
				Tokens:          node.heuristicTokens,
				HeuristicTokens: node.heuristicTokens,
			}
			surfaceTokens += node.heuristicTokens
		}
		return PricedSurface{
			SystemTokens:  systemTokens,
			SurfaceTokens: surfaceTokens,
			Nodes:         nodes,
		}, nil
	}
	var imagePrices []ImagePrice
	if pricing.Images != nil && len(allImages) > 0 {
		var err error
		imagePrices, err = pricing.Images.PriceImages(allImages)
		if err != nil {
			return PricedSurface{}, err
		}
		if len(imagePrices) != len(allImages) {
			return PricedSurface{}, fmt.Errorf(
				"%w: route image pricing answered %d prices for %d occurrences",
				ErrImagePricingMismatch, len(imagePrices), len(allImages),
			)
		}
	}
	cursor := 0
	nodes := make([]NodeMeasurement, len(analyzed))
	surfaceTokens := systemTokens
	for i, node := range analyzed {
		tokens := node.heuristicTokens
		if pricing.FileText != nil && len(node.files) > 0 {
			tokens -= node.fileStructuralTokens
			for _, file := range node.files {
				tokens += EstimateTextBlockTokens(pricing.FileText(file))
			}
		}
		if pricing.Images != nil && len(node.images) > 0 {
			tokens -= node.imageStructuralTokens
			for range node.images {
				price := imagePrices[cursor]
				cursor++
				tokens += price.VisualTokens + EstimateTextBlockTokens(price.Text)
			}
		}
		nodes[i] = NodeMeasurement{
			Tokens:          tokens,
			HeuristicTokens: node.heuristicTokens,
		}
		surfaceTokens += tokens
	}
	return PricedSurface{
		SystemTokens:  systemTokens,
		SurfaceTokens: surfaceTokens,
		Nodes:         nodes,
	}, nil
}
