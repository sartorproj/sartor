import { matchRoutes } from 'react-router';
import type { ServerState } from '@/lib/server';
import type { Area, AreaNav, AreaTab, NavGroup } from './types';

export type NavArea = Area & { nav: AreaNav };

export const GROUPS: Array<{ id?: NavGroup; label?: string }> = [
  {},
  { id: 'optimise', label: 'Optimise' },
  { id: 'respond', label: 'Respond' },
  { id: 'manage', label: 'Manage' },
  { id: 'setup', label: 'Set up' },
];

/** The areas in the navigation. Each leads to the first of its tabs that the caller may open. */
export function visibleAreas(areas: Area[], server: ServerState): NavArea[] {
  return areas.flatMap((area) => {
    const { nav } = area;
    if (!nav || !(area.shown?.(server) ?? true)) return [];
    const to = nav.tabs ? nav.tabs.find((tab) => tab.shown?.(server) ?? true)?.to : nav.to;
    return to ? [{ ...area, nav: { ...nav, to } }] : [];
  });
}

/** The area whose page is at an address. */
export function areaAt(areas: Area[], pathname: string): Area | undefined {
  const routes = areas.flatMap((area) => Object.keys(area.routes).map((path) => ({ path, handle: area })));
  return matchRoutes(routes, pathname)?.[0].route.handle;
}

/** The tabs of the page at an address: none for the pages below them, as that of one workload. */
export function tabsAt(areas: Area[], pathname: string, server: ServerState): { area: NavArea; tabs: AreaTab[] } | undefined {
  const area = areaAt(areas, pathname);
  if (!area?.nav?.tabs?.some((tab) => tab.to === pathname)) return undefined;
  const tabs = area.nav.tabs.filter((tab) => tab.shown?.(server) ?? true);
  return tabs.length > 1 ? { area: { ...area, nav: area.nav }, tabs } : undefined;
}

/** The three areas beside "More" on a phone: what people open there, and else what comes next. */
export function phoneAreas(visible: NavArea[]): NavArea[] {
  const wanted = ['home', 'alerts', 'workloads'];
  const first = visible.filter((a) => wanted.includes(a.id));
  const rest = visible.filter((a) => !wanted.includes(a.id));
  const picked = new Set([...first, ...rest].slice(0, 3));
  return visible.filter((a) => picked.has(a));
}
