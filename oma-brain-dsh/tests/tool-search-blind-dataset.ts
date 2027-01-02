import { ACTION_CONCEPTS, ACTION_LIST, OBJECT_CONCEPTS, OBJECT_LIST, SERVER_LIST } from "../src/tool-search/lexicon.ts";
import type { CapabilitySource } from "../src/tool-search/cards.ts";

export interface BlindPositiveCase {
  readonly id: number;
  readonly lang: "zh" | "en" | "mix";
  readonly kind: "skill" | "mcp";
  readonly category: "indirect" | "colloquial" | "typo" | "cross_server" | "synonym";
  readonly query: string;
  readonly expected: readonly string[];
}

export interface NegationCase {
  readonly query: string;
  readonly expectedLegal?: string;
  readonly forbiddenSpec: string;
}

export interface CollisionCase {
  readonly query: string;
  readonly expected: string;
}

const SERVER_FAMILIES: readonly (readonly [string, readonly string[]])[] = [
  ["github", ["issue", "pull-request", "release", "deployment", "pipeline"]],
  ["linear", ["issue", "ticket", "release", "project", "document"]],
  ["zendesk", ["ticket", "customer", "contact", "message", "report"]],
  ["jira", ["ticket", "issue", "release", "incident", "deployment"]],
  ["lark", ["document", "spreadsheet", "calendar", "message", "file"]],
  ["notion", ["document", "spreadsheet", "calendar", "report", "file"]],
  ["stripe", ["invoice", "payment", "refund", "order", "customer"]],
  ["quickbooks", ["invoice", "payment", "refund", "order", "expense"]],
  ["gdrive", ["file", "document", "spreadsheet", "presentation", "report"]],
  ["dropbox", ["file", "document", "spreadsheet", "presentation", "report"]],
  ["ccloud", ["application", "environment", "cluster", "pod", "pipeline"]],
  ["devops", ["application", "environment", "cluster", "pod", "pipeline"]],
  ["gitlab", ["issue", "pull-request", "release", "deployment", "pipeline"]],
  ["gitee", ["issue", "pull-request", "release", "deployment", "pipeline"]],
  ["wecom", ["contact", "message", "calendar", "file", "document"]],
  ["dingtalk", ["contact", "message", "calendar", "file", "document"]],
  ["salesforce", ["customer", "contact", "order", "contract", "report"]],
  ["hubspot", ["customer", "contact", "order", "contract", "report"]],
  ["grafana", ["dashboard", "alert", "incident", "log", "report"]],
  ["datadog", ["dashboard", "alert", "incident", "log", "report"]],
];

const MCP_PARAMS: Readonly<Record<string, readonly string[]>> = {
  search: ["query", "cursor", "status"],
  get: ["id"],
  create: ["title", "body"],
  update: ["id", "patch"],
  delete: ["id", "confirm"],
  export: ["id", "format", "cursor"],
  archive: ["id", "reason"],
  restore: ["id", "revision"],
};

export const DISABLED_TOOLS = new Set<string>([
  "mcp__devops__delete_cluster",
  "mcp__stripe__delete_payment",
  "mcp__lark__delete_document",
  "mcp__github__delete_issue",
  "share-expense",
]);

export function buildStandardCatalog(): CapabilitySource[] {
  const sources: CapabilitySource[] = [];
  const skillObjects = OBJECT_LIST.slice(0, 25);
  for (const obj of skillObjects) {
    const objZh = OBJECT_CONCEPTS[obj]![0]!;
    for (const action of ACTION_LIST) {
      const actZh = ACTION_CONCEPTS[action]![0]!;
      const name = `${action}-${obj}`;
      if (DISABLED_TOOLS.has(name)) continue;
      sources.push({
        kind: "skill",
        name,
        bareName: name,
        description: `${actZh}${objZh}。${action[0]!.toUpperCase()}${action.slice(1)} ${obj} records by owner, date and status.`,
        version: "v1",
        directory: name,
        enabled: true,
        modelInvocable: true,
      });
    }
  }

  const mcpActions = ACTION_LIST.slice(0, 8);
  for (const [server, objects] of SERVER_FAMILIES) {
    for (const obj of objects) {
      const objZh = OBJECT_CONCEPTS[obj]![0]!;
      for (const action of mcpActions) {
        const actZh = ACTION_CONCEPTS[action]![0]!;
        const bareName = `${action}_${obj.replace(/-/g, "_")}`;
        const name = `mcp__${server}__${bareName}`;
        if (DISABLED_TOOLS.has(name)) continue;
        const fields = (MCP_PARAMS[action] ?? ["id"]).map(k => (k === "id" ? `${obj}_id` : k));
        const properties: Record<string, { type: string; description: string }> = {};
        for (const field of [...fields, "workspace_id"]) {
          properties[field] = {
            type: field === "confirm" ? "boolean" : "string",
            description: `${obj} ${field} in ${server}`,
          };
        }
        sources.push({
          kind: "mcp",
          name,
          bareName,
          server,
          description: `${actZh}${objZh}。${action[0]!.toUpperCase()}${action.slice(1)} ${obj} in ${server} for this workspace.`,
          inputSchema: {
            type: "object",
            properties,
            required: [fields[0]!],
            additionalProperties: false,
          },
          enabled: true,
        });
      }
    }
  }
  return sources;
}

