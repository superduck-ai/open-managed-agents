import type { ImageInput } from "./images.ts";
import type { AttachmentStore } from "@deepseek-ai/dsh-attachment";
import type { JSONSchema7, LanguageModelV4, SharedV4ProviderOptions } from "@ai-sdk/provider";
import type { GenerateOptions, LlmResolvedModelInfo } from "@deepseek-ai/dsh-llm";

export interface ProjectedWireTool {
  readonly type: "function";
  readonly name: string;
  readonly description?: string;
  readonly inputSchema: JSONSchema7;
  readonly providerOptions?: SharedV4ProviderOptions;
}

export interface ToolReferenceOverride {
  readonly type: "tool-reference";
  readonly toolName: string;
}

export interface PromptProjection {
  readonly tools?: readonly ProjectedWireTool[];
  readonly systemCacheControl?: { readonly type: "ephemeral" };
  readonly toolResultOverrides?: ReadonlyMap<string, readonly ToolReferenceOverride[]>;
  readonly onWireBody?: (rawBody: string) => void;
}

export interface AiSdkRoute {
  model: LanguageModelV4;
  imageInput?: ImageInput;
  maxRequestBodyBytes?: number;
  toolImagesAsUser?: boolean;
  replayFormat: string;
  signedReasoning?: boolean;
  maxOutputTokens?: number;
  maxOutputTokensLimit?: number;
  providerOptions?: SharedV4ProviderOptions;
}

export interface AiSdkAdapterOptions {
  attachments?: AttachmentStore;
  route(options: GenerateOptions): AiSdkRoute;
  imageInput?(provider: string, model: string): ImageInput | undefined;
  callScope?<T>(request: GenerateOptions, action: () => Promise<T>): Promise<T>;
  prepareProjection?(options: GenerateOptions, route: AiSdkRoute): Promise<PromptProjection | undefined> | PromptProjection | undefined;
  modelInfo?(provider: string, model: string): LlmResolvedModelInfo;
  history?(options: GenerateOptions): GenerateOptions;
  onCallStart?(options: GenerateOptions): void;
  onRequestBody?(options: GenerateOptions, body: Record<string, unknown>): void;
  onMessageID?(options: GenerateOptions, messageID: string): void;
  onRequestID?(options: GenerateOptions, requestID: string): void;
}
