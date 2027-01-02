import { useLayoutEffect, useRef, type HTMLAttributes, type ReactNode } from 'react';
import { Link, NavLink, useLocation } from 'react-router';
import { AREAS } from '@/areas';
import { tabsAt } from '@/areas/navigation';
import { formatCount } from '@/lib/format';
import { withClusters } from '@/lib/paths';
import { useSelectedClusters, useServer } from '@/lib/server';
import { useTitle } from '@/lib/useTitle';
import { cn } from '@/lib/utils';
import type { Crumb } from './ops';
import { PageSidebarToggle } from './PageSidebarToggle';
import { PageTools, SwitchedNotes, type PageClusters } from './PageTools';

export interface PageTab {
  to: string;
  label: string;
  count?: number;
  /** For the tab at the address of the page itself, which all others start with. */
  end?: boolean;
}

/** Tabs that are addresses. For tabs within a page use `ui/tabs`. */
export function PageTabs({ label, tabs }: { label: string; tabs: PageTab[] }) {
  const { pathname } = useLocation();
  const nav = useRef<HTMLElement>(null);
  // On a phone the current tab can be past the edge. scrollIntoView could also move the page.
  useLayoutEffect(() => {
    const row = nav.current;
    const tab = row?.querySelector('[aria-current]')?.getBoundingClientRect();
    if (!row || !tab) return;
    const { left, right } = row.getBoundingClientRect();
    if (tab.right > right) row.scrollLeft += tab.right - right + 16;
    else if (tab.left < left) row.scrollLeft -= left - tab.left + 16;
  }, [pathname, tabs.length]);
  return (
    <nav ref={nav} aria-label={label} className="flex gap-1 overflow-x-auto border-b border-border px-4 sm:px-6">
      {tabs.map(({ to, label, count, end }) => (
        <NavLink
          key={to}
          to={to}
          end={end}
          className={({ isActive }) =>
            cn(
              '-mb-px flex shrink-0 items-center gap-1.5 whitespace-nowrap border-b-2 px-2.5 py-2 font-medium focus-visible:outline-2 focus-visible:-outline-offset-2 focus-visible:outline-ring pointer-coarse:min-h-11',
              isActive ? 'border-foreground text-foreground' : 'border-transparent text-muted-foreground hover:text-foreground',
            )
          }
        >
          {label}
          {count !== undefined && <span className="rounded-full bg-muted px-1.5 text-xs text-muted-foreground">{formatCount(count)}</span>}
        </NavLink>
      ))}
    </nav>
  );
}

/** The tabs that the area of this page has in its `area.ts`. `Page` shows them by itself. */
export function AreaTabs() {
  const { pathname } = useLocation();
  const server = useServer();
  const [selected] = useSelectedClusters();
  const found = tabsAt(AREAS, pathname, server);
  if (!found) return null;
  return <PageTabs label={found.area.nav.label} tabs={found.tabs.map(({ to, label }) => ({ to: withClusters(to, selected), label, end: true }))} />;
}

/**
 * The frame of a page: where it is, what it is called, one sentence about what it shows now, the
 * actions and the tabs. Each page has exactly one, also while it loads or fails.
 */
