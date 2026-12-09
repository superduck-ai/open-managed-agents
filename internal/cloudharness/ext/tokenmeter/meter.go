package tokenmeter

import (
	"container/list"
	"context"
	"sync"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
)

const (
	ExtensionName            = "token-meter"
	DefaultMaxAnchors        = 4096
	defaultPostModelPriority = 10
)

type BaselineKind string

const (
	BaselineNone      BaselineKind = "none"
	BaselineEstimated BaselineKind = "estimated"
	BaselineUsage     BaselineKind = "usage"
)

type Baseline struct {
	Kind   BaselineKind
	Tokens int64
	Usage  *harness.Usage
}

type Anchor struct {
	EnvelopeDigest      string
	Usage               *harness.Usage
	AnchorSurfaceTokens int64
	AnchorToolsTokens   int64
}

type Measurement struct {
	Baseline           Baseline
	SurfaceDeltaTokens int64
	TotalTokens        int64
	SurfaceTokens      int64
	SystemTokens       int64
	ToolsTokens        int64
	Nodes              []NodeMeasurement
}

type MeasureRequest struct {
	ThreadID       harness.ThreadID
	Envelope       RequestEnvelope
	Prompt         harness.AssembledPrompt
	History        []harness.Message
	AnchorOverride *Anchor
}

type RecordAnchorInput struct {
	Envelope            RequestEnvelope
	Prompt              harness.AssembledPrompt
	PreAssistantHistory []harness.Message
	Assistant           harness.AssistantMessage
	ProviderAssistant   *harness.AssistantMessage
	Usage               *harness.Usage
}

type Options struct {
	Name              string
	PostModelPriority int
	MaxAnchors        int
	ResolvePricing    RoutePricingResolver
	OnAnchor          func(ctx context.Context, threadID harness.ThreadID, anchor Anchor)
}

type anchorEntry struct {
	threadID harness.ThreadID
	anchor   Anchor
}

type Meter struct {
	name              string
	postModelPriority int
	maxAnchors        int
	resolvePricing    RoutePricingResolver
	onAnchor          func(ctx context.Context, threadID harness.ThreadID, anchor Anchor)

	mu         sync.Mutex
	anchors    map[harness.ThreadID]*list.Element
	anchorList *list.List
}

func New(opts Options) *Meter {
	name := opts.Name
	if name == "" {
		name = ExtensionName
	}
	priority := opts.PostModelPriority
	if priority == 0 {
		priority = defaultPostModelPriority
	}
	maxAnchors := opts.MaxAnchors
	if maxAnchors <= 0 {
		maxAnchors = DefaultMaxAnchors
	}
	return &Meter{
		name:              name,
		postModelPriority: priority,
		maxAnchors:        maxAnchors,
		resolvePricing:    opts.ResolvePricing,
		onAnchor:          opts.OnAnchor,
		anchors:           make(map[harness.ThreadID]*list.Element),
		anchorList:        list.New(),
	}
}

func (m *Meter) Name() string {
	return m.name
}

func (m *Meter) Register(b *harness.ExtensionBuilder) error {
	b.UsePostModel(m.name, m.postModelPriority, m.postModelMiddleware)
	return nil
}

func (m *Meter) EstimateMessage(msg harness.Message) int64 {
	return EstimateMessage(msg)
}

func (m *Meter) HydrateAnchor(threadID harness.ThreadID, anchor *Anchor) {
	if m == nil || threadID == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if anchor == nil || anchor.EnvelopeDigest == "" {
		m.deleteAnchorLocked(threadID)
		return
	}
	m.putAnchorLocked(threadID, cloneAnchor(*anchor))
}

func (m *Meter) ResetThread(threadID harness.ThreadID) {
	if m == nil || threadID == "" {
		return
	}
	m.mu.Lock()
	m.deleteAnchorLocked(threadID)
	m.mu.Unlock()
}

