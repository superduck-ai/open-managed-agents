import { z } from 'zod';
import { platformQuickstartTools } from '../platformQuickstartRequest';
import { builderToolInputs } from './tools';

const configurationDescription =
  'Propose the complete agent configuration for user confirmation before saving. Include user-supplied source material needed by future sessions in system as reference data, preserving facts and unknowns. Keep explicit user restrictions on runtime behavior in their own wording in a User constraints section of system; do not replace them with weaker optional or unconfirmed exceptions. Declare software the user requests for runtime setup in environment_packages by package manager, including on the initial proposal; do not claim it is installed in system. Preserve declared dependencies on partial updates. File deliverables must use the platform outputs mount and a downloadable link, never a working-directory-only path. When narrowing output scope, replace the complete output contract and remove obsolete sections while preserving unrelated fields. Preserve explicit JSON field types, missing-value handling and JSON-only format; clarify an unspecified type if choosing a representation changes correctness. This call opens a confirmation card; it does not mean the agent is saved. Only a successful save result confirms persistence.';

export function builderTools(models: string[]) {
  return Object.entries(builderToolInputs).map(([name, schema]) => {
    const official = platformQuickstartTools.find((tool) => tool.name === name);
    const inputSchema = z.toJSONSchema(schema, { unrepresentable: 'any' });
    if (name === 'build_agent_config' && inputSchema.properties)
      inputSchema.properties.model = { type: 'string', enum: models };
    return {
      name,
      description:
        (name === 'build_agent_config'
          ? configurationDescription
          : ({
              list_agents: 'List actual active workspace agents to find reusable knowledge and configurations.',
              read_agent:
                'Read an existing workspace agent as reference for a new confirmed proposal. This does not select or modify that agent.',
              list_capabilities:
                'Inspect configured workspace MCP discovery status and actual tool names. Unknown or error entries are not usable; authorization and runtime success are separate.',
            }[name] ?? official?.description)) ??
        (name === 'pick_environment'
          ? 'Choose an existing environment or request a new one.'
          : 'Choose vaults by credential coverage, or request a new vault.'),
      input_schema: inputSchema,
    };
  });
}