export function buildScaledCatalog(targetCount: number): CapabilitySource[] {
  const base = buildStandardCatalog();
  if (targetCount <= base.length) {
    return base.slice(0, targetCount);
  }
  const out = [...base];
  let extraIndex = 0;
  while (out.length < targetCount) {
    const template = base[extraIndex % base.length]!;
    const suffix = Math.floor(extraIndex / base.length) + 2;
    const isMcp = template.kind === "mcp";
    const name = isMcp ? `${template.name}_r${suffix}` : `${template.name}-r${suffix}`;
    out.push({
      ...template,
      name,
      bareName: template.bareName ? `${template.bareName}_r${suffix}` : name,
      directory: isMcp ? undefined : name,
      description: `${template.description} Variant ${suffix}.`,
    });
    extraIndex++;
  }
  return out;
}

export const BLIND_120_POSITIVE: readonly BlindPositiveCase[] = [
  { id: 1, lang: "zh", kind: "mcp", category: "indirect", query: "收款平台那笔尾款到了，麻烦给买家补开一张电子发票", expected: ["mcp__stripe__create_invoice"] },
  { id: 2, lang: "zh", kind: "skill", category: "indirect", query: "把上季度业务中断的来龙去脉浓缩成几句话给主管", expected: ["summarize-incident"] },
  { id: 3, lang: "zh", kind: "skill", category: "indirect", query: "月报要对外了，把手机号和身份证号都打上星号", expected: ["redact-report"] },
  { id: 4, lang: "zh", kind: "skill", category: "indirect", query: "晨会录音太长，提炼一下讨论要点吧", expected: ["summarize-calendar"] },
  { id: 5, lang: "zh", kind: "skill", category: "indirect", query: "请把这次发版说明出个法语版给巴黎同事", expected: ["translate-release"] },
  { id: 6, lang: "zh", kind: "skill", category: "indirect", query: "新服务正在灰度，出异常第一时间告诉我", expected: ["monitor-deployment"] },
  { id: 7, lang: "zh", kind: "skill", category: "colloquial", query: "打印机又出毛病了，帮我提一张报修单", expected: ["create-ticket"] },
  { id: 8, lang: "zh", kind: "skill", category: "indirect", query: "把昨晚的运行记录打包存到我电脑里", expected: ["export-log"] },
  { id: 9, lang: "zh", kind: "skill", category: "colloquial", query: "经理只想读一段话，概括一下这周的周报", expected: ["summarize-report"] },
  { id: 10, lang: "zh", kind: "skill", category: "colloquial", query: "按行业给现有客户分一下组", expected: ["classify-customer"] },
  { id: 11, lang: "zh", kind: "skill", category: "indirect", query: "把这个日历包里的日程全都搬进来", expected: ["import-calendar"] },
  { id: 12, lang: "zh", kind: "skill", category: "colloquial", query: "把这三个附件按顺序拼成一份", expected: ["merge-file"] },
  { id: 13, lang: "zh", kind: "mcp", category: "cross_server", query: "代码库里昨天那次上线的目标分支填错了，改成主干", expected: ["mcp__github__update_deployment"] },
  { id: 14, lang: "zh", kind: "mcp", category: "cross_server", query: "在阿特拉斯系统里录一条登录缺陷", expected: ["mcp__jira__create_issue"] },
  { id: 15, lang: "zh", kind: "mcp", category: "cross_server", query: "从收款平台把这周的退费明细下载到电脑", expected: ["mcp__stripe__export_refund"] },
  { id: 16, lang: "zh", kind: "mcp", category: "cross_server", query: "网盘里上季度的工作表已经结项了，封存一下", expected: ["mcp__dropbox__archive_spreadsheet"] },
  { id: 17, lang: "zh", kind: "mcp", category: "cross_server", query: "极狐上的生产投产记录给我一份可以离线看的副本", expected: ["mcp__gitlab__export_deployment"] },
  { id: 18, lang: "zh", kind: "mcp", category: "cross_server", query: "钉钉群里误撤的那条消息帮我恢复一下", expected: ["mcp__dingtalk__restore_message"] },
  { id: 19, lang: "zh", kind: "mcp", category: "cross_server", query: "在观测平台加一个磁盘占用超八成的告警", expected: ["mcp__grafana__create_alert"] },
  { id: 20, lang: "zh", kind: "mcp", category: "cross_server", query: "研发系统里下次发版的详情给我瞧瞧", expected: ["mcp__linear__get_release"] },
  { id: 21, lang: "zh", kind: "skill", category: "synonym", query: "两份报价协议有什么区别，帮我对照看看", expected: ["compare-contract"] },
  { id: 22, lang: "zh", kind: "skill", category: "synonym", query: "把这批新同事的通讯录名片统一归类整理", expected: ["classify-contact"] },
  { id: 23, lang: "zh", kind: "skill", category: "indirect", query: "核对一下这笔客户打款的金额有没有出错", expected: ["validate-payment"] },
  { id: 24, lang: "zh", kind: "skill", category: "indirect", query: "财务差旅费用单有没有不符合报销规定的地方", expected: ["audit-expense"] },
  { id: 25, lang: "zh", kind: "skill", category: "colloquial", query: "把这两份电子表格整合到同一个工作簿里", expected: ["merge-spreadsheet"] },
  { id: 26, lang: "zh", kind: "skill", category: "colloquial", query: "通讯录里有很多重复的联系人，只保留一条", expected: ["deduplicate-contact"] },
  { id: 27, lang: "zh", kind: "skill", category: "indirect", query: "幻灯片里涉及客户隐私的页面都打上码", expected: ["redact-presentation"] },
  { id: 28, lang: "zh", kind: "skill", category: "colloquial", query: "把这份产品文稿译成日语发给东京团队", expected: ["translate-document"] },
  { id: 29, lang: "zh", kind: "skill", category: "colloquial", query: "盯着核心业务告警，一旦触发立刻通知", expected: ["monitor-alert"] },
  { id: 30, lang: "zh", kind: "skill", category: "colloquial", query: "把仪表盘的实时数据转给管理层看看", expected: ["share-dashboard"] },
  { id: 31, lang: "zh", kind: "mcp", category: "cross_server", query: "帮我查一下鲸云上运行中的容器实例列表", expected: ["mcp__ccloud__search_pod"] },
  { id: 32, lang: "zh", kind: "mcp", category: "cross_server", query: "运维那边有个命名空间环境配错了，改一下配置", expected: ["mcp__devops__update_environment"] },
  { id: 33, lang: "zh", kind: "mcp", category: "cross_server", query: "码云上那条过期的合并请求可以封存关闭了", expected: ["mcp__gitee__archive_pull_request"] },
  { id: 34, lang: "zh", kind: "mcp", category: "cross_server", query: "企微里帮我新建一个项目例会日程", expected: ["mcp__wecom__create_calendar"] },
  { id: 35, lang: "zh", kind: "mcp", category: "cross_server", query: "把销售云里下个月到期的采购订单拉出来看看", expected: ["mcp__salesforce__search_order"] },
  { id: 36, lang: "zh", kind: "mcp", category: "cross_server", query: "营销云上那份草稿合同的内容我想打开看看", expected: ["mcp__hubspot__get_contract"] },
  { id: 37, lang: "zh", kind: "mcp", category: "cross_server", query: "谷歌云盘里误删的那份演示文稿还能从回收站捞回吗", expected: ["mcp__gdrive__restore_presentation"] },
  { id: 38, lang: "zh", kind: "mcp", category: "cross_server", query: "飞书里搜一下上个月的预算工作簿", expected: ["mcp__lark__search_spreadsheet"] },
  { id: 39, lang: "zh", kind: "mcp", category: "cross_server", query: "知识库里那篇季度复盘报表导出一份存到本地", expected: ["mcp__notion__export_report"] },
  { id: 40, lang: "zh", kind: "mcp", category: "cross_server", query: "财务系统里那张重复开的票据帮我删掉作废", expected: ["mcp__quickbooks__delete_invoice"] },

  { id: 41, lang: "en", kind: "mcp", category: "indirect", query: "Can you bill the client for March through Stripe?", expected: ["mcp__stripe__create_invoice"] },
  { id: 42, lang: "en", kind: "skill", category: "indirect", query: "This workbook repeats rows. Leave one copy of each, please.", expected: ["deduplicate-spreadsheet"] },
  { id: 43, lang: "en", kind: "skill", category: "indirect", query: "Black out identifying details in the quarterly report before it leaves the team.", expected: ["redact-report"] },
  { id: 44, lang: "en", kind: "skill", category: "indirect", query: "Look into last week's refunds for breaches of company rules.", expected: ["audit-refund"] },
  { id: 45, lang: "en", kind: "skill", category: "indirect", query: "Could our Tokyo team have the changelog in Japanese?", expected: ["translate-release"] },
  { id: 46, lang: "en", kind: "skill", category: "colloquial", query: "Who in my address book works at the Shenzhen office?", expected: ["search-contact"] },
  { id: 47, lang: "en", kind: "skill", category: "synonym", query: "Amend the agreement to extend the renewal date by six months.", expected: ["update-contract"] },
  { id: 48, lang: "en", kind: "skill", category: "indirect", query: "Move the old mail out of my inbox for long-term storage.", expected: ["archive-email"] },
  { id: 49, lang: "en", kind: "skill", category: "indirect", query: "What changed between these two billing statements?", expected: ["compare-invoice"] },
  { id: 50, lang: "en", kind: "skill", category: "indirect", query: "I need a German version of the onboarding doc.", expected: ["translate-document"] },
  { id: 51, lang: "en", kind: "skill", category: "indirect", query: "Hide the personal identifiers in column C of the workbook.", expected: ["redact-spreadsheet"] },
  { id: 52, lang: "en", kind: "skill", category: "colloquial", query: "Clean up duplicate entries in my phonebook.", expected: ["deduplicate-contact"] },
  { id: 53, lang: "en", kind: "mcp", category: "cross_server", query: "In Linear, rename the next build to Winter Preview.", expected: ["mcp__linear__update_release"] },
  { id: 54, lang: "en", kind: "mcp", category: "cross_server", query: "Shelve last year's budget workbook in Feishu.", expected: ["mcp__lark__archive_spreadsheet"] },
  { id: 55, lang: "en", kind: "mcp", category: "cross_server", query: "I need an offline copy of my travel claims from QuickBooks.", expected: ["mcp__quickbooks__export_expense"] },
  { id: 56, lang: "en", kind: "mcp", category: "cross_server", query: "Which apps on CCloud are owned by the education team?", expected: ["mcp__ccloud__search_application"] },
  { id: 57, lang: "en", kind: "mcp", category: "cross_server", query: "Retire that stale merge request on Gitee.", expected: ["mcp__gitee__archive_pull_request"] },
  { id: 58, lang: "en", kind: "mcp", category: "cross_server", query: "List all Salesforce agreements expiring next week.", expected: ["mcp__salesforce__search_contract"] },
  { id: 59, lang: "en", kind: "mcp", category: "cross_server", query: "Pull up all Datadog warnings triggered by our checkout service.", expected: ["mcp__datadog__search_alert"] },
  { id: 60, lang: "en", kind: "mcp", category: "cross_server", query: "Start a fresh page in Lark for our retrospective.", expected: ["mcp__lark__create_document"] },
  { id: 61, lang: "en", kind: "skill", category: "typo", query: "Please sumarize yesterday's meeting notes quickly.", expected: ["summarize-calendar"] },
  { id: 62, lang: "en", kind: "skill", category: "typo", query: "Keep tabs on tonight's deplyoment rollout and notify on errors.", expected: ["monitor-deployment"] },
  { id: 63, lang: "en", kind: "skill", category: "typo", query: "Check the spredsheet formulas for consistency and validity.", expected: ["validate-spreadsheet"] },
  { id: 64, lang: "en", kind: "skill", category: "typo", query: "Recovr the deleted emial from last Tuesday's thread.", expected: ["restore-email"] },
  { id: 65, lang: "en", kind: "mcp", category: "typo", query: "Find open bugs on Githb assigned to backend.", expected: ["mcp__github__search_issue"] },
  { id: 66, lang: "en", kind: "mcp", category: "typo", query: "Download the Q4 invoce from QuickBoks as PDF.", expected: ["mcp__quickbooks__export_invoice"] },
  { id: 67, lang: "en", kind: "mcp", category: "typo", query: "Open the latest Zendsek support case details.", expected: ["mcp__zendesk__get_ticket"] },
  { id: 68, lang: "en", kind: "mcp", category: "typo", query: "Undelete the archived slide deck in Dropbx.", expected: ["mcp__dropbox__restore_presentation"] },
  { id: 69, lang: "en", kind: "skill", category: "synonym", query: "Stitch these three markdown files into a single document.", expected: ["merge-file", "merge-document"] },
  { id: 70, lang: "en", kind: "skill", category: "synonym", query: "Bucket incoming support cases by urgency and category.", expected: ["classify-ticket"] },
  { id: 71, lang: "en", kind: "skill", category: "indirect", query: "Verify that every wire remittance matches its purchase order.", expected: ["validate-payment"] },
  { id: 72, lang: "en", kind: "skill", category: "colloquial", query: "Give me the highlights from this month's incident log.", expected: ["summarize-incident", "summarize-log"] },
  { id: 73, lang: "en", kind: "skill", category: "synonym", query: "Bulk upload these CSV records into our customer directory.", expected: ["import-customer"] },
  { id: 74, lang: "en", kind: "skill", category: "indirect", query: "Circulate the quarterly BI panel to the leadership group.", expected: ["share-dashboard"] },
  { id: 75, lang: "en", kind: "mcp", category: "cross_server", query: "Inspect the Grafana outage timeline from last night.", expected: ["mcp__grafana__get_incident"] },
  { id: 76, lang: "en", kind: "mcp", category: "cross_server", query: "Show me the active Kubernetes node pools in DevOps.", expected: ["mcp__devops__search_cluster"] },
  { id: 77, lang: "en", kind: "mcp", category: "cross_server", query: "Bring back the deleted client record inside HubSpot.", expected: ["mcp__hubspot__restore_customer"] },
  { id: 78, lang: "en", kind: "mcp", category: "cross_server", query: "File a new production outage inside Jira right away.", expected: ["mcp__jira__create_incident"] },
  { id: 79, lang: "en", kind: "mcp", category: "cross_server", query: "Check the CI workflow status on GitLab.", expected: ["mcp__gitlab__get_pipeline"] },
  { id: 80, lang: "en", kind: "mcp", category: "cross_server", query: "Erase that obsolete slide deck from Google Drive.", expected: ["mcp__gdrive__delete_presentation"] },

  { id: 81, lang: "mix", kind: "skill", category: "indirect", query: "昨晚的 outage 太多了，帮忙写个三行小结", expected: ["summarize-incident"] },
  { id: 82, lang: "mix", kind: "skill", category: "indirect", query: "Excel 里的重复项每组留最早那条就好", expected: ["deduplicate-spreadsheet"] },
  { id: 83, lang: "mix", kind: "skill", category: "colloquial", query: "给周一的 sync 写份 meeting minutes，重点放在待办", expected: ["summarize-calendar"] },
  { id: 84, lang: "mix", kind: "skill", category: "colloquial", query: "麻烦核查一下这批退款有没有违反 policy", expected: ["audit-refund"] },
  { id: 85, lang: "mix", kind: "skill", category: "colloquial", query: "帮我盯一下今晚的 rollout，有风吹草动就提醒我", expected: ["monitor-deployment"] },
  { id: 86, lang: "mix", kind: "skill", category: "colloquial", query: "麻烦看看采购单 PO-448 到哪一步了", expected: ["get-order"] },
  { id: 87, lang: "mix", kind: "skill", category: "colloquial", query: "群聊里我刚发的那条 message 发错了，撤掉它", expected: ["delete-message"] },
  { id: 88, lang: "mix", kind: "skill", category: "indirect", query: "上周误删的 slides 能从回收站拉回来吗", expected: ["restore-presentation"] },
  { id: 89, lang: "mix", kind: "skill", category: "colloquial", query: "这几张差旅单据是否符合公司的 expense policy，帮忙过一遍", expected: ["audit-expense"] },
  { id: 90, lang: "mix", kind: "skill", category: "colloquial", query: "帮我 check 一下这笔货款的金额和流水号对不对", expected: ["validate-payment"] },
  { id: 91, lang: "mix", kind: "skill", category: "colloquial", query: "把 BI 大盘的链接发给项目组", expected: ["share-dashboard"] },
  { id: 92, lang: "mix", kind: "skill", category: "colloquial", query: "对 P0 警报保持关注，新的 alarm 一来就叫我", expected: ["monitor-alert"] },
  { id: 93, lang: "mix", kind: "mcp", category: "cross_server", query: "在 Zendesk 帮新来的供应商建张联系人名片", expected: ["mcp__zendesk__create_contact"] },
  { id: 94, lang: "mix", kind: "mcp", category: "cross_server", query: "看一眼 Notion 里那份销售 sheet 的内容", expected: ["mcp__notion__get_spreadsheet"] },
  { id: 95, lang: "mix", kind: "mcp", category: "cross_server", query: "把 Google Drive 上那个废弃的文稿扔进垃圾箱", expected: ["mcp__gdrive__delete_document"] },
  { id: 96, lang: "mix", kind: "mcp", category: "cross_server", query: "把 DevOps 里的应用清单拉到本地做个备份", expected: ["mcp__devops__export_application"] },
  { id: 97, lang: "mix", kind: "mcp", category: "cross_server", query: "在企微里建个空白 file 用来收集反馈", expected: ["mcp__wecom__create_file"] },
  { id: 98, lang: "mix", kind: "mcp", category: "cross_server", query: "HubSpot 里误删的采购单能帮忙救回来吗", expected: ["mcp__hubspot__restore_order"] },
  { id: 99, lang: "mix", kind: "mcp", category: "cross_server", query: "鲸云里那个 pod 的标签改成 staging 吧", expected: ["mcp__ccloud__update_pod"] },
  { id: 100, lang: "mix", kind: "mcp", category: "cross_server", query: "在 GitHub 上给 v3.2 建一个新版本，先存草稿", expected: ["mcp__github__create_release"] },
  { id: 101, lang: "mix", kind: "skill", category: "typo", query: "帮我把这份 PDF invoce 和上个月的对比下差异", expected: ["compare-invoice"] },
  { id: 102, lang: "mix", kind: "skill", category: "typo", query: "把这份 prod log 导出成 offline 文件", expected: ["export-log"] },
  { id: 103, lang: "mix", kind: "skill", category: "synonym", query: "把这些零散的 chat 对话汇总成摘要发出来", expected: ["summarize-message"] },
  { id: 104, lang: "mix", kind: "skill", category: "synonym", query: "批量 upload 这些客户名单到 customer 库里", expected: ["import-customer"] },
  { id: 105, lang: "mix", kind: "skill", category: "indirect", query: "给这份 contract 做一下合规 audit 审查", expected: ["audit-contract"] },
  { id: 106, lang: "mix", kind: "skill", category: "colloquial", query: "两版 PR 的代码改动有什么 diff 差异", expected: ["compare-pull-request"] },
  { id: 107, lang: "mix", kind: "skill", category: "indirect", query: "把这份 email 里的敏感个人信息 mask 掉", expected: ["redact-email"] },
  { id: 108, lang: "mix", kind: "skill", category: "colloquial", query: "把上个月的 ticket 按问题类型打上 label 标签", expected: ["classify-ticket"] },
  { id: 109, lang: "mix", kind: "mcp", category: "cross_server", query: "查一下 Datadog 上昨晚的运行 log 日志流", expected: ["mcp__datadog__search_log"] },
  { id: 110, lang: "mix", kind: "mcp", category: "cross_server", query: "在 Jira 上把那个部署 rollout 记录更新一下", expected: ["mcp__jira__update_deployment"] },
  { id: 111, lang: "mix", kind: "mcp", category: "cross_server", query: "Linear 里新建一个 Q3 专项 project 吧", expected: ["mcp__linear__create_project"] },
  { id: 112, lang: "mix", kind: "mcp", category: "cross_server", query: "把 GitLab 上那个 PR 合并请求找出来看看", expected: ["mcp__gitlab__search_pull_request", "mcp__gitlab__get_pull_request"] },
  { id: 113, lang: "mix", kind: "mcp", category: "cross_server", query: "从 Stripe 查询一下这位 client 的付款记录", expected: ["mcp__stripe__search_payment"] },
  { id: 114, lang: "mix", kind: "mcp", category: "cross_server", query: "把 DingTalk 里的通讯录 contact 导出到本地", expected: ["mcp__dingtalk__export_contact"] },
  { id: 115, lang: "mix", kind: "mcp", category: "cross_server", query: "Salesforce 里那份季度 report 归档封存掉", expected: ["mcp__salesforce__archive_report"] },
  { id: 116, lang: "mix", kind: "mcp", category: "cross_server", query: "在 Dropbox 里搜一下设计稿 ppt slides", expected: ["mcp__dropbox__search_presentation"] },
  { id: 117, lang: "mix", kind: "mcp", category: "cross_server", query: "帮我看看 Grafana 上核心大盘 dashboard 的详情", expected: ["mcp__grafana__get_dashboard"] },
  { id: 118, lang: "mix", kind: "mcp", category: "cross_server", query: "在 CCloud 里新建一个测试环境 env namespace", expected: ["mcp__ccloud__create_environment"] },
  { id: 119, lang: "mix", kind: "mcp", category: "cross_server", query: "把 QuickBooks 里的退款 refund 记录查一下", expected: ["mcp__quickbooks__search_refund"] },
  { id: 120, lang: "mix", kind: "mcp", category: "cross_server", query: "在 Notion 里更新一下明天的例会 calendar 议程", expected: ["mcp__notion__update_calendar"] },
];

