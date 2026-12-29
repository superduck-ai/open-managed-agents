import type * as React from 'react';
import { useI18n } from '@/shared/i18n';
import { Sheet, SheetContent, SheetDescription, SheetHeader, SheetTitle } from '@/shared/ui/sheet';

const SIDEBAR_WIDTH_MOBILE = '18rem';

export function MobileSidebarSheet({
  open,
  onOpenChange,
  dir,
  side,
  children,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  dir?: React.ComponentProps<'div'>['dir'];
  side: 'left' | 'right';
  children?: React.ReactNode;
}) {
  const { msg } = useI18n();
  return (
    <Sheet open={open} onOpenChange={onOpenChange}>
      <SheetContent
        dir={dir}
        side={side}
        data-sidebar="sidebar"
        data-slot="sidebar"
        data-mobile="true"
        className="w-(--sidebar-width) bg-sidebar p-0 text-sidebar-foreground [&>button]:hidden"
        style={
          {
            '--sidebar-width': SIDEBAR_WIDTH_MOBILE,
          } as React.CSSProperties
        }
      >
        <SheetHeader className="sr-only">
          <SheetTitle>{msg('common.sidebar', 'Sidebar')}</SheetTitle>
          <SheetDescription>{msg('common.mobileSidebar', 'Displays the mobile sidebar.')}</SheetDescription>
        </SheetHeader>
        <div className="flex h-full w-full flex-col">{children}</div>
      </SheetContent>
    </Sheet>
  );
}
