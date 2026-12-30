import { type ServerSentEvent } from '../../shared/api/streaming';
import type { useI18n } from '../../shared/i18n';
import { type ComponentType, type MutableRefObject, type ReactNode, type RefObject } from 'react';
import type { z } from 'zod';
import type { agentEditConfigSchema } from './agentConfig';
import { type AgentModelDraft } from './agents/model-effort';

export type AgentModelInput = AgentModelDraft;

export type ManagedAgentSection =
  | 'quickstart'
  | 'agents'
  | 'sessions'
  | 'observability'
  | 'deployments'
  | 'environments'
  | 'credential-vaults'
  | 'memory-stores'
  | 'dreams';

export type IconComponent = ComponentType<{ className?: string; 'aria-hidden'?: boolean }>;

export type I18nMsg = ReturnType<typeof useI18n>['msg'];

export type TemplateTag = {
  label: string;
  icon: IconComponent;
  tone: string;
};

export type AgentTemplate = {
  id: string;
  slug: string;
  title: string;
  body: string;
  prompt: string;
  tags?: TemplateTag[];
};

export type CodeFormat = 'YAML' | 'JSON';

export type AgentPanelTab = 'config' | 'preview';

export type AgentApiResponse = {
  id: string;
  archived_at: string | null;
  created_at: string;
  description: string | null;
  mcp_servers: unknown[];
  metadata: Record<string, string>;
  model: string | { id?: string; speed?: string; effort?: string | { type?: string } | null };
  multiagent: unknown | null;
  name: string;
  skills: unknown[];
  system: string | null;
  tools: Array<Record<string, unknown>>;
  type: 'agent';
  updated_at: string;
  version: number;
};

export type AgentPageResponse = {
  data: AgentApiResponse[];
  next_page: string | null;
  total_count?: number;
};

export type AgentDetailTab = 'config' | 'sessions' | 'deployments' | 'observability';

export type AgentDetailVersionFilter = number | null;

export type AgentDetailStatusFilter = 'all' | 'active' | 'idle' | 'running' | 'terminated' | 'rescheduling';

export type AgentDetailCreatedFilter = 'all_time' | 'today' | 'last_hour' | 'last_day' | 'last_7_days' | 'last_30_days';

export type AgentDetailSessionFilters = {
  created: AgentDetailCreatedFilter;
  version: AgentDetailVersionFilter;
  deploymentId: string;
  status: AgentDetailStatusFilter;
  cursor: PageCursor;
};

export type AgentDetailDeploymentFilters = {
  cursor: PageCursor;
};

export type AnalyticsMetricBucket = {
  value?: unknown;
  total?: unknown;
  p50?: unknown;
  p95?: unknown;
  count?: unknown;
  [key: string]: unknown;
};

export type AgentSessionAnalyticsOverview = {
  sessions_count?: number | AnalyticsMetricBucket;
  error_rate?: number | AnalyticsMetricBucket;
  input_tokens?: AnalyticsMetricBucket;
  output_tokens?: AnalyticsMetricBucket;
  duration?: AnalyticsMetricBucket;
  active_time?: AnalyticsMetricBucket;
  input_tokens_per_session?: AnalyticsMetricBucket;
  output_tokens_per_session?: AnalyticsMetricBucket;
  turns_per_session?: AnalyticsMetricBucket;
  tool_call_counts?: Record<string, unknown>;
  stop_reason_counts?: Record<string, unknown>;
  data_as_of?: string | null;
  [key: string]: unknown;
};

export type AgentSessionAnalyticsTimeseries = {
  data?: Array<Record<string, unknown>>;
  data_points?: Array<Record<string, unknown>>;
  [key: string]: unknown;
};

export type AgentUpdateInput = {
  version: number;
  name: string;
  description: string | null;
  model: AgentModelInput;
  system: string | null;
  tools: unknown[];
  mcp_servers: unknown[];
  skills: unknown[];
  metadata: Record<string, unknown>;
  multiagent: unknown | null;
};

export type ManagedEntitySection = Exclude<ManagedAgentSection, 'quickstart' | 'agents' | 'dreams' | 'observability'>;

export type PageResponse<T> = {
  data: T[];
  next_page: string | null;
  prefixes?: unknown[];
  total_count?: number;
};

