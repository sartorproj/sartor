import { useEffect, useRef, useState, type ReactNode, type RefObject } from 'react';
import { Link, useLocation, useNavigationType } from 'react-router';
import { Menu, PanelLeftClose, PanelLeftOpen } from 'lucide-react';
import { AREAS } from '@/areas';
import { useNavCounts, type NavCounts } from '@/areas/navCounts';
import { areaAt, GROUPS, phoneAreas, visibleAreas, type NavArea } from '@/areas/navigation';
import { withClusters } from '@/lib/paths';
import { initSidebarCollapsed, readSidebarCollapsed, sidebarToggleKey, writeSidebarCollapsed } from '@/lib/sidebar';
import { isSearchKey, SearchContext } from '@/lib/searchContext';
import { useSelectedClusters, useServer } from '@/lib/server';
import { cn } from '@/lib/utils';
import { ClusterSwitch } from './ClusterSwitch';
import { NavBadge } from './NavBadge';
import { SearchDialog } from './SearchDialog';
import { UserMenu } from './sign-in/UserMenu';
import { ThemeToggle } from './ThemeToggle';
import { Button } from './ui/button';
import { Dialog, DialogContent, DialogTitle, DialogTrigger } from './ui/dialog';
import { Tooltip } from './ui/tooltip';

function SartorMark({ className }: { className?: string }) {
  return (
    <svg className={className} viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" aria-hidden>
      <circle cx="6" cy="6" r="3" />
      <circle cx="6" cy="18" r="3" />
      <path d="M20 4 8.1 15.9M14.5 14.5 20 20M8.1 8.1 12 12" />
    </svg>
  );
}

const FOCUS = 'focus-visible:outline-2 focus-visible:-outline-offset-2 focus-visible:outline-ring';

const countsOf = (counts: NavCounts, ids: string[]) => ids.flatMap((id) => counts[id] ?? []);

function NavEntry({
  area,
  counts,
  current,
  collapsed,
  onPick,
}: {
  area: NavArea;
  counts: NavCounts;
  current?: string;
  collapsed: boolean;
  onPick?: () => void;
}) {
  const [selected] = useSelectedClusters();
  const { id, nav } = area;
  const Icon = nav.icon;
  const active = id === current;
  const link = (
    <Link
      to={withClusters(nav.to, selected)}
      aria-current={active ? 'page' : undefined}
      onClick={onPick}
      className={cn(
        'flex h-9 items-center gap-2.5 rounded-md px-2.5 pointer-coarse:h-11',
        FOCUS,
        active ? 'bg-selected font-medium text-foreground' : 'text-muted-foreground hover:bg-hover hover:text-foreground',
        collapsed && 'justify-center px-0',
      )}
    >
      <Icon aria-hidden className="size-4 shrink-0" />
      <span className={cn('min-w-0 flex-1 truncate', collapsed && 'sr-only')}>{nav.label}</span>
      {!collapsed && <NavBadge counts={countsOf(counts, [id])} className="ml-auto" />}
      {collapsed && <NavBadge counts={countsOf(counts, [id])} className="absolute left-1/2 top-1 ml-2" />}
    </Link>
  );
  return (
    <li className="relative">
      {collapsed ? (
        <Tooltip text={nav.label} side="right">
          {link}
        </Tooltip>
      ) : (
        link
      )}
    </li>
  );
}

/** All areas by group, in the sidebar and in "More". */
export function NavList({
  areas,
  counts,
  current,
  collapsed = false,
  onPick,
}: {
  areas: NavArea[];
  counts: NavCounts;
  current?: string;
  collapsed?: boolean;
  onPick?: () => void;
}) {
  return GROUPS.map((group) => {
    if (!group.id) return null;
    const items = areas.filter((area) => area.nav.group === group.id);
    if (items.length === 0) return null;
    return (
      <div key={group.label ?? 'top'} className="mb-3">
        {group.label && !collapsed && <div className="px-2.5 pb-1 text-xs font-medium text-muted-foreground">{group.label}</div>}
        {group.label && collapsed && <div className="my-1 border-t border-border" aria-hidden />}
        <ul aria-label={group.label}>
          {items.map((area) => (
            <NavEntry key={area.id} area={area} counts={counts} current={current} collapsed={collapsed} onPick={onPick} />
          ))}
        </ul>
      </div>
    );
  });
}