func (m *Meter) Anchor(threadID harness.ThreadID) (Anchor, bool) {
	if m == nil || threadID == "" {
		return Anchor{}, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	anchor, ok := m.getAnchorLocked(threadID)
	if !ok {
		return Anchor{}, false
	}
	return cloneAnchor(anchor), true
}

func (m *Meter) Measure(ctx context.Context, req MeasureRequest) (Measurement, error) {
	pricing := m.routePricing(ctx, req.Envelope)
	surface, err := PriceSurface(req.Prompt, req.History, pricing)
	if err != nil {
		return Measurement{}, err
	}
	envInfo := analyzeEnvelope(req.Envelope)
	anchor := m.resolveAnchor(req)

	var baseline Baseline
	var surfaceDelta int64
	switch {
	case anchor != nil && anchor.EnvelopeDigest == envInfo.digest:
		estimatedAnchor := anchor.AnchorToolsTokens + anchor.AnchorSurfaceTokens
		if anchor.Usage != nil && !harness.UsageIsZero(*anchor.Usage) && UsageTokens(*anchor.Usage) >= estimatedAnchor {
			baseline = Baseline{
				Kind:   BaselineUsage,
				Tokens: UsageTokens(*anchor.Usage),
				Usage:  cloneUsage(anchor.Usage),
			}
		} else {
			baseline = Baseline{
				Kind:   BaselineEstimated,
				Tokens: estimatedAnchor,
			}
		}
		surfaceDelta = surface.SurfaceTokens - anchor.AnchorSurfaceTokens
	case req.Envelope.IsEmpty() && surface.SurfaceTokens == 0:
		baseline = Baseline{Kind: BaselineNone, Tokens: 0}
		surfaceDelta = 0
	default:
		baseline = Baseline{
			Kind:   BaselineEstimated,
			Tokens: envInfo.toolsTokens + surface.SurfaceTokens,
		}
		surfaceDelta = 0
	}

	total := max(int64(0), baseline.Tokens+surfaceDelta)
	return Measurement{
		Baseline:           baseline,
		SurfaceDeltaTokens: surfaceDelta,
		TotalTokens:        total,
		SurfaceTokens:      surface.SurfaceTokens,
		SystemTokens:       surface.SystemTokens,
		ToolsTokens:        envInfo.toolsTokens,
		Nodes:              surface.Nodes,
	}, nil
}

func (m *Meter) RecordAnchor(ctx context.Context, threadID harness.ThreadID, input RecordAnchorInput) (Anchor, error) {
	pricing := m.routePricing(ctx, input.Envelope)
	assistantForAnchor := input.Assistant
	if input.Usage != nil && !harness.UsageIsZero(*input.Usage) && input.ProviderAssistant != nil {
		assistantForAnchor = *input.ProviderAssistant
	}
	surface, err := priceSurfaceWithExtra(input.Prompt, input.PreAssistantHistory, assistantForAnchor, pricing)
	if err != nil {
		return Anchor{}, err
	}
	envInfo := analyzeEnvelope(input.Envelope)
	var usage *harness.Usage
	if input.Usage != nil && !harness.UsageIsZero(*input.Usage) {
		usage = cloneUsage(input.Usage)
	}
	anchor := Anchor{
		EnvelopeDigest:      envInfo.digest,
		Usage:               usage,
		AnchorSurfaceTokens: surface.SurfaceTokens,
		AnchorToolsTokens:   envInfo.toolsTokens,
	}
	if m != nil && threadID != "" {
		m.mu.Lock()
		m.putAnchorLocked(threadID, cloneAnchor(anchor))
		m.mu.Unlock()
		if m.onAnchor != nil {
			m.onAnchor(ctx, threadID, cloneAnchor(anchor))
		}
	}
	return anchor, nil
}

func (m *Meter) postModelMiddleware(ctx context.Context, req harness.PostModelRequest, next harness.PostModelNext) (harness.PostModelDecision, error) {
	if req.ThreadID != "" {
		env := RequestEnvelope{
			Provider:        req.Provider,
			Model:           req.ModelID,
			APIBackend:      req.APIBackend,
			Effort:          req.Effort,
			MaxOutputTokens: req.ReservedCompletionTokens,
			Tools:           req.Tools,
		}
		if _, err := m.RecordAnchor(ctx, req.ThreadID, RecordAnchorInput{
			Envelope:            env,
			Prompt:              req.Prompt,
			PreAssistantHistory: req.History,
			Assistant:           req.Assistant,
			Usage:               req.Usage,
		}); err != nil {
			m.ResetThread(req.ThreadID)
			return harness.PostModelDecision{}, err
		}
	}
	return next(ctx, req)
}

func (m *Meter) routePricing(ctx context.Context, env RequestEnvelope) RoutePricing {
	if m == nil || m.resolvePricing == nil {
		return RoutePricing{}
	}
	return m.resolvePricing(ctx, RouteTarget{
		Provider:   env.Provider,
		Model:      env.Model,
		APIBackend: env.APIBackend,
	})
}

func (m *Meter) resolveAnchor(req MeasureRequest) *Anchor {
	if req.AnchorOverride != nil {
		cloned := cloneAnchor(*req.AnchorOverride)
		return &cloned
	}
	if m == nil || req.ThreadID == "" {
		return nil
	}
	m.mu.Lock()
	anchor, ok := m.getAnchorLocked(req.ThreadID)
	m.mu.Unlock()
	if !ok {
		return nil
	}
	cloned := cloneAnchor(anchor)
	return &cloned
}

func (m *Meter) putAnchorLocked(threadID harness.ThreadID, anchor Anchor) {
	if elem, ok := m.anchors[threadID]; ok {
		elem.Value.(*anchorEntry).anchor = anchor
		m.anchorList.MoveToFront(elem)
		return
	}
	elem := m.anchorList.PushFront(&anchorEntry{
		threadID: threadID,
		anchor:   anchor,
	})
	m.anchors[threadID] = elem
	for m.anchorList.Len() > m.maxAnchors {
		oldest := m.anchorList.Back()
		if oldest == nil {
			break
		}
		m.anchorList.Remove(oldest)
		delete(m.anchors, oldest.Value.(*anchorEntry).threadID)
	}
}

func (m *Meter) getAnchorLocked(threadID harness.ThreadID) (Anchor, bool) {
	elem, ok := m.anchors[threadID]
	if !ok {
		return Anchor{}, false
	}
	m.anchorList.MoveToFront(elem)
	return elem.Value.(*anchorEntry).anchor, true
}

func (m *Meter) deleteAnchorLocked(threadID harness.ThreadID) {
	elem, ok := m.anchors[threadID]
	if !ok {
		return
	}
	m.anchorList.Remove(elem)
	delete(m.anchors, threadID)
}

func cloneAnchor(anchor Anchor) Anchor {
	return Anchor{
		EnvelopeDigest:      anchor.EnvelopeDigest,
		Usage:               cloneUsage(anchor.Usage),
		AnchorSurfaceTokens: anchor.AnchorSurfaceTokens,
		AnchorToolsTokens:   anchor.AnchorToolsTokens,
	}
}

func cloneUsage(usage *harness.Usage) *harness.Usage {
	if usage == nil {
		return nil
	}
	copied := *usage
	return &copied
}
