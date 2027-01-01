import { useEffect, useRef, useState, type ReactNode, type RefObject } from 'react';
import { Link, useLocation, useNavigationType } from 'react-router';
import { Menu } from 'lucide-react';
import { AREAS } from '@/areas';
import { useNavCounts, type NavCounts } from '@/areas/navCounts';
import { areaAt, GROUPS, phoneAreas, visibleAreas, type NavArea } from '@/areas/navigation';
import { withClusters } from '@/lib/paths';
import { isSearchKey, SearchContext } from '@/lib/searchContext';
import { useSelectedClusters, useServer } from '@/lib/server';
import { cn } from '@/lib/utils';
import { NavBadge } from './NavBadge';
import { SearchDialog } from './SearchDialog';
import { UserMenu } from './sign-in/UserMenu';
import { ThemeToggle } from './ThemeToggle';
import { Dialog, DialogContent, DialogTitle, DialogTrigger } from './ui/dialog';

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

/** All areas by group, in the sidebar and in "More". */
export function NavList({ areas, counts, current, onPick }: { areas: NavArea[]; counts: NavCounts; current?: string; onPick?: () => void }) {
  const [selected] = useSelectedClusters();
  return GROUPS.map((group) => {
    const items = areas.filter((area) => area.nav.group === group.id);
    if (items.length === 0) return null;
    return (
      <div key={group.label ?? 'top'} className="mb-3">
        {group.label && <div className="px-2.5 pb-1 text-xs font-medium text-muted-foreground">{group.label}</div>}
        <ul aria-label={group.label}>
          {items.map(({ id, nav: { icon: Icon, label, to } }) => (
            <li key={id}>
              <Link
                to={withClusters(to, selected)}
                aria-current={id === current ? 'page' : undefined}
                onClick={onPick}
                className={cn(
                  'flex h-8 items-center gap-2.5 rounded-md px-2.5 pointer-coarse:h-11',
                  FOCUS,
                  id === current ? 'bg-accent font-medium text-foreground' : 'text-muted-foreground hover:bg-accent/60 hover:text-foreground',
                )}
              >
                <Icon aria-hidden className="size-4 shrink-0" />
                {label}
                <NavBadge counts={countsOf(counts, [id])} className="ml-auto" />
              </Link>
            </li>
          ))}
        </ul>
      </div>
    );
  });
}

/** What the key allows, the version of the server and the theme. */
function NavFoot({ onPick }: { onPick?: () => void }) {
  const { info } = useServer();
  return (
    <div className="space-y-2">
      <UserMenu onPick={onPick} />
      <div className="flex flex-wrap items-center justify-between gap-2">
        {info && (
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
    <nav aria-label="Main" className="fixed inset-x-0 bottom-0 z-40 flex h-(--bottom-bar) border-t border-border bg-sunk lg:hidden">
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
            <NavList areas={areas} counts={counts} current={current} onPick={() => setOpen(false)} />
          </nav>
          <NavFoot onPick={() => setOpen(false)} />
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
  const main = useRef<HTMLElement>(null);
  const areas = visibleAreas(AREAS, server);
  const counts = useNavCounts(areas);
  const current = areaAt(AREAS, pathname)?.id;
  useArrival(main);

  useEffect(() => {
    const onKeyDown = (e: KeyboardEvent) => {
      if (!isSearchKey(e)) return;
      e.preventDefault();
      setSearching(true);
    };
    window.addEventListener('keydown', onKeyDown);
    return () => window.removeEventListener('keydown', onKeyDown);
  }, []);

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
        <nav aria-label="Main" className="fixed inset-y-0 left-0 z-40 flex w-54 flex-col border-r border-border bg-sunk max-lg:hidden">
          <Link to={withClusters('/', selected)} className={cn('m-2 flex items-center gap-2.5 rounded-md p-1.5 font-semibold', FOCUS)}>
            <span className="grid size-7 place-items-center rounded-md bg-primary text-primary-foreground">
              <SartorMark className="size-4" />
            </span>
            Sartor
          </Link>
          <div className="min-h-0 flex-1 overflow-y-auto px-2 pt-1">
            <NavList areas={areas} counts={counts} current={current} />
          </div>
          <div className="border-t border-border p-3">
            <NavFoot />
          </div>
        </nav>
        <main ref={main} id="main" tabIndex={-1} className="min-w-0 pb-(--bottom-bar) outline-none lg:ml-54">
          {children}
        </main>
        <PhoneBar areas={areas} counts={counts} current={current} />
        <SearchDialog areas={areas} open={searching} onOpenChange={setSearching} />
      </div>
    </SearchContext>
  );
}