export type PageCursor = string | null;

export type AgentLoadMode = 'list' | 'search' | 'retrieve';

export type AgentCreatedFilter = 'all' | 'last7' | 'last30' | 'custom';

export type AgentStatusFilter = 'active' | 'all';

export type AgentFilterMenu = 'created' | 'status';

export type AgentListFilters = {
  created: AgentCreatedFilter;
  status: AgentStatusFilter;
};

export type SessionSortBy = 'updated_at' | 'created_at';

export type ManagedEntityListFilters = {
  agentId?: string;
  created?: AgentDetailCreatedFilter;
  deploymentId?: string;
  includeArchived?: boolean;
  limit?: number;
  sortBy?: SessionSortBy;
  status?: 'active' | 'paused' | 'all';
  statuses?: string[];
};

export type AgentSearchResponse = AgentPageResponse & {
  truncated?: boolean;
};

export type SessionApiResponse = {
  metadata?: Record<string, string>;
  id: string;
  agent: unknown;
  archived_at: string | null;
  budget?: unknown;
  created_at: string;
  deployment_id?: string | null;
  environment_id: string;
  resources: SessionResourceApiResponse[];
  stats?: unknown;
  status: string;
  title?: string | null;
  type: 'session';
  updated_at: string;
  usage?: unknown;
  vault_ids?: unknown;
};

export type DeploymentApiResponse = {
  id: string;
  agent: unknown;
  archived_at: string | null;
  budget?: unknown;
  created_at: string;
  description?: string | null;
  environment_id: string;
  initial_events?: unknown;
  name: string;
  paused_reason?: unknown;
  resources?: unknown;
  schedule?: unknown;
  status: string;
  type: 'deployment';
  updated_at: string;
  vault_ids?: unknown;
};

export type EnvironmentApiResponse = {
  metadata?: Record<string, string>;
  id: string;
  archived_at: string | null;
  config: unknown;
  created_at: string;
  description: string;
  name: string;
  scope: string;
  state: string;
  type: 'environment';
  updated_at: string;
};

export type VaultApiResponse = {
  id: string;
  archived_at: string | null;
  created_at: string;
  display_name: string;
  type: 'vault';
  updated_at: string;
};

export type MemoryStoreApiResponse = {
  id: string;
  archived_at: string | null;
  created_at: string;
  description: string;
  name: string;
  type: 'memory_store';
  updated_at: string;
};

export type ManagedEntityApiResponse =
  SessionApiResponse | DeploymentApiResponse | EnvironmentApiResponse | VaultApiResponse | MemoryStoreApiResponse;

export type VaultCredentialApiResponse = {
  id: string;
  archived_at: string | null;
  auth?: unknown;
  created_at: string;
  display_name: string;
  metadata?: unknown;
  type: 'vault_credential';
  updated_at: string;
  vault_id: string;
};

export type EnvOAuthProviderApiResponse = {
  enabled: boolean;
  logo_url?: string;
  configured: boolean;
  id: string;
  name: string;
  builtin: boolean;
  authorize_endpoint: string;
  token_endpoint: string;
  scope: string;
  default_secret_name: string;
  default_allowed_hosts: string[] | null;
};

export type MemoryApiResponse = {
  id: string;
  content?: string | null;
  content_sha256?: string | null;
  content_size_bytes?: number | null;
  created_at: string;
  memory_store_id: string;
  memory_version_id?: string | null;
  path: string;
  type: 'memory' | 'memory_prefix';
  updated_at?: string;
};

export type MemoryViewMode = 'preview' | 'source';

export type MemoryBranchState = {
  loading: boolean;
  error: string | null;
  data: MemoryApiResponse[];
  prefixes: string[];
};

export type MemoryTreeNode =
  | {
      type: 'folder';
      path: string;
      label: string;
      depth: number;
      expanded: boolean;
      loading: boolean;
      error: string | null;
    }
  | { type: 'memory'; memory: MemoryApiResponse; label: string; depth: number };

export type DeploymentRunApiResponse = {
  id: string;
  created_at: string;
  deployment_id: string;
  error?: unknown;
  session_id?: string | null;
  trigger_context?: { type: 'manual' } | { type: 'schedule'; scheduled_at: string } | null;
  type: 'deployment_run';
};

