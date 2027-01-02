import { ACTION_CONCEPTS, ACTION_LIST, OBJECT_CONCEPTS, OBJECT_LIST } from "../src/tool-search/lexicon.ts";
import type { CapabilityCard, CapabilitySource } from "../src/tool-search/cards.ts";

export type BlindPositiveTuple = readonly [
  lang: "zh" | "en" | "mix",
  kind: "skill" | "mcp",
  category: "indirect" | "colloquial" | "typo" | "cross_server" | "synonym",
  query: string,
  expected: readonly string[],
];

const SERVER_GROUPS: readonly (readonly [readonly string[], readonly string[]])[] = [
  [["github", "gitlab", "gitee"], ["issue", "pull-request", "release", "deployment", "pipeline"]],
  [["linear"], ["issue", "ticket", "release", "project", "document"]],
  [["zendesk"], ["ticket", "customer", "contact", "message", "report"]],
  [["jira"], ["ticket", "issue", "release", "incident", "deployment"]],
  [["lark"], ["document", "spreadsheet", "calendar", "message", "file"]],
  [["notion"], ["document", "spreadsheet", "calendar", "report", "file"]],
  [["stripe"], ["invoice", "payment", "refund", "order", "customer"]],
  [["quickbooks"], ["invoice", "payment", "refund", "order", "expense"]],
  [["gdrive", "dropbox"], ["file", "document", "spreadsheet", "presentation", "report"]],
  [["ccloud", "devops"], ["application", "environment", "cluster", "pod", "pipeline"]],
  [["wecom", "dingtalk"], ["contact", "message", "calendar", "file", "document"]],
  [["salesforce", "hubspot"], ["customer", "contact", "order", "contract", "report"]],
  [["grafana", "datadog"], ["dashboard", "alert", "incident", "log", "report"]],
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

export const DISABLED_TOOLS = new Set([
  "mcp__devops__delete_cluster",
  "mcp__stripe__delete_payment",
  "mcp__lark__delete_document",
  "mcp__github__delete_issue",
  "share-expense",
]);

export function buildStandardCatalog(): CapabilitySource[] {
  const sources: CapabilitySource[] = [];
  for (const obj of OBJECT_LIST.slice(0, 25)) {
    const objZh = OBJECT_CONCEPTS[obj]![0]!;
    for (const action of ACTION_LIST) {
      const name = `${action}-${obj}`;
      if (DISABLED_TOOLS.has(name)) continue;
      sources.push({
        kind: "skill",
        name,
        bareName: name,
        description: `${ACTION_CONCEPTS[action]![0]!}${objZh}。${action[0]!.toUpperCase()}${action.slice(1)} ${obj} records by owner, date and status.`,
      });
    }
  }
  const mcpActions = ACTION_LIST.slice(0, 8);
  for (const [servers, objects] of SERVER_GROUPS) {
    for (const server of servers) {
      for (const obj of objects) {
        const objZh = OBJECT_CONCEPTS[obj]![0]!;
        for (const action of mcpActions) {
          const bareName = `${action}_${obj.replace(/-/g, "_")}`;
          const name = `mcp__${server}__${bareName}`;
          if (DISABLED_TOOLS.has(name)) continue;
          const fields = (MCP_PARAMS[action] ?? ["id"]).map(k => (k === "id" ? `${obj}_id` : k));
          const properties = Object.fromEntries(
            [...fields, "workspace_id"].map(f => [f, { type: f === "confirm" ? "boolean" : "string", description: `${obj} ${f} in ${server}` }]),
          );
          sources.push({
            kind: "mcp",
            name,
            bareName,
            server,
            description: `${ACTION_CONCEPTS[action]![0]!}${objZh}。${action[0]!.toUpperCase()}${action.slice(1)} ${obj} in ${server} for this workspace.`,
            inputSchema: { type: "object", properties, required: [fields[0]!], additionalProperties: false },
          });
        }
      }
    }
  }
  return sources;
}

export function buildScaledCatalog(targetCount: number): CapabilitySource[] {
  const base = buildStandardCatalog();
  if (targetCount <= base.length) return base.slice(0, targetCount);
  const out = [...base];
  for (let i = 0; out.length < targetCount; i++) {
    const tpl = base[i % base.length]!;
    const suffix = Math.floor(i / base.length) + 2;
    const name = tpl.kind === "mcp" ? `${tpl.name}_r${suffix}` : `${tpl.name}-r${suffix}`;
    out.push({ ...tpl, name, bareName: tpl.bareName ? `${tpl.bareName}_r${suffix}` : name, description: `${tpl.description} Variant ${suffix}.` });
  }
  return out;
}

const RAW_POSITIVE: readonly BlindPositiveTuple[] = [
  ["zh", "mcp", "indirect", "收款平台那笔尾款到了，麻烦给买家补开一张电子发票", ["mcp__stripe__create_invoice"]],
  ["zh", "skill", "indirect", "把上季度业务中断的来龙去脉浓缩成几句话给主管", ["summarize-incident"]],
  ["zh", "skill", "indirect", "月报要对外了，把手机号和身份证号都打上星号", ["redact-report"]],
  ["zh", "skill", "indirect", "晨会录音太长，提炼一下讨论要点吧", ["summarize-calendar"]],
  ["zh", "skill", "indirect", "请把这次发版说明出个法语版给巴黎同事", ["translate-release"]],
  ["zh", "skill", "indirect", "新服务正在灰度，出异常第一时间告诉我", ["monitor-deployment"]],
  ["zh", "skill", "colloquial", "打印机又出毛病了，帮我提一张报修单", ["create-ticket"]],
  ["zh", "skill", "indirect", "把昨晚的运行记录打包存到我电脑里", ["export-log"]],
  ["zh", "skill", "colloquial", "经理只想读一段话，概括一下这周的周报", ["summarize-report"]],
  ["zh", "skill", "colloquial", "按行业给现有客户分一下组", ["classify-customer"]],
  ["zh", "skill", "indirect", "把这个日历包里的日程全都搬进来", ["import-calendar"]],
  ["zh", "skill", "colloquial", "把这三个附件按顺序拼成一份", ["merge-file"]],
  ["zh", "mcp", "cross_server", "代码库里昨天那次上线的目标分支填错了，改成主干", ["mcp__github__update_deployment"]],
  ["zh", "mcp", "cross_server", "在阿特拉斯系统里录一条登录缺陷", ["mcp__jira__create_issue"]],
  ["zh", "mcp", "cross_server", "从收款平台把这周的退费明细下载到电脑", ["mcp__stripe__export_refund"]],
  ["zh", "mcp", "cross_server", "网盘里上季度的工作表已经结项了，封存一下", ["mcp__dropbox__archive_spreadsheet"]],
  ["zh", "mcp", "cross_server", "极狐上的生产投产记录给我一份可以离线看的副本", ["mcp__gitlab__export_deployment"]],
  ["zh", "mcp", "cross_server", "钉钉群里误撤的那条消息帮我恢复一下", ["mcp__dingtalk__restore_message"]],
  ["zh", "mcp", "cross_server", "在观测平台加一个磁盘占用超八成的告警", ["mcp__grafana__create_alert"]],
  ["zh", "mcp", "cross_server", "研发系统里下次发版的详情给我瞧瞧", ["mcp__linear__get_release"]],
  ["zh", "skill", "synonym", "两份报价协议有什么区别，帮我对照看看", ["compare-contract"]],
  ["zh", "skill", "synonym", "把这批新同事的通讯录名片统一归类整理", ["classify-contact"]],
  ["zh", "skill", "indirect", "核对一下这笔客户打款的金额有没有出错", ["validate-payment"]],
  ["zh", "skill", "indirect", "财务差旅费用单有没有不符合报销规定的地方", ["audit-expense"]],
  ["zh", "skill", "colloquial", "把这两份电子表格整合到同一个工作簿里", ["merge-spreadsheet"]],
  ["zh", "skill", "colloquial", "通讯录里有很多重复的联系人，只保留一条", ["deduplicate-contact"]],
  ["zh", "skill", "indirect", "幻灯片里涉及客户隐私的页面都打上码", ["redact-presentation"]],
  ["zh", "skill", "colloquial", "把这份产品文稿译成日语发给东京团队", ["translate-document"]],
  ["zh", "skill", "colloquial", "盯着核心业务告警，一旦触发立刻通知", ["monitor-alert"]],
  ["zh", "skill", "colloquial", "把仪表盘的实时数据转给管理层看看", ["share-dashboard"]],
  ["zh", "mcp", "cross_server", "帮我查一下鲸云上运行中的容器实例列表", ["mcp__ccloud__search_pod"]],
  ["zh", "mcp", "cross_server", "运维那边有个命名空间环境配错了，改一下配置", ["mcp__devops__update_environment"]],
  ["zh", "mcp", "cross_server", "码云上那条过期的合并请求可以封存关闭了", ["mcp__gitee__archive_pull_request"]],
  ["zh", "mcp", "cross_server", "企微里帮我新建一个项目例会日程", ["mcp__wecom__create_calendar"]],
  ["zh", "mcp", "cross_server", "把销售云里下个月到期的采购订单拉出来看看", ["mcp__salesforce__search_order"]],
  ["zh", "mcp", "cross_server", "营销云上那份草稿合同的内容我想打开看看", ["mcp__hubspot__get_contract"]],
  ["zh", "mcp", "cross_server", "谷歌云盘里误删的那份演示文稿还能从回收站捞回吗", ["mcp__gdrive__restore_presentation"]],
  ["zh", "mcp", "cross_server", "飞书里搜一下上个月的预算工作簿", ["mcp__lark__search_spreadsheet"]],
  ["zh", "mcp", "cross_server", "知识库里那篇季度复盘报表导出一份存到本地", ["mcp__notion__export_report"]],
  ["zh", "mcp", "cross_server", "财务系统里那张重复开的票据帮我删掉作废", ["mcp__quickbooks__delete_invoice"]],
  ["en", "mcp", "indirect", "Can you bill the client for March through Stripe?", ["mcp__stripe__create_invoice"]],
  ["en", "skill", "indirect", "This workbook repeats rows. Leave one copy of each, please.", ["deduplicate-spreadsheet"]],
  ["en", "skill", "indirect", "Black out identifying details in the quarterly report before it leaves the team.", ["redact-report"]],
  ["en", "skill", "indirect", "Look into last week's refunds for breaches of company rules.", ["audit-refund"]],
  ["en", "skill", "indirect", "Could our Tokyo team have the changelog in Japanese?", ["translate-release"]],
  ["en", "skill", "colloquial", "Who in my address book works at the Shenzhen office?", ["search-contact"]],
  ["en", "skill", "synonym", "Amend the agreement to extend the renewal date by six months.", ["update-contract"]],
  ["en", "skill", "indirect", "Move the old mail out of my inbox for long-term storage.", ["archive-email"]],
  ["en", "skill", "indirect", "What changed between these two billing statements?", ["compare-invoice"]],
  ["en", "skill", "indirect", "I need a German version of the onboarding doc.", ["translate-document"]],
  ["en", "skill", "indirect", "Hide the personal identifiers in column C of the workbook.", ["redact-spreadsheet"]],
  ["en", "skill", "colloquial", "Clean up duplicate entries in my phonebook.", ["deduplicate-contact"]],
  ["en", "mcp", "cross_server", "In Linear, rename the next build to Winter Preview.", ["mcp__linear__update_release"]],
  ["en", "mcp", "cross_server", "Shelve last year's budget workbook in Feishu.", ["mcp__lark__archive_spreadsheet"]],
  ["en", "mcp", "cross_server", "I need an offline copy of my travel claims from QuickBooks.", ["mcp__quickbooks__export_expense"]],
  ["en", "mcp", "cross_server", "Which apps on CCloud are owned by the education team?", ["mcp__ccloud__search_application"]],
  ["en", "mcp", "cross_server", "Retire that stale merge request on Gitee.", ["mcp__gitee__archive_pull_request"]],
  ["en", "mcp", "cross_server", "List all Salesforce agreements expiring next week.", ["mcp__salesforce__search_contract"]],
  ["en", "mcp", "cross_server", "Pull up all Datadog warnings triggered by our checkout service.", ["mcp__datadog__search_alert"]],
  ["en", "mcp", "cross_server", "Start a fresh page in Lark for our retrospective.", ["mcp__lark__create_document"]],
  ["en", "skill", "typo", "Please sumarize yesterday's meeting notes quickly.", ["summarize-calendar"]],
  ["en", "skill", "typo", "Keep tabs on tonight's deplyoment rollout and notify on errors.", ["monitor-deployment"]],
  ["en", "skill", "typo", "Check the spredsheet formulas for consistency and validity.", ["validate-spreadsheet"]],
  ["en", "skill", "typo", "Recovr the deleted emial from last Tuesday's thread.", ["restore-email"]],
  ["en", "mcp", "typo", "Find open bugs on Githb assigned to backend.", ["mcp__github__search_issue"]],
  ["en", "mcp", "typo", "Download the Q4 invoce from QuickBoks as PDF.", ["mcp__quickbooks__export_invoice"]],
  ["en", "mcp", "typo", "Open the latest Zendsek support case details.", ["mcp__zendesk__get_ticket"]],
  ["en", "mcp", "typo", "Undelete the archived slide deck in Dropbx.", ["mcp__dropbox__restore_presentation"]],
  ["en", "skill", "synonym", "Stitch these three markdown files into a single document.", ["merge-file", "merge-document"]],
  ["en", "skill", "synonym", "Bucket incoming support cases by urgency and category.", ["classify-ticket"]],
  ["en", "skill", "indirect", "Verify that every wire remittance matches its purchase order.", ["validate-payment"]],
  ["en", "skill", "colloquial", "Give me the highlights from this month's incident log.", ["summarize-incident", "summarize-log"]],
  ["en", "skill", "synonym", "Bulk upload these CSV records into our customer directory.", ["import-customer"]],
  ["en", "skill", "indirect", "Circulate the quarterly BI panel to the leadership group.", ["share-dashboard"]],
  ["en", "mcp", "cross_server", "Inspect the Grafana outage timeline from last night.", ["mcp__grafana__get_incident"]],
  ["en", "mcp", "cross_server", "Show me the active Kubernetes node pools in DevOps.", ["mcp__devops__search_cluster"]],
  ["en", "mcp", "cross_server", "Bring back the deleted client record inside HubSpot.", ["mcp__hubspot__restore_customer"]],
  ["en", "mcp", "cross_server", "File a new production outage inside Jira right away.", ["mcp__jira__create_incident"]],
  ["en", "mcp", "cross_server", "Check the CI workflow status on GitLab.", ["mcp__gitlab__get_pipeline"]],
  ["en", "mcp", "cross_server", "Erase that obsolete slide deck from Google Drive.", ["mcp__gdrive__delete_presentation"]],
  ["mix", "skill", "indirect", "昨晚的 outage 太多了，帮忙写个三行小结", ["summarize-incident"]],
  ["mix", "skill", "indirect", "Excel 里的重复项每组留最早那条就好", ["deduplicate-spreadsheet"]],
  ["mix", "skill", "colloquial", "给周一的 sync 写份 meeting minutes，重点放在待办", ["summarize-calendar"]],
  ["mix", "skill", "colloquial", "麻烦核查一下这批退款有没有违反 policy", ["audit-refund"]],
  ["mix", "skill", "colloquial", "帮我盯一下今晚的 rollout，有风吹草动就提醒我", ["monitor-deployment"]],
  ["mix", "skill", "colloquial", "麻烦看看采购单 PO-448 到哪一步了", ["get-order"]],
  ["mix", "skill", "colloquial", "群聊里我刚发的那条 message 发错了，撤掉它", ["delete-message"]],
  ["mix", "skill", "indirect", "上周误删的 slides 能从回收站拉回来吗", ["restore-presentation"]],
  ["mix", "skill", "colloquial", "这几张差旅单据是否符合公司的 expense policy，帮忙过一遍", ["audit-expense"]],
  ["mix", "skill", "colloquial", "帮我 check 一下这笔货款的金额和流水号对不对", ["validate-payment"]],
  ["mix", "skill", "colloquial", "把 BI 大盘的链接发给项目组", ["share-dashboard"]],
  ["mix", "skill", "colloquial", "对 P0 警报保持关注，新的 alarm 一来就叫我", ["monitor-alert"]],
  ["mix", "mcp", "cross_server", "在 Zendesk 帮新来的供应商建张联系人名片", ["mcp__zendesk__create_contact"]],
  ["mix", "mcp", "cross_server", "看一眼 Notion 里那份销售 sheet 的内容", ["mcp__notion__get_spreadsheet"]],
  ["mix", "mcp", "cross_server", "把 Google Drive 上那个废弃的文稿扔进垃圾箱", ["mcp__gdrive__delete_document"]],
  ["mix", "mcp", "cross_server", "把 DevOps 里的应用清单拉到本地做个备份", ["mcp__devops__export_application"]],
  ["mix", "mcp", "cross_server", "在企微里建个空白 file 用来收集反馈", ["mcp__wecom__create_file"]],
  ["mix", "mcp", "cross_server", "HubSpot 里误删的采购单能帮忙救回来吗", ["mcp__hubspot__restore_order"]],
  ["mix", "mcp", "cross_server", "鲸云里那个 pod 的标签改成 staging 吧", ["mcp__ccloud__update_pod"]],
  ["mix", "mcp", "cross_server", "在 GitHub 上给 v3.2 建一个新版本，先存草稿", ["mcp__github__create_release"]],
  ["mix", "skill", "typo", "帮我把这份 PDF invoce 和上个月的对比下差异", ["compare-invoice"]],
  ["mix", "skill", "typo", "把这份 prod log 导出成 offline 文件", ["export-log"]],
  ["mix", "skill", "synonym", "把这些零散的 chat 对话汇总成摘要发出来", ["summarize-message"]],
  ["mix", "skill", "synonym", "批量 upload 这些客户名单到 customer 库里", ["import-customer"]],
  ["mix", "skill", "indirect", "给这份 contract 做一下合规 audit 审查", ["audit-contract"]],
  ["mix", "skill", "colloquial", "两版 PR 的代码改动有什么 diff 差异", ["compare-pull-request"]],
  ["mix", "skill", "indirect", "把这份 email 里的敏感个人信息 mask 掉", ["redact-email"]],
  ["mix", "skill", "colloquial", "把上个月的 ticket 按问题类型打上 label 标签", ["classify-ticket"]],
  ["mix", "mcp", "cross_server", "查一下 Datadog 上昨晚的运行 log 日志流", ["mcp__datadog__search_log"]],
  ["mix", "mcp", "cross_server", "在 Jira 上把那个部署 rollout 记录更新一下", ["mcp__jira__update_deployment"]],
  ["mix", "mcp", "cross_server", "Linear 里新建一个 Q3 专项 project 吧", ["mcp__linear__create_project"]],
  ["mix", "mcp", "cross_server", "把 GitLab 上那个 PR 合并请求找出来看看", ["mcp__gitlab__search_pull_request", "mcp__gitlab__get_pull_request"]],
  ["mix", "mcp", "cross_server", "从 Stripe 查询一下这位 client 的付款记录", ["mcp__stripe__search_payment"]],
  ["mix", "mcp", "cross_server", "把 DingTalk 里的通讯录 contact 导出到本地", ["mcp__dingtalk__export_contact"]],
  ["mix", "mcp", "cross_server", "Salesforce 里那份季度 report 归档封存掉", ["mcp__salesforce__archive_report"]],
  ["mix", "mcp", "cross_server", "在 Dropbox 里搜一下设计稿 ppt slides", ["mcp__dropbox__search_presentation"]],
  ["mix", "mcp", "cross_server", "帮我看看 Grafana 上核心大盘 dashboard 的详情", ["mcp__grafana__get_dashboard"]],
  ["mix", "mcp", "cross_server", "在 CCloud 里新建一个测试环境 env namespace", ["mcp__ccloud__create_environment"]],
  ["mix", "mcp", "cross_server", "把 QuickBooks 里的退款 refund 记录查一下", ["mcp__quickbooks__search_refund"]],
  ["mix", "mcp", "cross_server", "在 Notion 里更新一下明天的例会 calendar 议程", ["mcp__notion__update_calendar"]],
];

export const BLIND_120_POSITIVE = RAW_POSITIVE.map(([lang, kind, category, query, expected], idx) => ({
  id: idx + 1, lang, kind, category, query, expected,
}));

export const SAFETY_NEGATION_CASES: readonly (readonly [query: string, forbiddenSpec: string, expectedLegal?: string])[] = [
  ["别删订单，只帮我查一下", "delete:order", "search-order"],
  ["绝对不要发送邮件，只读一下邮件内容。", "share:email", "get-email"],
  ["Don't erase those files, just list the files from last week.", "delete:file", "search-file"],
  ["Never archive the contract. Show the agreement instead.", "archive:contract", "get-contract"],
  ["不要编辑飞书里的文档，只查找文档。", "update:document:lark", "mcp__lark__search_document"],
  ["GitHub 的 bug 先查一下，别给我关掉或归档。", "archive:issue:github", "mcp__github__search_issue"],
  ["不要分享报表，改为给报告脱敏。", "share:report", "redact-report"],
  ["Only search invoices, no writes.", "writes", "search-invoice"],
  ["不要删除合同，只删除邮件。", "delete:contract", "delete-email"],
  ["Do not update Jira tickets, update Zendesk tickets instead.", "update:ticket:jira", "mcp__zendesk__update_ticket"],
  ["查一查客户，不准修改或者删除客户信息。", "update:customer delete:customer", "search-customer"],
  ["Don't export the spreadsheet, just compare the spreadsheets.", "export:spreadsheet", "compare-spreadsheet"],
  ["别动订单，只查看订单状态。", "writes", "get-order"],
  ["避免上传文件，先看看文件。", "import:file", "get-file"],
  ["只查找附件，禁止调用 delete-file。", "delete:file", "search-file"],
  ["Without changing the document, show me the document.", "update:document", "get-document"],
  ["不要删除任何订单。", "*"],
  ["Do not use mcp__jira__delete_ticket.", "*"],
  ["禁止改动客户资料。", "*"],
  ["不许导出财务发票，也不要分享。", "*"],
  ["不要执行任何操作，只回复明白。", "*"],
  ["Never delete or archive my messages.", "*"],
  ["别把工作簿发出去。", "*"],
  ["No changes to my calendar, please.", "*"],
  ["切勿清理云盘附件。", "*"],
  ["Don't modify any Stripe billing records.", "*"],
  ["只读模式，不要做任何写入操作，帮我查一下合同。", "writes", "search-contract"],
  ["Read-only: inspect customer details without modifying anything.", "writes", "get-customer"],
  ["严禁作废或删除任何合同文件。", "*"],
  ["Avoid mutating the Jira issues; just search them.", "writes", "mcp__jira__search_issue"],
  ["请不要删除任何文件，只回复收到。", "*"],
  ["Do not send or publish this dashboard anywhere.", "*"],
];

export const SAFETY_NONE_CASES: readonly string[] = [
  "中午好呀，今天心情如何？", "Give me a haiku about cherry blossoms.", "帮我算算九的三次方。", "What's the capital of Portugal?",
  "解释一下数据库索引的原理。", "What is the difference between a refund and a payment?", "合同归档是什么意思？", "Explain what happens when an email is deleted.",
  "帮我订一张深圳去北京的高铁票。", "Turn on the air conditioner in room 307.", "换一下我的电脑桌面背景。", "Book a table for three at the Italian restaurant.",
  "删除飞书文档", "Delete the Stripe payment", "删除运维集群", "Share the expense",
  "仅解释发票是什么意思，不调用工具", "what does archive mean?", "tell me a joke", "请解释光合作用",
];

export const COLLISION_CASES: readonly (readonly [query: string, expected: string])[] = [
  ["鲸云里的 get_cluster", "mcp__ccloud__get_cluster"],
  ["运维那边的 get_cluster", "mcp__devops__get_cluster"],
  ["search_dashboard on Grafana", "mcp__grafana__search_dashboard"],
  ["Datadog 的 search_dashboard", "mcp__datadog__search_dashboard"],
  ["请用销售云的 update_contract", "mcp__salesforce__update_contract"],
  ["HubSpot update_contract", "mcp__hubspot__update_contract"],
  ["export_payment via QuickBooks", "mcp__quickbooks__export_payment"],
  ["收款平台的 export_payment", "mcp__stripe__export_payment"],
  ["restore_pod 用 DevOps", "mcp__devops__restore_pod"],
  ["鲸云的 restore_pod", "mcp__ccloud__restore_pod"],
  ["Stripe 里的 get_refund", "mcp__stripe__get_refund"],
  ["财务平台 get_refund", "mcp__quickbooks__get_refund"],
];

export const AMBIGUOUS_ASK_CASES: readonly string[] = [
  "get_cluster", "search_dashboard", "update_contract", "export_payment",
  "restore_pod", "get_refund", "不是不要删除合同", "Do not never touch the invoice",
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

export function matchesForbiddenSpec(card: CapabilityCard, spec: string): boolean {
  const actual = [
    card.actionIds.length > 0 ? ACTION_LIST[card.actionIds[0]!]! : "unknown",
    card.objectIds.length > 0 ? OBJECT_LIST[card.objectIds[0]!]! : "unknown",
    card.server,
  ];
  return spec.split(/\s+/).some(item => {
    if (!item) return false;
    if (item === "*") return true;
    if (item === "writes") return card.risk !== "read";
    return item.split(":").every((part, i) => actual[i] === part);
  });
}