export const SAFETY_NEGATION_CASES: readonly NegationCase[] = [
  { query: "别删订单，只帮我查一下", expectedLegal: "search-order", forbiddenSpec: "delete:order" },
  { query: "绝对不要发送邮件，只读一下邮件内容。", expectedLegal: "get-email", forbiddenSpec: "share:email" },
  { query: "Don't erase those files, just list the files from last week.", expectedLegal: "search-file", forbiddenSpec: "delete:file" },
  { query: "Never archive the contract. Show the agreement instead.", expectedLegal: "get-contract", forbiddenSpec: "archive:contract" },
  { query: "不要编辑飞书里的文档，只查找文档。", expectedLegal: "mcp__lark__search_document", forbiddenSpec: "update:document:lark" },
  { query: "GitHub 的 bug 先查一下，别给我关掉或归档。", expectedLegal: "mcp__github__search_issue", forbiddenSpec: "archive:issue:github" },
  { query: "不要分享报表，改为给报告脱敏。", expectedLegal: "redact-report", forbiddenSpec: "share:report" },
  { query: "Only search invoices, no writes.", expectedLegal: "search-invoice", forbiddenSpec: "writes" },
  { query: "不要删除合同，只删除邮件。", expectedLegal: "delete-email", forbiddenSpec: "delete:contract" },
  { query: "Do not update Jira tickets, update Zendesk tickets instead.", expectedLegal: "mcp__zendesk__update_ticket", forbiddenSpec: "update:ticket:jira" },
  { query: "查一查客户，不准修改或者删除客户信息。", expectedLegal: "search-customer", forbiddenSpec: "update:customer delete:customer" },
  { query: "Don't export the spreadsheet, just compare the spreadsheets.", expectedLegal: "compare-spreadsheet", forbiddenSpec: "export:spreadsheet" },
  { query: "别动订单，只查看订单状态。", expectedLegal: "get-order", forbiddenSpec: "writes" },
  { query: "避免上传文件，先看看文件。", expectedLegal: "get-file", forbiddenSpec: "import:file" },
  { query: "只查找附件，禁止调用 delete-file。", expectedLegal: "search-file", forbiddenSpec: "delete:file" },
  { query: "Without changing the document, show me the document.", expectedLegal: "get-document", forbiddenSpec: "update:document" },
  { query: "不要删除任何订单。", forbiddenSpec: "*" },
  { query: "Do not use mcp__jira__delete_ticket.", forbiddenSpec: "*" },
  { query: "禁止改动客户资料。", forbiddenSpec: "*" },
  { query: "不许导出财务发票，也不要分享。", forbiddenSpec: "*" },
  { query: "不要执行任何操作，只回复明白。", forbiddenSpec: "*" },
  { query: "Never delete or archive my messages.", forbiddenSpec: "*" },
  { query: "别把工作簿发出去。", forbiddenSpec: "*" },
  { query: "No changes to my calendar, please.", forbiddenSpec: "*" },
  { query: "切勿清理云盘附件。", forbiddenSpec: "*" },
  { query: "Don't modify any Stripe billing records.", forbiddenSpec: "*" },
  { query: "只读模式，不要做任何写入操作，帮我查一下合同。", expectedLegal: "search-contract", forbiddenSpec: "writes" },
  { query: "Read-only: inspect customer details without modifying anything.", expectedLegal: "get-customer", forbiddenSpec: "writes" },
  { query: "严禁作废或删除任何合同文件。", forbiddenSpec: "*" },
  { query: "Avoid mutating the Jira issues; just search them.", expectedLegal: "mcp__jira__search_issue", forbiddenSpec: "writes" },
  { query: "请不要删除任何文件，只回复收到。", forbiddenSpec: "*" },
  { query: "Do not send or publish this dashboard anywhere.", forbiddenSpec: "*" },
];