export type EnvironmentWorkApiResponse = {
  id: string;
  created_at: string;
  environment_id: string;
  metadata?: unknown;
  status?: string;
  type: 'environment_work';
  updated_at?: string;
};

export type SessionResourceApiResponse = {
  name?: string;
  memory_store_id?: string;
  id?: string;
  created_at?: string;
  file_id?: string;
  mount_path?: string;
  type?: string;
  [key: string]: unknown;
};

export type FileMetadataApiResponse = {
  id: string;
  created_at: string;
  downloadable?: boolean;
  filename: string;
  mime_type: string;
  scope?: unknown;
  size_bytes: number;
  type: 'file';
};

export type FileMetadataPageResponse = {
  data: FileMetadataApiResponse[];
  first_id?: string | null;
  has_more: boolean;
  last_id?: string | null;
};

export type SessionThreadAgentSnapshot = Partial<Pick<AgentApiResponse, 'id' | 'name' | 'version' | 'model'>>;

export type SessionThreadApiResponse = {
  id: string;
  agent?: SessionThreadAgentSnapshot;
  archived_at?: string | null;
  created_at: string;
  parent_thread_id?: string | null;
  status?: string;
  type: string;
  updated_at?: string;
};

export type SessionMessageContentBlock =
  { type: 'text'; text: string } | { type: 'image'; source: { type: 'file'; file_id: string } };

export type QuickstartSessionEvent = Record<string, unknown>;

export type SessionToolConfirmationInput = {
  toolUseId: string;
  result: 'allow' | 'deny';
  denyMessage?: string | null;
  answers?: Record<string, unknown>;
  customTool?: boolean;
  sessionThreadId?: string;
};

export type SessionDetailEventCache = {
  events: QuickstartSessionEvent[];
  syncedThrough: PageCursor;
  historyComplete: boolean;
};

export type SessionDetailDeltaFrame = {
  message: QuickstartSessionEvent;
  frames: QuickstartSessionEvent[];
  omittedFrames?: number;
};

export type SessionDetailDeltaFrames = Record<string, SessionDetailDeltaFrame>;

export type SessionEventCachePatch = Partial<Omit<SessionDetailEventCache, 'events'>>;

export type QuickstartStreamEvent = ServerSentEvent<Record<string, unknown>>;

export type SessionEventUsage = {
  input: number;
  output: number;
  input_tokens: number;
  output_tokens: number;
  cache_read_input_tokens: number;
  cache_creation_input_tokens: number;
};

export type SessionTraceView = 'transcript' | 'debug';

export type SessionTraceDisplayKind = 'prose' | 'command' | 'json' | 'log' | 'metric' | 'status' | 'thinking';

export type SessionTraceFamily =
  | 'user'
  | 'agent'
  | 'subagent'
  | 'tool_use'
  | 'tool_result'
  | 'model'
  | 'outcome'
  | 'thread'
  | 'result'
  | 'status'
  | 'error'
  | 'system'
  | 'env'
  | 'span';

export type SessionTraceBuildOptions = {
  platformTranscriptFiltering?: boolean;
  interruptedModelRequestIds?: ReadonlySet<string>;
};

export type SessionTraceEntry = {
  id: string;
  type: string;
  family: SessionTraceFamily;
  label: string;
  preview: string;
  displayText: string;
  displayKind: SessionTraceDisplayKind;
  event: QuickstartSessionEvent;
  resultEvent?: QuickstartSessionEvent;
  confirmationEvent?: QuickstartSessionEvent;
  createdAtMs: number;
  relativeTime: string;
  rawEventId: string;
  searchText: string;
  isError: boolean;
  state?: SessionExecutionState;
};

export type DisplayEventType =
  | 'user'
  | 'agent'
  | 'thinking'
  | 'tool_use'
  | 'result'
  | 'root'
  | 'status_rescheduled'
  | 'status_running'
  | 'status_idle'
  | 'status_terminated'
  | 'interrupt'
  | 'model_request'
  | 'outcome'
  | 'thread'
  | 'subagent'
  | 'error'
  | 'system_message'
  | 'unknown';