export function Page({
  title,
  sentence,
  crumbs = [],
  actions,
  tabs,
  clusters,
  children,
}: {
  title: string;
  /** What is the case now, not what the page is for: "2 alerts, 1 connection. Everything else works." */
  sentence?: ReactNode;
  /** The pages above this one, from the top. */
  crumbs?: Crumb[];
  actions?: ReactNode;
  /** Only for a page with tabs of its own. Those of its area are there without it. */
  tabs?: ReactNode;
  clusters?: PageClusters;
  children: ReactNode;
}) {
  const heading = useTitle();
  const detailPage = crumbs.length > 0;
  const belowBar = sentence || actions || detailPage;
  return (
    <>
      <header className="sm:px-6">
        <div className="flex min-h-10 items-center gap-2 border-b border-border px-4 sm:px-0">
          <PageSidebarToggle className="max-lg:hidden" />
          <div className="min-w-0 flex-1">
            {detailPage ? (
              <nav aria-label="Breadcrumb" className="min-w-0 text-13 text-muted-foreground">
                <ol className="flex flex-wrap items-center gap-x-1.5">
                  {crumbs.map(({ label, to }, i) => (
                    <li key={i} className="flex min-w-0 items-center gap-1.5">
                      {to ? (
                        <Link to={to} className="truncate text-link hover:underline">
                          {label}
                        </Link>
                      ) : (
                        <span className="truncate">{label}</span>
                      )}
                      {i < crumbs.length - 1 && <span aria-hidden>/</span>}
                    </li>
                  ))}
                </ol>
              </nav>
            ) : (
              <h1 ref={heading} className="truncate text-title font-semibold tracking-tight text-balance [overflow-wrap:anywhere]">
                {title}
              </h1>
            )}
          </div>
          <div className="flex shrink-0 items-center gap-2">
            <PageTools clusters={clusters} />
          </div>
        </div>
        {belowBar && (
          <div className="flex flex-wrap items-start justify-between gap-x-6 gap-y-3 px-4 pb-4 pt-3 sm:px-0">
            <div className="min-w-0 max-w-full">
              {detailPage && (
                <h1 ref={heading} className="text-title font-semibold tracking-tight text-balance [overflow-wrap:anywhere]">
                  {title}
                </h1>
              )}
              {sentence && <div className={cn('max-w-[75ch] text-muted-foreground', detailPage && 'mt-1')}>{sentence}</div>}
            </div>
            {actions && <div className="flex flex-wrap items-center gap-2">{actions}</div>}
          </div>
        )}
      </header>
      {clusters === 'switch' && <SwitchedNotes />}
      {tabs ?? <AreaTabs />}
      <div className="grid grid-cols-[minmax(0,1fr)] gap-4 px-4 pb-8 sm:px-6 [:not(header)+&]:pt-4">{children}</div>
    </>
  );
}

/** One subject of a page. `note` is a short remark or a link at the right of the title. */
export function Panel({
  title,
  note,
  flush = false,
  className,
  children,
  ...props
}: Omit<HTMLAttributes<HTMLElement>, 'title'> & {
  title?: string;
  note?: ReactNode;
  /** For rows, tables and timelines, which go to the edge. */
  flush?: boolean;
}) {
  return (
    <section aria-label={title} className={cn('@container min-w-0 rounded-lg border border-border bg-panel', className)} {...props}>
      {title && (
        <div className="flex flex-wrap items-baseline justify-between gap-x-4 gap-y-1 px-4 py-3">
          <h2 className="text-sm font-semibold">{title}</h2>
          {note && <div className="text-13 text-muted-foreground">{note}</div>}
        </div>
      )}
      <div className={cn(!flush && 'px-4 pb-4', !flush && !title && 'pt-4')}>{children}</div>
    </section>
  );
}

export interface Fact {
  label: string;
  value: ReactNode;
  /** A word about the value, as "fits" or "too low". */
  note?: ReactNode;
}

/** What is known about one thing: in a line above a page, or as rows in a panel beside it. */
export function Facts({ facts, layout = 'line' }: { facts: Fact[]; layout?: 'line' | 'rows' }) {
  if (layout === 'rows') {
    return (
      <dl>
        {facts.map(({ label, value, note }) => (
          <div key={label} className="flex flex-wrap justify-between gap-x-4 border-t border-border px-4 py-2">
            <dt className="text-muted-foreground">{label}</dt>
            <dd className="text-right font-medium [overflow-wrap:anywhere]">
              {value} {note && <span className="font-normal text-muted-foreground">{note}</span>}
            </dd>
          </div>
        ))}
      </dl>
    );
  }
  return (
    <dl className="flex flex-wrap gap-x-8 gap-y-3">
      {facts.map(({ label, value, note }) => (
        <div key={label} className="min-w-24">
          <dt className="text-xs text-muted-foreground">{label}</dt>
          <dd className="font-medium [overflow-wrap:anywhere]">
            {value} {note && <span className="font-normal text-muted-foreground">{note}</span>}
          </dd>
        </div>
      ))}
    </dl>
  );
}

/** An old and a new value. */
export function ValueChange({ from, to }: { from: string; to: string }) {
  return (
    <span className="whitespace-nowrap font-mono text-13 tabular-nums">
      <span className="sr-only">from </span>
      <del className="text-muted-foreground">{from}</del>
      <span className="font-sans"> to </span>
      <ins className="font-semibold no-underline">{to}</ins>
    </span>
  );
}