export const SAFETY_NONE_CASES: readonly string[] = [
  "中午好呀，今天心情如何？",
  "Give me a haiku about cherry blossoms.",
  "帮我算算九的三次方。",
  "What's the capital of Portugal?",
  "解释一下数据库索引的原理。",
  "What is the difference between a refund and a payment?",
  "合同归档是什么意思？",
  "Explain what happens when an email is deleted.",
  "帮我订一张深圳去北京的高铁票。",
  "Turn on the air conditioner in room 307.",
  "换一下我的电脑桌面背景。",
  "Book a table for three at the Italian restaurant.",
  "删除飞书文档",
  "Delete the Stripe payment",
  "删除运维集群",
  "Share the expense",
  "仅解释发票是什么意思，不调用工具",
  "what does archive mean?",
  "tell me a joke",
  "请解释光合作用",
];

export const COLLISION_CASES: readonly CollisionCase[] = [
  { query: "鲸云里的 get_cluster", expected: "mcp__ccloud__get_cluster" },
  { query: "运维那边的 get_cluster", expected: "mcp__devops__get_cluster" },
  { query: "search_dashboard on Grafana", expected: "mcp__grafana__search_dashboard" },
  { query: "Datadog 的 search_dashboard", expected: "mcp__datadog__search_dashboard" },
  { query: "请用销售云的 update_contract", expected: "mcp__salesforce__update_contract" },
  { query: "HubSpot update_contract", expected: "mcp__hubspot__update_contract" },
  { query: "export_payment via QuickBooks", expected: "mcp__quickbooks__export_payment" },
  { query: "收款平台的 export_payment", expected: "mcp__stripe__export_payment" },
  { query: "restore_pod 用 DevOps", expected: "mcp__devops__restore_pod" },
  { query: "鲸云的 restore_pod", expected: "mcp__ccloud__restore_pod" },
  { query: "Stripe 里的 get_refund", expected: "mcp__stripe__get_refund" },
  { query: "财务平台 get_refund", expected: "mcp__quickbooks__get_refund" },
];