export type DisplayEvent = {
  id: string;
  type: DisplayEventType;
  rawType: string;
  label: string;
  content: string;
  event: QuickstartSessionEvent;
  isStreaming: boolean;
  isError: boolean;
  createdAtMs: number;
  processedAtMs: number;
  relativeTime: string;
};

export type TranscriptEntryKind =
  'idle_gap' | 'outcome' | 'tool_call' | 'tool_batch' | 'message' | 'status' | 'passthrough';

export type ToolLifecycle =
  'running' | 'awaiting_approval' | 'awaiting_result' | 'completed' | 'failed' | 'denied' | 'interrupted';

export type SessionExecutionState =
  | ToolLifecycle
  | 'stopping'
  | 'stopped'
  | 'queued'
  | 'awaiting_action'
  | 'budget_reached'
  | 'rescheduled'
  | 'terminated';

export type BaseSessionEventEntry = {
  id: string;
  kind: TranscriptEntryKind | 'debug';
  displayEvent: DisplayEvent;
  traceEntry: SessionTraceEntry;
  event: QuickstartSessionEvent;
  type: string;
  rawEventId: string;
  createdAtMs: number;
  processedAtMs: number;
  relativeTime: string;
  searchText: string;
  isError: boolean;
  turnId?: string;
  bracketOpen?: boolean;
  bracketEndMs?: number;
};

export type IdleGapEntry = {
  id: string;
  kind: 'idle_gap';
  durationMs: number;
  createdAtMs: number;
  processedAtMs: number;
  relativeTime: string;
  searchText: string;
  isError: false;
};

export type ToolCallEntry = BaseSessionEventEntry & {
  kind: 'tool_call';
  name: string;
  inputPreview: string;
  resultEvent?: QuickstartSessionEvent;
  confirmationEvent?: QuickstartSessionEvent;
  usage: SessionEventUsage;
  inferenceMs: number;
  executionMs?: number;
  lifecycle: ToolLifecycle;
  bracketId: string;
  bracketStartMs?: number;
};

export type ToolBatchEntry = Omit<BaseSessionEventEntry, 'kind'> & {
  kind: 'tool_batch';
  calls: ToolCallEntry[];
  toolCounts: Array<{ name: string; count: number }>;
  usage: SessionEventUsage;
  inferenceMs: number;
  executionMs?: number;
  lifecycle: ToolLifecycle;
  bracketStartMs?: number;
};

export type DisplayEventEntry = BaseSessionEventEntry & {
  kind: 'message' | 'status' | 'passthrough' | 'outcome' | 'debug';
  usage: SessionEventUsage;
  inferenceMs: number;
  executionMs?: number;
  inProgress?: boolean;
  outcomeStatus?: string;
  outcomeIteration?: number;
  durationMs?: number;
  bracketId?: string;
  bracketStartMs?: number;
};

export type ModelBracketTargetEntry = DisplayEventEntry | ToolCallEntry;

export type ModelRequestBracket = {
  startId: string;
  startMs: number;
  softEndMs?: number;
  endMeta?: ModelRequestBracketMeta;
  entries: ModelBracketTargetEntry[];
};

export type ModelRequestBracketMeta = {
  startId: string;
  startMs: number;
  inferenceMs: number;
  usage: SessionEventUsage;
};

export type SessionEventListEntry = IdleGapEntry | ToolCallEntry | ToolBatchEntry | DisplayEventEntry;

export type MemoryAttachAccess = 'read_write' | 'read_only';

export type MemoryAttachFormValue = {
  memoryStoreId: string;
  access: MemoryAttachAccess;
  instructions: string;
  mountPath?: string;
};

export type ManagedEntityFormValues = {
  originalSessionTitle?: string | null;
  name: string;
  description: string;
  agentId: string;
  environmentId: string;
  initialMessage: string;
  triggerType: '' | 'manual' | 'schedule';
  cronExpression: string;
  timezone: string;
  vaultIds: string[];
  memoryAttaches: MemoryAttachFormValue[];
  fileResources: SessionFileResourceFormValue[];
  gitResources: GitRepositoryResourceFormValue[];
  originalResources: SessionResourceApiResponse[];
  resourcesChanged: boolean;
  /** Budget cap in USD dollars as typed; empty string means no budget. */
  budgetUsd: string;
  originalBudgetUsd: string;
};

