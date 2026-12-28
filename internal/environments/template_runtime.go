package environments

import (
	"context"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/runtime/e2bruntime"
)

func (r *Runner) resolveEnvironmentSandbox(env db.Environment, work *db.EnvironmentWork) (e2bruntime.Resolution, templateChoice, error) {
	variables, err := environmentVariablesFromConfig(env.Config)
	if err != nil {
		return e2bruntime.Resolution{}, templateChoice{}, err
	}
	choice := chooseEnvironmentTemplate(env)
	env.ResolvedTemplate = choice.template
	resolution, err := r.provider.Resolve(env, work)
	if err != nil {
		return e2bruntime.Resolution{}, templateChoice{}, err
	}
	resolution.Envs = sandboxEnvironmentVariables(variables, resolution.Envs)
	return resolution, choice, nil
}

func (r *Runner) reportTemplateSource(ctx context.Context, run *runnerRun, env db.Environment, work *db.EnvironmentWork, template string, choice templateChoice) {
	run.markTemplateSource(choice)
	if choice.source != templateSourceDefault {
		return
	}
	spec, err := decodeEnvironmentBuildSpec(env.Config)
	if err != nil || !spec.requiresTemplate() {
		return
	}
	r.logger.WarnContext(ctx, "environment template spec not applied",
		"environment_id", env.ExternalID, "workspace_id", env.WorkspaceUUID,
		"work_id", work.ExternalID, "session_id", work.SessionExternalID,
		"template", template, "template_source", string(choice.source), "template_fallback", string(choice.fallback))
}

func sandboxManagerVariables(env db.Environment, placeholders map[string]string) (map[string]string, error) {
	if len(env.Config) == 0 {
		return placeholders, nil
	}
	variables, err := environmentVariablesFromConfig(env.Config)
	if err != nil {
		return nil, err
	}
	result := make(map[string]string, len(placeholders)+2)
	for _, key := range []string{"OMA_BASH_INLINE_BYTES", "OMA_BASH_PREVIEW_BYTES"} {
		if value, ok := variables[key]; ok {
			result[key] = value
		}
	}
	for key, value := range placeholders {
		result[key] = value
	}
	return result, nil
}
