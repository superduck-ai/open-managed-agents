import { useContext, useEffect, useRef, useState } from 'react';
import { Search } from 'lucide-react';
import { AuthContext } from '../../shared/auth/context';
import { useI18n } from '../../shared/i18n';
import { lazyExport } from '../../shared/lib/lazy';
import { isApplePlatform, matchesPrimaryModifierShortcut } from '../../shared/lib/platform';
import { useWorkspace } from '../../shared/workspaces/context';
import { Button } from '../../shared/ui/button';
import type { SearchRecord } from './search-data';
import { PlatformAdminContext } from '../platform-admin/context';
import './console-search.css';

const ConsoleSearchDialog = lazyExport(() => import('./ConsoleSearchDialog'), 'ConsoleSearchDialog', null);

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
  const [mountedDialog, setMountedDialog] = useState(false);
  const [query, setQuery] = useState('');
  const auth = useContext(AuthContext);
  const { orgUuid, activeWorkspaceId } = useWorkspace();
  const scope = JSON.stringify([auth?.account?.uuid, platform?.bootstrap.account.uuid, orgUuid, activeWorkspaceId]);
  const [history, setHistory] = useState<{ scope: string; records: SearchRecord[] }>({ scope, records: [] });
  if (history.scope !== scope) setHistory({ scope, records: [] });
  const trigger = useRef<HTMLButtonElement>(null);
  const applePlatform = isApplePlatform();
  const setDialogOpen = (next: boolean) => {
    if (next) setMountedDialog(true);
    setOpen(next);
  };
  useEffect(() => {
    const handler = (event: KeyboardEvent) => {
      if (!matchesPrimaryModifierShortcut(event, 'k', applePlatform)) return;
      event.preventDefault();
      if (!event.repeat) {
        setMountedDialog(true);
        setOpen((value) => !value);
      }
    };
    window.addEventListener('keydown', handler);
    return () => window.removeEventListener('keydown', handler);
  }, [applePlatform]);
  return (
    <>
      <Button
        ref={trigger}
        variant="outline"
        className="console-search-trigger"
        aria-haspopup="dialog"
        aria-expanded={open}
        onClick={() => setDialogOpen(true)}
      >
        <Search className="size-4" />
        <span>{searchTitle}</span>
        <kbd className="ml-auto hidden text-xs sm:inline">{applePlatform ? '⌘' : 'Ctrl'} K</kbd>
      </Button>
      {(open || mountedDialog) && (
        <ConsoleSearchDialog
          open={open}
          onOpenChange={setDialogOpen}
          trigger={trigger}
          searchTitle={searchTitle}
          platform={Boolean(platform)}
          recent={history.records}
          onRecent={(records) => setHistory({ scope, records })}
          currentPath={currentPath}
          query={query}
          onQuery={setQuery}
          onNavigate={onNavigate}
        />
      )}
    </>
  );
}
