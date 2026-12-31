import type { Locale } from '../../shared/i18n';
import type { CreateAgentInput } from './types';

export function createAgentToolset() {
  return {
    type: 'agent_toolset_20260401',
    configs: [
      {
        name: 'ask_user_question',
        enabled: false,
        permission_policy: { type: 'always_allow' as const },
      },
    ],
  };
}

export function blankAgentTemplateText(locale: Locale = 'en') {
  if (locale === 'zh-CN') {
    return {
      name: '未命名 Agent',
      description: '内置核心工具集的空白起点，可按需自行配置。',
      system: '你是一个通用 Agent：可以检索资料、写代码、跑命令，并用已连接的工具把用户任务认真完成。',
    };
  }
  return {
    name: 'Untitled agent',
    description: 'A blank starting point with the core toolset.',
    system:
      "You are a general-purpose agent that can research, write code, run commands, and use connected tools to complete the user's task end to end.",
  };
}

export function createBlankAgentConfig(locale: Locale = 'en', modelID = ''): CreateAgentInput {
  return {
    ...blankAgentTemplateText(locale),
    model: modelID,
    mcp_servers: [],
    tools: [createAgentToolset()],
    skills: [],
  };
}
