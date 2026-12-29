import { getConsoleRequestContext, getScopeSignal, reportApiAuthFailure, type ApiError } from './client';

export type Uploadable = File | Blob;

type AnthropicHeaderValue = string | null;
type AnthropicHeaders = Record<string, AnthropicHeaderValue>;

type AnthropicRequestContext = {
  organizationUuid?: string;
  workspaceId?: string;
};

type PageLike<T> = {
  data?: T[];
  has_more?: boolean;
  first_id?: string | null;
  last_id?: string | null;
  next_page?: string | null;
  prefixes?: unknown[];
  total_count?: unknown;
  body?: {
    total_count?: unknown;
  };
};

export type AnthropicPageResponse<T> = {
  data: T[];
  has_more: boolean;
  first_id?: string | null;
  last_id?: string | null;
  next_page?: string | null;
  prefixes?: unknown[];
  total_count?: number;
};

type BetaHeader =
  'files-api-2025-04-14' | 'message-batches-2024-09-24' | 'skills-2025-10-02' | 'managed-agents-2026-04-01';

type FetchRequestOptions = {
  method: 'GET' | 'POST' | 'PATCH' | 'DELETE';
  path: string;
  beta?: BetaHeader;
  query?: Record<string, unknown>;
  body?: unknown;
  formData?: FormData;
  workspaceId?: string;
  signal?: AbortSignal;
  rawResponse?: boolean;
  includeBetaQuery?: boolean;
};

const FILES_BETA: BetaHeader = 'files-api-2025-04-14';
const BATCHES_BETA: BetaHeader = 'message-batches-2024-09-24';
const SKILLS_BETA: BetaHeader = 'skills-2025-10-02';
const MANAGED_AGENTS_BETA: BetaHeader = 'managed-agents-2026-04-01';

export function anthropicBaseURL() {
  if (typeof window !== 'undefined' && window.location.origin) {
    return window.location.origin;
  }
  return 'http://127.0.0.1';
}

export function setAnthropicClientForTest(_client: unknown) {}

export function anthropicRequestHeaders(context: AnthropicRequestContext = {}): AnthropicHeaders {
  const activeContext = { ...getConsoleRequestContext() };
  if (context.organizationUuid !== undefined) {
    activeContext.organizationUuid = context.organizationUuid;
  }
  if (context.workspaceId !== undefined) {
    activeContext.workspaceId = context.workspaceId;
  }
  const headers: AnthropicHeaders = {
    'x-api-key': null,
    authorization: null,
  };
  if (activeContext.organizationUuid) {
    headers['x-organization-uuid'] = activeContext.organizationUuid;
  }
  if (activeContext.workspaceId) {
    headers['x-workspace-id'] = activeContext.workspaceId;
  }
  if (activeContext.csrfToken) {
    headers['x-csrf-token'] = activeContext.csrfToken;
  }
  return headers;
}

export function toPlainPage<T>(page: PageLike<T>): AnthropicPageResponse<T> {
  const response: AnthropicPageResponse<T> = {
    data: page.data ?? [],
    has_more: page.has_more ?? Boolean(page.next_page),
  };
  if ('first_id' in page) {
    response.first_id = page.first_id ?? null;
  }
  if ('last_id' in page) {
    response.last_id = page.last_id ?? null;
  }
  if ('next_page' in page) {
    response.next_page = page.next_page ?? null;
  }
  if ('prefixes' in page) {
    response.prefixes = page.prefixes ?? [];
  }
  const totalCount = finiteCount(page.total_count) ?? finiteCount(page.body?.total_count);
  if (totalCount !== undefined) {
    response.total_count = totalCount;
  }
  return response;
}

function finiteCount(value: unknown) {
  return typeof value === 'number' && Number.isFinite(value) && value >= 0 ? value : undefined;
}

function objectRecord(value: unknown): Record<string, unknown> {
  return value && typeof value === 'object' && !Array.isArray(value) ? (value as Record<string, unknown>) : {};
}

function stringValue(value: unknown) {
  return typeof value === 'string' && value ? value : null;
}

function splitBetaHeader(params: Record<string, unknown> | undefined, defaultBeta?: BetaHeader) {
  const extraBetas: string[] = [];
  const query: Record<string, unknown> = {};
  if (params) {
    for (const [key, value] of Object.entries(params)) {
      if (key === 'betas') {
        if (Array.isArray(value)) {
          for (const entry of value) {
            if (typeof entry === 'string' && entry) extraBetas.push(entry);
          }
        }
        continue;
      }
      if (value !== undefined) {
        query[key] = value;
      }
    }
  }
  const betas = [...extraBetas, ...(defaultBeta ? [defaultBeta] : [])];
  const uniqueBetas = [...new Set(betas)];
  return {
    betaHeader: uniqueBetas.length ? uniqueBetas.join(',') : undefined,
    query,
  };
}

