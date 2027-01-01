import { useInfiniteQuery } from '@tanstack/react-query';
import { Link } from 'react-router';
import { ApiProblem, NeedsDatabase } from '@/components/ApiProblem';
import { DataTable, type TableColumn } from '@/components/DataTable';
import { Page } from '@/components/Page';
import { Pill } from '@/components/ops';
import { Loading, State } from '@/components/State';
import { Button } from '@/components/ui/button';
import { keepsPolicies } from '@/lib/access';
import { actorText } from '@/lib/changePhase';
import { pluralCount } from '@/lib/format';
import { withClusters, workloadPath } from '@/lib/paths';
import { useSelectedClusters, useServer } from '@/lib/server';
import { flatten, settingLabel, settingValue } from '@/lib/sizing';
import { overridesQuery } from '@/lib/v2/queries';
import type { Schemas } from '@/lib/v2/client';

type OverrideRow = Schemas['Override'] & { workloadName: string; cluster: string };

export default function Overrides() {
  const { info, showClusters } = useServer();
  const [selected] = useSelectedClusters();
  const noDatabase = !!info && !keepsPolicies(info);
  const { data, error, refetch, hasNextPage, fetchNextPage, isFetchingNextPage } = useInfiniteQuery({ ...overridesQuery(selected), enabled: !noDatabase });
  const rows = data?.pages.flatMap((p) => p.items).map((o): OverrideRow => ({ ...o, workloadName: `${o.workload.namespace}/${o.workload.name}`, cluster: o.workload.cluster }));

  const columns: TableColumn<OverrideRow>[] = [
    {
      key: 'workloadName',
      label: 'Workload',
      sortable: true,
      render: (o) => (
        <div className="max-w-[18rem]">
          <Link to={`${withClusters(workloadPath(o.workload, 'settings'), selected)}#override`} className="block truncate font-medium text-foreground hover:underline" title={o.workloadName}>
            {o.workloadName}
          </Link>
          <div className="truncate text-xs text-muted-foreground">{[o.workload.kind, o.workload.component].filter(Boolean).join(' · ')}</div>
        </div>
      ),
    },
    ...(showClusters ? [{ key: 'cluster', label: 'Cluster', sortable: true, render: (o: OverrideRow) => <span className="block max-w-[12rem] truncate font-mono text-xs text-muted-foreground" title={o.cluster}>{o.cluster}</span> }] : []),
    {
      key: 'settings',
      label: 'Sets',
      render: (o) => (
        <div className="min-w-[12rem] max-w-[26rem] [overflow-wrap:anywhere]">
          {o.paused && <Pill tone="warn" className="mr-2">Paused</Pill>}
          {[...Object.entries(flatten(o.settings)).map(([name, value]) => `${settingLabel(name)}: ${settingValue(name, value)}`), ...(o.writeBack ? [`File: ${o.writeBack.path}`] : [])].join(' · ')}
        </div>
      ),
    },
    { key: 'reason', label: 'Reason', render: (o) => <span className="line-clamp-2 min-w-[10rem] max-w-[22rem] text-muted-foreground [overflow-wrap:anywhere]" title={o.reason}>{o.reason ?? 'None given'}</span> },
    {
      key: 'updatedAt',
      label: 'Changed',
      sortable: true,
      render: (o) => (
        <div className="max-w-[14rem] text-muted-foreground">
          <div className="whitespace-nowrap">{new Date(o.updatedAt).toLocaleDateString()}</div>
          <div className="truncate text-xs text-muted-foreground" title={actorText(o.updatedBy)}>{actorText(o.updatedBy)}</div>
        </div>
      ),
    },
  ];

  const pausedCount = rows ? rows.filter((o) => o.paused).length : 0;
  const sentence = noDatabase
    ? 'Overrides need a database.'
    : !rows
      ? undefined
      : rows.length === 0
        ? 'No overrides.'
        : `${pluralCount(rows.length, 'override')}${pausedCount > 0 ? `, ${pausedCount} paused` : ''}. Overrides win over policies.`;

  const body = noDatabase ? (
    <NeedsDatabase what="overrides" />
  ) : !rows ? (
    error ? <ApiProblem error={error} what="the overrides" onRetry={refetch} /> : <Loading what="the overrides" />
  ) : rows.length === 0 ? (
    <State kind="empty" title="No overrides">
      An override sets something for a single workload. It is made on the page of the workload.
    </State>
  ) : (
    <>
      <DataTable data={rows} columns={columns} searchPlaceholder="Search overrides..." />
      {hasNextPage && (
        <Button variant="outline" size="sm" disabled={isFetchingNextPage} onClick={() => fetchNextPage()}>
          {isFetchingNextPage ? 'Loading…' : 'Load more'}
        </Button>
      )}
    </>
  );

  return (
    <Page title="Overrides" sentence={sentence} clusters="switch">
      {body}
    </Page>
  );
}
