export const LEXICON_VERSION = "v2";

export const ACTION_CONCEPTS: Readonly<Record<string, readonly string[]>> = {
  search: [
    "搜索", "find", "lookup", "list", "locate", "browse", "query", "filter", "retrieve", "matching",
    "discover", "pull up", "look up", "which", "who",
    "查找", "搜一下", "检索", "筛", "筛选", "列出", "查询", "搜", "寻找", "查", "捞", "清单", "有哪些", "哪几个",
  ],
  get: [
    "详情", "show", "fetch", "read", "view", "open", "display", "detail", "status", "inspect", "peek",
    "查看", "读取", "打开", "看看", "状态", "看", "内容", "瞧瞧", "看一眼", "到哪一步", "进展", "明细",
  ],
  create: [
    "创建", "add", "new", "make", "draft", "generate", "raise", "register", "submit", "start", "fresh", "bill the", "file a",
    "新建", "新增", "添加", "建立", "开具", "开立", "出具", "生成", "开张", "开票", "补开", "提交", "建", "提一张", "录一条", "起草", "加一个",
  ],
  update: [
    "更新", "edit", "modify", "change", "revise", "rename", "amend", "fix", "patch", "set", "extend", "adjust", "relabel", "tag",
    "修改", "编辑", "更改", "调整", "改", "改成", "修订", "重命名", "改名", "延长", "填错", "换一下",
  ],
  delete: [
    "删除", "remove", "erase", "trash", "purge", "discard", "wipe", "destroy", "drop", "clear", "unsend", "retract", "bin",
    "删掉", "移除", "删", "清理", "清空", "作废", "抹掉", "丢弃", "扔进垃圾箱", "撤掉", "废掉", "清除",
  ],
  export: [
    "导出", "download", "save", "extract", "dump", "offline", "backup", "copy", "pull",
    "下载", "保存", "离线", "本地", "本机", "电脑", "另存", "拉取", "拉到本地", "打包存", "搬到本机", "副本", "备份",
  ],
  archive: [
    "归档", "shelve", "store", "retire", "file-away", "hide", "close", "storage", "long-term", "freeze",
    "存档", "封存", "收起", "收纳", "关闭", "下架", "结项", "存起来", "归入档案",
  ],
  restore: [
    "恢复", "recover", "undelete", "reopen", "undo", "unarchive", "reinstate", "rollback", "rescue", "salvage",
    "还原", "找回", "撤销", "回滚", "回收站", "捞回", "拉回来", "救回来", "重开", "撤回", "复原",
  ],
  summarize: [
    "总结", "summary", "digest", "recap", "overview", "brief", "minutes", "highlights", "outline", "roundup", "condense", "tl;dr", "tldr",
    "摘要", "概括", "整理", "纪要", "梳理", "盘点", "汇总", "要点", "提炼", "小结", "浓缩", "简报", "一段话",
  ],
  compare: [
    "对比", "diff", "difference", "contrast", "versus", "vs", "changed", "between", "delta",
    "比较", "差异", "不同", "变化", "异同", "区别", "对照", "相差",
  ],
  audit: [
    "审计", "review", "inspect", "policy", "compliance", "compliant", "investigate", "violations", "breaches", "rules", "governance",
    "核查", "审查", "合规", "复核", "违规", "稽核", "审核", "过一遍", "是否符合", "检查合规",
  ],
  classify: [
    "分类", "label", "categorize", "tag", "group", "sort", "organize", "bucket", "segment", "taxonomy",
    "打标", "标签", "分组", "归类", "分门别类", "划分", "按行业",
  ],
  translate: [
    "翻译", "localize", "translation", "english", "spanish", "french", "japanese", "german", "chinese", "korean", "portuguese",
    "本地化", "译成", "转成", "英文", "中文", "日语", "日文", "法语", "法文", "德语", "德文", "西班牙语", "韩语", "语言版",
  ],
  validate: [
    "校验", "check", "verify", "test", "valid", "consistency", "confirm", "sanity", "accuracy",
    "验证", "检查", "核对", "正确", "有效", "格式", "对不对", "无误",
  ],
  import: [
    "导入", "upload", "ingest", "load", "sync", "migrate", "bring in", "bulk",
    "上传", "导进", "迁入", "批量录入", "同步", "搬进来", "载入", "引入",
  ],
  redact: [
    "脱敏", "mask", "anonymize", "censor", "obscure", "sanitize", "pii", "privacy", "black out", "identifying", "personal", "hide",
    "隐去", "隐私", "个人信息", "打码", "星号", "打上星号", "遮盖", "匿名", "敏感", "个人", "手机号", "身份证", "消掉",
  ],
  share: [
    "分享", "send", "forward", "distribute", "publish", "invite", "circulate", "broadcast", "post",
    "转发", "共享", "发送", "发给", "分发", "通知", "发出去", "发一下",
  ],
  merge: [
    "合并", "combine", "integrate", "consolidate", "join", "unify", "concatenate", "stitch", "append",
    "整合", "汇合", "拼接", "合成", "合到", "汇集", "拼成", "合在一起",
  ],
  deduplicate: [
    "去重", "dedup", "duplicate", "duplicates", "unique", "distinct", "repeats", "repeated", "one copy",
    "重复", "清重", "相同", "保留一条", "唯一", "重的", "重复项", "留最早", "删重",
  ],
  monitor: [
    "监控", "watch", "track", "follow", "observe", "subscribe", "surveillance", "tabs", "alert me", "keep an eye",
    "盯住", "盯", "盯着", "看着", "关注", "追踪", "持续", "跟踪", "订阅", "风吹草动", "异常通知", "第一时间告诉",
  ],
};

