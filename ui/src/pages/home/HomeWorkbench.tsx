import { useMemo, useRef } from 'react';
import { useNavigate, useSearchParams } from 'react-router';
import { useInfiniteQuery } from '@tanstack/react-query';
import { CircleAlert } from 'lucide-react';
import { PhasePill } from '@/components/changes/PhasePill';
import { Panel } from '@/components/Page';
import { Loading } from '@/components/State';
import { formatCount, when } from '@/lib/format';
import { withClusters } from '@/lib/paths';
import { useSelectedClusters } from '@/lib/server';
import { withParams } from '@/lib/params';
import { cn } from '@/lib/utils';
import { allChangesQuery } from '@/lib/v2/queries';
import { isInCluster } from '@/lib/applying';
import type { Attention } from './useAttention';
import { SavingsSummary } from './SavingsSummary';
import { HomeCasePanel } from './HomeCasePanel';
import { buildHomeQueue, HOME_SEGMENTS, type HomeRow, type HomeSegment } from './homeQueue';
import { useHomeKeyboard } from './useHomeKeyboard';
function RowIcon({ row }: { row: HomeRow }) {
  if (row.tone === 'bad') return <CircleAlert aria-hidden className="size-4 text-bad" />;
  if (row.tone === 'warn') return <CircleAlert aria-hidden className="size-4 text-warn" />;
  return <span aria-hidden className="size-2 rounded-full bg-muted-foreground" />;
}

/** Home workbench: sectioned queue and case panel (mockup 01/02, 79/80). */
export function HomeWorkbench({ attention, footer }: { attention: Attention; footer?: React.ReactNode }) {
  const [params, setParams] = useSearchParams();
  const navigate = useNavigate();
  const [selected] = useSelectedClusters();
  const listRef = useRef<HTMLDivElement>(null);
  const picked = params.get('case')?.trim();
  const { data: changesData, isPending: changesLoading } = useInfiniteQuery(allChangesQuery({ clusters: selected }));
  const changes = useMemo(() => changesData?.pages[0]?.items ?? [], [changesData]);

  const rows = useMemo(() => buildHomeQueue(attention.items, changes), [attention.items, changes]);
  const selectedRow = rows.find((r) => r.id === picked) ?? rows.find((r) => r.segment === 'needs') ?? rows[0];

  const setCase = (id: string) => setParams((p) => withParams(p, { case: id }), { replace: true });

  useHomeKeyboard(listRef, '[data-home-row]', (el) => {
    const href = el.dataset.fullPage;
    if (href) navigate(withClusters(href, selected));
  });

  const counts = Object.fromEntries(HOME_SEGMENTS.map((s) => [s.id, rows.filter((r) => r.segment === s.id).length])) as Record<HomeSegment, number>;

  if (attention.loading || changesLoading) {
    return <Loading what="what waits" rows={6} />;
  }

  return (
    <section aria-labelledby="home-workbench-title" className="grid gap-4 lg:grid-cols-[minmax(0,1fr)_minmax(300px,400px)] lg:items-start">
      <Panel flush aria-labelledby="home-workbench-title">
        <h2 id="home-workbench-title" className="sr-only">
          What waits
        </h2>
        <div ref={listRef} className="max-h-[min(70vh,36rem)] overflow-y-auto lg:max-h-[calc(100vh-14rem)]">
          {HOME_SEGMENTS.map((seg) => {
            const section = rows.filter((r) => r.segment === seg.id);
            if (section.length === 0 && seg.id !== 'needs') return null;
            return (
              <section key={seg.id} aria-labelledby={`home-${seg.id}`} className="border-b border-border last:border-b-0">
                <div className="flex items-center justify-between gap-2 px-4 py-2">
                  <h2 id={`home-${seg.id}`} className="text-sm font-semibold">
                    {seg.label}{' '}
                    <span className="font-normal text-muted-foreground">({formatCount(counts[seg.id] ?? section.length)})</span>
                  </h2>
                  {seg.id === 'needs' && (
                    <span className="hidden text-xs text-muted-foreground sm:inline" aria-hidden>
                      J · K
                    </span>
                  )}
                </div>
                {section.length === 0 ? (
                  <p className="px-4 pb-3 text-sm text-muted-foreground">{seg.id === 'needs' ? 'Nothing needs you right now.' : 'Nothing here.'}</p>
                ) : (
                  <ul>
                    {section.map((row) => {
                      const active = row.id === selectedRow?.id;
                      const changeId = row.id.startsWith('chg/') ? row.id.slice(4) : undefined;
                      const change = changeId ? changes.find((c) => c.id === changeId) : undefined;
                      return (
                        <li key={row.id}>
                          <button
                            type="button"
                            data-home-row={row.id}
                            data-full-page={row.fullPage}
                            aria-current={active ? 'true' : undefined}
                            onClick={() => setCase(row.id)}
                            className={cn(
                              'flex w-full items-start gap-3 border-t border-border px-4 py-3 text-left hover:bg-accent/50 focus-visible:outline-2 focus-visible:-outline-offset-2 focus-visible:outline-ring',
                              active && 'bg-accent/70',
                            )}
                          >
                            <span className="mt-1 shrink-0">
                              <RowIcon row={row} />
                            </span>
                            <span className="min-w-0 flex-1">
                              <span className="block font-medium [overflow-wrap:anywhere]">{row.title}</span>
                              <span className="block text-sm text-muted-foreground [overflow-wrap:anywhere]">{row.text}</span>
                            </span>
                            {change && <PhasePill phase={change.phase} inCluster={isInCluster(change)} />}
                            {row.since !== undefined && (
                              <time dateTime={new Date(row.since).toISOString()} className="shrink-0 text-xs text-muted-foreground">
                                {when(new Date(row.since).toISOString())}
                              </time>
                            )}
                          </button>
                        </li>
                      );
                    })}
                  </ul>
                )}
              </section>
            );
          })}
        </div>
      </Panel>
      <HomeCasePanel caseRef={selectedRow?.caseRef} />
      <div className="grid gap-4 lg:col-span-2 lg:grid-cols-2">
        {footer}
        <SavingsSummary />
      </div>
    </section>
  );
}