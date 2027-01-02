import { consoleRequestHeaders, getConsoleRequestContext, getScopeSignal } from '../../../shared/api/client';
import { useSessionFiles } from './SessionFileContext';
import { sessionFilePreviewKind } from './sessionFilePreviewModel';
import { sessionOutputFileForPath } from './sessionOutputModel';
import { useSessionFileDownload } from './useSessionFileDownload';
import {
  memo,
  useEffect,
  useMemo,
  useState,
  createElement,
  isValidElement,
  type ComponentPropsWithoutRef,
  type ReactNode,
} from 'react';
import ReactMarkdown, { type Components, type UrlTransform } from 'react-markdown';
import remarkGfm from 'remark-gfm';
import { useFormatters, useI18n } from '../../../shared/i18n';
import { SyntaxCodeBlock } from '../components/CodeBlocks';
import { parseTranscriptCode } from './sessionTraceModel';

const TRANSCRIPT_TEXT_LIMIT = 50_000;
const TRANSCRIPT_REMARK_PLUGINS = [remarkGfm];
const transcriptHeadingClassName = 'text-sm font-semibold leading-5 text-foreground';

function transcriptHeading(tag: 'h1' | 'h2' | 'h3' | 'h4' | 'h5' | 'h6') {
  return ({ node: _node, ...props }: ComponentPropsWithoutRef<typeof tag> & { node?: unknown }) =>
    createElement(tag, { ...props, className: transcriptHeadingClassName });
}

function TranscriptFileLink({ node: _node, href, ...props }: ComponentPropsWithoutRef<'a'> & { node?: unknown }) {
  const sessionFiles = useSessionFiles();
  const file = href && sessionFiles ? sessionOutputFileForPath(sessionFiles.files, href) : undefined;
  const { download, downloading } = useSessionFileDownload(sessionFiles?.workspaceId ?? '');
  return (
    <a
      {...props}
      href={file ? '#download-file' : href || undefined}
      target={file ? undefined : '_blank'}
      rel="noreferrer"
      title={file?.path}
      aria-busy={file ? downloading : undefined}
      onClick={
        file
          ? (event) => {
              event.preventDefault();
              event.stopPropagation();
              if (sessionFiles?.openPreview && sessionFilePreviewKind(file)) sessionFiles.openPreview(file.id);
              else void download(file);
            }
          : undefined
      }
      className="font-medium text-session-link underline decoration-session-link/35 underline-offset-2 hover:decoration-current"
    />
  );
}

export function protectedTranscriptImage(src: string) {
  let url: URL;
  try {
    url = new URL(src, window.location.origin);
  } catch {
    return false;
  }
  return url.origin === window.location.origin && /^\/(?:v1\/files\/|api\/(?:[^/]+\/)?files\/)/.test(url.pathname);
}

function TranscriptImage({ node: _node, src, ...props }: ComponentPropsWithoutRef<'img'> & { node?: unknown }) {
  const source = typeof src === 'string' ? src : '';
  const protectedResource = Boolean(source && protectedTranscriptImage(source));
  const [loaded, setLoaded] = useState<{ source: string; url: string }>();
  const context = getConsoleRequestContext();
  useEffect(() => {
    if (!protectedResource) return;
    const scopeSignal = getScopeSignal();
    const controller = new AbortController();
    let objectUrl: string | undefined;
    const revoke = () => {
      if (objectUrl) URL.revokeObjectURL(objectUrl);
      setLoaded(undefined);
    };
    scopeSignal.addEventListener('abort', revoke, { once: true });
    void (async () => {
      const response = await fetch(source, {
        credentials: 'include',
        headers: consoleRequestHeaders(),
        signal: AbortSignal.any([scopeSignal, controller.signal]),
        redirect: 'error',
      });
      if (!response.ok) throw new Error('Image unavailable');
      const blob = await response.blob();
      scopeSignal.throwIfAborted();
      controller.signal.throwIfAborted();
      objectUrl = URL.createObjectURL(blob);
      setLoaded({ source, url: objectUrl });
    })().catch(() => undefined);
    return () => {
      controller.abort();
      scopeSignal.removeEventListener('abort', revoke);
      revoke();
    };
  }, [source, protectedResource, context.organizationUuid, context.workspaceId]);
  return (
    <img
      {...props}
      src={protectedResource ? (loaded?.source === source ? loaded.url : undefined) : source || undefined}
      loading="lazy"
      decoding="async"
      className="max-h-[32rem] max-w-full rounded-lg border-[0.5px] border-border object-contain"
    />
  );
}