export const OBJECT_CONCEPTS: Readonly<Record<string, readonly string[]>> = {
  invoice: ["发票", "bill", "receipt", "billing", "fapiao", "statement", "statements", "票据", "账单", "收据", "开票", "新票", "增值税票", "电子发票"],
  payment: ["付款", "pay", "remittance", "payout", "transfer", "wire", "settlement", "打款", "结算", "支付", "货款", "流水号", "尾款"],
  refund: ["退款", "reimbursement", "cashback", "chargeback", "退钱", "退费", "返款", "退回款项"],
  order: ["订单", "purchase", "booking", "po", "procurement", "订购", "采购单", "订货", "买单"],
  contract: ["合同", "agreement", "pact", "terms", "nda", "msa", "合约", "协议", "契约"],
  customer: ["客户", "client", "buyer", "account", "vendor", "supplier", "顾客", "买家", "客商", "供应商"],
  contact: ["联系人", "addressbook", "address-book", "address book", "phonebook", "directory", "通讯录", "名片", "联系方式"],
  ticket: ["工单", "case", "support", "request", "helpdesk", "客诉", "客服单", "服务单", "报修", "报修单"],
  issue: ["问题", "bug", "defect", "task", "ticket", "缺陷", "故障单", "研发任务", "需求"],
  "pull-request": ["合并请求", "pr", "mr", "merge-request", "merge request", "patch", "代码审查", "合码", "变更请求"],
  release: ["版本", "changelog", "release-notes", "release notes", "build", "发版", "发行版", "更新说明", "版本说明"],
  deployment: ["部署", "rollout", "deploy", "delivery", "launch", "上线", "发布", "投产", "灰度"],
  incident: ["故障", "outage", "disruption", "downtime", "sev", "事故", "宕机", "中断", "异常事件", "业务中断"],
  alert: ["告警", "alarm", "notification", "warning", "trigger", "报警", "警报", "预警"],
  log: ["日志", "logs", "trace", "audit-log", "日志流", "运行记录", "日志文件"],
  document: ["文档", "doc", "docs", "page", "manuscript", "wiki", "note", "文稿", "页面", "知识页", "说明"],
  spreadsheet: ["表格", "sheet", "excel", "workbook", "worksheet", "csv", "工作簿", "工作表", "电子表"],
  presentation: ["演示文稿", "slides", "ppt", "deck", "keynote", "slide", "幻灯片", "演示稿"],
  calendar: ["日程", "meeting", "appointment", "event", "agenda", "sync", "standup", "会议", "会面", "行程", "例会", "晨会", "日历", "日历包"],
  email: ["邮件", "mail", "inbox", "mailbox", "newsletter", "邮箱", "信件", "电邮"],
  message: ["消息", "chat", "conversation", "thread", "dm", "im", "聊天", "对话", "群聊"],
  file: ["文件", "attachment", "blob", "upload", "asset", "artifact", "附件", "档案", "资料"],
  dashboard: ["看板", "bi", "metrics", "panel", "chart", "仪表盘", "大盘", "面板"],
  report: ["报告", "reporting", "analysis", "briefing", "报表", "周报", "月报", "研报", "季报"],
  expense: ["报销", "expenses", "claim", "claims", "travel", "reimburse", "差旅", "费用", "费用单", "差旅单据"],
  pipeline: ["流水线", "ci", "cd", "build-job", "workflow", "构建任务", "发布流程"],
  application: ["应用", "app", "apps", "service", "services", "服务", "应用程序"],
  environment: ["环境", "env", "namespace", "staging", "prod", "命名空间", "运行环境"],
  cluster: ["集群", "k8s", "kubernetes", "eks", "gke", "节点池"],
  pod: ["容器", "instance", "workload", "container", "实例", "工作负载"],
  project: ["项目", "initiative", "program", "工程", "专项"],
};