/** Home and areas without a group. */
function NavTop({ areas, counts, current, collapsed, onPick }: { areas: NavArea[]; counts: NavCounts; current?: string; collapsed: boolean; onPick?: () => void }) {
  const top = areas.filter((area) => !area.nav.group);
  if (top.length === 0) return null;
  return (
    <ul className="mb-3" aria-label="Home">
      {top.map((area) => (
        <NavEntry key={area.id} area={area} counts={counts} current={current} collapsed={collapsed} onPick={onPick} />
      ))}
    </ul>
  );
}

function SettingsLink({ area, current, collapsed, onPick }: { area: NavArea; current?: string; collapsed: boolean; onPick?: () => void }) {
  const [selected] = useSelectedClusters();
  const active = area.id === current;
  const link = (
    <Link
      to={withClusters(area.nav.to, selected)}
      aria-current={active ? 'page' : undefined}
      onClick={onPick}
      className={cn(
        'flex h-9 items-center gap-2.5 rounded-md px-2.5',
        FOCUS,
        active ? 'bg-selected font-medium text-foreground' : 'text-muted-foreground hover:bg-hover hover:text-foreground',
        collapsed && 'justify-center px-0',
      )}
    >
      <area.nav.icon aria-hidden className="size-4 shrink-0" />
      <span className={cn(collapsed && 'sr-only')}>Settings</span>
    </Link>
  );
  if (!collapsed) return link;
  return (
    <Tooltip text="Settings" side="right">
      {link}
    </Tooltip>
  );
}

/** What the key allows, the version of the server and the theme. */
function NavFoot({ collapsed, settings, current, onPick }: { collapsed: boolean; settings?: NavArea; current?: string; onPick?: () => void }) {
  const { info } = useServer();
  return (
    <div className="space-y-2">
      {settings && <SettingsLink area={settings} current={current} collapsed={collapsed} onPick={onPick} />}
      <UserMenu onPick={onPick} collapsed={collapsed} />
      <div className={cn('flex flex-wrap items-center justify-between gap-2', collapsed && 'flex-col')}>
        {info && !collapsed && (
          <div className="min-w-0 text-xs text-muted-foreground">
            <div className="capitalize">{info.caller.role}</div>
            <div className="truncate font-mono" title={`Sartor server ${info.version}`}>
              {info.version}
            </div>
          </div>
        )}
        <ThemeToggle />
      </div>
    </div>
  );
}

/** At the corner of the icon of a phone item. */
const ON_ICON = 'absolute left-1/2 top-1 ml-1.5';

const phoneItem = (active: boolean) => cn('relative flex flex-1 flex-col items-center justify-center gap-0.5 text-xs', FOCUS, active ? 'font-medium text-foreground' : 'text-muted-foreground');

export function PhoneBar({ areas, counts, current }: { areas: NavArea[]; counts: NavCounts; current?: string }) {
  const [selected] = useSelectedClusters();
  const [open, setOpen] = useState(false);
  const shown = phoneAreas(areas);
  const hidden = areas.filter((area) => !shown.includes(area)).map((area) => area.id);
  return (
    <nav aria-label="Main" className="fixed inset-x-0 bottom-0 z-40 flex h-(--bottom-bar) border-t border-border bg-nav lg:hidden">
      {shown.map(({ id, nav: { icon: Icon, label, to } }) => (
        <Link key={id} to={withClusters(to, selected)} aria-current={id === current ? 'page' : undefined} className={phoneItem(id === current)}>
          <Icon aria-hidden className="size-5" />
          {label}
          <NavBadge counts={countsOf(counts, [id])} className={ON_ICON} />
        </Link>
      ))}
      <Dialog open={open} onOpenChange={setOpen}>
        <DialogTrigger className={phoneItem(!!current && !shown.some((area) => area.id === current))}>
          <Menu aria-hidden className="size-5" />
          More
          <NavBadge counts={countsOf(counts, hidden)} className={ON_ICON} />
        </DialogTrigger>
        <DialogContent aria-describedby={undefined}>
          <DialogTitle>All pages</DialogTitle>
          <nav aria-label="All pages">
            <NavTop areas={areas} counts={counts} current={current} collapsed={false} onPick={() => setOpen(false)} />
            <NavList areas={areas} counts={counts} current={current} onPick={() => setOpen(false)} />
          </nav>
          <NavFoot collapsed={false} settings={areas.find((a) => a.id === 'settings')} current={current} onPick={() => setOpen(false)} />
        </DialogContent>
      </Dialog>
    </nav>
  );
}

