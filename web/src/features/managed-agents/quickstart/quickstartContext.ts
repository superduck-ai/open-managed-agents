import { type Locale } from '../../../shared/i18n';

export type QuickstartStep = 'agent' | 'environment' | 'session' | 'deploy' | 'integrate';
export type QuickstartMessage = { role: 'user' | 'assistant'; content: string | Array<Record<string, unknown>> };
export type QuickstartRequestInput = {
  step: QuickstartStep;
  deploymentSchedulePlanned: boolean;
  agentConfig: Record<string, unknown>;
  modelID: string;
  agentDescription?: string | null;
  messages?: QuickstartMessage[];
  locale?: Locale;
};

export const buildInitialQuickstartMessage = (input: QuickstartRequestInput): QuickstartMessage => ({
  role: 'user',
  content: buildQuickstartTurnContextText(input),
});

export function buildQuickstartTurnContextText(input: QuickstartRequestInput): string {
  const desc = input.agentDescription?.trim();
  const zh = (input.locale ?? 'en') === 'zh-CN';
  const intro = zh
    ? desc
      ? ['我正在构建一个 agent。这是我的描述：', `"${desc}"`]
      : ['我正在构建一个新的 agent。']
    : desc
      ? ["I'm building an agent. Here's my description:", `"${desc}"`]
      : ["I'm building a new agent."];
  return [
    `[Current quickstart step: "${input.step}". Follow this step's instructions from the system prompt.]`,
    '',
    `[Deployment schedule planned: ${input.deploymentSchedulePlanned ? 'yes' : 'no'}.]`,
    '',
    ...intro,
    '',
    zh ? '这是当前的配置：' : "Here's the current config:",
    JSON.stringify(input.agentConfig, null, 2),
    '',
    zh
      ? '请从当前 quickstart 步骤开始（见 turn context）。'
      : 'Start from the current quickstart step (see turn context).',
  ].join('\n');
}

export const isPlainObject = (v: unknown): v is Record<string, unknown> =>
  Boolean(v) && typeof v === 'object' && !Array.isArray(v);

const sortObjectKeys = (v: unknown): unknown =>
  Array.isArray(v)
    ? v.map(sortObjectKeys)
    : isPlainObject(v)
      ? Object.fromEntries(
          Object.keys(v)
            .sort()
            .map((k) => [k, sortObjectKeys(v[k])]),
        )
      : v;

export const stableStringify = (value: unknown) => JSON.stringify(sortObjectKeys(value), null, 2);