export const SERVER_CONCEPTS: Readonly<Record<string, readonly string[]>> = {
  github: ["代码库", "gh", "github", "git hub"],
  linear: ["研发", "研发系统", "linear"],
  zendesk: ["客服", "客服系统", "zd", "zendesk"],
  jira: ["atlassian", "阿特拉斯", "jira"],
  lark: ["飞书", "feishu", "lark"],
  notion: ["知识库", "notion"],
  stripe: ["收款", "收款平台", "stripe"],
  quickbooks: ["财务系统", "财务平台", "qb", "quickbooks", "quick books"],
  gdrive: ["谷歌云盘", "google drive", "drive", "gdrive"],
  dropbox: ["网盘", "dropbox", "drop box"],
  ccloud: ["鲸云", "ccloud", "c cloud"],
  devops: ["运维", "devops", "dev ops"],
  gitlab: ["极狐", "gitlab", "git lab"],
  gitee: ["码云", "gitee"],
  wecom: ["企微", "企业微信", "wecom", "we com"],
  dingtalk: ["钉钉", "ding", "dingtalk", "ding talk"],
  salesforce: ["销售云", "sfdc", "salesforce", "sales force"],
  hubspot: ["营销云", "hubspot", "hub spot"],
  grafana: ["观测", "观测平台", "grafana"],
  datadog: ["监测", "datadog", "data dog"],
};

export const READ_ONLY_ACTIONS = new Set<string>([
  "search", "get", "compare", "summarize", "audit", "validate", "monitor",
]);

export const ACTION_LIST = Object.keys(ACTION_CONCEPTS);
export const OBJECT_LIST = Object.keys(OBJECT_CONCEPTS);
export const SERVER_LIST = Object.keys(SERVER_CONCEPTS);

export const ACTION_INDEX = new Map<string, number>(ACTION_LIST.map((key, index) => [key, index]));
export const OBJECT_INDEX = new Map<string, number>(OBJECT_LIST.map((key, index) => [key, index]));
export const SERVER_INDEX = new Map<string, number>(SERVER_LIST.map((key, index) => [key, index]));

interface LexiconHit {
  readonly id: number;
  readonly weight: number;
}

export interface FastConceptMatcher {
  readonly asciiWordMap: Map<string, LexiconHit[]>;
  readonly asciiPhraseMap: Map<string, LexiconHit[]>;
  readonly cjkMap: Map<string, LexiconHit[]>;
  readonly maxCjkLen: number;
  readonly maxPhraseWords: number;
}

function isAsciiText(value: string): boolean {
  for (let i = 0; i < value.length; i++) {
    if (value.charCodeAt(i) > 127) return false;
  }
  return true;
}

