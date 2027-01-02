import { createContext, useContext, type ReactNode } from 'react';
import { PanelLeftClose, PanelLeftOpen } from 'lucide-react';
import { cn } from '@/lib/utils';
import { Button } from '@/components/ui/button';

const FOCUS = 'focus-visible:outline-2 focus-visible:-outline-offset-2 focus-visible:outline-ring';

export interface SidebarState {
  collapsed: boolean;
  toggle: () => void;
}

const SidebarContext = createContext<SidebarState | null>(null);

export function SidebarProvider({ value, children }: { value: SidebarState; children: ReactNode }) {
  return <SidebarContext value={value}>{children}</SidebarContext>;
}

export function useSidebar() {
  return useContext(SidebarContext);
}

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