/** Another page starts at its top, and screen readers and the Tab key start there too. */
function useArrival(main: RefObject<HTMLElement | null>) {
  const { pathname, hash } = useLocation();
  const type = useNavigationType();
  const last = useRef(pathname);
  useEffect(() => {
    if (last.current === pathname) return;
    last.current = pathname;
    if (type !== 'PUSH' || hash) return;
    window.scrollTo(0, 0);
    main.current?.focus({ preventScroll: true });
  }, [pathname, hash, type, main]);
}

export default function Layout({ children }: { children: ReactNode }) {
  const { pathname } = useLocation();
  const server = useServer();
  const [selected] = useSelectedClusters();
  const [searching, setSearching] = useState(false);
  const [collapsed, setCollapsed] = useState(readSidebarCollapsed);
  const main = useRef<HTMLElement>(null);
  const areas = visibleAreas(AREAS, server);
  const mainAreas = areas.filter((area) => area.id !== 'settings');
  const settingsArea = areas.find((area) => area.id === 'settings');
  const counts = useNavCounts(areas);
  const current = areaAt(AREAS, pathname)?.id;
  useArrival(main);

  useEffect(() => initSidebarCollapsed(), []);

  useEffect(() => {
    const onKeyDown = (e: KeyboardEvent) => {
      if (sidebarToggleKey(e)) {
        e.preventDefault();
        setCollapsed((c) => {
          const next = !c;
          writeSidebarCollapsed(next);
          return next;
        });
        return;
      }
      if (!isSearchKey(e)) return;
      e.preventDefault();
      setSearching(true);
    };
    window.addEventListener('keydown', onKeyDown);
    return () => window.removeEventListener('keydown', onKeyDown);
  }, []);

  useEffect(() => {
    writeSidebarCollapsed(collapsed);
  }, [collapsed]);

  return (
      <SearchContext value={() => setSearching(true)}>
        <div className="min-h-dvh bg-background text-foreground">
          <a
            href="#main"
            onClick={(e) => {
              e.preventDefault();
              main.current?.focus();
            }}
            className="fixed left-2 top-2 z-50 -translate-y-16 rounded-md bg-primary px-3 py-2 font-medium text-primary-foreground focus:translate-y-0"
          >
            Skip to the page
          </a>
          <nav
            aria-label="Sidebar"
            className={cn(
              'fixed inset-y-0 left-0 z-40 flex w-(--sidebar-width) flex-col border-r border-border bg-nav max-lg:hidden',
              collapsed && 'items-stretch',
            )}
          >
            <div className="flex flex-col gap-2 p-2">
              <ClusterSwitch collapsed={collapsed} />
              <div className="flex items-center gap-1">
                {!collapsed && (
                  <Link to={withClusters('/', selected)} className={cn('flex min-w-0 flex-1 items-center gap-2 rounded-md p-1.5 font-semibold', FOCUS)}>
                    <span className="grid size-7 place-items-center rounded-md bg-foreground text-background">
                      <SartorMark className="size-4" />
                    </span>
                    <span className="truncate">Sartor</span>
                  </Link>
                )}
                <Button
                  type="button"
                  variant="ghost"
                  size="icon"
                  className={cn('shrink-0', collapsed && 'mx-auto')}
                  aria-label={collapsed ? 'Expand the menu' : 'Collapse the menu'}
                  aria-pressed={collapsed}
                  onClick={() => setCollapsed((c) => !c)}
                >
                  {collapsed ? <PanelLeftOpen aria-hidden /> : <PanelLeftClose aria-hidden />}
                </Button>
              </div>
            </div>
            <div className="min-h-0 flex-1 overflow-y-auto px-2 pt-1">
              <NavTop areas={mainAreas} counts={counts} current={current} collapsed={collapsed} />
              <NavList areas={mainAreas} counts={counts} current={current} collapsed={collapsed} />
            </div>
            <div className="border-t border-border p-3">
              <NavFoot collapsed={collapsed} settings={settingsArea} current={current} />
            </div>
          </nav>
          <main ref={main} id="main" tabIndex={-1} className="min-w-0 pb-(--bottom-bar) outline-none lg:ml-(--sidebar-width)">
            {children}
          </main>
          <PhoneBar areas={areas} counts={counts} current={current} />
          <SearchDialog areas={areas} open={searching} onOpenChange={setSearching} />
        </div>
      </SearchContext>
  );
}