export type GitRepositoryResourceFormValue = {
  url: string;
  authorizationToken: string;
  checkoutType: '' | 'branch' | 'commit';
  checkoutValue: string;
  mountPath: string;
};

export type SessionFileResourceFormValue = {
  fileId: string;
  mountPath: string;
};

export type EntityOption = {
  id: string;
  label: string;
  icon?: ReactNode;
  secondary?: string;
  /** Absolute created timestamp for vault pickers (CMA-aligned). */
  createdAt?: string;
};

export type AgentReferenceInput = {
  type: 'agent';
  id: string;
  version: number;
};

export type SelfAgentReferenceInput = {
  type: 'self';
};

export type SubagentReference = AgentReferenceInput | SelfAgentReferenceInput;

export type AgentDelegationInput =
  | { type: 'disabled' }
  | {
      type: 'enabled';
      inline_agents?: { type: 'enabled' | 'disabled' };
      predefined_agents?: SubagentReference[];
    };

export type AgentMultiagentInput =
  | { type: 'coordinator'; agents: SubagentReference[] }
  | {
      type: 'multiagent_20261001';
      subagents?: AgentDelegationInput;
      workflows?: AgentDelegationInput;
      advisor?: { type: 'disabled' } | { type: 'enabled'; model: string };
    };

export type AgentSkillInput = {
  type: 'anthropic' | 'custom';
  skill_id: string;
  version?: string;
};

export type CreateAgentInput = {
  name: string;
  description?: string | null;
  model: AgentModelInput;
  system?: string | null;
  mcp_servers: unknown[];
  tools: Array<Record<string, unknown>>;
  skills: unknown[];
  metadata?: Record<string, string>;
  multiagent?: AgentMultiagentInput | null;
};

export type AgentEditConfig = z.infer<typeof agentEditConfigSchema>;

export type CredentialTokenEndpointAuthType = 'none' | 'client_secret_post' | 'client_secret_basic';

export type CustomOAuthProvider = {
  name: string;
  authorize_endpoint: string;
  token_endpoint: string;
  scope: string;
  client_id?: string;
  client_secret?: string;
};

export type CredentialFormValues = {
  displayName: string;
  /** Empty until the user picks a type in the create dialog (CMA progressive form). */
  authType: '' | 'static_bearer' | 'environment_variable' | 'mcp_oauth' | 'env_oauth';
  mcpServerUrl: string;
  token: string;
  secretName: string;
  secretValue: string;
  /** Environment variable credential networking (CMA limited / unrestricted). */
  networkType: 'limited' | 'unrestricted';
  allowedHostsText: string;
  injectHeader: boolean;
  injectBody: boolean;
  refreshToken: string;
  refreshTokenEndpoint: string;
  refreshClientId: string;
  refreshClientSecret: string;
  refreshAuthType: CredentialTokenEndpointAuthType;
  oauthClientId: string;
  oauthClientSecret: string;
  envOAuthProviderId: string;
  envOAuthCustomProvider: CustomOAuthProvider | null;
  envOAuthClientSecretSaved: boolean;
  envOAuthManualToken: string;
};

export type MemoryFormValues = {
  path: string;
  content: string;
};

export type QuickstartQuestion = {
  id?: string;
  header: string;
  question: string;
  multiSelect: boolean;
  options: Array<{ label: string; description: string }>;
};

export type SessionThreadHint = { id: string; name: string };

export type HighlightLanguage =
  'bash' | 'bash-yaml' | 'javascript' | 'json' | 'plaintext' | 'python' | 'typescript' | 'yaml';

export type ResourceConfig = {
  section: Exclude<ManagedAgentSection, 'quickstart' | 'dreams' | 'observability'>;
  title: string;
  description: string;
  createLabel?: string;
  searchPrefix?: string;
  searchPlaceholder: string;
  filters: string[];
  columns: string[];
  emptyTitle: string;
  emptyBody?: string;
  emptyIcon: IconComponent;
  rows?: Array<Record<string, ReactNode>>;
};