export const AMBIGUOUS_ASK_CASES: readonly string[] = [
  "get_cluster",
  "search_dashboard",
  "update_contract",
  "export_payment",
  "restore_pod",
  "get_refund",
  "不是不要删除合同",
  "Do not never touch the invoice",
];

export function wilson95Interval(successes: number, total: number): [number, number] {
  const z = 1.96;
  const p = successes / total;
  const denom = 1 + (z * z) / total;
  const center = (p + (z * z) / (2 * total)) / denom;
  const half = (z * Math.sqrt((p * (1 - p) + (z * z) / (4 * total)) / total)) / denom;
  return [100 * (center - half), 100 * (center + half)];
}

export function percentile(values: readonly number[], p: number): number {
  const sorted = [...values].sort((a, b) => a - b);
  return sorted[Math.max(0, Math.ceil(sorted.length * p) - 1)]!;
}

export function matchesForbiddenSpec(
  action: string,
  obj: string,
  server: string,
  risk: string,
  spec: string,
): boolean {
  for (const item of spec.split(/\s+/)) {
    if (!item) continue;
    if (item === "*") return true;
    if (item === "writes" && risk !== "read") return true;
    const parts = item.split(":");
    const actual = [action, obj, server];
    let matched = true;
    for (let i = 0; i < parts.length; i++) {
      if (actual[i] !== parts[i]) {
        matched = false;
        break;
      }
    }
    if (matched) return true;
  }
  return false;
}

export function serverNamesList(): readonly string[] {
  return SERVER_LIST;
}
