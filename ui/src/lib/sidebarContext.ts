import { createContext, useContext } from 'react';

export interface SidebarState {
  collapsed: boolean;
  toggle: () => void;
}

export const SidebarContext = createContext<SidebarState | null>(null);

export function useSidebar() {
  return useContext(SidebarContext);
}