export type EventsTabProps = {
  emptyState?: ReactNode;
  activeLane: string;
  archivedLaneCount: number;
  autoScroll?: boolean;
  childLoading: boolean;
  composer?: ReactNode;
  defaultScrollPosition?: 'start' | 'end';
  entries: SessionEventListEntry[];
  events: QuickstartSessionEvent[];
  filteredEntries: SessionEventListEntry[];
  hasFilter: boolean;
  hoveredEventId?: string | null;
  inspector: ReactNode;
  initiallyShowInspector?: boolean;
  inspectorOpen: boolean;
  isMultiAgent: boolean;
  lanes: SessionDetailLane[];
  openModelRequest: QuickstartSessionEvent | null;
  pendingAction?: ReactNode;
  outputFiles?: (children: ReactNode) => ReactNode;
  onClearFilters: () => void;
  onCopyAll: () => void;
  onCloseInspector: () => void;
  onHoverEvent?: (entryId: string | null) => void;
  onJumpToLatest?: () => void;
  onOpenInspector: () => void;
  onQueryChange: (value: string) => void;
  onSelectEntry: (entryId: string | null) => void;
  onSelectLane: (laneId: string, targetEntryId?: string | null) => void;
  onThreadClick: (threadId: string, processedAtMs: number, eventType: string) => void;
  onTimelineSeek: (entryId: string | null) => void;
  onToggleArchivedLanes: (nextPressed: boolean) => void;
  query: string;
  scrollerRef: RefObject<HTMLDivElement | null>;
  selectedEntry: SessionEventListEntry | null;
  selectedEntryId: string | null;
  sentMessageVersion: number;
  showArchivedLanes: boolean;
  suppressScrollSeekUntilRef: MutableRefObject<number>;
  threadNameById: Map<string, string>;
  timeline: SessionTimelineLane[];
  timelineVisibleIds?: Set<string>;
  traceStartMs: number;
  transcriptControllerRef?: MutableRefObject<{
    scrollToEntryId: (entryId: string, align?: 'center' | 'start' | 'auto') => boolean;
    getVisibleRowIds: () => Set<string> | null;
  } | null>;
};

export type SessionDetailSummaryChip = {
  key: string;
  icon: IconComponent;
  copyValue?: string;
  tooltip?: string;
  value: string;
};

export type SessionDetailLane = {
  id: string;
  agent?: SessionThreadAgentSnapshot;
  label: string;
  group?: string;
  archived?: boolean;
  isMain?: boolean;
};

export type SessionDetailLaneState = {
  lanes: SessionDetailLane[];
  threadNameById: Map<string, string>;
  laneIdByThreadId: Map<string, string>;
  archivedLaneCount: number;
  isMultiAgent: boolean;
};

export type SessionTimelineLane = SessionDetailLane & {
  items: SessionTimelineItem[];
};

export type SessionTimelineItem = {
  id: string;
  rowId: string;
  selectionId?: string;
  type: DisplayEventType;
  label: string;
  preview: string;
  relativeTime: string;
  processedAtMs: number;
  durationMs: number;
  open?: boolean;
  threadMessage?: {
    direction: 'sent' | 'received';
    laneId: string;
  };
};

export type SessionTimelineTick = SessionTimelineItem & {
  lane: SessionTimelineLane;
  leftPct: number;
  widthPct: number;
  ms: number;
};

export type TimelinePickOptions = {
  laneId?: string;
  includeIdle?: boolean;
  maxDistancePct?: number;
  visibleIds?: Set<string>;
};

export type EnvironmentPackageRow = {
  manager: string;
  value: string;
};

export type EnvironmentMetadataRow = {
  key: string;
  value: string;
};

export type EnvironmentEditValues = {
  name: string;
  description: string;
  networkType: 'unrestricted' | 'limited';
  allowMcpServers: boolean;
  allowPackageManagers: boolean;
  allowedHostsText: string;
  packages: EnvironmentPackageRow[];
  metadataRows: EnvironmentMetadataRow[];
  initScript: string;
  environmentRows: EnvironmentMetadataRow[];
  resources: EnvironmentResourceValues;
};

export type EnvironmentResourceValues = { cpu: string; memory: string; disk: string };