function appendQueryEntry(searchParams: URLSearchParams, key: string, value: unknown) {
  if (value === undefined || value === null) return;
  if (Array.isArray(value)) {
    const arrayKey = key.endsWith('[]') ? key : `${key}[]`;
    for (const entry of value) {
      if (entry !== undefined && entry !== null) {
        searchParams.append(arrayKey, String(entry));
      }
    }
    return;
  }
  searchParams.append(key, String(value));
}

function buildRequestUrl(path: string, query: Record<string, unknown>, includeBetaQuery: boolean) {
  const searchParams = new URLSearchParams();
  if (includeBetaQuery) {
    searchParams.set('beta', 'true');
  }
  for (const [key, value] of Object.entries(query)) {
    appendQueryEntry(searchParams, key, value);
  }
  const suffix = searchParams.toString();
  if (!suffix) return path;
  return path.includes('?') ? `${path}&${suffix}` : `${path}?${suffix}`;
}

function buildRequestHeaders(
  workspaceId: string | undefined,
  betaHeader: string | undefined,
  hasJsonBody: boolean,
  rawResponse: boolean,
) {
  const headers = new Headers();
  headers.set('anthropic-version', '2023-06-01');
  if (!rawResponse) {
    headers.set('accept', 'application/json');
  }
  if (hasJsonBody) {
    headers.set('content-type', 'application/json');
  }
  if (betaHeader) {
    headers.set('anthropic-beta', betaHeader);
  }
  const scopedHeaders = anthropicRequestHeaders({ workspaceId });
  for (const [key, value] of Object.entries(scopedHeaders)) {
    if (value !== null) {
      headers.set(key, value);
    }
  }
  return headers;
}

async function parseErrorResponse(response: Response): Promise<ApiError> {
  let payload: Record<string, unknown> = {};
  let fallbackMessage = response.statusText || 'Request failed';
  try {
    const text = await response.text();
    if (text) {
      try {
        payload = objectRecord(JSON.parse(text));
      } catch {
        fallbackMessage = text;
      }
    }
  } catch {
    payload = {};
  }
  const nestedError = objectRecord(payload.error);
  const code =
    stringValue(nestedError.code) ??
    stringValue(payload.code) ??
    stringValue(nestedError.type) ??
    stringValue(payload.type) ??
    'request_failed';
  const message = stringValue(nestedError.message) ?? stringValue(payload.message) ?? fallbackMessage;
  return {
    status: response.status,
    code,
    message,
  };
}

function splitBodyBetas(body: Record<string, unknown>, defaultBeta?: BetaHeader) {
  const { betaHeader, query } = splitBetaHeader(body, defaultBeta);
  return { betaHeader, payload: query };
}

function prepareApiRequest(options: FetchRequestOptions) {
  const isBodyObject = options.body !== undefined && options.body !== null && typeof options.body === 'object';
  const { betaHeader: queryBeta, query } = splitBetaHeader(options.query, options.beta);
  const bodySplit = isBodyObject && !options.formData ? splitBodyBetas(options.body as Record<string, unknown>) : null;
  const mergedBeta = [bodySplit?.betaHeader, queryBeta].filter(Boolean).join(',') || undefined;
  const includeBetaQuery = options.includeBetaQuery ?? Boolean(options.beta);
  const url = buildRequestUrl(options.path, query, includeBetaQuery);
  const hasJsonBody = !options.formData && options.body !== undefined;
  const headers = buildRequestHeaders(options.workspaceId, mergedBeta, hasJsonBody, Boolean(options.rawResponse));
  const body = options.formData
    ? options.formData
    : hasJsonBody
      ? JSON.stringify(bodySplit?.payload ?? options.body)
      : undefined;
  return { url, headers, body };
}

function isEmptyAcceptedResponse(response: Response) {
  if (response.status !== 204 && response.status !== 202) {
    return false;
  }
  const contentLength = response.headers.get('content-length');
  const contentType = response.headers.get('content-type') ?? '';
  return contentLength === '0' || !contentType.includes('json');
}

