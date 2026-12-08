package cloudharness

import "context"

const AutoCompactionExtensionName = "auto-compaction"

type AutoCompactionExtension struct {
	priority int
}

func NewAutoCompactionExtension() AutoCompactionExtension {
	return AutoCompactionExtension{priority: 100}
}

func (AutoCompactionExtension) Name() string {
	return AutoCompactionExtensionName
}

func (e AutoCompactionExtension) Register(b *ExtensionBuilder) error {
	b.UsePostModel(AutoCompactionExtensionName, e.priority, func(ctx context.Context, req PostModelRequest, next PostModelNext) (PostModelDecision, error) {
		decision, err := next(ctx, req)
		if err != nil {
			return decision, err
		}
		if decision.RequestCompaction {
			return decision, nil
		}
		usedTokens := StepContextTokens(req.Usage, req.EstimatedInput, req.EstimatedOutput)
		if ShouldAutoCompact(req.ContextWindow, usedTokens) {
			decision.RequestCompaction = true
			decision.PreCompactionTokens = usedTokens
		}
		return decision, nil
	})
	return nil
}