const transcriptMarkdownComponents: Components = {
  a: TranscriptFileLink,
  blockquote: ({ node: _node, ...props }) => (
    <blockquote {...props} className="border-l-[0.5px] border-border pl-3 text-muted-foreground" />
  ),
  code: ({ node: _node, ...props }) => (
    <code
      {...props}
      className="rounded border-[0.5px] border-border bg-secondary px-1 py-0.5 font-mono text-xs text-foreground"
    />
  ),
  del: ({ node: _node, ...props }) => <del {...props} className="text-muted-foreground" />,
  h1: transcriptHeading('h1'),
  h2: transcriptHeading('h2'),
  h3: transcriptHeading('h3'),
  h4: transcriptHeading('h4'),
  h5: transcriptHeading('h5'),
  h6: transcriptHeading('h6'),
  hr: ({ node: _node, ...props }) => <hr {...props} className="border-t-[0.5px] border-border/70" />,
  img: TranscriptImage,
  input: ({ node: _node, ...props }) => <input {...props} className="mt-0.5 size-4 accent-primary" />,
  li: ({ node: _node, ...props }) => <li {...props} className="pl-1 marker:text-muted-foreground" />,
  ol: ({ node: _node, ...props }) => <ol {...props} className="list-decimal pl-5" />,
  p: ({ node: _node, ...props }) => <p {...props} className="break-words text-sm leading-5 text-foreground" />,
  pre: ({ node: _node, children, ...props }) => {
    if (!isValidElement<{ className?: string; children?: ReactNode }>(children)) {
      return (
        <pre {...props} className="whitespace-pre-wrap break-words">
          {children}
        </pre>
      );
    }
    const language = /language-([\w-]+)/.exec(children.props.className ?? '')?.[1];
    return <SyntaxCodeBlock value={String(children.props.children ?? '').replace(/\n$/, '')} language={language} />;
  },
  table: ({ node: _node, ...props }) => (
    <div className="scrollbar-none overflow-x-auto rounded-md border-[0.5px] border-border">
      <table {...props} className="min-w-full border-collapse text-left text-sm" />
    </div>
  ),
  td: ({ node: _node, ...props }) => <td {...props} className="border-t-[0.5px] border-border px-3 py-2 align-top" />,
  th: ({ node: _node, ...props }) => (
    <th {...props} className="border-b-[0.5px] border-border bg-secondary px-3 py-2 font-semibold text-foreground" />
  ),
  ul: ({ node: _node, ...props }) => <ul {...props} className="list-disc pl-5" />,
};

const transcriptMarkdownUrlTransform: UrlTransform = (value, key) => {
  if (key === 'href' && value.startsWith('sandbox:/')) return value;
  if (/^https?:/i.test(value) || (value.startsWith('/') && !value.startsWith('//'))) {
    return value;
  }
  if (key === 'href' && (/^mailto:/i.test(value) || value.startsWith('#'))) {
    return value;
  }
  return '';
};

export const TranscriptContent = memo(function TranscriptContent({ value }: { value: string }) {
  const code = useMemo(() => (value.length <= TRANSCRIPT_TEXT_LIMIT ? parseTranscriptCode(value) : null), [value]);
  if (code) {
    return <SyntaxCodeBlock value={code.value} language={code.language} />;
  }

  return <MarkdownTranscriptContent value={value} />;
});

export const MarkdownTranscriptContent = memo(function MarkdownTranscriptContent({ value }: { value: string }) {
  const { msg } = useI18n();
  const formatters = useFormatters();
  const truncated = value.length > TRANSCRIPT_TEXT_LIMIT;
  const displayedValue = truncated ? value.slice(0, TRANSCRIPT_TEXT_LIMIT) : value;
  return (
    <div
      data-testid="session-trace-markdown"
      className="flex flex-col gap-1.5 whitespace-normal text-sm leading-5 text-foreground"
    >
      <ReactMarkdown
        remarkPlugins={TRANSCRIPT_REMARK_PLUGINS}
        skipHtml
        urlTransform={transcriptMarkdownUrlTransform}
        components={transcriptMarkdownComponents}
      >
        {displayedValue}
      </ReactMarkdown>
      {truncated ? (
        <p role="note" className="mt-1 text-xs text-muted-foreground">
          {msg(
            'managedAgents.sessions.trace.truncatedContent',
            'Truncated — showing the first {limit} of {total} characters.',
            {
              limit: formatters.number(TRANSCRIPT_TEXT_LIMIT),
              total: formatters.number(value.length),
            },
          )}
        </p>
      ) : null}
    </div>
  );
});
