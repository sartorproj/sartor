import { PanelLeftClose, PanelLeftOpen } from 'lucide-react';
import { useSidebar } from '@/lib/sidebarContext';
import { cn } from '@/lib/utils';
import { Button } from './ui/button';

const FOCUS = 'focus-visible:outline-2 focus-visible:-outline-offset-2 focus-visible:outline-ring';

/** Collapse control in the page header (desktop). */
export function PageSidebarToggle({ className }: { className?: string }) {
  const sidebar = useSidebar();
  if (!sidebar) return null;
  const { collapsed, toggle } = sidebar;
  return (
    <Button
      type="button"
      variant="ghost"
      size="icon"
      className={cn('size-9 shrink-0 text-muted-foreground', FOCUS, className)}
      aria-label={collapsed ? 'Expand the menu' : 'Collapse the menu'}
      aria-pressed={collapsed}
      onClick={toggle}
    >
      {collapsed ? <PanelLeftOpen aria-hidden className="size-4" /> : <PanelLeftClose aria-hidden className="size-4" />}
    </Button>
  );
}