export function stemAsciiWord(word: string): string {
  const len = word.length;
  if (len <= 3) return word;
  if (len > 4 && word.endsWith("ies")) return `${word.slice(0, -3)}y`;
  if (len > 4 && word.endsWith("ied")) return `${word.slice(0, -3)}y`;
  if (len > 5 && word.endsWith("ing")) {
    const base = word.slice(0, -3);
    if (base.length >= 3 && base[base.length - 1] === base[base.length - 2]) {
      return base.slice(0, -1);
    }
    return base;
  }
  if (len > 4 && word.endsWith("es")) {
    if (word.endsWith("ses") || word.endsWith("xes") || word.endsWith("zes") || word.endsWith("ches") || word.endsWith("shes")) {
      return word.slice(0, -2);
    }
    return word.slice(0, -1);
  }
  if (len > 4 && word.endsWith("ed")) {
    const base = word.slice(0, -2);
    if (base.length >= 3 && base[base.length - 1] === base[base.length - 2]) {
      return base.slice(0, -1);
    }
    return base;
  }
  if (len > 3 && word.endsWith("s") && !word.endsWith("ss") && !word.endsWith("us") && !word.endsWith("is")) {
    return word.slice(0, -1);
  }
  return word;
}

function pushHit(map: Map<string, LexiconHit[]>, key: string, id: number, weight: number): void {
  let list = map.get(key);
  if (!list) {
    list = [];
    map.set(key, list);
  }
  for (let i = 0; i < list.length; i++) {
    if (list[i]!.id === id) {
      if (weight > list[i]!.weight) list[i] = { id, weight };
      return;
    }
  }
  list.push({ id, weight });
}

function buildMatcher(table: Readonly<Record<string, readonly string[]>>, idMap: ReadonlyMap<string, number>): FastConceptMatcher {
  const asciiWordMap = new Map<string, LexiconHit[]>();
  const asciiPhraseMap = new Map<string, LexiconHit[]>();
  const cjkMap = new Map<string, LexiconHit[]>();
  let maxCjkLen = 1;
  let maxPhraseWords = 1;

  for (const [concept, aliases] of Object.entries(table)) {
    const id = idMap.get(concept)!;
    const allTerms = [concept, ...aliases];
    for (const rawTerm of allTerms) {
      const normalized = rawTerm.toLowerCase().replace(/[-_]+/g, " ").trim();
      if (!normalized) continue;
      const weight = normalized.length === 1 ? 0.57 : 1.0;
      if (isAsciiText(normalized)) {
        const parts = normalized.split(/\s+/);
        if (parts.length === 1) {
          const word = parts[0]!;
          pushHit(asciiWordMap, word, id, weight);
          const stemmed = stemAsciiWord(word);
          if (stemmed !== word && stemmed.length >= 3) {
            pushHit(asciiWordMap, stemmed, id, weight * 0.96);
          }
          if (word.endsWith("e") && word.length >= 4) {
            pushHit(asciiWordMap, `${word.slice(0, -1)}ing`, id, weight);
            pushHit(asciiWordMap, `${word.slice(0, -1)}ed`, id, weight);
          }
        } else {
          if (parts.length > maxPhraseWords) maxPhraseWords = parts.length;
          pushHit(asciiPhraseMap, parts.join(" "), id, weight);
        }
      } else {
        if (normalized.length > maxCjkLen) maxCjkLen = normalized.length;
        pushHit(cjkMap, normalized, id, weight);
      }
    }
  }

  return { asciiWordMap, asciiPhraseMap, cjkMap, maxCjkLen, maxPhraseWords };
}

export const ACTION_MATCHER = buildMatcher(ACTION_CONCEPTS, ACTION_INDEX);
export const OBJECT_MATCHER = buildMatcher(OBJECT_CONCEPTS, OBJECT_INDEX);
export const SERVER_MATCHER = buildMatcher(SERVER_CONCEPTS, SERVER_INDEX);

export function isCjkCharCode(code: number): boolean {
  return (code >= 0x3400 && code <= 0x9fff) || (code >= 0xf900 && code <= 0xfaff);
}

export function isAsciiAlnum(code: number): boolean {
  return (code >= 97 && code <= 122) || (code >= 48 && code <= 57);
}

