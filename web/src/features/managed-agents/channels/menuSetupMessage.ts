import type { useI18n } from '../../../shared/i18n';

const menuMessages: Record<string, string> = {
  '应用还没有版本。请在飞书创建首个版本后重新保存凭据；若尚无自定义菜单，也可在接入时确认草稿菜单为空': 'emptyDraft',
  '飞书应用正在审核中，请在审核结束后重新保存凭据': 'inReview',
  '「新建会话」菜单已配置。请在飞书后台通过长连接订阅机器人自定义菜单事件（application.bot.menu_v6），然后发布应用版本。':
    'subscribe',
  '「新建会话」菜单已配置，请在飞书开发者后台发布应用版本。': 'publish',
  '菜单已配置，请在飞书后台核对发布状态。': 'publishStatus',
  '菜单已配置，未收到版本 ID，请在飞书后台核对发布状态': 'missingVersion',
  '「新建会话」菜单已提交发布，版本生效后即可使用。': 'submitted',
  飞书未返回版本查询状态: 'versionStatus',
  飞书未返回版本列表: 'versionList',
  '飞书应用版本未返回机器人能力，请启用机器人后重新保存凭据': 'botAbility',
  飞书返回了空菜单节点: 'invalidNode',
  '飞书一级菜单或菜单总数已满，请先腾出一个位置': 'full',
  '默认菜单配置未完成，请检查飞书应用权限后重新保存凭据。': 'retry',
};

export function menuSetupMessage(message: string, { locale, msg }: ReturnType<typeof useI18n>) {
  if (locale === 'zh-CN') return message;
  const boundPrefix = '渠道已绑定。';
  const bound = message.startsWith(boundPrefix);
  const detail = bound ? message.slice(boundPrefix.length) : message;
  const code = detail.match(/失败（(-?\d+)），请检查应用管理权限和版本状态$/)?.[1];
  const localized = code
    ? msg(
        'managedAgents.channels.menuSetup.apiError',
        '飞书菜单配置失败（{code}），请检查应用管理权限和版本状态，然后重新保存凭据。',
        { code },
      )
    : msg('managedAgents.channels.menuSetup.' + (menuMessages[detail] ?? 'retry'), detail);
  return bound
    ? msg('managedAgents.channels.menuSetup.bound', '渠道已绑定。{detail}', { detail: localized })
    : localized;
}