async function apiRequest<T>(options: FetchRequestOptions): Promise<T> {
  const scopeSignal = getScopeSignal();
  const context = getConsoleRequestContext();
  const combinedSignal = options.signal ? AbortSignal.any([options.signal, scopeSignal]) : scopeSignal;
  const { url, headers, body } = prepareApiRequest(options);

  let response: Response;
  try {
    response = await fetch(url, {
      method: options.method,
      headers,
      credentials: 'include',
      signal: combinedSignal,
      ...(body !== undefined ? { body } : {}),
    });
  } catch (error) {
    scopeSignal.throwIfAborted();
    combinedSignal.throwIfAborted();
    throw {
      status: 0,
      code: 'connection_error',
      message: 'Connection error.',
      cause: error,
    } satisfies ApiError & { cause: unknown };
  }
  scopeSignal.throwIfAborted();
  combinedSignal.throwIfAborted();

  if (!response.ok) {
    const apiError = await parseErrorResponse(response);
    scopeSignal.throwIfAborted();
    combinedSignal.throwIfAborted();
    reportApiAuthFailure(response.status, context);
    throw apiError;
  }

  if (options.rawResponse) {
    return response as unknown as T;
  }
  if (isEmptyAcceptedResponse(response)) {
    return undefined as T;
  }
  const text = await response.text();
  scopeSignal.throwIfAborted();
  combinedSignal.throwIfAborted();
  return text ? (JSON.parse(text) as T) : (undefined as T);
}

async function apiPage<T>(options: FetchRequestOptions) {
  const result = await apiRequest<PageLike<T>>(options);
  return toPlainPage<T>(result);
}

function encodeSegment(segment: string) {
  return encodeURIComponent(segment);
}

function appendUploadFile(formData: FormData, field: string, file: Uploadable) {
  if (typeof File !== 'undefined' && file instanceof File) {
    formData.append(field, file, file.name);
    return;
  }
  formData.append(field, file);
}

function buildSkillFormData(params: { display_title?: string | null; files?: Uploadable[] | null }) {
  const formData = new FormData();
  if (params.display_title !== undefined && params.display_title !== null) {
    formData.append('display_title', params.display_title);
  }
  if (params.files) {
    for (const file of params.files) {
      appendUploadFile(formData, 'files[]', file);
    }
  }
  return formData;
}

export const anthropicApi = {
  models: {
    list<T>(params: Record<string, unknown>, workspaceId?: string) {
      return apiPage<T>({ method: 'GET', path: '/v1/models', query: params, workspaceId, includeBetaQuery: false });
    },
  },
};