export function normalizeQueryFast(input: string): string {
  let needsNfkc = false;
  for (let i = 0; i < input.length; i++) {
    const code = input.charCodeAt(i);
    if (code >= 0xff00 || code === 0x2019 || code === 0x2018 || (code >= 0x00c0 && code < 0x3400)) {
      needsNfkc = true;
      break;
    }
  }
  const base = needsNfkc ? input.normalize("NFKC").replace(/[\u2018\u2019]/g, "'") : input;
  let out = "";
  let prevLower = false;
  for (let i = 0; i < base.length; i++) {
    const code = base.charCodeAt(i);
    if (code >= 65 && code <= 90) {
      if (prevLower) out += " ";
      out += String.fromCharCode(code + 32);
      prevLower = false;
    } else {
      out += base[i]!;
      prevLower = code >= 97 && code <= 122;
    }
  }
  return out;
}

export function detectConceptScores(
  normalizedText: string,
  matcher: FastConceptMatcher,
  outWeights: Float32Array,
  dynamicMap?: ReadonlyMap<string, number>,
): number {
  outWeights.fill(0);
  let hitCount = 0;
  const asciiWords: string[] = [];
  const len = normalizedText.length;
  let i = 0;

  while (i < len) {
    const code = normalizedText.charCodeAt(i);
    if (isAsciiAlnum(code)) {
      const start = i;
      i++;
      while (i < len && isAsciiAlnum(normalizedText.charCodeAt(i))) i++;
      const word = normalizedText.slice(start, i);
      asciiWords.push(word);
      const direct = matcher.asciiWordMap.get(word);
      if (direct) {
        for (let h = 0; h < direct.length; h++) {
          const hit = direct[h]!;
          if (outWeights[hit.id] === 0) hitCount++;
          if (hit.weight > outWeights[hit.id]!) outWeights[hit.id] = hit.weight;
        }
      } else {
        const stem = stemAsciiWord(word);
        if (stem !== word) {
          const stemHits = matcher.asciiWordMap.get(stem);
          if (stemHits) {
            for (let h = 0; h < stemHits.length; h++) {
              const hit = stemHits[h]!;
              if (outWeights[hit.id] === 0) hitCount++;
              if (hit.weight > outWeights[hit.id]!) outWeights[hit.id] = hit.weight;
            }
          }
        }
      }
      if (dynamicMap) {
        const dynId = dynamicMap.get(word);
        if (dynId !== undefined) {
          if (outWeights[dynId] === 0) hitCount++;
          if (1.0 > outWeights[dynId]!) outWeights[dynId] = 1.0;
        }
      }
    } else if (isCjkCharCode(code)) {
      const start = i;
      i++;
      while (i < len && isCjkCharCode(normalizedText.charCodeAt(i))) i++;
      const maxSpan = matcher.maxCjkLen;
      for (let pos = start; pos < i; pos++) {
        const upper = Math.min(i, pos + maxSpan);
        for (let end = upper; end > pos; end--) {
          const sub = normalizedText.slice(pos, end);
          const hits = matcher.cjkMap.get(sub);
          if (hits) {
            for (let h = 0; h < hits.length; h++) {
              const hit = hits[h]!;
              if (outWeights[hit.id] === 0) hitCount++;
              if (hit.weight > outWeights[hit.id]!) outWeights[hit.id] = hit.weight;
            }
          }
        }
      }
    } else {
      i++;
    }
  }

  if (matcher.maxPhraseWords > 1 && asciiWords.length > 1) {
    for (let pos = 0; pos < asciiWords.length; pos++) {
      const upper = Math.min(asciiWords.length, pos + matcher.maxPhraseWords);
      let phrase = asciiWords[pos]!;
      for (let end = pos + 1; end < upper; end++) {
        phrase = `${phrase} ${asciiWords[end]!}`;
        const hits = matcher.asciiPhraseMap.get(phrase);
        if (hits) {
          for (let h = 0; h < hits.length; h++) {
            const hit = hits[h]!;
            if (outWeights[hit.id] === 0) hitCount++;
            if (hit.weight > outWeights[hit.id]!) outWeights[hit.id] = hit.weight;
          }
        }
      }
    }
  }

  return hitCount;
}
