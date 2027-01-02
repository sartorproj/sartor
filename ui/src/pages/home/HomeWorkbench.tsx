import { useCallback, useEffect, useMemo, type ReactNode } from 'react';
import { Link, useSearchParams } from 'react-router';
import { useInfiniteQuery } from '@tanstack/react-query';
import { Panel } from '@/components/Page';
import { PhasePill } from '@/components/changes/PhasePill';
import { Loading, State } from '@/components/State';
import { Button } from '@/components/ui/button';
import { isInCluster } from '@/lib/applying';
import { formatCount } from '@/lib/format';
import { withClusters } from '@/lib/paths';
import { useSelectedClusters } from '@/lib/server';
import { withParams } from '@/lib/params';
import { cn } from '@/lib/utils';
import { allChangesQuery } from '@/lib/v2/queries';
import type { Attention } from './useAttention';
import { SavingsSummary } from './SavingsSummary';

type Segment = 'needs' | 'underway' | 'done';

const DONE_PHASES = new Set(['Verified', 'Rejected', 'Withdrawn', 'Superseded']);

function segmentOf(phase: string): Segment {
  if (DONE_PHASES.has(phase)) return 'done';
  if (phase === 'Opened' || phase === 'Approval') return 'needs';
  return 'underway';
}

function CasePanel({ title, text, action }: { title: string; text: string; action: { label: string; to: string } }) {
  const [selected] = useSelectedClusters();
  return (
    <aside className="flex min-h-48 flex-col rounded-lg border border-border bg-panel lg:min-h-0">
      <div className="flex-1 space-y-3 p-4">
        <h2 className="font-semibold [overflow-wrap:anywhere]">{title}</h2>
        <p className="text-sm text-muted-foreground [overflow-wrap:anywhere]">{text}</p>
      </div>
      <footer className="border-t border-border p-4">
        <Button asChild className="w-full sm:w-auto">
          <Link to={withClusters(action.to, selected)}>{action.label}</Link>
        </Button>
      </footer>
    </aside>
  );
}

/** Home list with segments and a case panel beside it on wide screens. */
export function HomeWorkbench({ attention, footer }: { attention: Attention; footer?: ReactNode }) {
  const [params, setParams] = useSearchParams();
  const segment = (params.get('queue') as Segment | null) ?? 'needs';
  const pick = params.get('case')?.trim();
  const [selected] = useSelectedClusters();
  const { data: changesData, isPending: changesLoading } = useInfiniteQuery(allChangesQuery({ clusters: selected }));
  const changes = useMemo(() => changesData?.pages[0]?.items ?? [], [changesData]);

  const attentionRows = useMemo(
    () =>
      attention.items.map((item) => ({
        id: `${item.source.id}/${item.id}`,
        title: item.title,
        text: item.text,
        action: item.action,
        segment: 'needs' as const,
      })),
    [attention.items],
  );

  const changeRows = useMemo(
    () =>
      changes.map((c) => ({
        id: `change/${c.id}`,
        title: c.workload.name,
        text: [c.workload.cluster, c.workload.namespace].filter(Boolean).join(', '),
        action: { label: 'Open the change', to: `/changes/${encodeURIComponent(c.id)}` },
        segment: segmentOf(c.phase),
        phase: c.phase,
        inCluster: isInCluster(c),
      })),
    [changes],
  );

  const all = [...attentionRows, ...changeRows];
  const filtered = all.filter((r) => r.segment === segment);
  const selectedRow = filtered.find((r) => r.id === pick) ?? filtered[0];

  const counts = {
    needs: all.filter((r) => r.segment === 'needs').length,
    underway: all.filter((r) => r.segment === 'underway').length,
    done: all.filter((r) => r.segment === 'done').length,
  };

  const setSegment = (q: Segment) => setParams((p) => withParams(p, { queue: q === 'needs' ? undefined : q, case: undefined }), { replace: true });
  const setCase = useCallback((id: string) => setParams((p) => withParams(p, { case: id }), { replace: true }), [setParams]);

  const move = useCallback(
    (delta: number) => {
      if (filtered.length === 0) return;
      const at = filtered.findIndex((r) => r.id === selectedRow?.id);
      const i = Math.max(0, Math.min(filtered.length - 1, at + delta));
      setCase(filtered[i]!.id);
    },
    [filtered, selectedRow?.id, setCase],
  );

  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.target instanceof HTMLInputElement || e.target instanceof HTMLTextAreaElement) return;
      if (e.key === 'j' || e.key === 'J') {
        e.preventDefault();
        move(1);
      }
      if (e.key === 'k' || e.key === 'K') {
        e.preventDefault();
        move(-1);
      }
    };
    window.addEventListener('keydown', onKey);
    return () => window.removeEventListener('keydown', onKey);
  }, [move]);

  return (
    <section aria-labelledby="home-workbench-title" className="grid gap-4 lg:grid-cols-[minmax(0,1fr)_minmax(280px,360px)] lg:items-start">
      <Panel flush id="home-workbench-title" title="What waits">
        <div className="flex gap-1 overflow-x-auto border-b border-border px-4 py-2" role="tablist" aria-label="Queues">
          {(
            [
              ['needs', 'Needs you', counts.needs],
              ['underway', 'Under way', counts.underway],
              ['done', 'Done', counts.done],
            ] as const
          ).map(([id, label, count]) => (
            <button
              key={id}
              type="button"
              role="tab"
              aria-selected={segment === id}
              onClick={() => setSegment(id)}
              className={cn(
                'inline-flex h-8 shrink-0 items-center gap-1.5 rounded-md px-3 text-sm font-medium',
                segment === id ? 'bg-accent text-foreground' : 'text-muted-foreground hover:bg-accent/60',
              )}
            >
              {label}
              {count > 0 && <span className="font-mono text-xs tabular-nums">{formatCount(count)}</span>}
            </button>
          ))}
        </div>
        {attention.loading || changesLoading ? (
          <Loading what="what waits" rows={4} />
        ) : filtered.length === 0 ? (
          <State kind="empty" title={segment === 'needs' ? 'Nothing needs you' : 'Nothing here'}>
            {segment === 'needs' ? 'Changes and alerts will show up when something needs a person.' : 'Try another segment.'}
          </State>
        ) : (
          <ul>
            {filtered.map((row) => {
              const active = row.id === selectedRow?.id;
              const change = 'phase' in row ? row : undefined;
              return (
                <li key={row.id} className="border-t border-border">
                  <button
                    type="button"
                    onClick={() => setCase(row.id)}
                    className={cn('flex w-full items-start gap-3 px-4 py-3 text-left hover:bg-accent/50', active && 'bg-accent/60')}
                  >
                    <span className="min-w-0 flex-1">
                      <span className="block font-medium [overflow-wrap:anywhere]">{row.title}</span>
                      <span className="block text-sm text-muted-foreground [overflow-wrap:anywhere]">{row.text}</span>
                    </span>
                    {change && <PhasePill phase={change.phase} inCluster={change.inCluster} />}
                  </button>
                </li>
              );
            })}
          </ul>
        )}
      </Panel>
      {selectedRow ? (
        <CasePanel title={selectedRow.title} text={selectedRow.text} action={selectedRow.action} />
      ) : (
        <aside className="hidden rounded-lg border border-dashed border-border p-4 text-sm text-muted-foreground lg:block">Pick a row to see what to do next.</aside>
      )}
      <div className="grid gap-4 lg:col-span-2 lg:grid-cols-2">
        {footer}
        <SavingsSummary />
      </div>
    </section>
  );
}