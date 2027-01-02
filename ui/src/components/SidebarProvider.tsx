import type { ReactNode } from 'react';
import { SidebarContext, type SidebarState } from '@/lib/sidebarContext';

export function SidebarProvider({ value, children }: { value: SidebarState; children: ReactNode }) {
  return <SidebarContext value={value}>{children}</SidebarContext>;
}