import { Suspense, lazy, useContext, useEffect, useRef, useState } from 'react';
import { Search } from 'lucide-react';
import { AuthContext } from '../../shared/auth/context';
import { useI18n } from '../../shared/i18n';
import { useWorkspace } from '../../shared/workspaces/context';
import { Button } from '../../shared/ui/button';
import { OptionalLazyBoundary } from '../../shared/ui/optional-lazy-boundary';
import { PlatformAdminContext } from '../platform-admin/context';
import type { SearchRecord } from './search-data';

const loadSearchContent = () => import('./ConsoleSearchContent');

const LazyConsoleSearchContent = lazy(async () => {
  const module = await loadSearchContent();
  return { default: module.ConsoleSearchContent };
});

export function ConsoleSearch({
  currentPath,
  onNavigate,
}: {
  currentPath: string;
  onNavigate?: (href: string) => void | Promise<void>;
}) {
  const { msg } = useI18n();
  const platform = useContext(PlatformAdminContext);
  const searchTitle = platform
    ? msg('search.platform', 'Search super admin…')
    : msg('search.console', 'Search console…');
  const [open, setOpen] = useState(false);
  const [hasOpened, setHasOpened] = useState(false);
  const [query, setQuery] = useState('');
  const auth = useContext(AuthContext);
  const { orgUuid, activeWorkspaceId } = useWorkspace();
  const scope = JSON.stringify([auth?.account?.uuid, platform?.bootstrap.account.uuid, orgUuid, activeWorkspaceId]);
  const [history, setHistory] = useState<{ scope: string; records: SearchRecord[] }>({ scope, records: [] });
  if (history.scope !== scope) setHistory({ scope, records: [] });
  const trigger = useRef<HTMLButtonElement>(null);
  const setDialogOpen = (next: boolean) => {
    if (next) setHasOpened(true);
    setOpen(next);
  };
  useEffect(() => {
    const handler = (event: KeyboardEvent) => {
      if ((event.metaKey || event.ctrlKey) && event.key.toLowerCase() === 'k') {
        event.preventDefault();
        setHasOpened(true);
        setOpen((value) => !value);
      }
    };
    window.addEventListener('keydown', handler);
    return () => window.removeEventListener('keydown', handler);
  }, []);
  return (
    <>
      <Button
        ref={trigger}
        variant="outline"
        className="console-search-trigger"
        aria-haspopup="dialog"
        aria-expanded={open}
        onMouseEnter={() => void loadSearchContent().catch(() => undefined)}
        onFocus={() => void loadSearchContent().catch(() => undefined)}
        onClick={() => setDialogOpen(true)}
      >
        <Search className="size-4" />
        <span>{searchTitle}</span>
        <kbd className="ml-auto hidden text-xs sm:inline">{navigator.platform.includes('Mac') ? '⌘' : 'Ctrl'} K</kbd>
      </Button>
      {hasOpened && (
        <OptionalLazyBoundary>
          <Suspense fallback={null}>
            <LazyConsoleSearchContent
              open={open}
              onOpenChange={setDialogOpen}
              triggerRef={trigger}
              platform={Boolean(platform)}
              searchTitle={searchTitle}
              recent={history.records}
              onRecent={(records) => setHistory({ scope, records })}
              currentPath={currentPath}
              query={query}
              onQuery={setQuery}
              onNavigate={onNavigate}
              onClose={() => setOpen(false)}
            />
          </Suspense>
        </OptionalLazyBoundary>
      )}
    </>
  );
}