export const anthropicBetaApi = {
  files: {
    download(fileId: string, workspaceId?: string, signal?: AbortSignal) {
      return apiRequest<Response>({
        method: 'GET',
        path: `/v1/files/${encodeSegment(fileId)}/content`,
        beta: FILES_BETA,
        workspaceId,
        signal,
        rawResponse: true,
      });
    },
    list<T>(params: Record<string, unknown>, workspaceId?: string, signal?: AbortSignal) {
      return apiPage<T>({ method: 'GET', path: '/v1/files', beta: FILES_BETA, query: params, workspaceId, signal });
    },
    retrieveMetadata<T>(fileId: string, workspaceId?: string) {
      return apiRequest<T>({
        method: 'GET',
        path: `/v1/files/${encodeSegment(fileId)}`,
        beta: FILES_BETA,
        workspaceId,
      });
    },
    upload<T>(file: Uploadable, workspaceId?: string) {
      const formData = new FormData();
      appendUploadFile(formData, 'file', file);
      return apiRequest<T>({ method: 'POST', path: '/v1/files', beta: FILES_BETA, formData, workspaceId });
    },
    delete<T>(fileId: string, workspaceId?: string) {
      return apiRequest<T>({
        method: 'DELETE',
        path: `/v1/files/${encodeSegment(fileId)}`,
        beta: FILES_BETA,
        workspaceId,
      });
    },
  },
  messageBatches: {
    create<T>(params: Record<string, unknown>, workspaceId?: string) {
      return apiRequest<T>({
        method: 'POST',
        path: '/v1/messages/batches',
        beta: BATCHES_BETA,
        body: params,
        workspaceId,
      });
    },
    list<T>(params: Record<string, unknown>, workspaceId?: string) {
      return apiPage<T>({
        method: 'GET',
        path: '/v1/messages/batches',
        beta: BATCHES_BETA,
        query: params,
        workspaceId,
      });
    },
    retrieve<T>(batchId: string, workspaceId?: string) {
      return apiRequest<T>({
        method: 'GET',
        path: `/v1/messages/batches/${encodeSegment(batchId)}`,
        beta: BATCHES_BETA,
        workspaceId,
      });
    },
    cancel<T>(batchId: string, workspaceId?: string) {
      return apiRequest<T>({
        method: 'POST',
        path: `/v1/messages/batches/${encodeSegment(batchId)}/cancel`,
        beta: BATCHES_BETA,
        workspaceId,
      });
    },
    delete<T>(batchId: string, workspaceId?: string) {
      return apiRequest<T>({
        method: 'DELETE',
        path: `/v1/messages/batches/${encodeSegment(batchId)}`,
        beta: BATCHES_BETA,
        workspaceId,
      });
    },
  },
  skills: {
    create<T>(params: { display_title?: string | null; files?: Uploadable[] | null }, workspaceId?: string) {
      return apiRequest<T>({
        method: 'POST',
        path: '/v1/skills',
        beta: SKILLS_BETA,
        formData: buildSkillFormData(params),
        workspaceId,
      });
    },
    list<T>(params: Record<string, unknown>, workspaceId?: string) {
      return apiPage<T>({ method: 'GET', path: '/v1/skills', beta: SKILLS_BETA, query: params, workspaceId });
    },
    retrieve<T>(skillId: string, workspaceId?: string) {
      return apiRequest<T>({
        method: 'GET',
        path: `/v1/skills/${encodeSegment(skillId)}`,
        beta: SKILLS_BETA,
        workspaceId,
      });
    },
    delete<T>(skillId: string, workspaceId?: string) {
      return apiRequest<T>({
        method: 'DELETE',
        path: `/v1/skills/${encodeSegment(skillId)}`,
        beta: SKILLS_BETA,
        workspaceId,
      });
    },
    versions: {
      create<T>(skillId: string, params: { files?: Uploadable[] | null }, workspaceId?: string) {
        return apiRequest<T>({
          method: 'POST',
          path: `/v1/skills/${encodeSegment(skillId)}/versions`,
          beta: SKILLS_BETA,
          formData: buildSkillFormData(params),
          workspaceId,
        });
      },
      list<T>(skillId: string, params: Record<string, unknown>, workspaceId?: string) {
        return apiPage<T>({
          method: 'GET',
          path: `/v1/skills/${encodeSegment(skillId)}/versions`,
          beta: SKILLS_BETA,
          query: params,
          workspaceId,
        });
      },
      retrieve<T>(skillId: string, version: string, workspaceId?: string) {
        return apiRequest<T>({
          method: 'GET',
          path: `/v1/skills/${encodeSegment(skillId)}/versions/${encodeSegment(version)}`,
          beta: SKILLS_BETA,
          workspaceId,
        });
      },
      delete<T>(skillId: string, version: string, workspaceId?: string) {
        return apiRequest<T>({
          method: 'DELETE',
          path: `/v1/skills/${encodeSegment(skillId)}/versions/${encodeSegment(version)}`,
          beta: SKILLS_BETA,
          workspaceId,
        });
      },
    },
  },
  channels: {
    authorization<T>(workspaceId: string, id?: string, body?: { name: string }) {
      return apiRequest<T>({
        method: body ? 'POST' : 'GET',
        path: `/v1/channels/authorizations${id ? `/${encodeSegment(id)}` : ''}`,
        beta: MANAGED_AGENTS_BETA,
        workspaceId,
        ...(body ? { body } : {}),
      });
    },
    checkCredentials(workspaceId: string, body: { app_id: string; app_secret: string }) {
      return apiRequest<{ ok: boolean }>({
        method: 'POST',
        path: '/v1/channels/credentials/check',
        beta: MANAGED_AGENTS_BETA,
        workspaceId,
        body,
      });
    },
    qr<T>(workspaceId: string, channelId: string, agentId?: string) {
      return apiRequest<T>({
        method: 'GET',
        path: `/v1/channels/${encodeSegment(channelId)}/qr`,
        beta: MANAGED_AGENTS_BETA,
        query: agentId ? { agent_id: agentId } : undefined,
        workspaceId,
      });
    },
    list<T>(workspaceId: string) {
      return apiRequest<T>({
        method: 'GET',
        path: '/v1/channels',
        beta: MANAGED_AGENTS_BETA,
        workspaceId,
      });
    },
  },
  agents: {
    channels<T>(
      agentId: string,
      workspaceId: string,
      suffix = '',
      method: 'GET' | 'POST' | 'PATCH' | 'DELETE' = 'GET',
      body?: unknown,
    ) {
      return apiRequest<T>({
        method,
        path: `/v1/agents/${encodeSegment(agentId)}/channels${suffix}`,
        beta: MANAGED_AGENTS_BETA,
        workspaceId,
        ...(body === undefined ? {} : { body }),
      });
    },
    create<T>(params: Record<string, unknown>, workspaceId?: string) {
      return apiRequest<T>({
        method: 'POST',
        path: '/v1/agents',
        beta: MANAGED_AGENTS_BETA,
        body: params,
        workspaceId,
      });
    },
    list<T>(params: Record<string, unknown>, workspaceId?: string) {
      return apiPage<T>({ method: 'GET', path: '/v1/agents', beta: MANAGED_AGENTS_BETA, query: params, workspaceId });
    },
    retrieve<T>(agentId: string, params: Record<string, unknown> = {}, workspaceId?: string) {
      return apiRequest<T>({
        method: 'GET',
        path: `/v1/agents/${encodeSegment(agentId)}`,
        beta: MANAGED_AGENTS_BETA,
        query: params,
        workspaceId,
      });
    },
    update<T>(agentId: string, params: Record<string, unknown>, workspaceId?: string) {
      return apiRequest<T>({
        method: 'POST',
        path: `/v1/agents/${encodeSegment(agentId)}`,
        beta: MANAGED_AGENTS_BETA,
        body: params,
        workspaceId,
      });
    },
    archive<T>(agentId: string, workspaceId?: string) {
      return apiRequest<T>({
        method: 'POST',
        path: `/v1/agents/${encodeSegment(agentId)}/archive`,
        beta: MANAGED_AGENTS_BETA,
        workspaceId,
      });
    },
    versions: {
      list<T>(agentId: string, params: Record<string, unknown>, workspaceId?: string) {
        return apiPage<T>({
          method: 'GET',
          path: `/v1/agents/${encodeSegment(agentId)}/versions`,
          beta: MANAGED_AGENTS_BETA,
          query: params,
          workspaceId,
        });
      },
    },
  },
  sessions: {
    create<T>(params: Record<string, unknown>, workspaceId?: string) {
      return apiRequest<T>({
        method: 'POST',
        path: '/v1/sessions',
        beta: MANAGED_AGENTS_BETA,
        body: params,
        workspaceId,
      });
    },
    list<T>(params: Record<string, unknown>, workspaceId?: string) {
      return apiPage<T>({ method: 'GET', path: '/v1/sessions', beta: MANAGED_AGENTS_BETA, query: params, workspaceId });
    },
    retrieve<T>(sessionId: string, workspaceId?: string) {
      return apiRequest<T>({
        method: 'GET',
        path: `/v1/sessions/${encodeSegment(sessionId)}`,
        beta: MANAGED_AGENTS_BETA,
        workspaceId,
      });
    },
    update<T>(sessionId: string, params: Record<string, unknown>, workspaceId?: string) {
      return apiRequest<T>({
        method: 'POST',
        path: `/v1/sessions/${encodeSegment(sessionId)}`,
        beta: MANAGED_AGENTS_BETA,
        body: params,
        workspaceId,
      });
    },
    archive<T>(sessionId: string, workspaceId?: string) {
      return apiRequest<T>({
        method: 'POST',
        path: `/v1/sessions/${encodeSegment(sessionId)}/archive`,
        beta: MANAGED_AGENTS_BETA,
        workspaceId,
      });
    },
    delete<T>(sessionId: string, workspaceId?: string) {
      return apiRequest<T>({
        method: 'DELETE',
        path: `/v1/sessions/${encodeSegment(sessionId)}`,
        beta: MANAGED_AGENTS_BETA,
        workspaceId,
      });
    },
    events: {
      list<T>(sessionId: string, params: Record<string, unknown>, workspaceId?: string) {
        return apiPage<T>({
          method: 'GET',
          path: `/v1/sessions/${encodeSegment(sessionId)}/events`,
          beta: MANAGED_AGENTS_BETA,
          query: params,
          workspaceId,
        });
      },
      send<T>(sessionId: string, params: Record<string, unknown>, workspaceId?: string) {
        return apiRequest<T>({
          method: 'POST',
          path: `/v1/sessions/${encodeSegment(sessionId)}/events`,
          beta: MANAGED_AGENTS_BETA,
          body: params,
          workspaceId,
        });
      },
    },
    resources: {
      update<T>(sessionId: string, resourceId: string, authorizationToken: string, workspaceId?: string) {
        return apiRequest<T>({
          method: 'POST',
          path: `/v1/sessions/${encodeSegment(sessionId)}/resources/${encodeSegment(resourceId)}`,
          beta: MANAGED_AGENTS_BETA,
          body: { authorization_token: authorizationToken },
          workspaceId,
        });
      },
      add<T>(sessionId: string, params: Record<string, unknown>, workspaceId?: string) {
        return apiRequest<T>({
          method: 'POST',
          path: `/v1/sessions/${encodeSegment(sessionId)}/resources`,
          beta: MANAGED_AGENTS_BETA,
          body: params,
          workspaceId,
        });
      },
      list<T>(sessionId: string, params: Record<string, unknown>, workspaceId?: string) {
        return apiPage<T>({
          method: 'GET',
          path: `/v1/sessions/${encodeSegment(sessionId)}/resources`,
          beta: MANAGED_AGENTS_BETA,
          query: params,
          workspaceId,
        });
      },
    },
    threads: {
      list<T>(sessionId: string, params: Record<string, unknown>, workspaceId?: string) {
        return apiPage<T>({
          method: 'GET',
          path: `/v1/sessions/${encodeSegment(sessionId)}/threads`,
          beta: MANAGED_AGENTS_BETA,
          query: params,
          workspaceId,
        });
      },
    },
  },
  environments: {
    create<T>(params: Record<string, unknown>, workspaceId?: string) {
      return apiRequest<T>({
        method: 'POST',
        path: '/v1/environments',
        beta: MANAGED_AGENTS_BETA,
        body: params,
        workspaceId,
      });
    },
    list<T>(params: Record<string, unknown>, workspaceId?: string) {
      return apiPage<T>({
        method: 'GET',
        path: '/v1/environments',
        beta: MANAGED_AGENTS_BETA,
        query: params,
        workspaceId,
      });
    },
    retrieve<T>(environmentId: string, workspaceId?: string) {
      return apiRequest<T>({
        method: 'GET',
        path: `/v1/environments/${encodeSegment(environmentId)}`,
        beta: MANAGED_AGENTS_BETA,
        workspaceId,
      });
    },
    update<T>(environmentId: string, params: Record<string, unknown>, workspaceId?: string) {
      return apiRequest<T>({
        method: 'POST',
        path: `/v1/environments/${encodeSegment(environmentId)}`,
        beta: MANAGED_AGENTS_BETA,
        body: params,
        workspaceId,
      });
    },
    archive<T>(environmentId: string, workspaceId?: string) {
      return apiRequest<T>({
        method: 'POST',
        path: `/v1/environments/${encodeSegment(environmentId)}/archive`,
        beta: MANAGED_AGENTS_BETA,
        workspaceId,
      });
    },
    delete<T>(environmentId: string, workspaceId?: string) {
      return apiRequest<T>({
        method: 'DELETE',
        path: `/v1/environments/${encodeSegment(environmentId)}`,
        beta: MANAGED_AGENTS_BETA,
        workspaceId,
      });
    },
    prebuild: {
      retrieve<T>(environmentId: string, workspaceId: string, signal?: AbortSignal) {
        return apiRequest<T>({
          method: 'GET',
          path: `/v1/environments/${encodeSegment(environmentId)}/prebuild`,
          includeBetaQuery: true,
          workspaceId,
          signal,
        });
      },
      start(environmentId: string, workspaceId: string) {
        return apiRequest<void>({
          method: 'POST',
          path: `/v1/environments/${encodeSegment(environmentId)}/prebuild`,
          includeBetaQuery: true,
          workspaceId,
        });
      },
      cancel(environmentId: string, workspaceId: string, body: { job_id: string }) {
        return apiRequest<void>({
          method: 'POST',
          path: `/v1/environments/${encodeSegment(environmentId)}/prebuild/cancel`,
          includeBetaQuery: true,
          workspaceId,
          body,
        });
      },
      logs<T>(
        environmentId: string,
        workspaceId: string,
        params: { stage: string; job_id: string; cursor: string },
        signal?: AbortSignal,
      ) {
        return apiRequest<T>({
          method: 'GET',
          path: `/v1/environments/${encodeSegment(environmentId)}/prebuild/logs`,
          includeBetaQuery: true,
          query: params,
          workspaceId,
          signal,
        });
      },
    },
    work: {
      list<T>(environmentId: string, params: Record<string, unknown>, workspaceId?: string) {
        return apiPage<T>({
          method: 'GET',
          path: `/v1/environments/${encodeSegment(environmentId)}/work`,
          beta: MANAGED_AGENTS_BETA,
          query: params,
          workspaceId,
        });
      },
    },
  },
  deployments: {
    create<T>(params: Record<string, unknown>, workspaceId?: string) {
      return apiRequest<T>({
        method: 'POST',
        path: '/v1/deployments',
        beta: MANAGED_AGENTS_BETA,
        body: params,
        workspaceId,
      });
    },
    list<T>(params: Record<string, unknown>, workspaceId?: string) {
      return apiPage<T>({
        method: 'GET',
        path: '/v1/deployments',
        beta: MANAGED_AGENTS_BETA,
        query: params,
        workspaceId,
      });
    },
    retrieve<T>(deploymentId: string, workspaceId?: string) {
      return apiRequest<T>({
        method: 'GET',
        path: `/v1/deployments/${encodeSegment(deploymentId)}`,
        beta: MANAGED_AGENTS_BETA,
        workspaceId,
      });
    },
    update<T>(deploymentId: string, params: Record<string, unknown>, workspaceId?: string) {
      return apiRequest<T>({
        method: 'POST',
        path: `/v1/deployments/${encodeSegment(deploymentId)}`,
        beta: MANAGED_AGENTS_BETA,
        body: params,
        workspaceId,
      });
    },
    archive<T>(deploymentId: string, workspaceId?: string) {
      return apiRequest<T>({
        method: 'POST',
        path: `/v1/deployments/${encodeSegment(deploymentId)}/archive`,
        beta: MANAGED_AGENTS_BETA,
        workspaceId,
      });
    },
    run<T>(deploymentId: string, workspaceId?: string) {
      return apiRequest<T>({
        method: 'POST',
        path: `/v1/deployments/${encodeSegment(deploymentId)}/run`,
        beta: MANAGED_AGENTS_BETA,
        workspaceId,
      });
    },
    pause<T>(deploymentId: string, workspaceId?: string) {
      return apiRequest<T>({
        method: 'POST',
        path: `/v1/deployments/${encodeSegment(deploymentId)}/pause`,
        beta: MANAGED_AGENTS_BETA,
        workspaceId,
      });
    },
    unpause<T>(deploymentId: string, workspaceId?: string) {
      return apiRequest<T>({
        method: 'POST',
        path: `/v1/deployments/${encodeSegment(deploymentId)}/unpause`,
        beta: MANAGED_AGENTS_BETA,
        workspaceId,
      });
    },
  },
  deploymentRuns: {
    list<T>(params: Record<string, unknown>, workspaceId?: string) {
      return apiPage<T>({
        method: 'GET',
        path: '/v1/deployment_runs',
        beta: MANAGED_AGENTS_BETA,
        query: params,
        workspaceId,
      });
    },
  },
  vaults: {
    create<T>(params: Record<string, unknown>, workspaceId?: string) {
      return apiRequest<T>({
        method: 'POST',
        path: '/v1/vaults',
        beta: MANAGED_AGENTS_BETA,
        body: params,
        workspaceId,
      });
    },
    list<T>(params: Record<string, unknown>, workspaceId?: string) {
      return apiPage<T>({ method: 'GET', path: '/v1/vaults', beta: MANAGED_AGENTS_BETA, query: params, workspaceId });
    },
    retrieve<T>(vaultId: string, workspaceId?: string) {
      return apiRequest<T>({
        method: 'GET',
        path: `/v1/vaults/${encodeSegment(vaultId)}`,
        beta: MANAGED_AGENTS_BETA,
        workspaceId,
      });
    },
    update<T>(vaultId: string, params: Record<string, unknown>, workspaceId?: string) {
      return apiRequest<T>({
        method: 'POST',
        path: `/v1/vaults/${encodeSegment(vaultId)}`,
        beta: MANAGED_AGENTS_BETA,
        body: params,
        workspaceId,
      });
    },
    archive<T>(vaultId: string, workspaceId?: string) {
      return apiRequest<T>({
        method: 'POST',
        path: `/v1/vaults/${encodeSegment(vaultId)}/archive`,
        beta: MANAGED_AGENTS_BETA,
        workspaceId,
      });
    },
    delete<T>(vaultId: string, workspaceId?: string) {
      return apiRequest<T>({
        method: 'DELETE',
        path: `/v1/vaults/${encodeSegment(vaultId)}`,
        beta: MANAGED_AGENTS_BETA,
        workspaceId,
      });
    },
    credentials: {
      create<T>(vaultId: string, params: Record<string, unknown>, workspaceId?: string) {
        return apiRequest<T>({
          method: 'POST',
          path: `/v1/vaults/${encodeSegment(vaultId)}/credentials`,
          beta: MANAGED_AGENTS_BETA,
          body: params,
          workspaceId,
        });
      },
      list<T>(vaultId: string, params: Record<string, unknown>, workspaceId?: string) {
        return apiPage<T>({
          method: 'GET',
          path: `/v1/vaults/${encodeSegment(vaultId)}/credentials`,
          beta: MANAGED_AGENTS_BETA,
          query: params,
          workspaceId,
        });
      },
      retrieve<T>(vaultId: string, credentialId: string, workspaceId?: string) {
        return apiRequest<T>({
          method: 'GET',
          path: `/v1/vaults/${encodeSegment(vaultId)}/credentials/${encodeSegment(credentialId)}`,
          beta: MANAGED_AGENTS_BETA,
          workspaceId,
        });
      },
      update<T>(vaultId: string, credentialId: string, params: Record<string, unknown>, workspaceId?: string) {
        return apiRequest<T>({
          method: 'POST',
          path: `/v1/vaults/${encodeSegment(vaultId)}/credentials/${encodeSegment(credentialId)}`,
          beta: MANAGED_AGENTS_BETA,
          body: params,
          workspaceId,
        });
      },
      archive<T>(vaultId: string, credentialId: string, workspaceId?: string) {
        return apiRequest<T>({
          method: 'POST',
          path: `/v1/vaults/${encodeSegment(vaultId)}/credentials/${encodeSegment(credentialId)}/archive`,
          beta: MANAGED_AGENTS_BETA,
          workspaceId,
        });
      },
      delete<T>(vaultId: string, credentialId: string, workspaceId?: string) {
        return apiRequest<T>({
          method: 'DELETE',
          path: `/v1/vaults/${encodeSegment(vaultId)}/credentials/${encodeSegment(credentialId)}`,
          beta: MANAGED_AGENTS_BETA,
          workspaceId,
        });
      },
    },
  },
  memoryStores: {
    create<T>(params: Record<string, unknown>, workspaceId?: string) {
      return apiRequest<T>({
        method: 'POST',
        path: '/v1/memory_stores',
        beta: MANAGED_AGENTS_BETA,
        body: params,
        workspaceId,
      });
    },
    list<T>(params: Record<string, unknown>, workspaceId?: string) {
      return apiPage<T>({
        method: 'GET',
        path: '/v1/memory_stores',
        beta: MANAGED_AGENTS_BETA,
        query: params,
        workspaceId,
      });
    },
    retrieve<T>(memoryStoreId: string, workspaceId?: string) {
      return apiRequest<T>({
        method: 'GET',
        path: `/v1/memory_stores/${encodeSegment(memoryStoreId)}`,
        beta: MANAGED_AGENTS_BETA,
        workspaceId,
      });
    },
    update<T>(memoryStoreId: string, params: Record<string, unknown>, workspaceId?: string) {
      return apiRequest<T>({
        method: 'POST',
        path: `/v1/memory_stores/${encodeSegment(memoryStoreId)}`,
        beta: MANAGED_AGENTS_BETA,
        body: params,
        workspaceId,
      });
    },
    archive<T>(memoryStoreId: string, workspaceId?: string) {
      return apiRequest<T>({
        method: 'POST',
        path: `/v1/memory_stores/${encodeSegment(memoryStoreId)}/archive`,
        beta: MANAGED_AGENTS_BETA,
        workspaceId,
      });
    },
    delete<T>(memoryStoreId: string, workspaceId?: string) {
      return apiRequest<T>({
        method: 'DELETE',
        path: `/v1/memory_stores/${encodeSegment(memoryStoreId)}`,
        beta: MANAGED_AGENTS_BETA,
        workspaceId,
      });
    },
    memories: {
      create<T>(memoryStoreId: string, params: Record<string, unknown>, workspaceId?: string) {
        const { view, ...body } = params;
        return apiRequest<T>({
          method: 'POST',
          path: `/v1/memory_stores/${encodeSegment(memoryStoreId)}/memories`,
          beta: MANAGED_AGENTS_BETA,
          query: view !== undefined ? { view } : undefined,
          body,
          workspaceId,
        });
      },
      list<T>(memoryStoreId: string, params: Record<string, unknown>, workspaceId?: string) {
        return apiPage<T>({
          method: 'GET',
          path: `/v1/memory_stores/${encodeSegment(memoryStoreId)}/memories`,
          beta: MANAGED_AGENTS_BETA,
          query: params,
          workspaceId,
        });
      },
      retrieve<T>(memoryStoreId: string, memoryId: string, params: Record<string, unknown>, workspaceId?: string) {
        return apiRequest<T>({
          method: 'GET',
          path: `/v1/memory_stores/${encodeSegment(memoryStoreId)}/memories/${encodeSegment(memoryId)}`,
          beta: MANAGED_AGENTS_BETA,
          query: params,
          workspaceId,
        });
      },
      update<T>(memoryStoreId: string, memoryId: string, params: Record<string, unknown>, workspaceId?: string) {
        const { view, ...body } = params;
        return apiRequest<T>({
          method: 'POST',
          path: `/v1/memory_stores/${encodeSegment(memoryStoreId)}/memories/${encodeSegment(memoryId)}`,
          beta: MANAGED_AGENTS_BETA,
          query: view !== undefined ? { view } : undefined,
          body,
          workspaceId,
        });
      },
      delete<T>(memoryStoreId: string, memoryId: string, workspaceId?: string) {
        return apiRequest<T>({
          method: 'DELETE',
          path: `/v1/memory_stores/${encodeSegment(memoryStoreId)}/memories/${encodeSegment(memoryId)}`,
          beta: MANAGED_AGENTS_BETA,
          workspaceId,
        });
      },
    },
  },
};
